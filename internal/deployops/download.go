package deployops

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Progress describes the current phase. Total is zero for a status message
// and negative for a stream whose size hasn't been advertised.
type Progress struct {
	Phase          string
	Bytes, Total   int64
	BytesPerSecond float64
	Complete       bool
}

func (e *engine) phase(en, zh string) {
	e.report(Progress{Phase: T(e.o.Lang, en, zh)})
}

func (e *engine) report(p Progress) {
	if e.progress != nil {
		e.progress(p)
	}
}

type meter struct {
	e           *engine
	p           Progress
	start, last time.Time
	offset      int64
}

func (e *engine) meter(phase string, offset, total int64) *meter {
	m := &meter{e: e, p: Progress{Phase: phase, Bytes: offset, Total: total}, start: time.Now(), offset: offset}
	m.publish()
	return m
}

func (m *meter) Write(b []byte) (int, error) {
	if err := m.e.ctx.Err(); err != nil {
		return 0, err
	}
	m.p.Bytes += int64(len(b))
	if time.Since(m.last) >= 200*time.Millisecond {
		m.publish()
	}
	return len(b), nil
}

func (m *meter) publish() {
	m.last = time.Now()
	if elapsed := m.last.Sub(m.start).Seconds(); elapsed > 0 {
		m.p.BytesPerSecond = float64(m.p.Bytes-m.offset) / elapsed
	}
	m.e.report(m.p)
}

var releaseClient = &http.Client{
	// The default transport honors HTTP(S)_PROXY and validates TLS.
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 || via[0].URL.Scheme == "https" && req.URL.Scheme != "https" {
			return errors.New("invalid release redirect")
		}
		return nil
	},
}

func (e *engine) releasesURL() string { return "https://github.com/" + e.o.Repo + "/releases" }

