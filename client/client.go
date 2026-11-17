// Package client is a Go client for hvmd's HTTP API on its Unix socket: one
// method per route of package api.
package client

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"time"

	"github.com/kenaucly/hvm/api"
)

// baseURL is the dummy origin of every request; the transport dials the
// socket whatever the host.
const baseURL = "http://hvmd"

// maxEvent caps one line of a streamed response's events in bytes.
const maxEvent = 1 << 20

// maxErrorBody caps how much of an error response body is read.
const maxErrorBody = 1 << 20

// Client talks to hvmd through its API socket.
type Client struct {
	// Owner, when not empty, is the uid whose workspaces every request acts
	// on, sent as ?owner=; only root may set it. Empty means the caller.
	Owner string

	// Remote reports that the client reaches hvmd through a tunnel; it is set
	// by whoever built the Client and read by the CLI, whose own uid says
	// nothing about the login user's.
	Remote bool

	http *http.Client
}

// New returns a Client for the hvmd socket at socketPath.
func New(socketPath string) *Client {
	return NewDialer(func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", socketPath)
	})
}

// NewDialer returns a Client whose connections come from dial; at most one is
// open at a time.
//
// MaxConnsPerHost: 1 means one ssh process per tunnel. A request waits while
// another holds the connection, but the CLI makes one request per process, so
// none ever waits; an upgraded exec stream leaves the pool, freeing the slot,
// when the transport hands it over.
func NewDialer(dial func(ctx context.Context) (net.Conn, error)) *Client {
	return &Client{http: &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dial(ctx)
		},
		MaxConnsPerHost: 1,
	}}}
}

// Close drops idle connections, which ends a tunnel's ssh process before the
// CLI exits.
func (c *Client) Close() {
	c.http.CloseIdleConnections()
}

// Error is a failure hvmd reported: a non-2xx response, or the error line
// that ends a streamed response.
type Error struct {
	Status  int    // the HTTP status
	Message string // the "error" of the api.ErrorResponse, or the status text
}

// Error returns the message hvmd gave.
func (e *Error) Error() string {
	return e.Message
}

// Version returns the versions hvmd reports.
func (c *Client) Version(ctx context.Context) (api.VersionInfo, error) {
	var v api.VersionInfo
	err := c.call(ctx, http.MethodGet, api.PathVersion, nil, &v)
	return v, err
}

// List returns the workspaces the caller may see: its own, or Owner's, or
// for root without Owner every owner's.
func (c *Client) List(ctx context.Context) ([]api.Workspace, error) {
	var ws []api.Workspace
	err := c.call(ctx, http.MethodGet, api.PathWorkspaces, nil, &ws)
	return ws, err
}

// Get returns the workspace name.
func (c *Client) Get(ctx context.Context, name string) (api.Workspace, error) {
	var w api.Workspace
	err := c.call(ctx, http.MethodGet, workspacePath(name, ""), nil, &w)
	return w, err
}

// Inspect returns the workspace name with the memory its VM holds when it is
// running, as hvm inspect shows it.
func (c *Client) Inspect(ctx context.Context, name string) (api.Workspace, error) {
	var w api.Workspace
	err := c.call(ctx, http.MethodGet, workspacePath(name, ""), url.Values{"memory": {"1"}}, &w)
	return w, err
}

// Create builds the workspace cs from the build context tar stream buildCtx,
// which it streams to hvmd as it reads it. Each line of build output is
// written to log with a trailing newline. A build that fails after output
// began is reported as an *Error with the response's status, 200.
func (c *Client) Create(ctx context.Context, cs api.CreateSpec, buildCtx io.Reader, log io.Writer) (api.Workspace, error) {
	return c.build(ctx, "create", api.PathWorkspaces, nil, cs, buildCtx, log)
}

// Rebuild rebuilds the stopped workspace name from cs and the build context
// tar stream buildCtx, keeping its data disk unless dropData is set, which
// sends drop_data=true. It streams and reports like Create.
func (c *Client) Rebuild(ctx context.Context, name string, cs api.CreateSpec, buildCtx io.Reader, log io.Writer, dropData bool) (api.Workspace, error) {
	var q url.Values
	if dropData {
		q = url.Values{"drop_data": {"true"}}
	}
	return c.build(ctx, "rebuild", workspacePath(name, "rebuild"), q, cs, buildCtx, log)
}

