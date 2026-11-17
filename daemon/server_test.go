package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kenaucly/hvm/agent/wire"
	"github.com/kenaucly/hvm/api"
	"github.com/kenaucly/hvm/manager"
	"github.com/kenaucly/hvm/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeManager is a Manager whose methods call the matching func field; a nil
// field fails the test.
type fakeManager struct {
	t      testing.TB
	create func(owner int, cs api.CreateSpec, ctxTar []byte, log io.Writer) (api.Workspace, error)
	// createCtx, when set, replaces create and sees the request context and
	// the unread context part.
	createCtx func(ctx context.Context, owner int, ctxTar io.Reader, log io.Writer) (api.Workspace, error)
	get       func(owner int, name string) (api.Workspace, error)
	inspect   func(owner int, name string) (api.Workspace, error)
	list      func(owner int, all bool) ([]api.Workspace, error)
	start     func(owner int, name string, log io.Writer) (api.Workspace, error)
	suspend   func(owner int, name string) (api.Workspace, error)
	reclaim   func(owner int, name string) (api.Reclaim, error)
	stop      func(owner int, name string, grace time.Duration) (api.Workspace, error)
	remove    func(owner int, name string, force bool) error
	logs      func(owner int, name string, follow bool, w io.Writer) error
	exec      func(owner int, name string, req wire.ExecRequest) (io.ReadWriteCloser, error)
	connect   func(owner int, name string, port int) (io.ReadWriteCloser, error)
	sshKey    func(owner int) (api.SSHKey, error)
	rebuild   func(owner int, name string, cs api.CreateSpec, ctxTar []byte, log io.Writer, dropData bool) (api.Workspace, error)
	resize    func(owner int, name string, cs api.CreateSpec) (api.Workspace, error)
	plan      func(owner int, name string, req api.PlanRequest) (api.Plan, error)
	secrets   func(owner int, name string, list []api.Secret, log io.Writer) (api.Workspace, bool, error)
	takeSnap  func(owner int, name, label string) (api.Snapshot, error)
	listSnaps func(owner int, all bool) ([]api.Snapshot, error)
	rmSnap    func(owner int, label string) error
	clone     func(owner int, label, name string) (api.Workspace, error)
	restore   func(owner int, name, label string) (api.Workspace, error)
}

func (f *fakeManager) unexpected(method string) {
	f.t.Fatalf("unexpected call to %s", method)
}

func (f *fakeManager) Create(ctx context.Context, owner int, cs api.CreateSpec, r io.Reader, log io.Writer) (api.Workspace, error) {
	if f.createCtx != nil {
		return f.createCtx(ctx, owner, r, log)
	}
	b, err := io.ReadAll(r)
	if err != nil {
		return api.Workspace{}, err
	}
	if f.create == nil {
		f.unexpected("Create")
	}
	return f.create(owner, cs, b, log)
}

func (f *fakeManager) Get(_ context.Context, owner int, name string) (api.Workspace, error) {
	if f.get == nil {
		f.unexpected("Get")
	}
	return f.get(owner, name)
}

func (f *fakeManager) Inspect(_ context.Context, owner int, name string) (api.Workspace, error) {
	if f.inspect == nil {
		f.unexpected("Inspect")
	}
	return f.inspect(owner, name)
}

func (f *fakeManager) List(_ context.Context, owner int, all bool) ([]api.Workspace, error) {
	if f.list == nil {
		f.unexpected("List")
	}
	return f.list(owner, all)
}

func (f *fakeManager) Start(_ context.Context, owner int, name string, log io.Writer) (api.Workspace, error) {
	if f.start == nil {
		f.unexpected("Start")
	}
	return f.start(owner, name, log)
}

func (f *fakeManager) Suspend(_ context.Context, owner int, name string) (api.Workspace, error) {
	if f.suspend == nil {
		f.unexpected("Suspend")
	}
	return f.suspend(owner, name)
}

func (f *fakeManager) Reclaim(_ context.Context, owner int, name string) (api.Reclaim, error) {
	if f.reclaim == nil {
		f.unexpected("Reclaim")
	}
	return f.reclaim(owner, name)
}

func (f *fakeManager) Stop(_ context.Context, owner int, name string, grace time.Duration) (api.Workspace, error) {
	if f.stop == nil {
		f.unexpected("Stop")
	}
	return f.stop(owner, name, grace)
}

func (f *fakeManager) Remove(_ context.Context, owner int, name string, force bool) error {
	if f.remove == nil {
		f.unexpected("Remove")
	}
	return f.remove(owner, name, force)
}

func (f *fakeManager) Logs(_ context.Context, owner int, name string, follow bool, w io.Writer) error {
	if f.logs == nil {
		f.unexpected("Logs")
	}
	return f.logs(owner, name, follow, w)
}

func (f *fakeManager) Exec(_ context.Context, owner int, name string, req wire.ExecRequest) (io.ReadWriteCloser, error) {
	if f.exec == nil {
		f.unexpected("Exec")
	}
	return f.exec(owner, name, req)
}

func (f *fakeManager) Connect(_ context.Context, owner int, name string, port int) (io.ReadWriteCloser, error) {
	if f.connect == nil {
		f.unexpected("Connect")
	}
	return f.connect(owner, name, port)
}

func (f *fakeManager) SSHKey(_ context.Context, owner int) (api.SSHKey, error) {
	if f.sshKey == nil {
		f.unexpected("SSHKey")
	}
	return f.sshKey(owner)
}

func (f *fakeManager) Rebuild(_ context.Context, owner int, name string, cs api.CreateSpec, r io.Reader, log io.Writer, dropData bool) (api.Workspace, error) {
	b, err := io.ReadAll(r)
	if err != nil {
		return api.Workspace{}, err
	}
	if f.rebuild == nil {
		f.unexpected("Rebuild")
	}
	return f.rebuild(owner, name, cs, b, log, dropData)
}

func (f *fakeManager) Resize(_ context.Context, owner int, name string, cs api.CreateSpec) (api.Workspace, error) {
	if f.resize == nil {
		f.unexpected("Resize")
	}
	return f.resize(owner, name, cs)
}

func (f *fakeManager) Plan(_ context.Context, owner int, name string, req api.PlanRequest) (api.Plan, error) {
	if f.plan == nil {
		f.unexpected("Plan")
	}
	return f.plan(owner, name, req)
}

func (f *fakeManager) SetSecrets(_ context.Context, owner int, name string, list []api.Secret, log io.Writer) (api.Workspace, bool, error) {
	if f.secrets == nil {
		f.unexpected("SetSecrets")
	}
	return f.secrets(owner, name, list, log)
}

func (f *fakeManager) TakeSnapshot(_ context.Context, owner int, name, label string) (api.Snapshot, error) {
	if f.takeSnap == nil {
		f.unexpected("TakeSnapshot")
	}
	return f.takeSnap(owner, name, label)
}

func (f *fakeManager) ListSnapshots(_ context.Context, owner int, all bool) ([]api.Snapshot, error) {
	if f.listSnaps == nil {
		f.unexpected("ListSnapshots")
	}
	return f.listSnaps(owner, all)
}

func (f *fakeManager) RemoveSnapshot(_ context.Context, owner int, label string) error {
	if f.rmSnap == nil {
		f.unexpected("RemoveSnapshot")
	}
	return f.rmSnap(owner, label)
}

func (f *fakeManager) Clone(_ context.Context, owner int, label, name string) (api.Workspace, error) {
	if f.clone == nil {
		f.unexpected("Clone")
	}
	return f.clone(owner, label, name)
}

func (f *fakeManager) Restore(_ context.Context, owner int, name, label string) (api.Workspace, error) {
	if f.restore == nil {
		f.unexpected("Restore")
	}
	return f.restore(owner, name, label)
}

// *manager.Manager is the Manager hvmd serves.
var _ Manager = (*manager.Manager)(nil)

var testVersion = api.VersionInfo{HVMD: "test", Firecracker: "Firecracker v1.17.0", Kernel: "/opt/hvm/vmlinux"}

// serve starts the daemon over fm on a Unix socket under t.TempDir() and
// returns a client dialing it; cleanup stops the daemon and checks that Serve
// returned nil.
func serve(t *testing.T, fm *fakeManager) *http.Client {
	return serveConfig(t, fm, Config{Version: testVersion})
}

func serveConfig(t *testing.T, fm *fakeManager, cfg Config) *http.Client {
	c, _ := serveCancel(t, fm, cfg)
	return c
}

