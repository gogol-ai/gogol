package procrun

import (
	"os"
	"syscall"
)

// changeTime returns a file's status change time, which, unlike the
// modification time, a user cannot set back.
func changeTime(fi os.FileInfo) int64 {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return st.Ctimespec.Nano()
	}
	return 0
}
