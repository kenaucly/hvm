package tunnel

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kenaucly/hvm/api"
	"github.com/kenaucly/hvm/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var ctx = context.Background()

// TestMain runs the binary as the fake ssh when HVM_FAKE_SSH is set, and as
// the test suite otherwise.
func TestMain(m *testing.M) {
	if os.Getenv("HVM_FAKE_SSH") != "" {
		os.Exit(fakeSSHMain())
	}
	os.Exit(m.Run())
}

// fakeSSHMain is the fake ssh. Its argv is os.Args after the first "--": it
// writes it, one argument per line, to $HVM_FAKE_ARGV, then acts on
// $HVM_FAKE_MODE: "relay" relays stdio to the Unix socket $HVM_FAKE_SOCKET
// and exits 0 when the socket ends, "exit255" writes a line to stderr and
// exits 255, "hang" sleeps 30 seconds ignoring stdin. It returns the exit
// status.
func fakeSSHMain() int {
	argv := os.Args[slices.Index(os.Args, "--")+1:]
	if err := os.WriteFile(os.Getenv("HVM_FAKE_ARGV"), []byte(strings.Join(argv, "\n")+"\n"), 0o600); err != nil {
		fmt.Fprintln(os.Stderr, "fake ssh:", err)
		return 1
	}
	switch mode := os.Getenv("HVM_FAKE_MODE"); mode {
	case "relay":
		c, err := net.Dial("unix", os.Getenv("HVM_FAKE_SOCKET"))
		if err != nil {
			fmt.Fprintln(os.Stderr, "fake ssh:", err)
			return 1
		}
		go func() {
			_, _ = io.Copy(c, os.Stdin)
			_ = c.(*net.UnixConn).CloseWrite()
		}()
		_, _ = io.Copy(os.Stdout, c)
		return 0
	case "exit255":
		fmt.Fprintln(os.Stderr, "ssh: connect to host box port 22: Connection refused")
		return 255
	case "hang":
		time.Sleep(30 * time.Second)
		return 0
	default:
		fmt.Fprintf(os.Stderr, "fake ssh: unknown mode %q\n", mode)
		return 1
	}
}

// fakeSSH writes an ssh script under t.TempDir() that re-executes the test
// binary as the fake ssh in mode, relaying to socket, and returns the
// script's path and the file the fake writes its argv to.
func fakeSSH(t *testing.T, mode, socket string) (ssh string, argvFile string) {
	t.Helper()
	bin, err := os.Executable()
	require.NoError(t, err)
	dir := t.TempDir()
	ssh = filepath.Join(dir, "ssh")
	require.NoError(t, os.WriteFile(ssh, []byte("#!/bin/sh\nexec \"$HVM_TEST_BIN\" -- \"$@\"\n"), 0o700))
	argvFile = filepath.Join(dir, "argv")
	t.Setenv("HVM_TEST_BIN", bin)
	t.Setenv("HVM_FAKE_SSH", "1")
	t.Setenv("HVM_FAKE_MODE", mode)
	t.Setenv("HVM_FAKE_SOCKET", socket)
	t.Setenv("HVM_FAKE_ARGV", argvFile)
	// Under -race a binary sleeps a second before exiting with status 0,
	// which would hide the status from a conn's one-second wait.
	t.Setenv("GORACE", strings.TrimSpace(os.Getenv("GORACE")+" atexit_sleep_ms=0"))
	return ssh, argvFile
}

// serve starts an http.Server on a Unix socket under t.TempDir() with h and
// returns the socket's path.
func serve(t *testing.T, h http.Handler) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "hvmd.sock")
	ln, err := net.Listen("unix", path)
	require.NoError(t, err)
	srv := &http.Server{Handler: h}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	t.Cleanup(func() {
		assert.NoError(t, srv.Close())
		assert.ErrorIs(t, <-done, http.ErrServerClosed)
	})
	return path
}

// mustParse parses the URL s.
func mustParse(t *testing.T, s string) *url.URL {
	t.Helper()
	u, err := url.Parse(s)
	require.NoError(t, err)
	return u
}

// dial dials d and closes the conn when the test ends.
func dial(t *testing.T, d Dialer) net.Conn {
	t.Helper()
	conn, err := d.Dial(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, conn.Close()) })
	return conn
}

// readFile returns the contents of path.
func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(b)
}

func TestDialRelaysHTTP(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/version", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(api.VersionInfo{HVMD: "dev"})
	})
	ssh, argv := fakeSSH(t, "relay", serve(t, mux))
	var errb bytes.Buffer
	d := Dialer{SSH: ssh, Dest: mustParse(t, "ssh://me@box:2222"), Socket: "/tmp/x.sock", Stderr: &errb}

	c := client.NewDialer(d.Dial)
	v, err := c.Version(ctx)
	require.NoError(t, err)
	c.Close()
	assert.Equal(t, "dev", v.HVMD)
	assert.Equal(t, "-T\n-p\n2222\n-l\nme\n--\nbox\nhvm\ndial-stdio\n--socket\n'/tmp/x.sock'\n", readFile(t, argv))

	d.Dest = mustParse(t, "ssh://box")
	c = client.NewDialer(d.Dial)
	v, err = c.Version(ctx)
	require.NoError(t, err)
	c.Close()
	assert.Equal(t, "dev", v.HVMD)
	assert.Equal(t, "-T\n--\nbox\nhvm\ndial-stdio\n--socket\n'/tmp/x.sock'\n", readFile(t, argv))

	// The remote shell splits the joined command line again: a path with a
	// space, or a quote, stays one word.
	d.Socket = "/tmp/my hvm/it's.sock"
	c = client.NewDialer(d.Dial)
	v, err = c.Version(ctx)
	require.NoError(t, err)
	c.Close()
	assert.Equal(t, "dev", v.HVMD)
	assert.Equal(t, "-T\n--\nbox\nhvm\ndial-stdio\n--socket\n'/tmp/my hvm/it'\\''s.sock'\n", readFile(t, argv))
	assert.Empty(t, errb.String())
}

