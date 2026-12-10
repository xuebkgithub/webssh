//go:build !unix

package relay

// cpuSeconds 在这个系统上取不到。
func cpuSeconds() (float64, bool) { return 0, false }
