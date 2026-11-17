// Package daemon is hvmd's HTTP API: a server on a Unix socket that serves
// the workspace routes of package api over a Manager, acting for the caller's
// uid as the socket's peer credentials give it. Root may act for any owner by
// passing ?owner=<uid>; any other caller sees and acts on its own workspaces
// only. The exec route upgrades its connection to a stream of wire frames
// that the daemon relays between the client and the guest agent; the connect
// route upgrades its connection to a plain byte stream that the daemon relays
// between the client and the guest's sshd.
package daemon

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/kenaucly/hvm/agent/wire"
	"github.com/kenaucly/hvm/api"
	"github.com/kenaucly/hvm/manager"
	"github.com/kenaucly/hvm/store"
)

// shutdownTimeout bounds how long Serve waits for in-flight requests once its
// context is done.
const shutdownTimeout = 10 * time.Second

// maxSpec caps the "spec" part of a create or rebuild request in bytes. It
// leaves room for a full secret set, 1 MiB of values that base64 makes
// about 1.4 MiB.
const maxSpec = 2 << 20

// maxSecretsRequest caps the body of a secrets request in bytes, with the
// same room as maxSpec.
const maxSecretsRequest = 2 << 20

// Manager is the workspace orchestration the daemon serves;
// *manager.Manager implements it.
type Manager interface {
	Create(ctx context.Context, ownerUID int, cs api.CreateSpec, context io.Reader, log io.Writer) (api.Workspace, error)
	Get(ctx context.Context, ownerUID int, name string) (api.Workspace, error)
	Inspect(ctx context.Context, ownerUID int, name string) (api.Workspace, error)
	List(ctx context.Context, ownerUID int, all bool) ([]api.Workspace, error)
	Start(ctx context.Context, ownerUID int, name string, log io.Writer) (api.Workspace, error)
	Suspend(ctx context.Context, ownerUID int, name string) (api.Workspace, error)
	Reclaim(ctx context.Context, ownerUID int, name string) (api.Reclaim, error)
	Stop(ctx context.Context, ownerUID int, name string, grace time.Duration) (api.Workspace, error)
	Remove(ctx context.Context, ownerUID int, name string, force bool) error
	Logs(ctx context.Context, ownerUID int, name string, follow bool, w io.Writer) error
	Exec(ctx context.Context, ownerUID int, name string, req wire.ExecRequest) (io.ReadWriteCloser, error)
	Connect(ctx context.Context, ownerUID int, name string, port int) (io.ReadWriteCloser, error)
	SSHKey(ctx context.Context, ownerUID int) (api.SSHKey, error)
	Rebuild(ctx context.Context, ownerUID int, name string, cs api.CreateSpec, context io.Reader, log io.Writer, dropData bool) (api.Workspace, error)
	Resize(ctx context.Context, ownerUID int, name string, cs api.CreateSpec) (api.Workspace, error)
	Plan(ctx context.Context, ownerUID int, name string, req api.PlanRequest) (api.Plan, error)
	SetSecrets(ctx context.Context, ownerUID int, name string, list []api.Secret, log io.Writer) (api.Workspace, bool, error)
	TakeSnapshot(ctx context.Context, ownerUID int, name, label string) (api.Snapshot, error)
	ListSnapshots(ctx context.Context, ownerUID int, all bool) ([]api.Snapshot, error)
	RemoveSnapshot(ctx context.Context, ownerUID int, label string) error
	Clone(ctx context.Context, ownerUID int, label, name string) (api.Workspace, error)
	Restore(ctx context.Context, ownerUID int, name, label string) (api.Workspace, error)
}

// Config configures a Server.
type Config struct {
	// Version is what GET /v1/version reports.
	Version api.VersionInfo
	// MaxBody caps the body of a create request in bytes; a larger body is
	// answered with 413. Zero means no cap.
	MaxBody int64
	// ReadHeaderTimeout is how long a connection may take to send a
	// request's headers, and IdleTimeout how long a connection may sit
	// between requests, before the daemon closes it. Zero means 10 s and
	// 2 min. Bodies and responses have no timeout: a build context upload
	// or a followed log may take as long as it takes.
	ReadHeaderTimeout, IdleTimeout time.Duration
}

