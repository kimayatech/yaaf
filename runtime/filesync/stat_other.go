//go:build !linux

package filesync

import "io/fs"

const noFollow = 0

func changeTime(fs.FileInfo) int64 { return 0 }
