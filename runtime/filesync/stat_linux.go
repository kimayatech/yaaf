package filesync

import (
	"io/fs"
	"syscall"
)

const noFollow = syscall.O_NOFOLLOW

func changeTime(fi fs.FileInfo) int64 {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return st.Ctim.Nano()
	}
	return 0
}
