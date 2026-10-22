package daemon

import (
	"bytes"
	"encoding/json"
	"net/http"
	"sync"

	"github.com/kenaucly/hvm/api"
)

// maxLogLine bounds a buffered partial build log line: once this much output
// has arrived without a newline it is sent as a line of its own.
const maxLogLine = 64 << 10

// lineWriter streams the output of a build, a start or a secrets request,
// the build commands' or the hooks', as NDJSON: one api.CreateEvent with Log
// set per line, then a final event from finish. The response header (status
// 200, application/x-ndjson) is written on the first byte of output, so a
// request that fails before any output can still be answered with an error
// status. It is safe for concurrent use.
type lineWriter struct {
	mu      sync.Mutex
	w       http.ResponseWriter
	rc      *http.ResponseController
	enc     *json.Encoder
	started bool
	partial []byte // output after the last newline
}

// newLineWriter returns a lineWriter on w.
func newLineWriter(w http.ResponseWriter) *lineWriter {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	return &lineWriter{w: w, rc: http.NewResponseController(w), enc: enc}
}

// Write sends each complete line of output as a log event and keeps the rest
// for the next Write. It never fails: a client that went away cancels the
// request's context, which is what ends the build or the hook.
func (l *lineWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.start()
	rest := append(l.partial, p...)
	for {
		i := bytes.IndexByte(rest, '\n')
		if i < 0 {
			break
		}
		l.emit(api.CreateEvent{Log: string(rest[:i])})
		rest = rest[i+1:]
	}
	if len(rest) >= maxLogLine {
		l.emit(api.CreateEvent{Log: string(rest)})
		rest = nil
	}
	l.partial = append(l.partial[:0], rest...)
	l.flush()
	return len(p), nil
}

// Started reports whether the response header has been written.
func (l *lineWriter) Started() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.started
}

// finish sends any partial last line as a log event, then ev, writing the
// response header first if no output came.
func (l *lineWriter) finish(ev api.CreateEvent) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.start()
	if len(l.partial) > 0 {
		l.emit(api.CreateEvent{Log: string(l.partial)})
		l.partial = nil
	}
	l.emit(ev)
	l.flush()
}

// start writes the response header once.
func (l *lineWriter) start() {
	if l.started {
		return
	}
	l.started = true
	l.w.Header().Set("Content-Type", "application/x-ndjson")
	l.w.WriteHeader(http.StatusOK)
}

// emit writes ev as one line. A write error means the client is gone, which
// the request's context reports.
func (l *lineWriter) emit(ev api.CreateEvent) {
	_ = l.enc.Encode(ev)
}

// flush pushes what has been written to the client.
func (l *lineWriter) flush() {
	_ = l.rc.Flush()
}

// flushWriter streams a workspace's console log as plain text, flushing after
// every write. The response header (status 200, text/plain) is written on the
// first byte, so a request that fails before any output can still be answered
// with an error status.
type flushWriter struct {
	w       http.ResponseWriter
	rc      *http.ResponseController
	started bool
}

// newFlushWriter returns a flushWriter on w.
func newFlushWriter(w http.ResponseWriter) *flushWriter {
	return &flushWriter{w: w, rc: http.NewResponseController(w)}
}

// Write writes p to the client and flushes it.
func (f *flushWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	f.start()
	n, err := f.w.Write(p)
	if err != nil {
		return n, err
	}
	_ = f.rc.Flush()
	return n, nil
}

// start writes the response header once.
func (f *flushWriter) start() {
	if f.started {
		return
	}
	f.started = true
	f.w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	f.w.WriteHeader(http.StatusOK)
}
