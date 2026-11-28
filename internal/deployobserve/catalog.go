package deployobserve

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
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

func observeCatalog(ctx context.Context, path string, query catalogReader) catalogObservation {
	result := catalogObservation{activity: Unknown}
	if path == "" {
		result.Evidence = Evidence{Unknown, "catalog path is unspecified"}
		return result
	}
	realPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		result.Evidence = absent(err)
		return result
	}
	before, err := regularStamp(realPath)
	if err != nil {
		result.Evidence = absent(err)
		return result
	}
	if err := quietCatalog(realPath); err != nil {
		result.Evidence = Evidence{Unknown, err.Error()}
		return result
	}
	// Immutable read-only SQLite access opens no journal or shared-memory side
	// files. A nonempty journal invalidates this observation because immutable
	// mode otherwise would read an older database view.
	dsn := url.URL{Scheme: "file", Path: realPath, RawQuery: "mode=ro&immutable=1&_query_only=on"}
	db, err := sql.Open("sqlite3", dsn.String())
	if err != nil {
		result.Evidence = Evidence{Unknown, "cannot open catalog read-only"}
		return result
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	err = db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&result.Version)
	if err == nil {
		err = query(ctx, db, &result)
	}
	after, statErr := regularStamp(realPath)
	rechecked, resolveErr := filepath.EvalSymlinks(path)
	switch {
	case resolveErr != nil || rechecked != realPath || statErr != nil || !os.SameFile(before, after) ||
		before.ModTime() != after.ModTime() || before.Size() != after.Size():
		result.Evidence = Evidence{Unknown, "catalog changed during the read-only observation"}
	case quietCatalog(realPath) != nil:
		result.Evidence = Evidence{Unknown, "catalog journal changed during the read-only observation"}
	case err != nil:
		result.Evidence = Evidence{Unknown, "catalog schema or reader records could not be inspected"}
	default:
		result.Evidence = Evidence{State: Present}
		return result
	}
	result.Version, result.refs, result.security, result.activity = 0, nil, nil, Unknown
	return result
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
	if meta != version || (version != 1 && version != 2 && version != 1001 && version != 1002 &&
		(version < 1005 || version > 1046)) {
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

	queries := []string{
		`SELECT 'registered-route', i.id, i.runtime_bundle_id, COALESCE(json_extract(b.manifest_json,'$.contracts.state_reader_id'),'')
		   FROM runtime_instances i JOIN runtime_bundles b ON b.id=i.runtime_bundle_id`,
		`SELECT 'binding', i.id, i.runtime_bundle_id, COALESCE(json_extract(b.manifest_json,'$.contracts.state_reader_id'),'')
		   FROM runtime_bindings i JOIN runtime_bundles b ON b.id=i.runtime_bundle_id`,
		`SELECT 'root-' || r.owner_kind, r.owner_id, r.bundle_id, COALESCE(json_extract(b.manifest_json,'$.contracts.state_reader_id'),'')
		   FROM runtime_bundle_refs r JOIN runtime_bundles b ON b.id=r.bundle_id`,
	}
	if version >= 1002 {
		queries = append(queries, `SELECT 'snapshot', snapshot_id, runtime_bundle_id, state_reader_id FROM vm_snapshot_provenance`)
	}
	if version >= 1009 {
		queries = append(queries, `SELECT c.purpose, c.capture_id, c.runtime_bundle_id, COALESCE(json_extract(b.manifest_json,'$.contracts.state_reader_id'),'')
		  FROM managed_statepoint_receipts c JOIN runtime_bundles b ON b.id=c.runtime_bundle_id`)
	}
	if version >= 1018 {
		queries = append(queries, `SELECT 'backup', b.backup_id || ':' || s.key,
		  json_extract(s.value,'$.bundle_digest'), json_extract(s.value,'$.state_reader_id')
		  FROM native_backup_selections b JOIN backup_runs r ON r.id=b.backup_id, json_each(b.worker_routes_json) s
		  WHERE r.state IN ('running','verified','retiring')`)
	}
	if version >= 1030 {
		queries = append(queries, `SELECT 'archived-snapshot', snapshot_id, bundle_digest, reader_id FROM snapshot_storage`)
	}
	if version >= 1042 {
		queries = append(queries, `SELECT 'saved-file-view', v.id, v.runtime_bundle_id,
		  COALESCE(json_extract(b.manifest_json,'$.contracts.state_reader_id'),''), v.worker_id
		  FROM saved_file_views v JOIN runtime_bundles b ON b.id=v.runtime_bundle_id`)
	}
	if version >= 1044 {
		queries = append(queries, `SELECT 'migration-source', operation_id,
		   json_extract(ticket_json,'$.source.bundle_digest'), json_extract(ticket_json,'$.source.reader_id'), source_worker_id
		   FROM machine_migrations WHERE phase NOT IN ('aborted','completed')
		   UNION ALL
		   SELECT 'migration-target', operation_id,
		   json_extract(ticket_json,'$.target.bundle_digest'), json_extract(ticket_json,'$.target.reader_id'), target_worker_id
		   FROM machine_migrations WHERE phase NOT IN ('aborted','completed')`)
	}
	return out.readReferences(ctx, db, queries)
}