func (e *engine) resolveTag() error {
	if e.o.Tag != "latest" {
		return nil
	}
	e.phase("Looking up the latest release…", "正在查询最新发布版本…")
	base := e.releasesURL()
	ctx, cancel := context.WithTimeout(e.ctx, 45*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, base+"/latest", nil)
	if err != nil {
		return err
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	tag, ok := strings.CutPrefix(resp.Request.URL.String(), base+"/tag/")
	if resp.StatusCode != http.StatusOK || !ok || !identifier.MatchString(tag) {
		return errors.New("cannot resolve the latest release tag")
	}
	e.o.Tag = tag
	return nil
}

// An interrupted response may be resumed only for the same representation.
// Without a strong ETag and a known size, a retry starts from byte zero.
type downloadPart struct {
	file  *os.File
	etag  string
	total int64
}

func (e *engine) download(url, dst string, limit int64) error {
	label := T(e.o.Lang, "Downloading ", "正在下载 ") + filepath.Base(dst)
	return e.downloadLabeled(url, dst, label, limit)
}

func (e *engine) downloadLabeled(url, dst, label string, limit int64) error {
	f, err := os.CreateTemp(filepath.Dir(dst), ".download-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	part := downloadPart{file: f}
	name := filepath.Base(url)
	e.report(Progress{Phase: label})
	for attempt := 1; ; attempt++ {
		retry, err := e.downloadOnce(url, label, &part, limit)
		if err == nil {
			if err = f.Close(); err != nil {
				return err
			}
			return os.Rename(f.Name(), dst)
		}
		if e.ctx.Err() != nil {
			return e.ctx.Err()
		}
		if !retry || attempt == 3 {
			return fmt.Errorf("download %s: %w", name, err)
		}
		e.phase(fmt.Sprintf("Retrying %s (%d/3)…", name, attempt+1),
			fmt.Sprintf("正在重试 %s（%d/3）…", name, attempt+1))
		select {
		case <-e.ctx.Done():
			return e.ctx.Err()
		case <-time.After(time.Duration(attempt) * time.Second):
		}
	}
}

func (e *engine) downloadOnce(url, label string, part *downloadPart, limit int64) (retry bool, err error) {
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	// Limit idle time rather than the duration of a multi-GiB transfer.
	idle := time.AfterFunc(45*time.Second, cancel)
	defer idle.Stop()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Accept-Encoding", "identity")
	offset, err := part.file.Seek(0, io.SeekCurrent)
	if err != nil {
		return false, err
	}
	resume := offset > 0 && offset < part.total && part.etag != ""
	if resume {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
		req.Header.Set("If-Range", part.etag)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return true, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		// Also handles servers that ignore Range or whose ETag has changed.
		if offset != 0 {
			if err := part.file.Truncate(0); err != nil {
				return false, err
			}
			if _, err := part.file.Seek(0, io.SeekStart); err != nil {
				return false, err
			}
			offset = 0
		}
		part.total = resp.ContentLength
		part.etag = resp.Header.Get("ETag")
		if !strings.HasPrefix(part.etag, `"`) || !strings.HasSuffix(part.etag, `"`) {
			part.etag = ""
		}
	case http.StatusPartialContent:
		want := fmt.Sprintf("bytes %d-%d/%d", offset, part.total-1, part.total)
		etag := resp.Header.Get("ETag")
		if !resume || resp.Header.Get("Content-Range") != want || etag != "" && etag != part.etag ||
			resp.ContentLength >= 0 && resp.ContentLength != part.total-offset {
			part.etag = ""
			return resume, errors.New("invalid partial response")
		}
	case http.StatusRequestedRangeNotSatisfiable:
		part.etag = ""
		return resume, errors.New(resp.Status)
	default:
		return resp.StatusCode >= 500 || resp.StatusCode == 408 || resp.StatusCode == 429, &downloadStatus{url, resp.StatusCode, resp.Status}
	}
	if limit > 0 && part.total > limit {
		return false, errors.New("download exceeds size limit")
	}
	m := e.meter(label, offset, part.total)
	buf := make([]byte, 128*1024)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			idle.Reset(45 * time.Second)
			if limit > 0 && m.p.Bytes+int64(n) > limit {
				return false, errors.New("download exceeds size limit")
			}
			if _, err = part.file.Write(buf[:n]); err != nil {
				return false, err
			}
			if _, err = m.Write(buf[:n]); err != nil {
				return false, err
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return true, rerr
		}
	}
	if part.total >= 0 && m.p.Bytes != part.total {
		return true, io.ErrUnexpectedEOF
	}
	m.p.Complete = true
	m.publish()
	return false, nil
}

type downloadStatus struct {
	url    string
	code   int
	status string
}

func (s *downloadStatus) Error() string { return s.status }

// fetchVerified accepts exactly one SHA-256 record for the requested asset.
// Fetch bounded metadata first so a missing manifest is distinguishable from a
// missing checksum. Check the sidecar first for potentially large payloads.
func (e *engine) fetchVerified(base, dir, name string, metadataLimit int64) error {
	path := filepath.Join(dir, name)
	if metadataLimit > 0 {
		if err := e.download(base+"/"+name, path, metadataLimit); err != nil {
			return err
		}
	}
	if err := e.download(base+"/"+name+".sha256", path+".sha256", 4096); err != nil {
		return err
	}
	record, err := os.ReadFile(path + ".sha256")
	if err != nil {
		return err
	}
	line := strings.TrimSuffix(strings.TrimSuffix(string(record), "\n"), "\r")
	fields := strings.Fields(line)
	if strings.ContainsAny(line, "\r\n") || len(fields) != 2 || strings.TrimPrefix(fields[1], "*") != name {
		return fmt.Errorf("invalid SHA-256 record for %s", name)
	}
	want, err := hex.DecodeString(fields[0])
	if err != nil || len(want) != sha256.Size {
		return fmt.Errorf("invalid SHA-256 digest for %s", name)
	}
	if metadataLimit == 0 {
		if err := e.download(base+"/"+name, path, 0); err != nil {
			return err
		}
	}
	return e.verifyDigest(path, hex.EncodeToString(want))
}

var errDigestMismatch = errors.New("SHA-256 mismatch")

func (e *engine) verifyDigest(path, want string) error {
	hash := sha256.New()
	err := e.readWithProgress(path, T(e.o.Lang, "Verifying SHA-256 integrity…", "校验 SHA-256 完整性…"), func(r io.Reader) error {
		_, err := io.Copy(hash, r)
		return err
	})
	if err != nil {
		return err
	}
	if hex.EncodeToString(hash.Sum(nil)) != want {
		return fmt.Errorf("%w for %s", errDigestMismatch, filepath.Base(path))
	}
	return nil
}

func (e *engine) readWithProgress(path, phase string, consume func(io.Reader) error) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	m := e.meter(phase, 0, st.Size())
	if err = consume(io.TeeReader(f, m)); err != nil {
		return err
	}
	m.p.Complete = true
	m.publish()
	return nil
}
