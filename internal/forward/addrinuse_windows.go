package forward

import (
	"errors"
	"syscall"
)

func isWindowsAddrInUse(err error) bool {
	// WSAEADDRINUSE 是 10048，WSAEACCES 是 10013（端口在系统保留的范围里时也是它）。
	var errno syscall.Errno
	return errors.As(err, &errno) && (errno == 10048 || errno == 10013)
}
