package main

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func publishFilesV2Directory(incoming, output string, replace bool) error {
	err := unix.Renameat2(unix.AT_FDCWD, incoming, unix.AT_FDCWD, output, unix.RENAME_NOREPLACE)
	if replace && errors.Is(err, unix.EEXIST) {
		err = unix.Renameat2(unix.AT_FDCWD, incoming, unix.AT_FDCWD, output, unix.RENAME_EXCHANGE)
	}
	if err != nil {
		return &os.LinkError{Op: "publish archive", Old: incoming, New: output, Err: err}
	}
	return nil
}
