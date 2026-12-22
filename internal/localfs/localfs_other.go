//go:build unix && !darwin && !linux

package localfs

// fsType is not implemented on this platform; the check accepts everything.
func fsType(string) (string, bool) { return "", false }
