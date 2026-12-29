//go:build !linux && !darwin && !windows

package procinfo

// Supported reports whether StartToken works on this platform.
func Supported() bool { return false }

func startToken(int) (string, bool) { return "", false }
