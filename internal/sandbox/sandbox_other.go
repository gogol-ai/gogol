//go:build unix && !darwin && !linux

package sandbox

import "fmt"

func probeArgv() ([]string, error) {
	return nil, fmt.Errorf("%w: gogol has no sandbox for this operating system", ErrUnsupported)
}

func probeHint() string { return "" }

func wrap(plan, string, []string) ([]string, error) {
	return nil, fmt.Errorf("%w: gogol has no sandbox for this operating system", ErrUnsupported)
}
