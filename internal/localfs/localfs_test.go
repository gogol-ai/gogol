//go:build unix

package localfs

import "testing"

func TestClassifiers(t *testing.T) {
	for _, n := range []string{"nfs", "smbfs", "cifs", "afpfs", "webdav", "macfuse", "fuse-t"} {
		if !isNetworkName(n) {
			t.Errorf("%s should be a network filesystem", n)
		}
	}
	for _, n := range []string{"apfs", "hfs", "ext4", "tmpfs", ""} {
		if isNetworkName(n) {
			t.Errorf("%s should be local", n)
		}
	}
	for _, m := range []int64{0x6969, 0xFF534D42, 0x65735546, 0x01021997, 0x6A656A63} {
		if !isNetworkMagic(m) {
			t.Errorf("magic 0x%x (NFS, CIFS, FUSE, 9P, virtiofs) must be network", m)
		}
	}
	if isNetworkMagic(0xEF53) { // ext4
		t.Error("ext4 magic must be local")
	}
}

func TestLocalTempDirAccepted(t *testing.T) {
	if err := Check(t.TempDir()); err != nil {
		t.Fatal(err)
	}
}

func TestMissingDirAccepted(t *testing.T) {
	if err := Check(t.TempDir() + "/does-not-exist"); err != nil {
		t.Fatalf("best-effort check must accept undeterminable dirs: %v", err)
	}
}
