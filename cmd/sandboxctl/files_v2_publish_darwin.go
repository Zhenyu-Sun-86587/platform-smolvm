package main

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func publishFilesV2Directory(incoming, output string, replace bool) error {
	err := unix.RenamexNp(incoming, output, unix.RENAME_EXCL)
	if replace && errors.Is(err, unix.EEXIST) {
		err = unix.RenamexNp(incoming, output, unix.RENAME_SWAP)
	}
	if err != nil {
		return &os.LinkError{Op: "publish archive", Old: incoming, New: output, Err: err}
	}
	return nil
}
