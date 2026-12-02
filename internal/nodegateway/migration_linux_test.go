package nodegateway

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"
)

type streamResponse struct{ *httptest.ResponseRecorder }

func (streamResponse) SetReadDeadline(time.Time) error { return nil }

func TestMigrationPipePreservesTheSourceCompletionMarker(t *testing.T) {
	for _, data := range [][]byte{nil, []byte("short"), {'r', 'a', 'm', 0xa5}, {'r', 'a', 'm', 0xa5, 0x01}} {
		ctx := context.Background()
		body := migrationDeadlineReader{ctx, http.NewResponseController(streamResponse{httptest.NewRecorder()}), bytes.NewReader(data)}
		got, err := receiveMigrationPipe(ctx, body, func(fd *os.File) ([]byte, error) { return io.ReadAll(fd) })
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("migration stream = %x, %v; want %x", got, err, data)
		}
	}
}
