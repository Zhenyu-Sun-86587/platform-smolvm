//go:build !linux && !darwin

package handoff

import "io/fs"

func fileDevInoCtime(info fs.FileInfo) (dev, ino uint64, ctimeNS int64, ok bool) {
	return 0, 0, 0, false
}