// Plan asks hvmd for the steps that would converge the workspace name to
// req's spec and build-context digest, without acting on any of them.
func (c *Client) Plan(ctx context.Context, name string, req api.PlanRequest) (api.Plan, error) {
	var p api.Plan
	err := c.post(ctx, workspacePath(name, "plan"), req, &p)
	return p, err
}

// build posts cs and buildCtx as a multipart body to path with query q and
// reads the response's stream of api.CreateEvent lines, as Create documents;
// op names the request in errors of the stream itself.
func (c *Client) build(ctx context.Context, op, path string, q url.Values, cs api.CreateSpec, buildCtx io.Reader, log io.Writer) (api.Workspace, error) {
	pr, pw := io.Pipe()
	// Closing the read side when build returns makes a write still under
	// way fail, so the goroutine below ends even if the request does not
	// consume the whole body.
	defer pr.Close()
	mw := multipart.NewWriter(pw)
	go func() { pw.CloseWithError(writeBuildBody(mw, cs, buildCtx)) }()

	resp, err := c.do(ctx, http.MethodPost, path, q, pr, mw.FormDataContentType())
	if err != nil {
		return api.Workspace{}, err
	}
	w, _, err := readEvents(resp, op, log)
	return w, err
}

// readEvents reads resp's stream of api.CreateEvent lines and closes its
// body. Each log event is written to log with a trailing newline; the
// workspace event is returned with its Unchanged flag, and the error event
// as an *Error with the response's status. op names the request in errors
// of the stream itself.
func readEvents(resp *http.Response, op string, log io.Writer) (api.Workspace, bool, error) {
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64<<10), maxEvent)
	for sc.Scan() {
		var ev api.CreateEvent
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			return api.Workspace{}, false, fmt.Errorf("%s: decode event: %w", op, err)
		}
		switch {
		case ev.Workspace != nil:
			return *ev.Workspace, ev.Unchanged, nil
		case ev.Error != "":
			return api.Workspace{}, false, &Error{Status: resp.StatusCode, Message: ev.Error}
		}
		if _, err := io.WriteString(log, ev.Log+"\n"); err != nil {
			return api.Workspace{}, false, fmt.Errorf("%s: write log: %w", op, err)
		}
	}
	if err := sc.Err(); err != nil {
		return api.Workspace{}, false, fmt.Errorf("%s: read stream: %w", op, err)
	}
	return api.Workspace{}, false, fmt.Errorf("%s: stream ended without a result", op)
}

// writeBuildBody writes a create or rebuild request body to mw: the "spec"
// part, cs as JSON, then the "context" part, buildCtx.
func writeBuildBody(mw *multipart.Writer, cs api.CreateSpec, buildCtx io.Reader) error {
	p, err := mw.CreatePart(partHeader("spec", "application/json"))
	if err != nil {
		return err
	}
	if err := json.NewEncoder(p).Encode(cs); err != nil {
		return err
	}
	p, err = mw.CreatePart(partHeader("context", "application/x-tar"))
	if err != nil {
		return err
	}
	if _, err := io.Copy(p, buildCtx); err != nil {
		return fmt.Errorf("build context: %w", err)
	}
	return mw.Close()
}

