//go:build !windows

package forward

func isWindowsAddrInUse(error) bool { return false }