// serveCancel is serveConfig that also returns a func that cancels the
// daemon's context and returns Serve's result.
func serveCancel(t *testing.T, fm *fakeManager, cfg Config) (*http.Client, func() error) {
	t.Helper()
	fm.t = t
	path := filepath.Join(t.TempDir(), "hvmd.sock")
	ln, err := Listen(path)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- New(fm, cfg).Serve(ctx, ln) }()
	var once sync.Once
	var serveErr error
	stop := func() error {
		cancel()
		once.Do(func() {
			select {
			case serveErr = <-done:
			case <-time.After(15 * time.Second):
				serveErr = errors.New("Serve did not return")
			}
		})
		return serveErr
	}
	t.Cleanup(func() { assert.NoError(t, stop()) })
	c := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		},
	}}
	t.Cleanup(c.CloseIdleConnections)
	return c, stop
}

// serveRaw is serveCancel for tests that speak to the socket themselves; it
// returns the socket path.
func serveRaw(t *testing.T, cfg Config) (string, func() error) {
	t.Helper()
	fm := &fakeManager{t: t}
	path := filepath.Join(t.TempDir(), "hvmd.sock")
	ln, err := Listen(path)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- New(fm, cfg).Serve(ctx, ln) }()
	stop := func() error {
		cancel()
		select {
		case err := <-done:
			return err
		case <-time.After(15 * time.Second):
			return errors.New("Serve did not return")
		}
	}
	t.Cleanup(func() { assert.NoError(t, stop()) })
	return path, stop
}

// multipartBody builds a create request body from parts given as form name
// and content.
func multipartBody(t *testing.T, parts ...[2]string) (*bytes.Buffer, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for _, p := range parts {
		ct := "application/json"
		if p[0] == "context" {
			ct = "application/x-tar"
		}
		h := textproto.MIMEHeader{}
		h.Set("Content-Disposition", fmt.Sprintf(`form-data; name=%q`, p[0]))
		h.Set("Content-Type", ct)
		w, err := mw.CreatePart(h)
		require.NoError(t, err)
		_, err = io.WriteString(w, p[1])
		require.NoError(t, err)
	}
	require.NoError(t, mw.Close())
	return &buf, mw.FormDataContentType()
}

// postCreate posts spec and the build context to the create route.
func postCreate(t *testing.T, c *http.Client, spec api.CreateSpec, contextBytes string) *http.Response {
	t.Helper()
	return postBuild(t, c, "http://hvmd/v1/workspaces", spec, contextBytes)
}

// postBuild posts spec and the build context as a multipart body to url.
func postBuild(t *testing.T, c *http.Client, url string, spec api.CreateSpec, contextBytes string) *http.Response {
	t.Helper()
	js, err := json.Marshal(spec)
	require.NoError(t, err)
	body, ct := multipartBody(t, [2]string{"spec", string(js)}, [2]string{"context", contextBytes})
	resp, err := c.Post(url, ct, body)
	require.NoError(t, err)
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func decodeError(t *testing.T, resp *http.Response) string {
	t.Helper()
	assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))
	var e api.ErrorResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&e))
	return e.Error
}

func TestVersion(t *testing.T) {
	c := serve(t, &fakeManager{})
	resp, err := c.Get("http://hvmd/v1/version")
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, 200, resp.StatusCode)
	assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))
	var v api.VersionInfo
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&v))
	assert.Equal(t, testVersion, v)
}

func TestPeerUIDReachesManager(t *testing.T) {
	var gotOwner, gotName = -1, ""
	var owners []int
	c := serve(t, &fakeManager{
		get: func(owner int, name string) (api.Workspace, error) {
			gotOwner, gotName = owner, name
			return api.Workspace{Name: name}, nil
		},
		takeSnap: func(owner int, _, _ string) (api.Snapshot, error) {
			owners = append(owners, owner)
			return api.Snapshot{}, nil
		},
		listSnaps: func(owner int, _ bool) ([]api.Snapshot, error) {
			owners = append(owners, owner)
			return nil, nil
		},
		rmSnap: func(owner int, _ string) error {
			owners = append(owners, owner)
			return nil
		},
		clone: func(owner int, _, _ string) (api.Workspace, error) {
			owners = append(owners, owner)
			return api.Workspace{}, nil
		},
		restore: func(owner int, _, _ string) (api.Workspace, error) {
			owners = append(owners, owner)
			return api.Workspace{}, nil
		},
	})
	resp, err := c.Get("http://hvmd/v1/workspaces/demo")
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, 200, resp.StatusCode)
	assert.Equal(t, os.Getuid(), gotOwner) // root resolves to 0, which is also Getuid()
	assert.Equal(t, "demo", gotName)
	var w api.Workspace
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&w))
	assert.Equal(t, "demo", w.Name)

	for _, r := range []struct{ method, path, body string }{
		{http.MethodPost, "/v1/snapshots", `{"workspace":"demo","label":"clean"}`},
		{http.MethodGet, "/v1/snapshots", ""},
		{http.MethodDelete, "/v1/snapshots/clean", ""},
		{http.MethodPost, "/v1/snapshots/clean/clone", `{"name":"demo2"}`},
		{http.MethodPost, "/v1/workspaces/demo/restore", `{"label":"clean"}`},
	} {
		resp := request(t, c, r.method, r.path, r.body)
		assert.Less(t, resp.StatusCode, 300, r.method+" "+r.path)
	}
	uid := os.Getuid()
	assert.Equal(t, []int{uid, uid, uid, uid, uid}, owners)
}

// GET of one workspace reaches Inspect with ?memory=1 and Get without it,
// and a memory value that is no boolean is a bad request.
func TestGetWorkspaceMemoryQuery(t *testing.T) {
	var calls []string
	c := serve(t, &fakeManager{
		get: func(_ int, name string) (api.Workspace, error) {
			calls = append(calls, "Get "+name)
			return api.Workspace{Name: name}, nil
		},
		inspect: func(_ int, name string) (api.Workspace, error) {
			calls = append(calls, "Inspect "+name)
			return api.Workspace{Name: name, Memory: &api.Memory{HostMiB: 5}}, nil
		},
	})
	resp := request(t, c, http.MethodGet, "/v1/workspaces/demo?memory=1", "")
	require.Equal(t, 200, resp.StatusCode)
	var w api.Workspace
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&w))
	assert.Equal(t, &api.Memory{HostMiB: 5}, w.Memory)
	resp = request(t, c, http.MethodGet, "/v1/workspaces/demo", "")
	require.Equal(t, 200, resp.StatusCode)
	resp = request(t, c, http.MethodGet, "/v1/workspaces/demo?memory=x", "")
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.Equal(t, []string{"Inspect demo", "Get demo"}, calls)
}

// request sends body, as JSON unless it is empty, to path with method and
// returns the response, which the test's cleanup closes.
func request(t *testing.T, c *http.Client, method, path, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, "http://hvmd"+path, strings.NewReader(body))
	require.NoError(t, err)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func TestMissingPeerCredIsForbidden(t *testing.T) {
	s := New(&fakeManager{t: t}, Config{Version: testVersion})
	for _, r := range []*http.Request{
		httptest.NewRequest(http.MethodGet, "/v1/version", nil),
		httptest.NewRequest(http.MethodGet, "/v1/workspaces", nil),
		httptest.NewRequest(http.MethodPost, "/v1/workspaces", nil),
		httptest.NewRequest(http.MethodGet, "/v1/workspaces/demo", nil),
		httptest.NewRequest(http.MethodPost, "/v1/workspaces/demo/start", nil),
		httptest.NewRequest(http.MethodPost, "/v1/workspaces/demo/suspend", nil),
		httptest.NewRequest(http.MethodPost, "/v1/workspaces/demo/reclaim", nil),
		httptest.NewRequest(http.MethodPost, "/v1/workspaces/demo/stop", nil),
		httptest.NewRequest(http.MethodDelete, "/v1/workspaces/demo", nil),
		httptest.NewRequest(http.MethodGet, "/v1/workspaces/demo/logs", nil),
		httptest.NewRequest(http.MethodPost, "/v1/workspaces/demo/exec", nil),
		httptest.NewRequest(http.MethodPost, "/v1/workspaces/demo/restore", nil),
		httptest.NewRequest(http.MethodPost, "/v1/snapshots", nil),
		httptest.NewRequest(http.MethodGet, "/v1/snapshots", nil),
		httptest.NewRequest(http.MethodDelete, "/v1/snapshots/clean", nil),
		httptest.NewRequest(http.MethodPost, "/v1/snapshots/clean/clone", nil),
	} {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, r)
		assert.Equal(t, 403, rec.Code, r.Method+" "+r.URL.Path)
		assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
		assert.JSONEq(t, `{"error":"peer credentials unavailable"}`, rec.Body.String())
	}
}

