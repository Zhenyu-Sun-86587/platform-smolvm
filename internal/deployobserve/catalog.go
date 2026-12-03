//go:build linux && cgo

package deployobserve

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	_ "github.com/mattn/go-sqlite3"
)

type catalogObservation struct {
	Schema
	refs     []Reference
	security map[string]string
	activity string
}

type catalogReader func(context.Context, *sql.DB, *catalogObservation) error

// Both deploy observation and bundle-history.py use these versioned pins.
//
//go:embed catalog_readers.json
var catalogReaderJSON []byte

var catalogReaderContracts, catalogReaderContractError = loadCatalogReaderContracts()

func loadCatalogReaderContracts() (map[string]catalogReaderContract, error) {
	var contracts map[string]catalogReaderContract
	err := json.Unmarshal(catalogReaderJSON, &contracts)
	return contracts, err
}

type catalogReaderContract struct {
	ExtraVersions []int `json:"extra_versions"`
	First         int   `json:"first"`
	Last          int   `json:"last"`
	References    []struct {
		Since   int      `json:"since"`
		Through int      `json:"through"`
		SQL     []string `json:"sql"`
	} `json:"references"`
}

func (c catalogReaderContract) supports(version int) bool {
	return version > 0 && (slices.Contains(c.ExtraVersions, version) || c.First <= version && version <= c.Last)
}

func (c catalogReaderContract) queries(version int) []string {
	var queries []string
	for _, ref := range c.References {
		if ref.Since <= version && (ref.Through == 0 || version <= ref.Through) {
			queries = append(queries, strings.Join(ref.SQL, "\n"))
		}
	}
	return queries
}

func observeCatalog(ctx context.Context, path string, query catalogReader, includeWAL bool) catalogObservation {
	unavailable := func(detail string) catalogObservation {
		return catalogObservation{activity: Unknown, Schema: Schema{Evidence: Evidence{Unknown, detail}}}
	}
	if path == "" {
		return unavailable("catalog path is unspecified")
	}
	realPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		return catalogObservation{activity: Unknown, Schema: Schema{Evidence: absent(err)}}
	}
	before, err := regularStamp(realPath)
	if err != nil {
		return catalogObservation{activity: Unknown, Schema: Schema{Evidence: absent(err)}}
	}
	if includeWAL {
		snapshot, err := readCatalogSnapshot(ctx, path, realPath, before, query)
		if err != nil {
			return unavailable(err.Error())
		}
		return snapshot
	}
	if err := quietCatalog(realPath); err != nil {
		return unavailable(err.Error())
	}
	// Immutable read-only SQLite access opens no journal or shared-memory side
	// files. A nonempty journal invalidates this observation because immutable
	// mode otherwise would read an older database view.
	result, err := readCatalog(ctx, realPath, true, query)
	after, statErr := regularStamp(realPath)
	rechecked, resolveErr := filepath.EvalSymlinks(path)
	switch {
	case resolveErr != nil || rechecked != realPath || statErr != nil || !sameCatalogStamp(before, after):
		return unavailable("catalog changed during the read-only observation")
	case quietCatalog(realPath) != nil:
		return unavailable("catalog journal changed during the read-only observation")
	case err != nil:
		return unavailable(err.Error())
	default:
		return result
	}
}

func readCatalogSnapshot(ctx context.Context, requestedPath, source string, before os.FileInfo, query catalogReader) (catalogObservation, error) {
	var zero catalogObservation
	wal, err := catalogSidecarStamp(source + "-wal")
	if err != nil {
		return zero, errors.New("cannot inspect catalog WAL")
	}
	if _, err := os.Lstat(source + "-journal"); !errors.Is(err, fs.ErrNotExist) {
		return zero, errors.New("cannot snapshot a catalog with a rollback journal")
	}
	scratch, err := os.MkdirTemp("", "sandbox-deploy-catalog-")
	if err != nil {
		return zero, errors.New("cannot create a private catalog snapshot")
	}
	defer os.RemoveAll(scratch)
	snapshot := filepath.Join(scratch, "catalog.sqlite")
	if err := copyCatalogFile(ctx, source, snapshot, before); err != nil {
		return zero, err
	}
	if wal != nil && wal.Size() != 0 {
		if err := copyCatalogFile(ctx, source+"-wal", snapshot+"-wal", wal); err != nil {
			return zero, err
		}
	}
	rechecked, resolveErr := filepath.EvalSymlinks(requestedPath)
	after, statErr := regularStamp(source)
	walAfter, walErr := catalogSidecarStamp(source + "-wal")
	_, journalErr := os.Lstat(source + "-journal")
	if resolveErr != nil || rechecked != source || statErr != nil || !sameCatalogStamp(before, after) ||
		walErr != nil || !sameCatalogStamp(wal, walAfter) || !errors.Is(journalErr, fs.ErrNotExist) {
		return zero, errors.New("catalog or WAL changed during the read-only snapshot")
	}
	// SQLite can build its WAL shared-memory index in this private directory.
	// The live database and its sidecars are never passed to SQLite.
	return readCatalog(ctx, snapshot, false, query)
}

