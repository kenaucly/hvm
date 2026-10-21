package agent

import "golang.org/x/sys/unix"

// fsSync flushes every filesystem: sync(2).
func fsSync() { unix.Sync() }

// fsIoctl opens the directory path and issues the ioctl req on it with an
// int argument of 0. Its errors are bare errnos, so that a message reads
// "freeze /home: operation not permitted".
func fsIoctl(path string, req uint) error {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	return unix.IoctlSetInt(fd, req, 0)
}

// clockSettime sets CLOCK_REALTIME to ns Unix nanoseconds: clock_settime(2).
// Its errors are bare errnos, so that a log line reads
// "clock: settime: operation not permitted".
func clockSettime(ns int64) error {
	ts := unix.NsecToTimespec(ns)
	return unix.ClockSettime(unix.CLOCK_REALTIME, &ts)
}