func TestOwnerQueryAsRootAndNonRoot(t *testing.T) {
	var gotOwner int
	var gotAll bool
	c := serve(t, &fakeManager{list: func(owner int, all bool) ([]api.Workspace, error) {
		gotOwner, gotAll = owner, all
		return nil, nil
	}})
	resp, err := c.Get("http://hvmd/v1/workspaces?owner=1000")
	require.NoError(t, err)
	resp.Body.Close()
	if os.Getuid() == 0 {
		assert.Equal(t, 200, resp.StatusCode)
		assert.Equal(t, 1000, gotOwner)
		assert.False(t, gotAll)
		resp, err = c.Get("http://hvmd/v1/workspaces")
		require.NoError(t, err)
		defer resp.Body.Close()
		assert.Equal(t, 200, resp.StatusCode)
		assert.True(t, gotAll)
		body, _ := io.ReadAll(resp.Body)
		assert.Equal(t, "[]", strings.TrimSpace(string(body)))
	} else {
		assert.Equal(t, 403, resp.StatusCode)
	}
}

func TestBadOwnerQueryIsRejected(t *testing.T) {
	c := serve(t, &fakeManager{})
	resp, err := c.Post("http://hvmd/v1/workspaces/demo/start?owner=bob", "", nil)
	require.NoError(t, err)
	defer resp.Body.Close()
	if os.Getuid() == 0 {
		assert.Equal(t, 400, resp.StatusCode)
	} else {
		assert.Equal(t, 403, resp.StatusCode)
	}
	decodeError(t, resp)
}

func TestErrorMapping(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
	}{
		{fmt.Errorf("%w: workspace is running", manager.ErrState), 409},
		{fmt.Errorf("%w; workspace is running", &manager.HookError{Hook: "on_start", Index: 1, Count: 1, Code: 1}), 502},
	} {
		c := serve(t, &fakeManager{start: func(int, string, io.Writer) (api.Workspace, error) {
			return api.Workspace{}, tc.err
		}})
		resp, err := c.Post("http://hvmd/v1/workspaces/demo/start", "", nil)
		require.NoError(t, err)
		defer resp.Body.Close()
		assert.Equal(t, tc.status, resp.StatusCode, tc.err)
		assert.Equal(t, tc.err.Error(), decodeError(t, resp))
	}
}

func TestQuotaIsForbidden(t *testing.T) {
	c := serve(t, &fakeManager{start: func(int, string, io.Writer) (api.Workspace, error) {
		return api.Workspace{}, fmt.Errorf("%w: vcpus: 4 in use, 2 requested, limit 4", manager.ErrQuota)
	}})
	resp, err := c.Post("http://hvmd/v1/workspaces/demo/start", "", nil)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, 403, resp.StatusCode)
	assert.Equal(t, "quota exceeded: vcpus: 4 in use, 2 requested, limit 4", decodeError(t, resp))
}

func TestSuspendAnswersTheWorkspace(t *testing.T) {
	c := serve(t, &fakeManager{suspend: func(owner int, name string) (api.Workspace, error) {
		assert.Equal(t, os.Getuid(), owner)
		assert.Equal(t, "demo", name)
		return api.Workspace{Name: "demo", State: "suspended"}, nil
	}})
	resp, err := c.Post("http://hvmd/v1/workspaces/demo/suspend", "", nil)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, 200, resp.StatusCode)
	assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))
	var ws api.Workspace
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&ws))
	assert.Equal(t, api.Workspace{Name: "demo", State: "suspended"}, ws)
}

func TestSuspendErrorMapping(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
	}{
		{fmt.Errorf("%w: workspace is stopped", manager.ErrState), 409},
		{fmt.Errorf("%w: snapshot: 8 GiB in use, 4 GiB requested, limit 8 GiB", manager.ErrQuota), 403},
		{fmt.Errorf("%w: demo", manager.ErrBusy), 409},
		{store.ErrNotFound, 404},
	} {
		t.Run(fmt.Sprint(tc.status), func(t *testing.T) {
			c := serve(t, &fakeManager{suspend: func(int, string) (api.Workspace, error) {
				return api.Workspace{}, tc.err
			}})
			resp, err := c.Post("http://hvmd/v1/workspaces/demo/suspend", "", nil)
			require.NoError(t, err)
			defer resp.Body.Close()
			assert.Equal(t, tc.status, resp.StatusCode, tc.err)
			assert.Equal(t, tc.err.Error(), decodeError(t, resp))
		})
	}
}

// POST reclaim reaches Reclaim with the caller's uid and the name, and
// answers the api.Reclaim.
func TestReclaimAnswersTheResult(t *testing.T) {
	var gotOwner int
	var gotName string
	c := serve(t, &fakeManager{reclaim: func(owner int, name string) (api.Reclaim, error) {
		gotOwner, gotName = owner, name
		return api.Reclaim{Name: "demo", FreedMiB: 7, Reclaimed: true}, nil
	}})
	resp, err := c.Post("http://hvmd/v1/workspaces/demo/reclaim", "", nil)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, 200, resp.StatusCode)
	assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.JSONEq(t, `{"name":"demo","freed_mib":7,"reclaimed":true}`, string(body))
	assert.Equal(t, os.Getuid(), gotOwner)
	assert.Equal(t, "demo", gotName)
}

// A state error from Reclaim answers 409 with its text.
func TestReclaimStateErrorIsConflict(t *testing.T) {
	want := fmt.Errorf("%w: workspace is stopped", manager.ErrState)
	c := serve(t, &fakeManager{reclaim: func(int, string) (api.Reclaim, error) {
		return api.Reclaim{}, want
	}})
	resp, err := c.Post("http://hvmd/v1/workspaces/demo/reclaim", "", nil)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, 409, resp.StatusCode)
	assert.Equal(t, want.Error(), decodeError(t, resp))
}

// ?owner= on reclaim reaches Reclaim for root and answers 403 for any other
// caller, without calling the manager.
func TestReclaimOwnerQuery(t *testing.T) {
	gotOwner := -1
	c := serve(t, &fakeManager{reclaim: func(owner int, name string) (api.Reclaim, error) {
		gotOwner = owner
		return api.Reclaim{Name: name}, nil
	}})
	resp, err := c.Post("http://hvmd/v1/workspaces/demo/reclaim?owner=1001", "", nil)
	require.NoError(t, err)
	defer resp.Body.Close()
	if os.Getuid() == 0 {
		assert.Equal(t, 200, resp.StatusCode)
		assert.Equal(t, 1001, gotOwner)
	} else {
		assert.Equal(t, 403, resp.StatusCode)
		assert.Equal(t, -1, gotOwner, "the manager is not called")
	}
}

func TestSilentConnectionIsClosedAfterReadHeaderTimeout(t *testing.T) {
	path, _ := serveRaw(t, Config{Version: testVersion, ReadHeaderTimeout: 200 * time.Millisecond})
	conn, err := net.Dial("unix", path)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, err = conn.Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF, "the daemon closes a connection that sends no request")
}

func TestIdleConnectionIsClosedAfterIdleTimeout(t *testing.T) {
	path, _ := serveRaw(t, Config{Version: testVersion, IdleTimeout: 200 * time.Millisecond})
	conn, err := net.Dial("unix", path)
	require.NoError(t, err)
	defer conn.Close()
	_, err = io.WriteString(conn, "GET /v1/version HTTP/1.1\r\nHost: hvmd\r\n\r\n")
	require.NoError(t, err)
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	buf, err := io.ReadAll(conn) // the response, then EOF once the connection has idled out
	require.NoError(t, err)
	assert.Contains(t, string(buf), "HTTP/1.1 200")
}