// Default connection timeouts, for a Config that leaves them zero.
const (
	DefaultReadHeaderTimeout = 10 * time.Second
	DefaultIdleTimeout       = 2 * time.Minute
)

// Server is hvmd's HTTP API over a Manager. It implements http.Handler;
// Serve runs it on a listener.
type Server struct {
	m   Manager
	cfg Config
	mux *http.ServeMux
}

var (
	// errForbidden wraps a request the caller may not make (403).
	errForbidden = errors.New("permission denied")
	// errBadRequest wraps a malformed request (400).
	errBadRequest = errors.New("bad request")
	// errSpecTooLarge reports a create or rebuild request's "spec" part over
	// maxSpec bytes (400).
	errSpecTooLarge = errors.New("spec too large")
)

// daemonCtxKey is the context key of the context Serve was given, so that a
// handler can tell a daemon shutdown from a client going away.
type daemonCtxKey struct{}

// New returns a Server for m.
func New(m Manager, cfg Config) *Server {
	s := &Server{m: m, cfg: cfg, mux: http.NewServeMux()}
	ws, sn := api.PathWorkspaces, api.PathSnapshots
	s.handle("GET "+api.PathVersion, s.version)
	s.handle("GET "+ws, s.list)
	s.handle("POST "+ws, s.create)
	s.handle("GET "+ws+"/{name}", s.get)
	s.handle("POST "+ws+"/{name}/start", s.start)
	s.handle("POST "+ws+"/{name}/suspend", s.suspend)
	s.handle("POST "+ws+"/{name}/reclaim", s.reclaim)
	s.handle("POST "+ws+"/{name}/stop", s.stop)
	s.handle("POST "+ws+"/{name}/rebuild", s.rebuild)
	s.handle("POST "+ws+"/{name}/resize", s.resize)
	s.handle("POST "+ws+"/{name}/plan", s.plan)
	s.handle("POST "+ws+"/{name}/restore", s.restore)
	s.handle("PUT "+ws+"/{name}/secrets", s.setSecrets)
	s.handle("DELETE "+ws+"/{name}", s.remove)
	s.handle("GET "+ws+"/{name}/logs", s.logs)
	s.handle("POST "+ws+"/{name}/exec", s.exec)
	s.handle("POST "+ws+"/{name}/connect", s.connect)
	s.handle("GET "+api.PathSSHKey, s.sshKey)
	s.handle("GET "+sn, s.listSnapshots)
	s.handle("POST "+sn, s.takeSnapshot)
	s.handle("DELETE "+sn+"/{label}", s.removeSnapshot)
	s.handle("POST "+sn+"/{label}/clone", s.clone)
	return s
}

// ServeHTTP routes r to its handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

// Serve serves the API on ln, which it closes, until ctx is done. It then
// stops accepting connections and waits up to 10 s for in-flight requests,
// whose contexts are cancelled with ctx, and returns nil after a clean
// shutdown.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	srv := &http.Server{
		Handler:           s,
		ConnContext:       peerCred,
		ReadHeaderTimeout: cmp.Or(s.cfg.ReadHeaderTimeout, DefaultReadHeaderTimeout),
		IdleTimeout:       cmp.Or(s.cfg.IdleTimeout, DefaultIdleTimeout),
		BaseContext: func(net.Listener) context.Context {
			return context.WithValue(ctx, daemonCtxKey{}, ctx)
		},
	}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	select {
	case err := <-served:
		return err
	case <-ctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	err := srv.Shutdown(sctx)
	if err != nil {
		srv.Close()
	}
	if serr := <-served; err == nil && !errors.Is(serr, http.ErrServerClosed) {
		err = serr
	}
	return err
}

// handle registers h for pattern. Requests without peer credentials are
// refused before h runs; h gets the caller's uid.
func (s *Server) handle(pattern string, h func(w http.ResponseWriter, r *http.Request, uid int)) {
	s.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		uid, ok := peerUID(r.Context())
		if !ok {
			writeJSON(w, http.StatusForbidden, api.ErrorResponse{Error: "peer credentials unavailable"})
			return
		}
		h(w, r, uid)
	})
}

func (s *Server) version(w http.ResponseWriter, _ *http.Request, _ int) {
	writeJSON(w, http.StatusOK, s.cfg.Version)
}

