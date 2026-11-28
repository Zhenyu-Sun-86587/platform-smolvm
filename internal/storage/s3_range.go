package storage

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
)

const maxVerifiedSpan = 8 << 20

// ReadVerifiedRange fetches one bounded span of an immutable object. The
// caller supplies digests from a trusted manifest for both the object key
// and the exact requested span. No bytes leave this method before validation.
func (p *Provider) ReadVerifiedRange(ctx context.Context, object Member, offset int64, span Member) ([]byte, error) {
	if !validDigest(object.Digest) || object.Bytes <= 0 || object.Bytes > maxObjectBytes || !validDigest(span.Digest) {
		return nil, ErrInvalid
	}
	if offset < 0 || offset >= object.Bytes || span.Bytes <= 0 || span.Bytes > maxVerifiedSpan || span.Bytes > object.Bytes-offset {
		return nil, ErrRange
	}
	backend, ok := p.backend.(interface {
		openRange(context.Context, string, int64, int64, int64) (io.ReadCloser, error)
	})
	if !ok {
		return nil, fmt.Errorf("%w: backend has no verified range support", ErrIncompatible)
	}
	in, err := backend.openRange(ctx, objectKey(object.Digest), offset, span.Bytes, object.Bytes)
	if err != nil {
		return nil, err
	}
	defer in.Close()
	var data bytes.Buffer
	data.Grow(int(span.Bytes))
	if err := copyVerified(ctx, &data, in, span); err != nil {
		return nil, err
	}
	return data.Bytes(), nil
}

func (s *s3Backend) openRange(ctx context.Context, key string, start, length, total int64) (io.ReadCloser, error) {
	end := start + length - 1
	rangeHeader := fmt.Sprintf("bytes=%d-%d", start, end)
	response, err := s.requestWithRange(ctx, http.MethodGet, key, nil, nil, 0, digest(nil), false, rangeHeader)
	if err != nil {
		return nil, err
	}
	if response.StatusCode == http.StatusPartialContent && response.ContentLength == length &&
		response.Header.Get("Content-Range") == fmt.Sprintf("bytes %d-%d/%d", start, end, total) &&
		response.Header.Get("Content-Encoding") == "" {
		return response.Body, nil
	}
	response.Body.Close()
	switch response.StatusCode {
	case http.StatusNotFound:
		return nil, ErrMissing
	case http.StatusOK, http.StatusPartialContent, http.StatusRequestedRangeNotSatisfiable:
		return nil, fmt.Errorf("%w: Silo range response differs from the requested span", ErrDigest)
	default:
		return nil, s3Status("get range", response.StatusCode)
	}
}
