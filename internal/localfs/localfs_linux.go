//go:build linux

package localfs

import (
	"fmt"
	"syscall"
)

func fsType(dir string) (desc string, network bool) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return "", false
	}
	magic := int64(uint32(st.Type))
	return fmt.Sprintf("type 0x%x", magic), isNetworkMagic(magic)
}