func (s *Server) list(w http.ResponseWriter, r *http.Request, uid int) {
	owner, all, err := resolveOwner(uid, r.URL.Query())
	if err != nil {
		writeError(w, r, err)
		return
	}
	out, err := s.m.List(r.Context(), owner, all)
	if err != nil {
		writeError(w, r, err)
		return
	}
	if out == nil {
		out = []api.Workspace{}
	}
	writeJSON(w, http.StatusOK, out)
}

// buildFunc is the manager call behind a build route: Create, or Rebuild of
// the workspace the route names.
type buildFunc func(ctx context.Context, owner int, cs api.CreateSpec, buildCtx io.Reader, log io.Writer) (api.Workspace, error)

// create builds a workspace from a multipart/form-data body, as build reads
// it.
func (s *Server) create(w http.ResponseWriter, r *http.Request, uid int) {
	s.build(w, r, uid, s.m.Create)
}

// rebuild rebuilds the stopped workspace name from a multipart/form-data
// body, as build reads it; drop_data=true lets a spec without a data disk
// drop the workspace's.
func (s *Server) rebuild(w http.ResponseWriter, r *http.Request, uid int) {
	name := r.PathValue("name")
	dropData, err := boolQuery(r.URL.Query(), "drop_data")
	if err != nil {
		writeError(w, r, err)
		return
	}
	s.build(w, r, uid, func(ctx context.Context, owner int, cs api.CreateSpec, buildCtx io.Reader, log io.Writer) (api.Workspace, error) {
		return s.m.Rebuild(ctx, owner, name, cs, buildCtx, log, dropData)
	})
}

// build serves a request whose multipart/form-data body has a first part,
// "spec", that is an api.CreateSpec and a second, "context", that is the
// build context tar stream, by passing them to call. The build output and
// the result are streamed as NDJSON api.CreateEvent lines; a failure before
// any output is a plain error response.
func (s *Server) build(w http.ResponseWriter, r *http.Request, uid int, call buildFunc) {
	owner, _, err := resolveOwner(uid, r.URL.Query())
	if err != nil {
		writeError(w, r, err)
		return
	}
	if s.cfg.MaxBody > 0 {
		r.Body = http.MaxBytesReader(w, r.Body, s.cfg.MaxBody)
	}
	mr, err := r.MultipartReader()
	if err != nil {
		writeError(w, r, fmt.Errorf("%w: want a multipart/form-data body: %w", errBadRequest, err))
		return
	}
	specPart, err := nextPart(mr, "spec")
	if err != nil {
		writeError(w, r, err)
		return
	}
	cs, err := readSpec(specPart)
	if err != nil {
		writeError(w, r, err)
		return
	}
	contextPart, err := nextPart(mr, "context")
	if err != nil {
		writeError(w, r, err)
		return
	}

	lw := newLineWriter(w)
	ws, err := call(r.Context(), owner, cs, contextPart, lw)
	finishStream(w, r, lw, ws, false, err)
}

// finishStream ends a request whose output went to lw with the outcome of
// the call: an error before any output as a plain error response, else the
// workspace or the error as the stream's final event, the workspace's marked
// unchanged when the call changed nothing.
func finishStream(w http.ResponseWriter, r *http.Request, lw *lineWriter, ws api.Workspace, unchanged bool, err error) {
	if err != nil && !lw.Started() {
		writeError(w, r, err)
		return
	}
	ev := api.CreateEvent{Workspace: &ws, Unchanged: unchanged}
	if err != nil {
		_, msg := failure(r, err)
		ev = api.CreateEvent{Error: msg}
	}
	lw.finish(ev)
}

// nextPart returns the next part of mr, which must be the form field name.
func nextPart(mr *multipart.Reader, name string) (*multipart.Part, error) {
	p, err := mr.NextPart()
	if errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%w: missing %q part", errBadRequest, name)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %s part: %w", errBadRequest, name, err)
	}
	if got := p.FormName(); got != name {
		return nil, fmt.Errorf("%w: want part %q, got %q", errBadRequest, name, got)
	}
	return p, nil
}