func TestDialStreamsUpgrade(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/workspaces/{name}/exec", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") != api.ExecUpgrade {
			http.Error(w, "no upgrade", http.StatusBadRequest)
			return
		}
		conn, rw, err := w.(http.Hijacker).Hijack()
		if !assert.NoError(t, err) {
			return
		}
		defer conn.Close()
		rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: " + api.ExecUpgrade + "\r\n\r\n")
		assert.NoError(t, rw.Flush())
		line, err := rw.ReadString('\n')
		assert.NoError(t, err)
		rw.WriteString(line)
		assert.NoError(t, rw.Flush())
	})
	ssh, _ := fakeSSH(t, "relay", serve(t, mux))
	conn := dial(t, Dialer{SSH: ssh, Dest: mustParse(t, "ssh://box"), Socket: "/tmp/x.sock", Stderr: io.Discard})
	assert.Equal(t, "ssh", conn.RemoteAddr().Network())
	assert.Equal(t, "box", conn.RemoteAddr().String())
	require.NoError(t, conn.SetDeadline(time.Now().Add(10*time.Second)))

	_, err := io.WriteString(conn, "POST /v1/workspaces/demo/exec HTTP/1.1\r\nHost: hvmd\r\nConnection: Upgrade\r\nUpgrade: "+api.ExecUpgrade+"\r\nContent-Length: 0\r\n\r\n")
	require.NoError(t, err)
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	require.NoError(t, err)
	assert.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)
	_, err = io.WriteString(conn, "hello\n")
	require.NoError(t, err)
	line, err := br.ReadString('\n')
	require.NoError(t, err)
	assert.Equal(t, "hello\n", line)
	_, err = br.ReadByte()
	assert.Equal(t, io.EOF, err)
}

func TestDialExit255(t *testing.T) {
	ssh, _ := fakeSSH(t, "exit255", "")
	var errb bytes.Buffer
	conn := dial(t, Dialer{SSH: ssh, Dest: mustParse(t, "ssh://me@box:2222"), Socket: "/tmp/x.sock", Stderr: &errb})
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(2*time.Second)))

	_, err := conn.Read(make([]byte, 1))
	var ee *ExitError
	require.ErrorAs(t, err, &ee)
	assert.Equal(t, &ExitError{Host: "box", Code: 255}, ee)
	assert.EqualError(t, err, "ssh exited with status 255")
	assert.Equal(t, "ssh: connect to host box port 22: Connection refused\n", errb.String())
}

func TestConnReadAfterExit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hvmd.sock")
	ln, err := net.Listen("unix", path)
	require.NoError(t, err)
	defer ln.Close()
	served := make(chan error, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			served <- err
			return
		}
		_, err = io.WriteString(c, "partial")
		served <- errors.Join(err, c.Close())
	}()
	ssh, _ := fakeSSH(t, "relay", path)
	conn := dial(t, Dialer{SSH: ssh, Dest: mustParse(t, "ssh://box"), Socket: "/tmp/x.sock", Stderr: io.Discard})
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(2*time.Second)))

	b := make([]byte, len("partial"))
	_, err = io.ReadFull(conn, b)
	require.NoError(t, err)
	assert.Equal(t, "partial", string(b))
	require.NoError(t, <-served)
	start := time.Now()
	_, err = conn.Read(b)
	assert.Equal(t, io.EOF, err)
	assert.Less(t, time.Since(start), exitWait, "Read saw the exit status")
}

func TestDialFindsSSHOnPath(t *testing.T) {
	ssh, _ := fakeSSH(t, "exit255", "")
	t.Setenv("PATH", filepath.Dir(ssh))
	conn := dial(t, Dialer{Dest: mustParse(t, "ssh://box"), Socket: "/tmp/x.sock", Stderr: io.Discard})
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(2*time.Second)))
	_, err := conn.Read(make([]byte, 1))
	assert.EqualError(t, err, "ssh exited with status 255")

	t.Setenv("PATH", t.TempDir())
	_, err = Dialer{Dest: mustParse(t, "ssh://box"), Socket: "/tmp/x.sock", Stderr: io.Discard}.Dial(ctx)
	assert.ErrorIs(t, err, exec.ErrNotFound)
}

func TestCloseKillsHung(t *testing.T) {
	ssh, _ := fakeSSH(t, "hang", "")
	conn, err := Dialer{SSH: ssh, Dest: mustParse(t, "ssh://box"), Socket: "/tmp/x.sock", Stderr: io.Discard}.Dial(ctx)
	require.NoError(t, err)

	start := time.Now()
	assert.NoError(t, conn.Close())
	assert.Less(t, time.Since(start), 2*time.Second)
	assert.NoError(t, conn.Close())
}
