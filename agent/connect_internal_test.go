package agent

import (
	"errors"
	"net"
	"os"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestConnectError(t *testing.T) {
	addr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 22}
	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"timeout": {
			err:  &net.OpError{Op: "dial", Net: "tcp", Addr: addr, Err: os.ErrDeadlineExceeded},
			want: "connect 127.0.0.1:22: i/o timeout",
		},
		"refused": {
			err:  &net.OpError{Op: "dial", Net: "tcp", Addr: addr, Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)},
			want: "connect 127.0.0.1:22: connection refused",
		},
		"bare": {
			err:  errors.New("no route"),
			want: "connect 127.0.0.1:22: no route",
		},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, connectError("127.0.0.1:22", tc.err))
		})
	}
}
