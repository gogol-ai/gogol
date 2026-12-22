//go:build !testhooks

// Package hook names points of a command at which a test build can stop,
// kill or delay it. In an ordinary build At does nothing.
package hook

// At marks a point. It does nothing in this build.
func At(point string) {}

// AtMember marks point followed by ":" and the group member the command
// runs for, if any. It does nothing in this build.
func AtMember(point string) {}

// On reports whether a test build sets the switch name. It is false in
// this build.
func On(name string) bool { return false }