func TestStopGraceAndDeleteForce(t *testing.T) {
	var gotGrace time.Duration
	var gotForce bool
	c := serve(t, &fakeManager{
		stop: func(_ int, _ string, g time.Duration) (api.Workspace, error) {
			gotGrace = g
			return api.Workspace{State: "stopped"}, nil
		},
		remove: func(_ int, _ string, force bool) error { gotForce = force; return nil },
	})
	resp, err := c.Post("http://hvmd/v1/workspaces/demo/stop?grace=3s", "", nil)
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, 200, resp.StatusCode)
	assert.Equal(t, 3*time.Second, gotGrace)
	resp, err = c.Post("http://hvmd/v1/workspaces/demo/stop?grace=soon", "", nil)
	require.NoError(t, err)
	assert.Equal(t, 400, resp.StatusCode)
	decodeError(t, resp)
	resp.Body.Close()
	req, _ := http.NewRequest(http.MethodDelete, "http://hvmd/v1/workspaces/demo?force=1", nil)
	resp, err = c.Do(req)
	require.NoError(t, err)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	assert.Equal(t, 204, resp.StatusCode)
	assert.Empty(t, body)
	assert.True(t, gotForce)
	req, _ = http.NewRequest(http.MethodDelete, "http://hvmd/v1/workspaces/demo", nil)
	resp, err = c.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, 204, resp.StatusCode)
	assert.False(t, gotForce)
	req, _ = http.NewRequest(http.MethodDelete, "http://hvmd/v1/workspaces/demo?force=yes", nil)
	resp, err = c.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, 400, resp.StatusCode)
}

func TestCreateStreamsNDJSON(t *testing.T) {
	c := serve(t, &fakeManager{create: func(owner int, cs api.CreateSpec, ctxTar []byte, log io.Writer) (api.Workspace, error) {
		assert.Equal(t, "demo", cs.Name)
		assert.Equal(t, "TARBYTES", string(ctxTar))
		io.WriteString(log, "step 1\nstep 2\n")
		return api.Workspace{Name: "demo", OwnerUID: owner}, nil
	}})
	resp := postCreate(t, c, api.CreateSpec{Name: "demo"}, "TARBYTES")
	assert.Equal(t, 200, resp.StatusCode)
	assert.Equal(t, "application/x-ndjson", resp.Header.Get("Content-Type"))
	body, _ := io.ReadAll(resp.Body)
	lines := strings.Split(strings.TrimSpace(string(body)), "\n")
	require.Len(t, lines, 3)
	assert.Equal(t, `{"log":"step 1"}`, lines[0])
	assert.Equal(t, `{"log":"step 2"}`, lines[1])
	var ev api.CreateEvent
	require.NoError(t, json.Unmarshal([]byte(lines[2]), &ev))
	require.NotNil(t, ev.Workspace)
	assert.Equal(t, "demo", ev.Workspace.Name)
	assert.Equal(t, os.Getuid(), ev.Workspace.OwnerUID)
}

func TestCreateEmitsPartialLastLine(t *testing.T) {
	c := serve(t, &fakeManager{create: func(_ int, _ api.CreateSpec, _ []byte, log io.Writer) (api.Workspace, error) {
		io.WriteString(log, "one\ntw")
		io.WriteString(log, "o\nthree")
		return api.Workspace{Name: "demo"}, nil
	}})
	resp := postCreate(t, c, api.CreateSpec{Name: "demo"}, "x")
	body, _ := io.ReadAll(resp.Body)
	lines := strings.Split(strings.TrimSpace(string(body)), "\n")
	require.Len(t, lines, 4)
	assert.Equal(t, `{"log":"one"}`, lines[0])
	assert.Equal(t, `{"log":"two"}`, lines[1])
	assert.Equal(t, `{"log":"three"}`, lines[2])
	assert.True(t, strings.HasPrefix(lines[3], `{"workspace":`))
}

func TestCreateWithoutLogIsOneWorkspaceLine(t *testing.T) {
	c := serve(t, &fakeManager{create: func(_ int, _ api.CreateSpec, _ []byte, _ io.Writer) (api.Workspace, error) {
		return api.Workspace{Name: "demo"}, nil
	}})
	resp := postCreate(t, c, api.CreateSpec{Name: "demo"}, "x")
	assert.Equal(t, 200, resp.StatusCode)
	assert.Equal(t, "application/x-ndjson", resp.Header.Get("Content-Type"))
	body, _ := io.ReadAll(resp.Body)
	lines := strings.Split(strings.TrimSpace(string(body)), "\n")
	require.Len(t, lines, 1)
	var ev api.CreateEvent
	require.NoError(t, json.Unmarshal([]byte(lines[0]), &ev))
	require.NotNil(t, ev.Workspace)
	assert.Equal(t, "demo", ev.Workspace.Name)
}

func TestCreateErrorAfterLogIsAnEventLine(t *testing.T) {
	c := serve(t, &fakeManager{create: func(_ int, _ api.CreateSpec, _ []byte, log io.Writer) (api.Workspace, error) {
		io.WriteString(log, "building\n")
		return api.Workspace{}, errors.New("build user image: exit status 1")
	}})
	resp := postCreate(t, c, api.CreateSpec{Name: "demo"}, "x")
	assert.Equal(t, 200, resp.StatusCode)
	body, _ := io.ReadAll(resp.Body)
	assert.True(t, strings.HasSuffix(strings.TrimSpace(string(body)), `{"error":"build user image: exit status 1"}`), string(body))
}

func TestCreateErrorBeforeLogIsAStatus(t *testing.T) {
	c := serve(t, &fakeManager{create: func(_ int, _ api.CreateSpec, _ []byte, _ io.Writer) (api.Workspace, error) {
		return api.Workspace{}, store.ErrExists
	}})
	resp := postCreate(t, c, api.CreateSpec{Name: "demo"}, "x")
	assert.Equal(t, 409, resp.StatusCode)
	assert.Equal(t, "workspace already exists", decodeError(t, resp))
}

func TestCreateRejectsMissingParts(t *testing.T) {
	c := serve(t, &fakeManager{})
	post := func(body io.Reader, ct string) *http.Response {
		resp, err := c.Post("http://hvmd/v1/workspaces", ct, body)
		require.NoError(t, err)
		t.Cleanup(func() { resp.Body.Close() })
		return resp
	}

	body, ct := multipartBody(t, [2]string{"context", "x"})
	resp := post(body, ct)
	assert.Equal(t, 400, resp.StatusCode)
	decodeError(t, resp)

	body, ct = multipartBody(t, [2]string{"spec", `{"name":"demo"}`})
	resp = post(body, ct)
	assert.Equal(t, 400, resp.StatusCode)
	decodeError(t, resp)

	body, ct = multipartBody(t, [2]string{"spec", `{"name":`}, [2]string{"context", "x"})
	resp = post(body, ct)
	assert.Equal(t, 400, resp.StatusCode)
	decodeError(t, resp)

	body, ct = multipartBody(t, [2]string{"spec", `{"name":"demo"}`}, [2]string{"other", "x"})
	resp = post(body, ct)
	assert.Equal(t, 400, resp.StatusCode)
	decodeError(t, resp)

	resp = post(strings.NewReader(`{"name":"demo"}`), "application/json")
	assert.Equal(t, 400, resp.StatusCode)
	decodeError(t, resp)
}

func TestCreateBodyOverMaxBody(t *testing.T) {
	c := serveConfig(t, &fakeManager{create: func(_ int, _ api.CreateSpec, _ []byte, _ io.Writer) (api.Workspace, error) {
		return api.Workspace{Name: "demo"}, nil
	}}, Config{Version: testVersion, MaxBody: 64 << 10})

	resp := postCreate(t, c, api.CreateSpec{Name: "demo"}, strings.Repeat("x", 32<<10))
	assert.Equal(t, 200, resp.StatusCode)

	resp = postCreate(t, c, api.CreateSpec{Name: "demo"}, strings.Repeat("x", 128<<10))
	assert.Equal(t, 413, resp.StatusCode)
	assert.Equal(t, "request body too large", decodeError(t, resp))
}

func TestCreateSpecOverLimit(t *testing.T) {
	c := serve(t, &fakeManager{})
	// A valid JSON object one byte over maxSpec.
	pad := maxSpec + 1 - len(`{"name":"demo","dockerfile":""}`)
	spec := `{"name":"demo","dockerfile":"` + strings.Repeat("x", pad) + `"}`
	require.Equal(t, maxSpec+1, len(spec))
	body, ct := multipartBody(t, [2]string{"spec", spec}, [2]string{"context", "x"})
	resp, err := c.Post("http://hvmd/v1/workspaces", ct, body)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, 400, resp.StatusCode)
	assert.Equal(t, "spec too large", decodeError(t, resp))
}

