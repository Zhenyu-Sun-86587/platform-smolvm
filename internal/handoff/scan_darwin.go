//go:build darwin

package handoff

import (
	"io/fs"
	"syscall"
)

func fileDevInoCtime(info fs.FileInfo) (dev, ino uint64, ctimeNS int64, ok bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, 0, false
	}
	return uint64(st.Dev), uint64(st.Ino), st.Ctimespec.Nano(), true
}
