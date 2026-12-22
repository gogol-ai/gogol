//go:build unix

// Package localfs guards against placing state on network filesystems,
// where flock and SQLite WAL do not provide the guarantees the engine
// relies on.
package localfs

import (
	"fmt"
	"os"
)

// OverrideEnv, when set to "1", disables the check.
const OverrideEnv = "GOGOL_ALLOW_NETWORK_FS"

// macOS file system type names of network filesystems, and of FUSE
// filesystems: most are remote (sshfs, cloud drives), and their locking
// depends on the implementation.
var networkNames = map[string]bool{
	"nfs": true, "smbfs": true, "cifs": true, "afpfs": true, "webdav": true, "ftp": true,
	"macfuse": true, "osxfuse": true, "fuse-t": true, "fusefs": true,
}

// Linux statfs magic numbers of network filesystems.
var networkMagics = map[int64]bool{
	0x6969:     true, // NFS
	0x517B:     true, // SMB
	0xFF534D42: true, // CIFS
	0xFE534D42: true, // SMB2
	0x5346414F: true, // AFS
	0x00C36400: true, // CephFS
	0x01021997: true, // 9P (WSL and VM shared folders)
	0x0BD00BD0: true, // Lustre
	0x47504653: true, // GPFS
	0x65735546: true, // FUSE (sshfs, GlusterFS, cloud drives)
	0x6A656A63: true, // Docker Desktop's file sharing (fakeowner); virtiofs itself is FUSE
	0x564C:     true, // NCP
	0x73757245: true, // Coda
}

func isNetworkName(name string) bool  { return networkNames[name] }
func isNetworkMagic(magic int64) bool { return networkMagics[magic] }

// Check returns an error if dir is on a network filesystem. It is
// best-effort: if the filesystem type cannot be determined, dir is accepted.
func Check(dir string) error {
	if os.Getenv(OverrideEnv) == "1" {
		return nil
	}
	desc, network := fsType(dir)
	if !network {
		return nil
	}
	return fmt.Errorf("state directory %s is on a network or FUSE filesystem (%s), where file locks and SQLite are unreliable; "+
		"use a local directory (--state-dir) or set %s=1 to accept the risk", dir, desc, OverrideEnv)
}
