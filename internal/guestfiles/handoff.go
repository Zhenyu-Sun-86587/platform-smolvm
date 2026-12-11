package guestfiles

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"

	"sandbox-platform/internal/handoff"
	"sandbox-platform/internal/lifecycle"
	rt "sandbox-platform/internal/runtime"
)

const maxHandoffScanCompressedBytes = 64 << 20

func (s *Session) requireHandoffSync() error {
	if err := s.startV2(); err != nil {
		return err
	}
	if !s.handoffSync {
		return &rt.CapabilityError{
			Capability: handoff.Capability,
			Status: rt.Capability{
				Status:     "unsupported",
				ReasonCode: "GUEST_HANDOFF_SYNC_UNSUPPORTED",
				Message:    "This machine's Guest Agent does not support incremental workspace handoff (system-workspace-handoff-v1); upgrade the machine runtime or image.",
			},
		}
	}
	return nil
}

func (s *Session) streamDownload(req v2Request, maxBytes int64, dst io.Writer) (V2Receipt, error) {
	var result V2Receipt
	if _, err := s.write(request{Method: "system_files_v2", V2: &req}); err != nil {
		return result, s.v2BeforeCommit(err)
	}
	var total int64
	hash := sha256.New()
	for {
		reply, err := s.read(frameLimit)
		if err != nil {
			return result, s.v2BeforeCommit(err)
		}
		if err := s.recheck(); err != nil {
			return result, s.v2BeforeCommit(err)
		}
		if reply.Status != "data_chunk" {
			if err := s.authorize(); err != nil {
				return result, err
			}
			if err := decodeV2(reply, &result); err != nil {
				return result, s.v2BeforeCommit(err)
			}
			if result.Bytes != total || result.SHA256 != hex.EncodeToString(hash.Sum(nil)) {
				return result, protocolError("handoff download receipt did not match delivered bytes")
			}
			return result, nil
		}
		var data []byte
		if err := json.Unmarshal(reply.Data, &data); err != nil || len(data) == 0 || len(data) > chunkSize ||
			reply.Done == nil || *reply.Done || int64(len(data)) > maxBytes-total {
			return result, protocolError("invalid handoff download chunk")
		}
		n, err := dst.Write(data)
		if err != nil {
			return result, s.v2BeforeCommit(err)
		}
		if n != len(data) {
			return result, io.ErrShortWrite
		}
		_, _ = hash.Write(data)
		total += int64(n)
	}
}

func (s *Session) HandoffScan(target []byte, includeGit, all bool, excludes []string) (handoff.TreeSnapshot, error) {
	var snap handoff.TreeSnapshot
	if ValidateV2Path(target, false) != nil {
		return snap, rt.ErrInvalid
	}
	if err := s.requireHandoffSync(); err != nil {
		return snap, err
	}
	var compressed bytes.Buffer
	incGit := includeGit
	allFlag := all
	req := v2Request{
		Operation:  "handoff_scan",
		Path:       target,
		IncludeGit: &incGit,
		All:        &allFlag,
		Excludes:   excludes,
	}
	if _, err := s.streamDownload(req, maxHandoffScanCompressedBytes, &compressed); err != nil {
		return snap, err
	}
	gz, err := gzip.NewReader(&compressed)
	if err != nil {
		return snap, protocolError("invalid gzip handoff scan snapshot")
	}
	defer gz.Close()
	if err := json.NewDecoder(io.LimitReader(gz, 256<<20)).Decode(&snap); err != nil {
		return snap, protocolError("invalid handoff scan snapshot JSON")
	}
	return snap, nil
}

func (s *Session) HandoffApply(target []byte, size int64, digest, owner string, src io.Reader, progress func(int64)) (handoff.ApplyReceipt, error) {
	var receipt handoff.ApplyReceipt
	if ValidateV2Path(target, false) != nil || size <= 0 || !ValidV2SHA256(digest) {
		return receipt, rt.ErrInvalid
	}
	if size > MaxV2Bytes {
		return receipt, tooLarge("handoff", "4 GiB")
	}
	if err := s.requireHandoffSync(); err != nil {
		return receipt, err
	}
	begin := v2Request{
		Operation: "handoff_apply_begin",
		Path:      target,
		Size:      size,
		SHA256:    digest,
		Owner:     owner,
	}
	reply, err := s.exchange(request{Method: "system_files_v2", V2: &begin}, frameLimit)
	if err != nil {
		return receipt, s.v2BeforeCommit(err)
	}
	if err := decodeV2(reply, nil); err != nil {
		return receipt, s.v2BeforeCommit(err)
	}

	stopBody := func() bool { return true }
	if closer, ok := src.(io.Closer); ok {
		stopBody = context.AfterFunc(s.ctx, func() { _ = closer.Close() })
		defer stopBody()
	}
	hash := sha256.New()
	buf := make([]byte, min(size, chunkSize))
	for remaining := size; remaining > 0; remaining -= int64(len(buf)) {
		buf = buf[:min(remaining, chunkSize)]
		if _, err := io.ReadFull(src, buf); err != nil {
			return receipt, v2BodyError(s, err, "handoff body ended before its declared size")
		}
		if err := s.recheck(); err != nil {
			return receipt, s.v2BeforeCommit(err)
		}
		chunk := v2Request{Operation: "write_chunk", Data: buf}
		reply, err := s.exchange(request{Method: "system_files_v2", V2: &chunk}, frameLimit)
		if err != nil {
			return receipt, s.v2BeforeCommit(err)
		}
		if err := decodeV2(reply, nil); err != nil {
			return receipt, s.v2BeforeCommit(err)
		}
		_, _ = hash.Write(buf)
		if progress != nil {
			progress(size - remaining + int64(len(buf)))
		}
	}
	var extra [1]byte
	if count, err := io.ReadFull(src, extra[:]); count > 0 || !errors.Is(err, io.EOF) {
		return receipt, v2BodyError(s, err, "handoff body does not match its declared size")
	}
	if hex.EncodeToString(hash.Sum(nil)) != digest {
		return receipt, &lifecycle.Failure{Code: "FILE_DIGEST_MISMATCH", Message: "handoff SHA-256 does not match the request"}
	}
	stopBody()
	err = s.v2Commit(v2Request{Operation: "write_commit"}, &receipt)
	return receipt, err
}

func (s *Session) HandoffFetch(target []byte, blobs []handoff.FetchBlob, dst io.Writer) (V2Receipt, error) {
	if ValidateV2Path(target, false) != nil {
		return V2Receipt{}, rt.ErrInvalid
	}
	if err := s.requireHandoffSync(); err != nil {
		return V2Receipt{}, err
	}
	if blobs == nil {
		blobs = []handoff.FetchBlob{}
	}
	req := v2Request{
		Operation: "handoff_fetch",
		Path:      target,
		Blobs:     blobs,
	}
	return s.streamDownload(req, MaxV2Bytes, dst)
}