func TestCreateSpecJustUnderLimit(t *testing.T) {
	var got api.CreateSpec
	c := serve(t, &fakeManager{create: func(_ int, cs api.CreateSpec, _ []byte, _ io.Writer) (api.Workspace, error) {
		got = cs
		return api.Workspace{Name: cs.Name}, nil
	}})
	pad := maxSpec - len(`{"name":"demo","dockerfile":""}`)
	spec := `{"name":"demo","dockerfile":"` + strings.Repeat("x", pad) + `"}`
	require.Equal(t, maxSpec, len(spec))
	body, ct := multipartBody(t, [2]string{"spec", spec}, [2]string{"context", "x"})
	resp, err := c.Post("http://hvmd/v1/workspaces", ct, body)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, 200, resp.StatusCode)
	assert.Equal(t, "demo", got.Name)
	assert.Len(t, got.Dockerfile, pad)
}

func TestLogsStream(t *testing.T) {
	var gotFollow bool
	c := serve(t, &fakeManager{logs: func(_ int, _ string, follow bool, w io.Writer) error {
		gotFollow = follow
		io.WriteString(w, "boot\n")
		return nil
	}})
	resp, err := c.Get("http://hvmd/v1/workspaces/demo/logs?follow=1")
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, 200, resp.StatusCode)
	assert.Equal(t, "text/plain; charset=utf-8", resp.Header.Get("Content-Type"))
	body, _ := io.ReadAll(resp.Body)
	assert.Equal(t, "boot\n", string(body))
	assert.True(t, gotFollow)
}

func TestLogsErrorBeforeOutputIsAStatus(t *testing.T) {
	c := serve(t, &fakeManager{logs: func(_ int, _ string, _ bool, _ io.Writer) error {
		return store.ErrNotFound
	}})
	resp, err := c.Get("http://hvmd/v1/workspaces/demo/logs")
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, 404, resp.StatusCode)
	assert.Equal(t, "workspace not found", decodeError(t, resp))
}

func TestLogsEmptyIsOK(t *testing.T) {
	c := serve(t, &fakeManager{logs: func(_ int, _ string, follow bool, _ io.Writer) error {
		assert.False(t, follow)
		return nil
	}})
	resp, err := c.Get("http://hvmd/v1/workspaces/demo/logs")
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, 200, resp.StatusCode)
	assert.Equal(t, "text/plain; charset=utf-8", resp.Header.Get("Content-Type"))
	body, _ := io.ReadAll(resp.Body)
	assert.Empty(t, body)
}

func TestShutdownCancelsInFlightCreate(t *testing.T) {
	started := make(chan struct{})
	c, stop := serveCancel(t, &fakeManager{createCtx: func(ctx context.Context, _ int, _ io.Reader, log io.Writer) (api.Workspace, error) {
		io.WriteString(log, "building\n")
		close(started)
		<-ctx.Done()
		return api.Workspace{}, ctx.Err()
	}}, Config{Version: testVersion})
	go func() {
		<-started
		time.Sleep(100 * time.Millisecond)
		_ = stop()
	}()
	resp := postCreate(t, c, api.CreateSpec{Name: "demo"}, "x")
	assert.Equal(t, 200, resp.StatusCode)
	body, _ := io.ReadAll(resp.Body)
	assert.True(t, strings.HasSuffix(strings.TrimSpace(string(body)), `{"error":"daemon shutting down"}`), string(body))
	begin := time.Now()
	assert.NoError(t, stop())
	assert.Less(t, time.Since(begin), 5*time.Second)
}

func TestShutdownBeforeLogIsUnavailable(t *testing.T) {
	started := make(chan struct{})
	c, stop := serveCancel(t, &fakeManager{createCtx: func(ctx context.Context, _ int, _ io.Reader, _ io.Writer) (api.Workspace, error) {
		close(started)
		<-ctx.Done()
		return api.Workspace{}, ctx.Err()
	}}, Config{Version: testVersion})
	go func() {
		<-started
		_ = stop()
	}()
	resp := postCreate(t, c, api.CreateSpec{Name: "demo"}, "x")
	assert.Equal(t, 503, resp.StatusCode)
	assert.Equal(t, "daemon shutting down", decodeError(t, resp))
}

func TestRebuildStreamsNDJSON(t *testing.T) {
	c := serve(t, &fakeManager{rebuild: func(owner int, name string, cs api.CreateSpec, ctxTar []byte, log io.Writer, dropData bool) (api.Workspace, error) {
		assert.Equal(t, "demo", name)
		assert.False(t, dropData)
		assert.Equal(t, "demo", cs.Name)
		assert.Equal(t, "TARBYTES", string(ctxTar))
		io.WriteString(log, "step 1\nstep 2\n")
		return api.Workspace{Name: "demo", OwnerUID: owner, DataGiB: 20}, nil
	}})
	resp := postBuild(t, c, "http://hvmd/v1/workspaces/demo/rebuild", api.CreateSpec{Name: "demo"}, "TARBYTES")
	assert.Equal(t, 200, resp.StatusCode)
	assert.Equal(t, "application/x-ndjson", resp.Header.Get("Content-Type"))
	body, _ := io.ReadAll(resp.Body)
	lines := strings.Split(strings.TrimSpace(string(body)), "\n")
	require.Len(t, lines, 3)
	assert.Equal(t, `{"log":"step 1"}`, lines[0])
	assert.Equal(t, `{"log":"step 2"}`, lines[1])
	var ev api.CreateEvent
	require.NoError(t, json.Unmarshal([]byte(lines[2]), &ev))
	require.NotNil(t, ev.Workspace)
	assert.Equal(t, "demo", ev.Workspace.Name)
	assert.Equal(t, os.Getuid(), ev.Workspace.OwnerUID)
	assert.Equal(t, 20, ev.Workspace.DataGiB)
}

func TestRebuildErrorBeforeLogIsAStatus(t *testing.T) {
	c := serve(t, &fakeManager{rebuild: func(int, string, api.CreateSpec, []byte, io.Writer, bool) (api.Workspace, error) {
		return api.Workspace{}, fmt.Errorf("%w: workspace is running", manager.ErrState)
	}})
	resp := postBuild(t, c, "http://hvmd/v1/workspaces/demo/rebuild", api.CreateSpec{Name: "demo"}, "x")
	assert.Equal(t, 409, resp.StatusCode)
	assert.Equal(t, "wrong workspace state: workspace is running", decodeError(t, resp))
}

func TestRebuildRejectsANonMultipartBody(t *testing.T) {
	c := serve(t, &fakeManager{})
	resp, err := c.Post("http://hvmd/v1/workspaces/demo/rebuild", "application/json", strings.NewReader("{}"))
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, 400, resp.StatusCode)
	assert.Equal(t, "bad request: want a multipart/form-data body: "+http.ErrNotMultipart.Error(), decodeError(t, resp))
}

func TestRebuildDropDataQuery(t *testing.T) {
	var got []bool
	c := serve(t, &fakeManager{rebuild: func(_ int, _ string, _ api.CreateSpec, _ []byte, _ io.Writer, dropData bool) (api.Workspace, error) {
		got = append(got, dropData)
		return api.Workspace{Name: "demo"}, nil
	}})
	resp := postBuild(t, c, "http://hvmd/v1/workspaces/demo/rebuild?drop_data=true", api.CreateSpec{Name: "demo"}, "x")
	assert.Equal(t, 200, resp.StatusCode)
	io.Copy(io.Discard, resp.Body)
	assert.Equal(t, []bool{true}, got, "the flag reaches the manager")
	resp = postBuild(t, c, "http://hvmd/v1/workspaces/demo/rebuild?drop_data=x", api.CreateSpec{Name: "demo"}, "x")
	assert.Equal(t, 400, resp.StatusCode)
	assert.Equal(t, `bad request: drop_data: want 1 or true, got "x"`, decodeError(t, resp))
	assert.Equal(t, []bool{true}, got, "a bad value never reaches the manager")
}

