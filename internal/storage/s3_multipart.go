package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"time"
)

const (
	maxParts         = 10000
	multipartMinPart = 64 << 20
	s3XMLLimit       = 2 << 20
)

type uploadPart struct {
	Number int    `xml:"PartNumber"`
	ETag   string `xml:"ETag"`
}
type completedUpload struct {
	XMLName xml.Name     `xml:"CompleteMultipartUpload"`
	Parts   []uploadPart `xml:"Part"`
}

func (s *s3Backend) putMultipart(ctx context.Context, key string, data io.Reader, size int64) error {
	var start int64
	pos, seekable := data.(io.Seeker)
	content, randomRead := data.(io.ReaderAt)
	if randomRead && seekable {
		var err error
		start, err = pos.Seek(0, io.SeekCurrent)
		if err != nil {
			return err
		}
	} else {
		spool, err := os.CreateTemp(s.stageDir, ".silo-multipart-")
		if err != nil {
			return err
		}
		defer os.Remove(spool.Name())
		defer spool.Close()
		n, err := io.Copy(spool, io.LimitReader(contextReader{ctx, data}, size+1))
		if err != nil {
			return err
		}
		if n != size {
			return ErrDigest
		}
		content = spool
	}

	upload, err := s.beginMultipart(ctx, key)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if committed {
			return
		}
		abortCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		res, err := s.request(abortCtx, http.MethodDelete, key, multipartQuery(upload, 0), nil, 0, digest(nil), false)
		if err == nil {
			res.Body.Close()
		}
	}()

	partBytes := max(int64(multipartMinPart), (size+maxParts-1)/maxParts)
	completed := completedUpload{}
	for offset := int64(0); offset < size; offset += partBytes {
		length := min(partBytes, size-offset)
		section := io.NewSectionReader(content, start+offset, length)
		number := len(completed.Parts) + 1
		tag, err := s.putPart(ctx, key, upload, number, section, length)
		if err != nil {
			return err
		}
		completed.Parts = append(completed.Parts, uploadPart{number, tag})
	}
	body, err := xml.Marshal(completed)
	if err != nil {
		return err
	}
	res, err := s.request(ctx, http.MethodPost, key, multipartQuery(upload, 0), bytes.NewReader(body), int64(len(body)), digest(body), true)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return s3Status("complete multipart", res.StatusCode)
	}
	var result struct {
		XMLName xml.Name
		Code    string
	}
	if err := readS3XML(res.Body, &result); err != nil {
		return err
	}
	switch result.XMLName.Local {
	case "CompleteMultipartUploadResult":
		committed = true
		return nil
	case "Error":
		if result.Code == "PreconditionFailed" || result.Code == "ConditionalRequestConflict" {
			return ErrConflict
		}
	}
	return fmt.Errorf("%w: Silo failed to complete multipart", ErrUnavailable)
}

func (s *s3Backend) beginMultipart(ctx context.Context, key string) (string, error) {
	res, err := s.request(ctx, http.MethodPost, key, url.Values{"uploads": {""}}, nil, 0, digest(nil), false)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", s3Status("begin multipart", res.StatusCode)
	}
	var result struct {
		XMLName  xml.Name `xml:"InitiateMultipartUploadResult"`
		UploadID string   `xml:"UploadId"`
	}
	if err := readS3XML(res.Body, &result); err != nil {
		return "", err
	}
	if result.UploadID == "" {
		return "", fmt.Errorf("%w: Silo returned an empty upload ID", ErrUnavailable)
	}
	return result.UploadID, nil
}

func (s *s3Backend) putPart(ctx context.Context, key, upload string, part int, content *io.SectionReader, size int64) (string, error) {
	hash := sha256.New()
	n, err := io.Copy(hash, contextReader{ctx, content})
	if err != nil {
		return "", err
	}
	if n != size {
		return "", ErrDigest
	}
	if _, err := content.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	expected := fmt.Sprintf("sha256:%x", hash.Sum(nil))
	res, err := s.request(ctx, http.MethodPut, key, multipartQuery(upload, part), content, size, expected, false)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", s3Status("put part", res.StatusCode)
	}
	tag := res.Header.Get("ETag")
	if tag == "" {
		return "", fmt.Errorf("%w: Silo omitted a multipart part ETag", ErrUnavailable)
	}
	return tag, nil
}

func readS3XML(in io.Reader, result any) error {
	raw, err := io.ReadAll(io.LimitReader(in, s3XMLLimit+1))
	if err != nil || len(raw) > s3XMLLimit || xml.Unmarshal(raw, result) != nil {
		return fmt.Errorf("%w: invalid Silo multipart receipt", ErrUnavailable)
	}
	return nil
}
