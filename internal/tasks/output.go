package tasks

import (
	"context"
	"errors"
	"io"
	"os"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

type logBudget struct {
	mu        sync.Mutex
	remaining int64
}

func (budget *logBudget) take(bytes int64) int64 {
	budget.mu.Lock()
	defer budget.mu.Unlock()
	bytes = min(bytes, budget.remaining)
	budget.remaining -= bytes
	return bytes
}

func diskAvailable(path string) (int64, error) {
	var stat unix.Statfs_t
	if err := unix.Statfs(path, &stat); err != nil {
		return 0, err
	}
	return int64(stat.Bavail) * stat.Bsize, nil
}

// collect drains the pipe even after a log error so the workload cannot
// deadlock while the runner waits for its exit.
func collect(j journal, runID, stream string, reader io.Reader, budget *logBudget, onDrop func()) (LogIndex, error) {
	buf := make([]byte, 64<<10)
	log := LogIndex{}
	var logErr error
	for {
		n, readErr := reader.Read(buf)
		if n > 0 {
			writable := int64(0)
			if logErr == nil {
				writable = budget.take(int64(n))
				log.CommittedTo, logErr = j.transfer(runID, stream, log.CommittedTo, buf[:writable], true)
			}
			if int64(n) > writable {
				log.Dropped += int64(n) - writable
				onDrop()
			}
			if logErr == nil {
				logErr = writeJSON(j.run(runID, stream, "index.json"), log)
			}
		}
		if readErr != nil {
			if readErr != io.EOF && logErr == nil {
				logErr = readErr
			}
			return log, logErr
		}
	}
}

func (j journal) transfer(run, stream string, pos int64, data []byte, writing bool) (int64, error) {
	flags := os.O_RDONLY
	if writing {
		flags = os.O_WRONLY | os.O_CREATE
	}
	for len(data) > 0 {
		skip := pos % segmentSize
		n := min(int64(len(data)), segmentSize-skip)
		file, err := os.OpenFile(j.run(run, stream, segmentName(pos/segmentSize)), flags, 0600)
		if err != nil {
			return pos, err
		}
		if writing {
			_, err = file.WriteAt(data[:n], skip)
			if err == nil {
				err = file.Sync()
			}
		} else {
			_, err = file.ReadAt(data[:n], skip)
		}
		if err = errors.Join(err, file.Close()); err != nil {
			return pos, err
		}
		pos += n
		data = data[n:]
	}
	return pos, nil
}

func (j journal) readOutput(t Task, stream string, offset int64, limit int) (Output, error) {
	index := t.Stdout
	if stream == "stderr" {
		index = t.Stderr
	}
	start := min(max(offset, index.RetainedFrom), index.CommittedTo)
	end := start + min(int64(limit), index.CommittedTo-start)
	data := make([]byte, end-start)
	if _, err := j.transfer(t.RunID, stream, start, data, false); err != nil {
		return Output{}, err
	}
	return Output{
		Stream: stream, Data: data, Start: start, End: end, Next: end,
		CommittedTo: index.CommittedTo, Dropped: index.Dropped, RetainedFrom: index.RetainedFrom,
		Gap:      offset < index.RetainedFrom || offset > index.CommittedTo || (end == index.CommittedTo && index.Dropped > 0),
		Complete: t.Terminal() && end == index.CommittedTo,
	}, nil
}

// WaitForJournal waits for an atomic update in a Guest journal directory.
// read must report whether the state it observed is ready.
func WaitForJournal(ctx context.Context, timeout time.Duration, path string, read func() (bool, error)) error {
	return waitJournal(ctx, timeout, nil, []string{path}, read)
}

// waitJournal rechecks after subscribing to atomic journal renames. Readers
// compute the current state under the manager lock on each read.
func waitJournal(ctx context.Context, timeout time.Duration, lock *sync.Mutex, paths []string, read func() (bool, error)) error {
	var file *os.File
	for {
		if ready, err := read(); ready || err != nil {
			return err
		}
		if file == nil {
			fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
			if err != nil {
				return err
			}
			file = os.NewFile(uintptr(fd), "task-journal")
			defer file.Close()
			for _, path := range paths {
				if _, err := unix.InotifyAddWatch(fd, path, unix.IN_MOVED_TO|unix.IN_DELETE_SELF); err != nil {
					return err
				}
			}
			if err := file.SetReadDeadline(time.Now().Add(timeout)); err != nil {
				return err
			}
			stop := context.AfterFunc(ctx, func() { file.Close() })
			defer stop()
			continue
		}
		var events [4096]byte
		if lock != nil {
			lock.Unlock()
		}
		_, err := file.Read(events[:])
		if lock != nil {
			lock.Lock()
		}
		if errors.Is(err, os.ErrDeadlineExceeded) {
			if ready, readErr := read(); ready || readErr != nil {
				return readErr
			}
		}
		if err != nil {
			return err
		}
	}
}