func catalogSidecarStamp(filename string) (os.FileInfo, error) {
	info, err := os.Lstat(filename)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err == nil && !info.Mode().IsRegular() {
		return nil, errors.New("catalog sidecar is not a regular file")
	}
	return info, err
}

func sameCatalogStamp(before, after os.FileInfo) bool {
	if before == nil || after == nil {
		return before == after
	}
	return os.SameFile(before, after) && before.Mode() == after.Mode() &&
		before.Size() == after.Size() && before.ModTime().Equal(after.ModTime())
}

func copyCatalogFile(ctx context.Context, source, dest string, stamp os.FileInfo) error {
	input, opened, err := openRegular(source)
	if err != nil {
		return errors.New("cannot open the catalog or WAL for a read-only snapshot")
	}
	defer input.Close()
	if !sameCatalogStamp(stamp, opened) {
		return errors.New("catalog or WAL changed before the read-only snapshot")
	}
	output, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return errors.New("cannot create a private catalog snapshot file")
	}
	_, copyErr := io.CopyN(output, catalogSnapshotReader{ctx, input}, stamp.Size())
	closeErr := output.Close()
	after, statErr := input.Stat()
	if copyErr != nil || closeErr != nil || statErr != nil || !sameCatalogStamp(stamp, after) {
		return errors.New("cannot copy a stable catalog or WAL for the read-only snapshot")
	}
	return nil
}

type catalogSnapshotReader struct {
	ctx   context.Context
	input *os.File
}

func (r catalogSnapshotReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.input.Read(p)
}

func readCatalog(ctx context.Context, filename string, immutable bool, query catalogReader) (catalogObservation, error) {
	queryParameters := "mode=ro&_query_only=on"
	if immutable {
		queryParameters += "&immutable=1"
	}
	dsn := url.URL{Scheme: "file", Path: filename, RawQuery: queryParameters}
	db, err := sql.Open("sqlite3", dsn.String())
	if err != nil {
		return catalogObservation{}, errors.New("cannot open catalog read-only")
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	result := catalogObservation{activity: Unknown}
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&result.Version); err != nil {
		return catalogObservation{}, errors.New("catalog schema could not be inspected")
	}
	if err := query(ctx, db, &result); err != nil {
		return catalogObservation{}, errors.New("catalog schema or reader records could not be inspected")
	}
	result.Evidence = Evidence{State: Present}
	return result, nil
}

func quietCatalog(path string) error {
	for _, suffix := range []string{"-wal", "-journal"} {
		info, err := os.Stat(path + suffix)
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil || !info.Mode().IsRegular():
			return errors.New("cannot inspect catalog journal state")
		case info.Size() > 0:
			return errors.New("catalog has a nonempty journal; a current read-only view is unavailable")
		}
	}
	return nil
}

func platformCatalog(ctx context.Context, db *sql.DB, out *catalogObservation) error {
	var meta int
	version := out.Version
	if err := db.QueryRowContext(ctx, "SELECT schema_version FROM meta WHERE id=1").Scan(&meta); err != nil {
		return err
	}
	contract := catalogReaderContracts["platform"]
	if catalogReaderContractError != nil || meta != version || !contract.supports(version) {
		return errors.New("unexpected platform catalog schema")
	}
	if version <= 2 {
		return nil
	}
	out.security = make(map[string]string)
	rows, err := db.QueryContext(ctx, "SELECT id, security_status FROM runtime_bundles")
	if err != nil {
		return err
	}
	for rows.Next() {
		var digest, status string
		if err := rows.Scan(&digest, &status); err != nil {
			rows.Close()
			return err
		}
		out.security[digest] = status
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}

	return out.readReferences(ctx, db, contract.queries(version))
}

func workerCatalog(ctx context.Context, db *sql.DB, out *catalogObservation) error {
	contract := catalogReaderContracts["worker"]
	if catalogReaderContractError != nil || !contract.supports(out.Version) {
		return errors.New("unexpected Worker catalog schema")
	}
	if err := out.readReferences(ctx, db, contract.queries(out.Version)); err != nil {
		return err
	}
	out.activity = "idle"
	for _, ref := range out.refs {
		switch ref.Kind {
		case "worker-execution", "worker-operation", "worker-migration-source", "worker-migration-target":
			out.activity = "active"
			return nil
		}
	}
	return nil
}