// postResize posts body as JSON to the resize route of demo.
func postResize(t *testing.T, c *http.Client, body string) *http.Response {
	t.Helper()
	resp, err := c.Post("http://hvmd/v1/workspaces/demo/resize", "application/json", strings.NewReader(body))
	require.NoError(t, err)
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func TestResizeAnswersTheWorkspace(t *testing.T) {
	c := serve(t, &fakeManager{resize: func(owner int, name string, cs api.CreateSpec) (api.Workspace, error) {
		assert.Equal(t, os.Getuid(), owner)
		assert.Equal(t, "demo", name)
		assert.Equal(t, 20, *cs.Resources.DiskGiB)
		require.NotNil(t, cs.Data)
		assert.Equal(t, 40, *cs.Data.SizeGiB)
		return api.Workspace{Name: "demo", DiskGiB: 20, DataGiB: 40}, nil
	}})
	js, err := json.Marshal(api.CreateSpec{
		Name:      "demo",
		Resources: api.Resources{DiskGiB: api.Int(20)},
		Data:      &api.DataSpec{Mount: "/data", SizeGiB: api.Int(40)},
	})
	require.NoError(t, err)
	resp := postResize(t, c, string(js))
	assert.Equal(t, 200, resp.StatusCode)
	assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))
	var ws api.Workspace
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&ws))
	assert.Equal(t, api.Workspace{Name: "demo", DiskGiB: 20, DataGiB: 40}, ws)
}

func TestResizeErrorMapping(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
	}{
		{fmt.Errorf("%w: data disk is 20 GiB; 10 GiB would shrink it", manager.ErrInvalid), 400},
		{store.ErrNotFound, 404},
		{fmt.Errorf("%w: workspace is running", manager.ErrState), 409},
	} {
		c := serve(t, &fakeManager{resize: func(int, string, api.CreateSpec) (api.Workspace, error) {
			return api.Workspace{}, tc.err
		}})
		resp := postResize(t, c, `{"name":"demo"}`)
		assert.Equal(t, tc.status, resp.StatusCode, tc.err)
		assert.Equal(t, tc.err.Error(), decodeError(t, resp))
	}
}

func TestResizeRejectsANonJSONBody(t *testing.T) {
	c := serve(t, &fakeManager{})
	resp := postResize(t, c, "not json")
	assert.Equal(t, 400, resp.StatusCode)
	assert.True(t, strings.HasPrefix(decodeError(t, resp), "bad request: "))
}

// postPlan posts body as JSON to the plan route of demo, with query
// appended to the URL.
func postPlan(t *testing.T, c *http.Client, query, body string) *http.Response {
	t.Helper()
	resp, err := c.Post("http://hvmd/v1/workspaces/demo/plan"+query, "application/json", strings.NewReader(body))
	require.NoError(t, err)
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func TestPlanRoute(t *testing.T) {
	want := api.Plan{Steps: []api.PlanStep{{Op: "secrets", Reason: "1 declared"}, {Op: "start"}}}
	var gotOwner int
	var got []api.PlanRequest
	c := serve(t, &fakeManager{plan: func(owner int, name string, req api.PlanRequest) (api.Plan, error) {
		gotOwner = owner
		assert.Equal(t, "demo", name)
		got = append(got, req)
		return want, nil
	}})
	js, err := json.Marshal(api.PlanRequest{
		Spec:          api.CreateSpec{Name: "demo", Secrets: []api.Secret{{Name: "TOKEN", Export: true, Value: []byte("t")}}},
		ContextDigest: "sha256:abc",
		NoStart:       true,
	})
	require.NoError(t, err)
	resp := postPlan(t, c, "", string(js))
	assert.Equal(t, 200, resp.StatusCode)
	assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))
	var plan api.Plan
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&plan))
	assert.Equal(t, want, plan)
	assert.Equal(t, os.Getuid(), gotOwner)
	require.Len(t, got, 1)
	assert.Equal(t, []api.Secret{{Name: "TOKEN", Export: true}}, got[0].Spec.Secrets, "the value never reaches the manager")
	assert.Equal(t, "sha256:abc", got[0].ContextDigest)
	assert.True(t, got[0].NoStart)

	resp = postPlan(t, c, "", "not json")
	assert.Equal(t, 400, resp.StatusCode)
	assert.True(t, strings.HasPrefix(decodeError(t, resp), "bad request: "))
	assert.Len(t, got, 1, "a malformed body never reaches the manager")

	resp = postPlan(t, c, "?owner=1000", `{"spec":{"name":"demo"}}`)
	if os.Getuid() == 0 {
		assert.Equal(t, 200, resp.StatusCode)
		assert.Equal(t, 1000, gotOwner)
	} else {
		assert.Equal(t, 403, resp.StatusCode)
	}
}

func TestPlanErrorMapping(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
	}{
		{fmt.Errorf("%w: data disk is 20 GiB; 10 GiB would shrink it", manager.ErrInvalid), 400},
		{fmt.Errorf("%w: workspace is starting", manager.ErrState), 409},
	} {
		c := serve(t, &fakeManager{plan: func(int, string, api.PlanRequest) (api.Plan, error) {
			return api.Plan{}, tc.err
		}})
		resp := postPlan(t, c, "", `{"spec":{"name":"demo"}}`)
		assert.Equal(t, tc.status, resp.StatusCode, tc.err)
		assert.Equal(t, tc.err.Error(), decodeError(t, resp))
	}
}

// putSecrets puts body as JSON to the secrets route of demo, with query
// appended to the URL.
func putSecrets(t *testing.T, c *http.Client, query, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPut, "http://hvmd/v1/workspaces/demo/secrets"+query, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func TestSetSecretsAnswersTheWorkspace(t *testing.T) {
	c := serve(t, &fakeManager{secrets: func(owner int, name string, list []api.Secret, _ io.Writer) (api.Workspace, bool, error) {
		assert.Equal(t, os.Getuid(), owner)
		assert.Equal(t, "demo", name)
		assert.Equal(t, []api.Secret{{Name: "TOKEN", Export: true, Value: []byte("t")}}, list)
		return api.Workspace{Name: "demo", Secrets: []api.SecretInfo{{Name: "TOKEN", Export: true}}}, false, nil
	}})
	resp := putSecrets(t, c, "", `{"secrets":[{"name":"TOKEN","export":true,"value":"dA=="}]}`)
	assert.Equal(t, 200, resp.StatusCode)
	assert.Equal(t, "application/x-ndjson", resp.Header.Get("Content-Type"))
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.NotContains(t, string(body), `"value"`)
	assert.NotContains(t, string(body), `"unchanged"`, "a changed set carries no mark")
	lines := strings.Split(strings.TrimSpace(string(body)), "\n")
	require.Len(t, lines, 1)
	var ev api.CreateEvent
	require.NoError(t, json.Unmarshal([]byte(lines[0]), &ev))
	require.NotNil(t, ev.Workspace)
	assert.Equal(t, api.Workspace{Name: "demo", Secrets: []api.SecretInfo{{Name: "TOKEN", Export: true}}}, *ev.Workspace)
}

// guestError is a bare error wrapping manager.ErrGuest, whose text, like
// the manager's delivery errors, has no "guest unreachable: " prefix.
type guestError string

func (e guestError) Error() string { return string(e) }

func (e guestError) Unwrap() error { return manager.ErrGuest }

func TestSetSecretsErrorMapping(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
	}{
		{fmt.Errorf("%w: secret DEPLOY_KEY: 70 KiB is over the 64 KiB limit", manager.ErrInvalid), 400},
		{fmt.Errorf("%w: demo", manager.ErrBusy), 409},
		{guestError("secrets stored; delivery failed: boom; they apply at the next start"), 502},
		{store.ErrNotFound, 404},
	} {
		c := serve(t, &fakeManager{secrets: func(int, string, []api.Secret, io.Writer) (api.Workspace, bool, error) {
			return api.Workspace{}, false, tc.err
		}})
		resp := putSecrets(t, c, "", `{"secrets":[]}`)
		assert.Equal(t, tc.status, resp.StatusCode, tc.err)
		assert.Equal(t, tc.err.Error(), decodeError(t, resp))
	}
}

func TestSetSecretsRejectsANonJSONBody(t *testing.T) {
	c := serve(t, &fakeManager{})
	resp := putSecrets(t, c, "", "not json")
	assert.Equal(t, 400, resp.StatusCode)
	assert.True(t, strings.HasPrefix(decodeError(t, resp), "bad request: secrets request: "))
}

func TestSetSecretsBodyOverLimit(t *testing.T) {
	called := false
	c := serve(t, &fakeManager{secrets: func(int, string, []api.Secret, io.Writer) (api.Workspace, bool, error) {
		called = true
		return api.Workspace{}, false, nil
	}})
	resp := putSecrets(t, c, "", strings.Repeat(" ", maxSecretsRequest+1))
	assert.Equal(t, 400, resp.StatusCode)
	assert.Equal(t, fmt.Sprintf("bad request: secrets request: over %d bytes", maxSecretsRequest), decodeError(t, resp))
	assert.False(t, called, "the manager is not called")
}

