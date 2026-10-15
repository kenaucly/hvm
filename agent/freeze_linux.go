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
