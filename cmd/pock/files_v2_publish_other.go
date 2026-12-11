//go:build !linux && !darwin

package main

import (
	"errors"
	"io/fs"
)

func publishFilesV2Directory(incoming, output string, replace bool) error {
	return errors.New("directory download requires atomic directory rename support on this platform")
}

func fileV2Hardlink(info fs.FileInfo) (fileV2Inode, bool) {
	return fileV2Inode{}, false
}
