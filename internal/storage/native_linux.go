package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"sandbox-platform/internal/nodeproto"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
)

const (
	workerManifestLimit = 16 << 20
	WorkerManifestFile  = "closure.json"
)

type transferManifest struct {
	Schema  string            `json:"schema"`
	Closure string            `json:"closure"`
	Digests map[string]string `json:"member_digests"`
}

type workerManifest struct {
	Precopied   []string          `json:"precopied,omitempty"`
	Digests     map[string]string `json:"member_digests,omitempty"`
	Schema      string            `json:"schema"`
	ID          string            `json:"backup_id"`
	Bundle      string            `json:"bundle_digest"`
	Reader      string            `json:"state_reader_id"`
	Generations []string          `json:"generations"`
	Members     map[string]int64  `json:"members"`
	Captures    []struct {
		Point struct {
			CaptureID      string   `json:"capture_id"`
			Representation string   `json:"representation_id"`
			Generations    []string `json:"disk_generations"`
		} `json:"point"`
		OperationID string `json:"commit_id"`
		Digest      string `json:"manifest_digest"`
	} `json:"captures"`
}

type WorkerClosure struct {
	Precopied            []string
	Manifest             Manifest
	WorkerManifestDigest string

	raw  []byte
	open func(context.Context, string) (io.ReadCloser, int64, error)
}

type PinnedClosure struct {
	*WorkerClosure
	backupID string
	client   workerclient.BackupControl
}

// PinClosure fixes the selected captures and generations using the existing
// Worker or Node backup control. A caller retrying an ambiguous pin must reuse
// its selection ID so the Worker can return the original receipt.
func PinClosure(ctx context.Context, client workerclient.BackupControl, selection workerclient.BackupSelection, bundle string) (*PinnedClosure, error) {
	if client == nil || !validID(selection.ID) || !validReader(selection.Reader) || !validDigest(bundle) ||
		len(selection.Captures)+len(selection.Generations) == 0 {
		return nil, ErrInvalid
	}
	selection.RequireMemberDigests = true
	in, expected, err := client.BackupManifest(ctx, selection)
	if err != nil {
		if workerclient.UnsupportedBackupDigests(err) || errors.Is(err, rt.ErrUnsupported) {
			return nil, ErrIncompatible
		}
		return nil, err
	}
	closure, err := ReadWorkerClosure(ctx, in, expected, selection, bundle, "NativeBackupClosure/1",
		func(ctx context.Context, name string) (io.ReadCloser, int64, error) {
			return client.BackupMember(ctx, selection.ID, name)
		})
	if err != nil {
		return nil, err
	}
	return &PinnedClosure{closure, selection.ID, client}, nil
}

// ReadWorkerClosure verifies the descriptor against its receipt, the chosen
// transfer kind and the precise source selection before any member is opened.
func ReadWorkerClosure(ctx context.Context, in io.ReadCloser, expected string, selection workerclient.BackupSelection, bundle, schema string,
	open func(context.Context, string) (io.ReadCloser, int64, error)) (*WorkerClosure, error) {
	raw, err := io.ReadAll(io.LimitReader(contextReader{ctx, in}, workerManifestLimit+1))
	if err := errors.Join(err, in.Close()); err != nil {
		return nil, err
	}
	if len(raw) > workerManifestLimit || digest(raw) != expected {
		return nil, fmt.Errorf("%w: Worker closure receipt", ErrDigest)
	}
	var digests map[string]string
	if schema == "NativeBackupClosure/1" {
		var transfer transferManifest
		if err := json.Unmarshal(raw, &transfer); err != nil {
			return nil, errors.Join(ErrInvalid, err)
		}
		if transfer.Schema != "NativeBackupTransfer/1" {
			return nil, ErrIncompatible
		}
		raw, digests = []byte(transfer.Closure), transfer.Digests
		expected = digest(raw)
	}
	var worker workerManifest
	if err := json.Unmarshal(raw, &worker); err != nil {
		return nil, errors.Join(ErrInvalid, err)
	}
	if schema == "LiveMigrationCut/1" {
		digests = worker.Digests
	}
	if len(digests) == 0 {
		return nil, ErrIncompatible
	}
	manifest, err := worker.verify(digests, selection, bundle, schema, Member{Bytes: int64(len(raw)), Digest: expected})
	if err != nil {
		return nil, err
	}
	return &WorkerClosure{Precopied: worker.Precopied, Manifest: manifest, WorkerManifestDigest: expected, raw: raw, open: open}, nil
}

func (worker *workerManifest) verify(digests map[string]string, selection workerclient.BackupSelection, bundle, schema string, receipt Member) (Manifest, error) {
	if worker.Schema != schema || worker.Bundle != bundle || worker.Reader != selection.Reader {
		return Manifest{}, ErrIncompatible
	}
	if worker.ID != selection.ID || len(worker.Captures) != len(selection.Captures) ||
		!slices.Equal(worker.Generations, selection.Generations) {
		return Manifest{}, fmt.Errorf("%w: Worker closure scope", ErrConflict)
	}
	if len(worker.Members) != len(digests) {
		return Manifest{}, fmt.Errorf("%w: incomplete Worker member digest set", ErrInvalid)
	}
	members := make(map[string]Member, len(worker.Members)+1)
	members[WorkerManifestFile] = receipt
	representations := make(map[string]bool)
	for name, size := range worker.Members {
		if !nodeproto.ValidMember(name) {
			return Manifest{}, ErrInvalid
		}
		members[name] = Member{Bytes: size, Digest: digests[name]}
		if path, ok := strings.CutPrefix(name, "statepoints/"); ok {
			representation, _, found := strings.Cut(path, "/")
			if !found {
				return Manifest{}, ErrInvalid
			}
			representations[representation] = true
		}
	}
	generations := slices.Clone(worker.Generations)
	captures := make(map[string]workerclient.BackupCapture, len(selection.Captures))
	for _, capture := range selection.Captures {
		captures[capture.CaptureID] = capture
	}
	for _, capture := range worker.Captures {
		selected, exists := captures[capture.Point.CaptureID]
		if !exists || selected.OperationID != capture.OperationID || selected.ManifestDigest != capture.Digest ||
			!validID(capture.OperationID) || !validDigest(capture.Digest) {
			return Manifest{}, fmt.Errorf("%w: Worker capture receipt", ErrConflict)
		}
		if !representations[capture.Point.Representation] {
			return Manifest{}, fmt.Errorf("%w: Worker capture representation", ErrMissing)
		}
		delete(captures, capture.Point.CaptureID)
		generations = append(generations, capture.Point.Generations...)
	}
	for _, generation := range generations {
		if _, exists := members["blocks/"+generation+"/data"]; !exists {
			return Manifest{}, fmt.Errorf("%w: Worker disk generation", ErrMissing)
		}
	}
	return NewManifest(worker.Bundle, worker.Reader, generations, members)
}

func (p *WorkerClosure) OpenMember(ctx context.Context, name string) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if name == WorkerManifestFile {
		return io.NopCloser(bytes.NewReader(p.raw)), nil
	}
	member, exists := p.Manifest.Members[name]
	if !exists {
		return nil, ErrMissing
	}
	in, size, err := p.open(ctx, name)
	if err != nil {
		return nil, err
	}
	if size != member.Bytes {
		in.Close()
		return nil, ErrDigest
	}
	return in, nil
}

func (p *PinnedClosure) ReleasePin(ctx context.Context) error {
	return p.client.ReleaseBackup(ctx, p.backupID)
}
