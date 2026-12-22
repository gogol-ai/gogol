//go:build unix && !darwin

package procrun

import "os"

// changeTime is used only where the gate binary is checked by path
// (macOS); elsewhere the gate is /proc/self/exe.
func changeTime(os.FileInfo) int64 { return 0 }
