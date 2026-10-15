package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/kenaucly/hvm/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// snapshotsCreated are the creation times of snapshotsMux's snapshots, in
// a zone of +05:45 that the test's local zone is unlikely to be, so the
// table shows them converted to local time.
var snapshotsCreated = [2]time.Time{
	time.Date(2026, 10, 15, 9, 30, 0, 0, time.FixedZone("", 5*60*60+45*60)),
	time.Date(2026, 10, 15, 17, 5, 0, 0, time.FixedZone("", 5*60*60+45*60)),
}

// snapshotsMux serves GET /v1/snapshots with clean, of demo, owned by 1000,
// and next, of big, owned by 1001.
func snapshotsMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/snapshots", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode([]api.Snapshot{
			{Label: "clean", OwnerUID: 1000, Source: "demo", State: "ready", SizeGiB: 13, CreatedAt: snapshotsCreated[0]},
			{Label: "next", OwnerUID: 1001, Source: "big", State: "creating", SizeGiB: 110, CreatedAt: snapshotsCreated[1]},
		})
	})
	return mux
}

// created formats t as the CREATED column does, in local time.
func created(t time.Time) string {
	return t.Local().Format("2006-01-02 15:04")
}

func TestSnapshotTakePrintsNothing(t *testing.T) {
	mux := http.NewServeMux()
	var got api.SnapshotRequest
	mux.HandleFunc("POST /v1/snapshots", func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, json.NewDecoder(r.Body).Decode(&got))
		json.NewEncoder(w).Encode(api.Snapshot{Label: got.Label, Source: got.Workspace, State: "ready"})
	})
	var out, errb bytes.Buffer
	require.Equal(t, 0, run(ctx, []string{"--socket", stubServer(t, mux), "snapshot", "take", "demo", "clean"}, &out, &errb, noEnv), errb.String())
	assert.Equal(t, api.SnapshotRequest{Workspace: "demo", Label: "clean"}, got)
	assert.Empty(t, out.String())
	assert.Empty(t, errb.String())
}

func TestSnapshotLsPrintsTable(t *testing.T) {
	fakeUID(t, 1000)
	var out, errb bytes.Buffer
	require.Equal(t, 0, run(ctx, []string{"--socket", stubServer(t, snapshotsMux()), "snapshot", "ls"}, &out, &errb, noEnv), errb.String())
	want := "LABEL  SOURCE  SIZE     CREATED           STATE\n" +
		"clean  demo    13 GiB   " + created(snapshotsCreated[0]) + "  ready\n" +
		"next   big     110 GiB  " + created(snapshotsCreated[1]) + "  creating\n"
	assert.Equal(t, want, out.String())
	assert.Empty(t, errb.String())
}

// Root sees every user's snapshots, so the OWNER column is shown, as ls
// shows it.
func TestSnapshotLsShowsOwnerAsRoot(t *testing.T) {
	fakeUID(t, 0)
	var out, errb bytes.Buffer
	require.Equal(t, 0, run(ctx, []string{"--socket", stubServer(t, snapshotsMux()), "snapshot", "ls"}, &out, &errb, noEnv), errb.String())
	want := "LABEL  SOURCE  SIZE     CREATED           STATE     OWNER\n" +
		"clean  demo    13 GiB   " + created(snapshotsCreated[0]) + "  ready     1000\n" +
		"next   big     110 GiB  " + created(snapshotsCreated[1]) + "  creating  1001\n"
	assert.Equal(t, want, out.String())
	assert.Empty(t, errb.String())
}

func TestSnapshotRmPrintsNothing(t *testing.T) {
	mux := http.NewServeMux()
	var removed string
	mux.HandleFunc("DELETE /v1/snapshots/{label}", func(w http.ResponseWriter, r *http.Request) {
		removed = r.PathValue("label")
		w.WriteHeader(http.StatusNoContent)
	})
	var out, errb bytes.Buffer
	require.Equal(t, 0, run(ctx, []string{"--socket", stubServer(t, mux), "snapshot", "rm", "clean"}, &out, &errb, noEnv), errb.String())
	assert.Equal(t, "clean", removed)
	assert.Empty(t, out.String())
	assert.Empty(t, errb.String())
}

func TestSnapshotRmNotFoundExitsOne(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("DELETE /v1/snapshots/{label}", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"error":"snapshot clean not found"}`)
	})
	var out, errb bytes.Buffer
	assert.Equal(t, 1, run(ctx, []string{"--socket", stubServer(t, mux), "snapshot", "rm", "clean"}, &out, &errb, noEnv))
	assert.Equal(t, "hvm: snapshot clean not found\n", errb.String())
	assert.Empty(t, out.String())
}

func TestSnapshotUsage(t *testing.T) {
	for _, args := range [][]string{
		{"snapshot"},                               // no verb
		{"snapshot", "frobnicate"},                 // unknown verb
		{"snapshot", "take", "demo"},               // missing LABEL
		{"snapshot", "take", "demo", "clean", "x"}, // extra argument
		{"snapshot", "ls", "x"},                    // extra argument
		{"snapshot", "rm"},                         // missing LABEL
		{"clone", "clean"},                         // missing NAME
		{"clone", "clean", "demo2", "x"},           // extra argument
		{"restore", "demo"},                        // missing LABEL
		{"restore", "demo", "clean", "x"},          // extra argument
	} {
		var out, errb bytes.Buffer
		assert.Equal(t, 2, run(ctx, append([]string{"--socket", "/nowhere"}, args...), &out, &errb, noEnv), "%q", args)
		assert.Contains(t, errb.String(), usage, "%q", args)
		assert.Empty(t, out.String(), "%q", args)
	}
}

func TestClonePrintsNothing(t *testing.T) {
	mux := http.NewServeMux()
	var label string
	var got api.CloneRequest
	mux.HandleFunc("POST /v1/snapshots/{label}/clone", func(w http.ResponseWriter, r *http.Request) {
		label = r.PathValue("label")
		require.NoError(t, json.NewDecoder(r.Body).Decode(&got))
		json.NewEncoder(w).Encode(api.Workspace{Name: got.Name, State: "stopped"})
	})
	var out, errb bytes.Buffer
	require.Equal(t, 0, run(ctx, []string{"--socket", stubServer(t, mux), "clone", "clean", "demo2"}, &out, &errb, noEnv), errb.String())
	assert.Equal(t, "clean", label)
	assert.Equal(t, api.CloneRequest{Name: "demo2"}, got)
	assert.Empty(t, out.String())
	assert.Empty(t, errb.String())
}

func TestRestorePrintsNothing(t *testing.T) {
	mux := http.NewServeMux()
	var name string
	var got api.RestoreRequest
	mux.HandleFunc("POST /v1/workspaces/{name}/restore", func(w http.ResponseWriter, r *http.Request) {
		name = r.PathValue("name")
		require.NoError(t, json.NewDecoder(r.Body).Decode(&got))
		json.NewEncoder(w).Encode(api.Workspace{Name: name, State: "stopped"})
	})
	var out, errb bytes.Buffer
	require.Equal(t, 0, run(ctx, []string{"--socket", stubServer(t, mux), "restore", "demo", "clean"}, &out, &errb, noEnv), errb.String())
	assert.Equal(t, "demo", name)
	assert.Equal(t, api.RestoreRequest{Label: "clean"}, got)
	assert.Empty(t, out.String())
	assert.Empty(t, errb.String())
}
