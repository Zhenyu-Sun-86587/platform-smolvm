package runtime

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
)

func copySavedFile(ctx context.Context, src io.Reader, dst io.Writer, result SavedFileResult, op string) error {
	hash := sha256.New()
	remaining := result.Bytes
	buf := make([]byte, 64<<10)
	for remaining > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := io.ReadFull(src, buf[:min(int64(len(buf)), remaining)])
		if err != nil {
			return err
		}
		if written, err := dst.Write(buf[:n]); err != nil {
			return err
		} else if written != n {
			return io.ErrShortWrite
		}
		_, _ = hash.Write(buf[:n])
		remaining -= int64(n)
	}
	if op == "read" || op == "archive" {
		if result.SHA256 != fmt.Sprintf("%x", hash.Sum(nil)) {
			return errors.New("saved file SHA-256 mismatch")
		}
	} else if result.SHA256 != "" {
		return errors.New("unexpected digest on saved file metadata")
	}
	var extra [1]byte
	if n, err := src.Read(extra[:]); n != 0 || err != io.EOF {
		return errors.Join(errors.New("invalid saved file end of stream"), err)
	}
	return ctx.Err()
}