func workerCatalog(ctx context.Context, db *sql.DB, out *catalogObservation) error {
	version := out.Version
	if version < 1 || version > 39 {
		return errors.New("unexpected Worker catalog schema")
	}
	var active bool
	activity := `SELECT EXISTS(SELECT 1 FROM executions WHERE phase!='exited'
		   UNION ALL SELECT 1 FROM operations WHERE phase='NEW'`
	if version >= 38 {
		activity += ` UNION ALL SELECT 1 FROM machine_migrations WHERE state NOT IN ('aborted','resumed','complete')`
	}
	err := db.QueryRowContext(ctx, activity+`)`).Scan(&active)
	if err != nil {
		return err
	}
	out.activity = "idle"
	if active {
		out.activity = "active"
	}
	queries := []string{
		`SELECT 'worker-execution', incarnation_id, bundle_digest, '' FROM executions WHERE phase!='exited'`,
		`SELECT 'worker-operation', operation_id, bundle_digest, '' FROM operations WHERE phase='NEW'`,
		`WITH RECURSIVE closure(id) AS (
			SELECT resource_id FROM root_refs WHERE state='active'
			UNION SELECT child_resource_id FROM resource_edges JOIN closure ON closure.id=owner_resource_id
		) SELECT 'worker-resource', r.resource_id, o.bundle_digest, '' FROM closure JOIN resources r ON r.resource_id=closure.id
		   JOIN operations o ON o.operation_id=r.created_by_operation`,
	}
	if version >= 10 {
		reader := "''"
		importJoin := ""
		if version >= 22 {
			// Imported closures keep their original reader explicitly. For
			// locally captured points the identity is the exact Bundle pin.
			reader = "COALESCE(i.state_reader_id,'')"
			importJoin = "LEFT JOIN native_backup_imports i USING(capture_id)"
		}
		queries = append(queries, `SELECT 'worker-statepoint', s.capture_id, o.bundle_digest, `+reader+
			` FROM statepoints s JOIN operations o USING(operation_id) `+importJoin+` WHERE s.phase!='aborted'`)
	}
	if version >= 17 {
		queries = append(queries, `SELECT 'worker-lifecycle', instance_id, bundle_digest, '' FROM lifecycle_policies`)
	}
	if version >= 18 {
		queries = append(queries, `SELECT 'worker-backup', backup_id, bundle_digest,
		  COALESCE(json_extract(manifest_json,'$.state_reader_id'),json_extract(selection_json,'$.state_reader_id'),'')
		  FROM native_backup_exports WHERE phase='pinned'`)
	}
	if version >= 35 {
		queries = append(queries, `SELECT 'worker-bucket-base', resource_id, bundle_digest, '' FROM bucket_block_bases`)
	}
	if version >= 38 {
		queries = append(queries, `SELECT 'worker-migration-' || side, migration_id,
		   json_extract(ticket_json,'$.' || side || '.bundle_digest'), json_extract(ticket_json,'$.' || side || '.reader_id')
		   FROM machine_migrations WHERE state NOT IN ('aborted','resumed','complete')`)
	}
	return out.readReferences(ctx, db, queries)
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
		result := observeCatalog(ctx, item.path, item.query)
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