// readSpec decodes a build request's "spec" part, of at most maxSpec bytes.
func readSpec(p *multipart.Part) (api.CreateSpec, error) {
	var cs api.CreateSpec
	b, err := io.ReadAll(io.LimitReader(p, maxSpec+1))
	if err != nil {
		return cs, fmt.Errorf("%w: spec part: %w", errBadRequest, err)
	}
	if len(b) > maxSpec {
		return cs, errSpecTooLarge
	}
	if err := json.Unmarshal(b, &cs); err != nil {
		return cs, fmt.Errorf("%w: spec: %w", errBadRequest, err)
	}
	return cs, nil
}

// get answers one workspace, with its memory through Inspect when it takes
// ?memory=1, and through Get otherwise.
func (s *Server) get(w http.ResponseWriter, r *http.Request, uid int) {
	q := r.URL.Query()
	owner, _, err := resolveOwner(uid, q)
	if err != nil {
		writeError(w, r, err)
		return
	}
	memory, err := boolQuery(q, "memory")
	if err != nil {
		writeError(w, r, err)
		return
	}
	read := s.m.Get
	if memory {
		read = s.m.Inspect
	}
	ws, err := read(r.Context(), owner, r.PathValue("name"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, ws)
}

// start boots or resumes the workspace name and streams its hooks' output
// and the result as NDJSON api.CreateEvent lines, as build does; a failure
// before any output is a plain error response.
func (s *Server) start(w http.ResponseWriter, r *http.Request, uid int) {
	owner, _, err := resolveOwner(uid, r.URL.Query())
	if err != nil {
		writeError(w, r, err)
		return
	}
	lw := newLineWriter(w)
	ws, err := s.m.Start(r.Context(), owner, r.PathValue("name"), lw)
	finishStream(w, r, lw, ws, false, err)
}

func (s *Server) suspend(w http.ResponseWriter, r *http.Request, uid int) {
	owner, _, err := resolveOwner(uid, r.URL.Query())
	if err != nil {
		writeError(w, r, err)
		return
	}
	ws, err := s.m.Suspend(r.Context(), owner, r.PathValue("name"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, ws)
}

// reclaim squeezes a running workspace's file cache back to the host and
// answers how much memory that freed.
func (s *Server) reclaim(w http.ResponseWriter, r *http.Request, uid int) {
	owner, _, err := resolveOwner(uid, r.URL.Query())
	if err != nil {
		writeError(w, r, err)
		return
	}
	res, err := s.m.Reclaim(r.Context(), owner, r.PathValue("name"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// stop takes an optional ?grace=<duration>, parsed with time.ParseDuration.
func (s *Server) stop(w http.ResponseWriter, r *http.Request, uid int) {
	q := r.URL.Query()
	owner, _, err := resolveOwner(uid, q)
	if err != nil {
		writeError(w, r, err)
		return
	}
	var grace time.Duration
	if v := q.Get("grace"); v != "" {
		if grace, err = time.ParseDuration(v); err != nil {
			writeError(w, r, fmt.Errorf("%w: grace: %w", errBadRequest, err))
			return
		}
	}
	ws, err := s.m.Stop(r.Context(), owner, r.PathValue("name"), grace)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, ws)
}

// resize applies the resources and disk sizes of the api.CreateSpec in the
// JSON body to the stopped workspace name; the spec's Dockerfile is ignored.
func (s *Server) resize(w http.ResponseWriter, r *http.Request, uid int) {
	owner, _, err := resolveOwner(uid, r.URL.Query())
	if err != nil {
		writeError(w, r, err)
		return
	}
	var cs api.CreateSpec
	if err := readRequest(r.Body, "resize request", &cs); err != nil {
		writeError(w, r, err)
		return
	}
	ws, err := s.m.Resize(r.Context(), owner, r.PathValue("name"), cs)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, ws)
}

// plan answers the steps hvm apply runs to bring workspace name to the
// api.PlanRequest in the JSON body. Secret values in the request are
// dropped before the manager sees them.
func (s *Server) plan(w http.ResponseWriter, r *http.Request, uid int) {
	owner, _, err := resolveOwner(uid, r.URL.Query())
	if err != nil {
		writeError(w, r, err)
		return
	}
	var req api.PlanRequest
	if err := readRequest(r.Body, "plan request", &req); err != nil {
		writeError(w, r, err)
		return
	}
	for i := range req.Spec.Secrets {
		req.Spec.Secrets[i].Value = nil
	}
	plan, err := s.m.Plan(r.Context(), owner, r.PathValue("name"), req)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, plan)
}

// setSecrets replaces the secrets of workspace name with the
// api.SecretsRequest in the JSON body, delivering them when it runs, and
// streams the on_secrets hook's output and the result, the workspace, whose
// secrets carry no values, as start does; the final event is marked
// unchanged when the set equals the stored one and nothing was done.
func (s *Server) setSecrets(w http.ResponseWriter, r *http.Request, uid int) {
	owner, _, err := resolveOwner(uid, r.URL.Query())
	if err != nil {
		writeError(w, r, err)
		return
	}
	var req api.SecretsRequest
	if err := readRequestMax(r.Body, "secrets request", maxSecretsRequest, &req); err != nil {
		writeError(w, r, err)
		return
	}
	lw := newLineWriter(w)
	ws, unchanged, err := s.m.SetSecrets(r.Context(), owner, r.PathValue("name"), req.Secrets, lw)
	finishStream(w, r, lw, ws, unchanged, err)
}

// remove takes an optional ?force=1 and answers 204 with no body.
func (s *Server) remove(w http.ResponseWriter, r *http.Request, uid int) {
	q := r.URL.Query()
	owner, _, err := resolveOwner(uid, q)
	if err != nil {
		writeError(w, r, err)
		return
	}
	force, err := boolQuery(q, "force")
	if err != nil {
		writeError(w, r, err)
		return
	}
	if err := s.m.Remove(r.Context(), owner, r.PathValue("name"), force); err != nil {
		writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// logs streams the console log as plain text, following it with ?follow=1.
// A failure before any output is a plain error response; one after it ends
// the stream.
func (s *Server) logs(w http.ResponseWriter, r *http.Request, uid int) {
	q := r.URL.Query()
	owner, _, err := resolveOwner(uid, q)
	if err != nil {
		writeError(w, r, err)
		return
	}
	follow, err := boolQuery(q, "follow")
	if err != nil {
		writeError(w, r, err)
		return
	}
	fw := newFlushWriter(w)
	err = s.m.Logs(r.Context(), owner, r.PathValue("name"), follow, fw)
	if fw.started {
		return
	}
	if err != nil {
		writeError(w, r, err)
		return
	}
	fw.start()
}

// sshKey answers with the owner's ssh keypair.
func (s *Server) sshKey(w http.ResponseWriter, r *http.Request, uid int) {
	owner, _, err := resolveOwner(uid, r.URL.Query())
	if err != nil {
		writeError(w, r, err)
		return
	}
	key, err := s.m.SSHKey(r.Context(), owner)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, key)
}

// takeSnapshot copies the disks of the workspace an api.SnapshotRequest in
// the JSON body names to a snapshot under its label, and answers with the
// snapshot.
func (s *Server) takeSnapshot(w http.ResponseWriter, r *http.Request, uid int) {
	owner, _, err := resolveOwner(uid, r.URL.Query())
	if err != nil {
		writeError(w, r, err)
		return
	}
	var req api.SnapshotRequest
	if err := readRequest(r.Body, "snapshot request", &req); err != nil {
		writeError(w, r, err)
		return
	}
	sn, err := s.m.TakeSnapshot(r.Context(), owner, req.Workspace, req.Label)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, sn)
}

// listSnapshots answers with the snapshots the caller may see, decided as
// list decides whose workspaces.
func (s *Server) listSnapshots(w http.ResponseWriter, r *http.Request, uid int) {
	owner, all, err := resolveOwner(uid, r.URL.Query())
	if err != nil {
		writeError(w, r, err)
		return
	}
	out, err := s.m.ListSnapshots(r.Context(), owner, all)
	if err != nil {
		writeError(w, r, err)
		return
	}
	if out == nil {
		out = []api.Snapshot{}
	}
	writeJSON(w, http.StatusOK, out)
}

// removeSnapshot deletes the snapshot label and answers 204 with no body.
func (s *Server) removeSnapshot(w http.ResponseWriter, r *http.Request, uid int) {
	owner, _, err := resolveOwner(uid, r.URL.Query())
	if err != nil {
		writeError(w, r, err)
		return
	}
	if err := s.m.RemoveSnapshot(r.Context(), owner, r.PathValue("label")); err != nil {
		writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// clone makes the stopped workspace an api.CloneRequest in the JSON body
// names from the snapshot label, and answers with the workspace.
func (s *Server) clone(w http.ResponseWriter, r *http.Request, uid int) {
	owner, _, err := resolveOwner(uid, r.URL.Query())
	if err != nil {
		writeError(w, r, err)
		return
	}
	var req api.CloneRequest
	if err := readRequest(r.Body, "clone request", &req); err != nil {
		writeError(w, r, err)
		return
	}
	ws, err := s.m.Clone(r.Context(), owner, r.PathValue("label"), req.Name)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, ws)
}

// restore replaces the disks of the stopped workspace name with those of the
// snapshot an api.RestoreRequest in the JSON body names, and answers with
// the workspace.
func (s *Server) restore(w http.ResponseWriter, r *http.Request, uid int) {
	owner, _, err := resolveOwner(uid, r.URL.Query())
	if err != nil {
		writeError(w, r, err)
		return
	}
	var req api.RestoreRequest
	if err := readRequest(r.Body, "restore request", &req); err != nil {
		writeError(w, r, err)
		return
	}
	ws, err := s.m.Restore(r.Context(), owner, r.PathValue("name"), req.Label)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, ws)
}

// resolveOwner returns whose workspaces a request from uid acts on, and for
// a listing whether it covers every owner. A non-root caller acts for itself
// and may not pass ?owner (403). Root acts for ?owner=<uid> when given (400
// if it is not a uid), else for uid 0, and lists every owner.
func resolveOwner(uid int, q url.Values) (owner int, all bool, err error) {
	if !q.Has("owner") {
		return uid, uid == 0, nil
	}
	if uid != 0 {
		return 0, false, fmt.Errorf("%w: only root may pass owner", errForbidden)
	}
	v := q.Get("owner")
	owner, err = strconv.Atoi(v)
	if err != nil || owner < 0 {
		return 0, false, fmt.Errorf("%w: owner: want a uid, got %q", errBadRequest, v)
	}
	return owner, false, nil
}

// boolQuery parses the query value key: "1" or "true" is true; absent, "0"
// or "false" is false; anything else is a bad request.
func boolQuery(q url.Values, key string) (bool, error) {
	switch v := q.Get(key); v {
	case "", "0", "false":
		return false, nil
	case "1", "true":
		return true, nil
	default:
		return false, fmt.Errorf("%w: %s: want 1 or true, got %q", errBadRequest, key, v)
	}
}

// statusOf returns the HTTP status for err.
func statusOf(err error) int {
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		return http.StatusRequestEntityTooLarge
	case errors.Is(err, errForbidden), errors.Is(err, manager.ErrQuota):
		return http.StatusForbidden
	case errors.Is(err, errBadRequest), errors.Is(err, errSpecTooLarge), errors.Is(err, manager.ErrInvalid),
		errors.Is(err, manager.ErrPort):
		return http.StatusBadRequest
	case errors.Is(err, store.ErrNotFound), errors.Is(err, store.ErrSnapshotNotFound):
		return http.StatusNotFound
	case errors.Is(err, store.ErrExists), errors.Is(err, store.ErrSnapshotExists), errors.Is(err, store.ErrNoIndex),
		errors.Is(err, manager.ErrState), errors.Is(err, manager.ErrBusy):
		return http.StatusConflict
	case errors.Is(err, manager.ErrGuest), errors.Is(err, manager.ErrHook):
		return http.StatusBadGateway
	default:
		return http.StatusInternalServerError
	}
}

// failure returns the status and message that report err from r: a
// cancellation by the daemon's shutdown is 503 "daemon shutting down", an
// oversized body 413 "request body too large", anything else statusOf and
// its own message.
func failure(r *http.Request, err error) (int, string) {
	if errors.Is(err, context.Canceled) {
		if d, ok := r.Context().Value(daemonCtxKey{}).(context.Context); ok && d.Err() != nil {
			return http.StatusServiceUnavailable, "daemon shutting down"
		}
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return http.StatusRequestEntityTooLarge, "request body too large"
	}
	return statusOf(err), err.Error()
}

// writeError answers r with err as an api.ErrorResponse.
func writeError(w http.ResponseWriter, r *http.Request, err error) {
	status, msg := failure(r, err)
	writeJSON(w, status, api.ErrorResponse{Error: msg})
}

// writeJSON answers with status and v as JSON.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