func (out *catalogObservation) readReferences(ctx context.Context, db *sql.DB, queries []string) error {
	for _, query := range queries {
		rows, err := db.QueryContext(ctx, query)
		if err != nil {
			return err
		}
		columns, err := rows.Columns()
		if err != nil || (len(columns) != 4 && len(columns) != 5) {
			rows.Close()
			return errors.New("unexpected reader reference columns")
		}
		for rows.Next() {
			var ref Reference
			args := []any{&ref.Kind, &ref.ID, &ref.BundleDigest, &ref.ReaderID}
			if len(columns) == 5 {
				args = append(args, &ref.TargetID)
			}
			if err := rows.Scan(args...); err != nil {
				rows.Close()
				return err
			}
			if !validDigest(ref.BundleDigest) || ref.ID == "" || !validReaderIfSet(ref.ReaderID) {
				rows.Close()
				return errors.New("invalid reader reference")
			}
			out.refs = append(out.refs, ref)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func (o *Observation) observeReaders(ctx context.Context, target Target) {
	p := target.Paths
	o.ReaderReferencesState = Evidence{State: Present}
	var security map[string]string
	for _, item := range []struct {
		path   string
		query  catalogReader
		schema **Schema
	}{
		{p.PlatformDB, platformCatalog, &o.PlatformSchema}, {p.WorkerDB, workerCatalog, &o.WorkerSchema},
	} {
		if item.path == "" {
			continue
		}
		result := observeCatalog(ctx, item.path, item.query, target.CatalogWAL)
		*item.schema = &result.Schema
		if item.schema == &o.WorkerSchema {
			o.WorkerActivity = result.activity
			if result.State == Missing && o.Install.State == Missing {
				o.WorkerActivity = "idle"
			}
		}
		if result.State != Present && !(result.State == Missing && o.Install.State == Missing) {
			o.ReaderReferencesState = Evidence{Unknown, "one or more managed catalogs could not be inspected"}
		}
		if result.security != nil {
			security = result.security
		}
		o.ReaderReferences = append(o.ReaderReferences, result.refs...)
	}
	if p.Backups != "" {
		refs, evidence := observeBackups(ctx, p.Backups)
		o.ReaderReferences = append(o.ReaderReferences, refs...)
		if evidence.State == Unknown {
			o.ReaderReferencesState = evidence
		}
	}
	o.Readers, o.ReaderHistory = observeHistory(ctx, p.BundleHistory, security)
	// Some legacy Worker tables retain a Bundle reference without directly
	// storing its reader. Resolve it through that exact installed manifest.
	for index, ref := range o.ReaderReferences {
		if ref.ReaderID != "" {
			continue
		}
		for _, reader := range o.Readers {
			if reader.State == Present && reader.Digest == ref.BundleDigest {
				o.ReaderReferences[index].ReaderID = reader.ReaderID
				break
			}
		}
	}
	slices.SortFunc(o.ReaderReferences, func(a, b Reference) int {
		return strings.Compare(a.Kind+"\x00"+a.ID+"\x00"+a.BundleDigest+"\x00"+a.ReaderID+"\x00"+a.TargetID,
			b.Kind+"\x00"+b.ID+"\x00"+b.BundleDigest+"\x00"+b.ReaderID+"\x00"+b.TargetID)
	})
	o.ReaderReferences = slices.Compact(o.ReaderReferences)
}

func observeBackups(ctx context.Context, root string) ([]Reference, Evidence) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, absent(err)
	}
	paths := []string{filepath.Join(root, "backup-manifest.json")}
	for _, entry := range entries {
		if entry.IsDir() {
			paths = append(paths, filepath.Join(root, entry.Name(), "backup-manifest.json"))
		}
	}
	state := Evidence{State: Present}
	var refs []Reference
	for _, path := range paths {
		if err := ctx.Err(); err != nil {
			return nil, Evidence{Unknown, "backup observations were interrupted"}
		}
		raw, err := readMetadata(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		var backup struct {
			Format int    `json:"format"`
			ID     string `json:"backup_id"`
			Native []struct {
				Digest   string `json:"bundle_digest"`
				ReaderID string `json:"state_reader_id"`
			} `json:"native_closures"`
		}
		if err != nil || json.Unmarshal(raw, &backup) != nil || (backup.Format != 1 && backup.Format != 2) {
			state = Evidence{Unknown, "a managed backup manifest could not be inspected"}
			continue
		}
		id := backup.ID
		if id == "" {
			id = filepath.Base(filepath.Dir(path))
		}
		for i, closure := range backup.Native {
			if !validDigest(closure.Digest) || !validReader(closure.ReaderID) {
				state = Evidence{Unknown, "a managed backup has an invalid reader reference"}
				continue
			}
			refs = append(refs, Reference{Kind: "backup-manifest", ID: fmt.Sprintf("%s:%d", id, i),
				BundleDigest: closure.Digest, ReaderID: closure.ReaderID})
		}
	}
	return refs, state
}
