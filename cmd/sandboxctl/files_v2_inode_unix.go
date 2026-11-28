//go:build linux || darwin

package main

import (
	"io/fs"
	"syscall"
)

func fileV2Hardlink(info fs.FileInfo) (fileV2Inode, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Nlink < 2 {
		return fileV2Inode{}, false
	}
	return fileV2Inode{device: uint64(stat.Dev), number: uint64(stat.Ino)}, true
}
