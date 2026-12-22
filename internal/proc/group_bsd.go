//go:build unix && !linux && !darwin

package proc

// groupHasLiveMember is implemented for Linux, where an init-less container
// leaves zombies, and darwin, where a member that is exiting keeps its
// group signalable; elsewhere a signalable group counts as alive.
func groupHasLiveMember(int) bool { return true }