// partHeader returns the header of the form part name of type contentType.
func partHeader(name, contentType string) textproto.MIMEHeader {
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name=%q`, name))
	h.Set("Content-Type", contentType)
	return h
}

// Start boots the workspace name, runs its hooks and returns it. Each line
// of hook output is written to log with a trailing newline. A hook that
// fails is reported as an *Error with the response's status, 200, the
// workspace still running.
func (c *Client) Start(ctx context.Context, name string, log io.Writer) (api.Workspace, error) {
	resp, err := c.do(ctx, http.MethodPost, workspacePath(name, "start"), nil, nil, "")
	if err != nil {
		return api.Workspace{}, err
	}
	w, _, err := readEvents(resp, "start", log)
	return w, err
}

// Suspend snapshots the running workspace name to disk and returns it
// suspended.
func (c *Client) Suspend(ctx context.Context, name string) (api.Workspace, error) {
	var w api.Workspace
	err := c.call(ctx, http.MethodPost, workspacePath(name, "suspend"), nil, &w)
	return w, err
}

// Reclaim squeezes the running workspace name's file cache back to the host
// and returns how much memory that freed.
func (c *Client) Reclaim(ctx context.Context, name string) (api.Reclaim, error) {
	var res api.Reclaim
	err := c.call(ctx, http.MethodPost, workspacePath(name, "reclaim"), nil, &res)
	return res, err
}

// Stop shuts down the workspace name and returns it. A grace above zero is
// how long the guest gets to power off before it is killed; zero leaves it
// to hvmd.
func (c *Client) Stop(ctx context.Context, name string, grace time.Duration) (api.Workspace, error) {
	q := url.Values{}
	if grace > 0 {
		q.Set("grace", grace.String())
	}
	var w api.Workspace
	err := c.call(ctx, http.MethodPost, workspacePath(name, "stop"), q, &w)
	return w, err
}

// Resize applies cs's resources and disk sizes to the stopped workspace name
// and returns it; cs's Dockerfile is ignored.
func (c *Client) Resize(ctx context.Context, name string, cs api.CreateSpec) (api.Workspace, error) {
	body, err := json.Marshal(cs)
	if err != nil {
		return api.Workspace{}, err
	}
	path := workspacePath(name, "resize")
	resp, err := c.do(ctx, http.MethodPost, path, nil, bytes.NewReader(body), "application/json")
	if err != nil {
		return api.Workspace{}, err
	}
	defer resp.Body.Close()
	var w api.Workspace
	if err := decodeBody(resp, &w); err != nil {
		return api.Workspace{}, fmt.Errorf("%s %s: decode response: %w", http.MethodPost, path, err)
	}
	return w, nil
}

// SetSecrets replaces the workspace name's secrets and returns it; a
// running workspace also gets them delivered and runs its on_secrets hook.
// It streams and reports like Start. The bool reports that hvmd found the
// secrets as stored and changed nothing.
func (c *Client) SetSecrets(ctx context.Context, name string, list []api.Secret, log io.Writer) (api.Workspace, bool, error) {
	body, err := json.Marshal(api.SecretsRequest{Secrets: list})
	if err != nil {
		return api.Workspace{}, false, err
	}
	resp, err := c.do(ctx, http.MethodPut, workspacePath(name, "secrets"), nil, bytes.NewReader(body), "application/json")
	if err != nil {
		return api.Workspace{}, false, err
	}
	return readEvents(resp, "secrets", log)
}

// Remove deletes the workspace name; force removes it even when running.
func (c *Client) Remove(ctx context.Context, name string, force bool) error {
	q := url.Values{}
	if force {
		q.Set("force", "1")
	}
	return c.call(ctx, http.MethodDelete, workspacePath(name, ""), q, nil)
}

// Logs copies the console log of the workspace name to w as it arrives. With
// follow it keeps copying new output until hvmd ends the stream or ctx is
// done.
func (c *Client) Logs(ctx context.Context, name string, follow bool, w io.Writer) error {
	q := url.Values{}
	if follow {
		q.Set("follow", "1")
	}
	resp, err := c.do(ctx, http.MethodGet, workspacePath(name, "logs"), q, nil, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, err = io.Copy(w, resp.Body)
	return err
}

// TakeSnapshot copies the disks of the workspace to a snapshot labelled
// label and returns it; a running workspace pauses for the copy.
func (c *Client) TakeSnapshot(ctx context.Context, workspace, label string) (api.Snapshot, error) {
	var sn api.Snapshot
	err := c.post(ctx, api.PathSnapshots, api.SnapshotRequest{Workspace: workspace, Label: label}, &sn)
	return sn, err
}

// ListSnapshots returns the snapshots the caller may see: its own, or
// Owner's, or for root without Owner every owner's.
func (c *Client) ListSnapshots(ctx context.Context) ([]api.Snapshot, error) {
	var list []api.Snapshot
	err := c.call(ctx, http.MethodGet, api.PathSnapshots, nil, &list)
	return list, err
}

// RemoveSnapshot deletes the snapshot label.
func (c *Client) RemoveSnapshot(ctx context.Context, label string) error {
	return c.call(ctx, http.MethodDelete, snapshotPath(label, ""), nil, nil)
}

// Clone makes the stopped workspace name from the snapshot label, with the
// spec and secrets the snapshot kept, and returns it.
func (c *Client) Clone(ctx context.Context, label, name string) (api.Workspace, error) {
	var w api.Workspace
	err := c.post(ctx, snapshotPath(label, "clone"), api.CloneRequest{Name: name}, &w)
	return w, err
}

// Restore replaces the disks of the stopped workspace name with those of the
// snapshot label and returns the workspace.
func (c *Client) Restore(ctx context.Context, name, label string) (api.Workspace, error) {
	var w api.Workspace
	err := c.post(ctx, workspacePath(name, "restore"), api.RestoreRequest{Label: label}, &w)
	return w, err
}

// snapshotPath returns the path of the snapshot label, followed by
// "/"+action when action is not empty.
func snapshotPath(label, action string) string {
	p := api.PathSnapshots + "/" + url.PathEscape(label)
	if action != "" {
		p += "/" + action
	}
	return p
}

// workspacePath returns the path of the workspace name, followed by
// "/"+action when action is not empty.
func workspacePath(name, action string) string {
	p := api.PathWorkspaces + "/" + url.PathEscape(name)
	if action != "" {
		p += "/" + action
	}
	return p
}

// call sends a request without a body and decodes a JSON answer into out,
// unless out is nil.
func (c *Client) call(ctx context.Context, method, path string, q url.Values, out any) error {
	resp, err := c.do(ctx, method, path, q, nil, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		return nil
	}
	if err := decodeBody(resp, out); err != nil {
		return fmt.Errorf("%s %s: decode response: %w", method, path, err)
	}
	return nil
}

// post sends in as a JSON body to path and decodes the JSON answer into
// out.
func (c *Client) post(ctx context.Context, path string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	resp, err := c.do(ctx, http.MethodPost, path, nil, bytes.NewReader(body), "application/json")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if err := decodeBody(resp, out); err != nil {
		return fmt.Errorf("%s %s: decode response: %w", http.MethodPost, path, err)
	}
	return nil
}

// decodeBody decodes resp's JSON body into out and reads the rest of it,
// the encoder's trailing newline, so that closing the body leaves the
// connection for the next request: a body closed unread drops it, and
// through a context the next request would dial a second ssh session.
func decodeBody(resp *http.Response, out any) error {
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

// do sends a request with query q, plus ?owner= when Owner is set, and
// returns a 2xx response for the caller to close. Any other status is
// returned as an *Error.
func (c *Client) do(ctx context.Context, method, path string, q url.Values, body io.Reader, contentType string) (*http.Response, error) {
	req, err := c.newRequest(ctx, method, path, q, body, contentType)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		defer resp.Body.Close()
		return nil, readError(resp)
	}
	return resp, nil
}

// newRequest builds a request with query q, plus ?owner= when Owner is set,
// and the Content-Type contentType unless it is empty.
func (c *Client) newRequest(ctx context.Context, method, path string, q url.Values, body io.Reader, contentType string) (*http.Request, error) {
	if q == nil {
		q = url.Values{}
	}
	if c.Owner != "" {
		q.Set("owner", c.Owner)
	}
	u := baseURL + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	return req, nil
}

// readError returns the *Error that the non-2xx resp reports.
func readError(resp *http.Response) *Error {
	e := &Error{Status: resp.StatusCode}
	var er api.ErrorResponse
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	if err == nil && json.Unmarshal(b, &er) == nil && er.Error != "" {
		e.Message = er.Error
		return e
	}
	e.Message = http.StatusText(resp.StatusCode)
	if e.Message == "" {
		e.Message = fmt.Sprintf("status %d", resp.StatusCode)
	}
	return e
}
