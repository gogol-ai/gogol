//go:build darwin

package sandbox

import (
	"fmt"
	"os"
	"strings"
	"syscall"
	"testing"
	"unsafe"
)

// TestCloneHelper is the program TestDenyReadCloneOfDirectory runs in the
// sandbox: it clones a directory with one clonefileat call.
func TestCloneHelper(t *testing.T) {
	src, dst, ok := strings.Cut(os.Getenv("GOGOL_TEST_CLONE"), ":")
	if !ok {
		t.Skip("a helper of another test")
	}
	from, err := syscall.BytePtrFromString(src)
	if err != nil {
		t.Fatal(err)
	}
	to, err := syscall.BytePtrFromString(dst)
	if err != nil {
		t.Fatal(err)
	}
	const sysClonefileat, atFDCWD = 462, -2
	cwd := atFDCWD
	_, _, errno := syscall.Syscall6(sysClonefileat, uintptr(cwd), uintptr(unsafe.Pointer(from)), uintptr(cwd), uintptr(unsafe.Pointer(to)), 0, 0)
	fmt.Println("clone:", errno)
}