func TestSetSecretsOwnerQuery(t *testing.T) {
	var gotOwner int
	c := serve(t, &fakeManager{secrets: func(owner int, _ string, _ []api.Secret, _ io.Writer) (api.Workspace, bool, error) {
		gotOwner = owner
		return api.Workspace{Name: "demo"}, false, nil
	}})
	resp := putSecrets(t, c, "?owner=1000", `{"secrets":[]}`)
	if os.Getuid() == 0 {
		assert.Equal(t, 200, resp.StatusCode)
		assert.Equal(t, 1000, gotOwner)
	} else {
		assert.Equal(t, 403, resp.StatusCode)
	}
}

func TestSetSecretsAcceptsAFullSet(t *testing.T) {
	// 16 values of 64 KiB, 1 MiB in all, are about 1.4 MiB as base64.
	var list []api.Secret
	for i := range 16 {
		list = append(list, api.Secret{Name: fmt.Sprintf("S%02d", i), Value: bytes.Repeat([]byte{0xff}, 64<<10)})
	}
	body, err := json.Marshal(api.SecretsRequest{Secrets: list})
	require.NoError(t, err)
	require.Greater(t, len(body), 1<<20)
	c := serve(t, &fakeManager{secrets: func(_ int, _ string, got []api.Secret, _ io.Writer) (api.Workspace, bool, error) {
		assert.Equal(t, list, got)
		return api.Workspace{Name: "demo"}, false, nil
	}})
	resp := putSecrets(t, c, "", string(body))
	assert.Equal(t, 200, resp.StatusCode)
}

func TestCreateSpecCarriesAFullSecretSet(t *testing.T) {
	var list []api.Secret
	for i := range 16 {
		list = append(list, api.Secret{Name: fmt.Sprintf("S%02d", i), Value: bytes.Repeat([]byte{0xff}, 64<<10)})
	}
	spec, err := json.Marshal(api.CreateSpec{Name: "demo", Secrets: list})
	require.NoError(t, err)
	require.Greater(t, len(spec), 1<<20)
	var got api.CreateSpec
	c := serve(t, &fakeManager{create: func(_ int, cs api.CreateSpec, _ []byte, _ io.Writer) (api.Workspace, error) {
		got = cs
		return api.Workspace{Name: cs.Name}, nil
	}})
	body, ct := multipartBody(t, [2]string{"spec", string(spec)}, [2]string{"context", "x"})
	resp, err := c.Post("http://hvmd/v1/workspaces", ct, body)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, 200, resp.StatusCode)
	assert.Equal(t, list, got.Secrets)
}

func TestSnapshotRoutes(t *testing.T) {
	uid := os.Getuid()
	snap := api.Snapshot{Label: "clean", Source: "demo", State: "ready", SizeGiB: 13, DiskGiB: 10, DataGiB: 3}
	var removed string
	c := serve(t, &fakeManager{
		takeSnap: func(owner int, name, label string) (api.Snapshot, error) {
			assert.Equal(t, uid, owner)
			assert.Equal(t, "demo", name)
			assert.Equal(t, "clean", label)
			return snap, nil
		},
		listSnaps: func(owner int, all bool) ([]api.Snapshot, error) {
			assert.Equal(t, uid, owner)
			assert.Equal(t, uid == 0, all)
			return nil, nil
		},
		rmSnap: func(owner int, label string) error {
			assert.Equal(t, uid, owner)
			removed = label
			return nil
		},
		clone: func(owner int, label, name string) (api.Workspace, error) {
			assert.Equal(t, uid, owner)
			assert.Equal(t, "clean", label)
			assert.Equal(t, "demo2", name)
			return api.Workspace{Name: "demo2", State: "stopped"}, nil
		},
		restore: func(owner int, name, label string) (api.Workspace, error) {
			assert.Equal(t, uid, owner)
			assert.Equal(t, "demo", name)
			assert.Equal(t, "clean", label)
			return api.Workspace{Name: "demo", State: "stopped", DiskGiB: 10}, nil
		},
	})

	resp := request(t, c, http.MethodPost, "/v1/snapshots", `{"workspace":"demo","label":"clean"}`)
	assert.Equal(t, 200, resp.StatusCode)
	assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))
	var gotSnap api.Snapshot
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&gotSnap))
	assert.Equal(t, snap, gotSnap)

	resp = request(t, c, http.MethodGet, "/v1/snapshots", "")
	assert.Equal(t, 200, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, "[]", strings.TrimSpace(string(body)))

	resp = request(t, c, http.MethodDelete, "/v1/snapshots/clean", "")
	assert.Equal(t, 204, resp.StatusCode)
	body, err = io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Empty(t, body)
	assert.Equal(t, "clean", removed)

	resp = request(t, c, http.MethodPost, "/v1/snapshots/clean/clone", `{"name":"demo2"}`)
	assert.Equal(t, 200, resp.StatusCode)
	var ws api.Workspace
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&ws))
	assert.Equal(t, api.Workspace{Name: "demo2", State: "stopped"}, ws)

	resp = request(t, c, http.MethodPost, "/v1/workspaces/demo/restore", `{"label":"clean"}`)
	assert.Equal(t, 200, resp.StatusCode)
	ws = api.Workspace{}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&ws))
	assert.Equal(t, api.Workspace{Name: "demo", State: "stopped", DiskGiB: 10}, ws)
}

func TestListSnapshotsOwnerQueryRefusedForNonRoot(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("needs a uid other than root")
	}
	called := false
	c := serve(t, &fakeManager{listSnaps: func(int, bool) ([]api.Snapshot, error) {
		called = true
		return nil, nil
	}})
	resp := request(t, c, http.MethodGet, "/v1/snapshots?owner=1000", "")
	assert.Equal(t, 403, resp.StatusCode)
	assert.False(t, called, "the manager is not called")
}

func TestListSnapshotsOwnerQueryAsRoot(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	var gotOwner int
	var gotAll bool
	c := serve(t, &fakeManager{listSnaps: func(owner int, all bool) ([]api.Snapshot, error) {
		gotOwner, gotAll = owner, all
		return []api.Snapshot{{Label: "clean"}}, nil
	}})
	resp := request(t, c, http.MethodGet, "/v1/snapshots?owner=1000", "")
	assert.Equal(t, 200, resp.StatusCode)
	assert.Equal(t, 1000, gotOwner)
	assert.False(t, gotAll)
	var list []api.Snapshot
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&list))
	assert.Equal(t, []api.Snapshot{{Label: "clean"}}, list)
}

func TestSnapshotErrorMapping(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
	}{
		{fmt.Errorf("%w: clean", store.ErrSnapshotNotFound), 404},
		{fmt.Errorf("%w: clean", store.ErrSnapshotExists), 409},
		{store.ErrNotFound, 404},
		{store.ErrExists, 409},
		{fmt.Errorf("%w: demo", manager.ErrBusy), 409},
		{fmt.Errorf("%w: snapshot_gib: 0 in use, 13 requested, limit 5", manager.ErrQuota), 403},
		{fmt.Errorf("%w: label: must match a name", manager.ErrInvalid), 400},
		{fmt.Errorf("%w: workspace is running; run hvm stop first", manager.ErrState), 409},
	} {
		fail := func() error { return tc.err }
		c := serve(t, &fakeManager{
			takeSnap:  func(int, string, string) (api.Snapshot, error) { return api.Snapshot{}, fail() },
			listSnaps: func(int, bool) ([]api.Snapshot, error) { return nil, fail() },
			rmSnap:    func(int, string) error { return fail() },
			clone:     func(int, string, string) (api.Workspace, error) { return api.Workspace{}, fail() },
			restore:   func(int, string, string) (api.Workspace, error) { return api.Workspace{}, fail() },
		})
		for _, r := range []struct{ method, path, body string }{
			{http.MethodPost, "/v1/snapshots", `{"workspace":"demo","label":"clean"}`},
			{http.MethodGet, "/v1/snapshots", ""},
			{http.MethodDelete, "/v1/snapshots/clean", ""},
			{http.MethodPost, "/v1/snapshots/clean/clone", `{"name":"demo2"}`},
			{http.MethodPost, "/v1/workspaces/demo/restore", `{"label":"clean"}`},
		} {
			resp := request(t, c, r.method, r.path, r.body)
			assert.Equal(t, tc.status, resp.StatusCode, "%s %s: %v", r.method, r.path, tc.err)
			assert.Equal(t, tc.err.Error(), decodeError(t, resp))
		}
	}
}

