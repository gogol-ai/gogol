// Command fakeagy stands in for agy's native binary in tests: with
// --version it prints the file beside it named <itself>.version (1.6.1 when
// there is none) and adds a line to <itself>.calls; otherwise it runs the
// shell script <itself>.sh with its arguments, in its place, with
// FAKEAGY_ARGV0 set to the name it was started by.
package main

import (
	"os"
	"syscall"
)

func main() {
	self, err := os.Executable()
	if err != nil {
		os.Exit(70)
	}
	if len(os.Args) == 2 && os.Args[1] == "--version" {
		v, err := os.ReadFile(self + ".version")
		if err != nil {
			v = []byte("1.6.1\n")
		}
		if f, err := os.OpenFile(self+".calls", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
			f.WriteString("version\n")
			f.Close()
		}
		os.Stdout.Write(v)
		return
	}
	args := append([]string{"/bin/sh", self + ".sh"}, os.Args[1:]...)
	if err := syscall.Exec("/bin/sh", args, append(os.Environ(), "FAKEAGY_ARGV0="+os.Args[0])); err != nil {
		os.Exit(71)
	}
}
