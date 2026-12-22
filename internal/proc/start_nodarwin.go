//go:build unix && !darwin

package proc

// kernStart reads the kinfo_proc start time on darwin only: other BSDs'
// kern.proc.pid MIB and kinfo_proc layout differ, so they keep ps.
func kernStart(int) string { return "" }
