package hostbound

import (
	"bufio"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
)

const responseIdle = 90 * time.Second

var errResponseLimit = errors.New("host-bound upstream response exceeds the limit")

type idleResponseReader struct {
	source io.Reader
	timer  *time.Timer
}

func (r idleResponseReader) Read(p []byte) (int, error) {
	n, err := r.source.Read(p)
	if n != 0 {
		r.timer.Reset(responseIdle)
	}
	return n, err
}

func decodeResponse(response *http.Response, reader io.Reader) (io.Reader, io.Closer, error) {
	var decoder io.ReadCloser
	var err error
	switch strings.ToLower(response.Header.Get("Content-Encoding")) {
	case "", "identity":
		return reader, nil, nil
	case "gzip":
		decoder, err = gzip.NewReader(reader)
	case "deflate":
		buffered := bufio.NewReader(reader)
		header, readErr := buffered.Peek(2)
		if readErr == nil && header[0]&15 == 8 && (int(header[0])*256+int(header[1]))%31 == 0 {
			decoder, err = zlib.NewReader(buffered)
		} else {
			decoder = flate.NewReader(buffered)
		}
	default:
		return nil, nil, errors.New("response encoding unsupported")
	}
	if err != nil {
		return nil, nil, err
	}
	response.Header.Del("Content-Encoding")
	return decoder, decoder, nil
}

// A filter carries only a suffix that could begin a match in the next read.
// Chaining filters preserves the same binding order as the buffered path.
type responseFilter struct {
	dst         io.Writer
	value       []byte
	replacement []byte
	prefix      []int
	pending     []byte
	written     int64
}

func newResponseFilter(dst io.Writer, binding Binding) *responseFilter {
	f := &responseFilter{dst: dst, value: binding.Value, replacement: []byte(binding.Placeholder),
		prefix: make([]int, len(binding.Value))}
	for i, matched := 1, 0; i < len(f.value); i++ {
		for matched > 0 && f.value[i] != f.value[matched] {
			matched = f.prefix[matched-1]
		}
		if f.value[i] == f.value[matched] {
			matched++
		}
		f.prefix[i] = matched
	}
	return f
}

func (f *responseFilter) emit(p []byte) error {
	if int64(len(p)) > responseLimit-f.written {
		return errResponseLimit
	}
	if len(p) == 0 {
		return nil
	}
	n, err := f.dst.Write(p)
	f.written += int64(n)
	if err == nil && n != len(p) {
		return io.ErrShortWrite
	}
	return err
}

func (f *responseFilter) Write(p []byte) (int, error) {
	f.pending = append(f.pending, p...)
	data := f.pending
	for index := bytes.Index(data, f.value); index >= 0; index = bytes.Index(data, f.value) {
		if err := f.emit(data[:index]); err != nil {
			return 0, err
		}
		if err := f.emit(f.replacement); err != nil {
			return 0, err
		}
		data = data[index+len(f.value):]
	}
	carry := 0
	for _, b := range data[len(data)-min(len(data), len(f.value)-1):] {
		for carry > 0 && b != f.value[carry] {
			carry = f.prefix[carry-1]
		}
		if b == f.value[carry] {
			carry++
		}
	}
	if err := f.emit(data[:len(data)-carry]); err != nil {
		return 0, err
	}
	copy(f.pending, data[len(data)-carry:])
	clear(f.pending[carry:])
	f.pending = f.pending[:carry]
	return len(p), nil
}

func streamResponse(ctx context.Context, w http.ResponseWriter, reader io.Reader, bindings []Binding) error {
	controller := http.NewResponseController(w)
	buffer := bufio.NewWriterSize(w, 32<<10)
	filters := make([]*responseFilter, len(bindings))
	var output io.Writer = buffer
	for i := len(bindings) - 1; i >= 0; i-- {
		filters[i] = newResponseFilter(output, bindings[i])
		output = filters[i]
	}
	data := make([]byte, 32<<10)
	defer func() {
		clear(data)
		for _, filter := range filters {
			clear(filter.pending)
		}
	}()
	flush := func() error {
		if err := buffer.Flush(); err != nil {
			return err
		}
		if err := controller.Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
			return err
		}
		return nil
	}
	var received int64
	for {
		n, readErr := reader.Read(data)
		if err := ctx.Err(); err != nil {
			return err
		}
		if int64(n) > responseLimit-received {
			return errResponseLimit
		}
		received += int64(n)
		_ = controller.SetWriteDeadline(time.Now().Add(responseIdle))
		if _, err := output.Write(data[:n]); err != nil {
			return err
		}
		if readErr == io.EOF {
			for _, filter := range filters {
				if err := filter.emit(filter.pending); err != nil {
					return err
				}
			}
			return flush()
		}
		if readErr != nil {
			return readErr
		}
		if err := flush(); err != nil {
			return err
		}
	}
}