func TestSnapshotRoutesRejectANonJSONBody(t *testing.T) {
	c := serve(t, &fakeManager{})
	for _, r := range []struct{ path, what string }{
		{"/v1/snapshots", "snapshot request"},
		{"/v1/snapshots/clean/clone", "clone request"},
		{"/v1/workspaces/demo/restore", "restore request"},
	} {
		resp := request(t, c, http.MethodPost, r.path, "not json")
		assert.Equal(t, 400, resp.StatusCode, r.path)
		assert.True(t, strings.HasPrefix(decodeError(t, resp), "bad request: "+r.what+": "), r.path)
	}
}

// streamLines returns the NDJSON lines of resp's body.
func streamLines(t *testing.T, resp *http.Response) []string {
	t.Helper()
	assert.Equal(t, "application/x-ndjson", resp.Header.Get("Content-Type"))
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return strings.Split(strings.TrimSpace(string(body)), "\n")
}

// postStart posts a start of demo.
func postStart(t *testing.T, c *http.Client) *http.Response {
	t.Helper()
	resp, err := c.Post("http://hvmd/v1/workspaces/demo/start", "", nil)
	require.NoError(t, err)
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func TestStartStreams(t *testing.T) {
	c := serve(t, &fakeManager{start: func(owner int, name string, log io.Writer) (api.Workspace, error) {
		assert.Equal(t, "demo", name)
		io.WriteString(log, "a\n")
		return api.Workspace{Name: "demo", OwnerUID: owner, State: "running"}, nil
	}})
	resp := postStart(t, c)
	assert.Equal(t, 200, resp.StatusCode)
	lines := streamLines(t, resp)
	require.Len(t, lines, 2)
	assert.Equal(t, `{"log":"a"}`, lines[0])
	var ev api.CreateEvent
	require.NoError(t, json.Unmarshal([]byte(lines[1]), &ev))
	require.NotNil(t, ev.Workspace)
	assert.Equal(t, api.Workspace{Name: "demo", OwnerUID: os.Getuid(), State: "running"}, *ev.Workspace)
}

func TestStartStreamsPartialAndLongLines(t *testing.T) {
	long := strings.Repeat("x", maxLogLine+100)
	c := serve(t, &fakeManager{start: func(_ int, _ string, log io.Writer) (api.Workspace, error) {
		io.WriteString(log, "hvm: on_start 1/1: big\n"+long)
		io.WriteString(log, "\npartial")
		return api.Workspace{Name: "demo"}, nil
	}})
	lines := streamLines(t, postStart(t, c))
	var logs []string
	for _, l := range lines[:len(lines)-1] {
		var ev api.CreateEvent
		require.NoError(t, json.Unmarshal([]byte(l), &ev))
		logs = append(logs, ev.Log)
	}
	assert.Equal(t, "hvm: on_start 1/1: big", logs[0])
	assert.Equal(t, long, strings.Join(logs[1:len(logs)-1], ""), "a line over 64 KiB reaches the client whole")
	assert.Equal(t, "partial", logs[len(logs)-1], "a last line without a newline is sent")
	assert.True(t, strings.HasPrefix(lines[len(lines)-1], `{"workspace":`), "the final event follows the output")
}

func TestStartHookErrorAfterOutput(t *testing.T) {
	c := serve(t, &fakeManager{start: func(_ int, _ string, log io.Writer) (api.Workspace, error) {
		io.WriteString(log, "hvm: on_create 1/1: false\n")
		return api.Workspace{Name: "demo", State: "running"},
			fmt.Errorf("%w; workspace is running", &manager.HookError{Hook: "on_create", Index: 1, Count: 1, Code: 1})
	}})
	resp := postStart(t, c)
	assert.Equal(t, 200, resp.StatusCode)
	lines := streamLines(t, resp)
	require.Len(t, lines, 2)
	assert.Equal(t, `{"log":"hvm: on_create 1/1: false"}`, lines[0])
	assert.Equal(t, `{"error":"on_create 1/1 failed: exit status 1; workspace is running"}`, lines[1])
}

func TestStartErrorBeforeOutput(t *testing.T) {
	c := serve(t, &fakeManager{start: func(int, string, io.Writer) (api.Workspace, error) {
		return api.Workspace{}, fmt.Errorf("%w: workspace is running", manager.ErrState)
	}})
	resp := postStart(t, c)
	assert.Equal(t, 409, resp.StatusCode)
	assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))
	assert.Equal(t, "wrong workspace state: workspace is running", decodeError(t, resp))
}

func TestSetSecretsStreams(t *testing.T) {
	c := serve(t, &fakeManager{secrets: func(_ int, _ string, _ []api.Secret, log io.Writer) (api.Workspace, bool, error) {
		io.WriteString(log, "hvm: on_secrets 1/1: reload\nreloaded\n")
		return api.Workspace{Name: "demo", Secrets: []api.SecretInfo{{Name: "TOKEN"}}}, false, nil
	}})
	resp := putSecrets(t, c, "", `{"secrets":[{"name":"TOKEN","value":"dA=="}]}`)
	assert.Equal(t, 200, resp.StatusCode)
	lines := streamLines(t, resp)
	require.Len(t, lines, 3)
	assert.Equal(t, `{"log":"hvm: on_secrets 1/1: reload"}`, lines[0])
	assert.Equal(t, `{"log":"reloaded"}`, lines[1])
	assert.Equal(t, `{"workspace":`, lines[2][:len(`{"workspace":`)])
	assert.NotContains(t, strings.Join(lines, "\n"), `"value"`)
}

func TestSecretsStreamMarksUnchanged(t *testing.T) {
	c := serve(t, &fakeManager{secrets: func(int, string, []api.Secret, io.Writer) (api.Workspace, bool, error) {
		return api.Workspace{Name: "demo", State: "running"}, true, nil
	}})
	resp := putSecrets(t, c, "", `{"secrets":[{"name":"TOKEN","value":"dA=="}]}`)
	assert.Equal(t, 200, resp.StatusCode)
	lines := streamLines(t, resp)
	require.Len(t, lines, 1)
	assert.Contains(t, lines[0], `"unchanged":true`)
	var ev api.CreateEvent
	require.NoError(t, json.Unmarshal([]byte(lines[0]), &ev))
	assert.True(t, ev.Unchanged)
	require.NotNil(t, ev.Workspace)
	assert.Equal(t, "demo", ev.Workspace.Name)
}

func TestSetSecretsHookErrorAfterOutput(t *testing.T) {
	c := serve(t, &fakeManager{secrets: func(_ int, _ string, _ []api.Secret, log io.Writer) (api.Workspace, bool, error) {
		io.WriteString(log, "hvm: on_secrets 1/1: fail\n")
		return api.Workspace{Name: "demo"}, false,
			fmt.Errorf("%w; secrets delivered", &manager.HookError{Hook: "on_secrets", Index: 1, Count: 1, Code: 1})
	}})
	resp := putSecrets(t, c, "", `{"secrets":[{"name":"TOKEN","value":"dA=="}]}`)
	assert.Equal(t, 200, resp.StatusCode)
	lines := streamLines(t, resp)
	require.Len(t, lines, 2)
	assert.Equal(t, `{"log":"hvm: on_secrets 1/1: fail"}`, lines[0])
	assert.Equal(t, `{"error":"on_secrets 1/1 failed: exit status 1; secrets delivered"}`, lines[1])
	assert.NotContains(t, strings.Join(lines, "\n"), `"value"`)
}

func TestSetSecretsErrorBeforeOutput(t *testing.T) {
	c := serve(t, &fakeManager{secrets: func(int, string, []api.Secret, io.Writer) (api.Workspace, bool, error) {
		return api.Workspace{}, false, fmt.Errorf("%w: workspace is starting", manager.ErrState)
	}})
	resp := putSecrets(t, c, "", `{"secrets":[{"name":"TOKEN","value":"dA=="}]}`)
	assert.Equal(t, 409, resp.StatusCode)
	assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.NotContains(t, string(body), `"value"`)
	var er api.ErrorResponse
	require.NoError(t, json.Unmarshal(body, &er))
	assert.Equal(t, "wrong workspace state: workspace is starting", er.Error)
}
