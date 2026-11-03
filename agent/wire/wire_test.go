package wire

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// countingWriter records the number of Write calls and the bytes written.
type countingWriter struct {
	calls int
	buf   bytes.Buffer
}

func (w *countingWriter) Write(p []byte) (int, error) {
	w.calls++
	return w.buf.Write(p)
}

func TestRoundTripEveryType(t *testing.T) {
	var buf bytes.Buffer
	enc, dec := NewEncoder(&buf), NewDecoder(&buf)
	frames := []Frame{
		{Type: TypeHello, Payload: []byte(`{"protocol":1,"version":"v0.3.0"}`)},
		{Type: TypeExec, Payload: []byte(`{"argv":["id"],"user":"","dir":""}`)},
		{Type: TypeStdin, Payload: []byte("abc")},
		{Type: TypeStdinEOF},
		{Type: TypeStdout, Payload: bytes.Repeat([]byte("x"), MaxPayload)},
		{Type: TypeStderr, Payload: []byte("e")},
		{Type: TypeExit, Payload: []byte(`{"code":3}`)},
		{Type: TypeError, Payload: []byte(`{"message":"no"}`)},
	}
	for _, f := range frames {
		require.NoError(t, enc.Write(f))
	}
	for _, want := range frames {
		got, err := dec.Read()
		require.NoError(t, err)
		assert.Equal(t, want.Type, got.Type)
		assert.Equal(t, want.Payload, got.Payload)
	}
	_, err := dec.Read()
	assert.ErrorIs(t, err, io.EOF)
}

func TestWireFormat(t *testing.T) {
	var buf bytes.Buffer
	require.NoError(t, NewEncoder(&buf).Write(Frame{Type: TypeStdin, Payload: []byte("hi")}))
	assert.Equal(t, []byte{3, 0, 0, 0, 2, 'h', 'i'}, buf.Bytes())
}

func TestEncoderWritesFrameInOneCall(t *testing.T) {
	w := &countingWriter{}
	require.NoError(t, NewEncoder(w).Write(Frame{Type: TypeStdout, Payload: []byte("abc")}))
	assert.Equal(t, 1, w.calls)
	assert.Equal(t, []byte{5, 0, 0, 0, 3, 'a', 'b', 'c'}, w.buf.Bytes())
}

func TestEncoderRefusesOversizedPayload(t *testing.T) {
	var buf bytes.Buffer
	err := NewEncoder(&buf).Write(Frame{Type: TypeStdin, Payload: make([]byte, MaxPayload+1)})
	assert.ErrorIs(t, err, ErrFrameTooLarge)
	assert.Zero(t, buf.Len(), "nothing written")
}

func TestDecoderRefusesOversizedLength(t *testing.T) {
	hdr := []byte{5, 0, 32, 0, 1} // length 2 MiB plus one, MaxPayload+1
	_, err := NewDecoder(bytes.NewReader(hdr)).Read()
	assert.ErrorIs(t, err, ErrFrameTooLarge)
}

func TestDecoderReportsTruncation(t *testing.T) {
	for _, in := range [][]byte{{5, 0, 0}, {5, 0, 0, 0, 4}, {5, 0, 0, 0, 4, 'a', 'b'}} {
		_, err := NewDecoder(bytes.NewReader(in)).Read()
		assert.ErrorIs(t, err, io.ErrUnexpectedEOF, "%v", in)
	}
}

func TestJSONHelpers(t *testing.T) {
	var buf bytes.Buffer
	require.NoError(t, NewEncoder(&buf).WriteJSON(TypeExit, Exit{Code: 7}))
	f, err := NewDecoder(&buf).Read()
	require.NoError(t, err)
	assert.Equal(t, TypeExit, f.Type)
	var e Exit
	require.NoError(t, f.Unmarshal(&e))
	assert.Equal(t, 7, e.Code)
	assert.Error(t, Frame{Type: TypeExit, Payload: []byte("{")}.Unmarshal(&e))
}

func TestTypeString(t *testing.T) {
	assert.Equal(t, "stdin-eof", TypeStdinEOF.String())
	assert.Equal(t, "type 42", Type(42).String())
}

// TestSetupCarriesIdentity pins a Setup carrying the workspace's identity,
// hostname and DNS only, under the spec's JSON names and round-trips whole.
func TestSetupCarriesIdentity(t *testing.T) {
	assert.Equal(t, 11, Protocol)
	req := Setup{User: "dev", Identity: Identity{Hostname: "demo2", DNS: []string{"1.1.1.1"}}}
	var buf bytes.Buffer
	require.NoError(t, NewEncoder(&buf).WriteJSON(TypeSetup, req))
	f, err := NewDecoder(&buf).Read()
	require.NoError(t, err)
	assert.Contains(t, string(f.Payload), `"identity":{"hostname":"demo2","dns":["1.1.1.1"]}`)
	var got Setup
	require.NoError(t, f.Unmarshal(&got))
	assert.Equal(t, req, got)
}

// TestProtocolFields pins the fields protocols 8 to 11 added under their
// JSON names, each left out when zero so that the payloads of the protocol
// before are unchanged, and the protocol number.
func TestProtocolFields(t *testing.T) {
	assert.Equal(t, 11, Protocol)
	for _, tc := range []struct {
		v        any
		want     string
		zero     any
		zeroWant string
	}{
		{
			Secret{Name: "k", Value: []byte("v"), Path: "~/.ssh/id", Owner: "dev", Mode: 0o400},
			`{"name":"k","export":false,"value":"dg==","path":"~/.ssh/id","owner":"dev","mode":256}`,
			Secret{Name: "k", Value: []byte("v")},
			`{"name":"k","export":false,"value":"dg=="}`,
		},
		{
			Secret{Name: "k", Value: []byte("v"), SSHKey: true},
			`{"name":"k","export":false,"value":"dg==","ssh_key":true}`,
			Secret{Name: "k", Value: []byte("v")},
			`{"name":"k","export":false,"value":"dg=="}`,
		},
		{Thaw{Paths: []string{"/home"}, Now: 42}, `{"paths":["/home"],"now":42}`, Thaw{Paths: []string{"/home"}}, `{"paths":["/home"]}`},
		{
			ExecRequest{Argv: []string{"id"}, Hook: "on_start"},
			`{"argv":["id"],"user":"","dir":"","hook":"on_start"}`,
			ExecRequest{Argv: []string{"id"}},
			`{"argv":["id"],"user":"","dir":""}`,
		},
		{
			ExecRequest{Argv: []string{"id"}, Env: []string{"A=1"}},
			`{"argv":["id"],"user":"","dir":"","env":["A=1"]}`,
			ExecRequest{Argv: []string{"id"}},
			`{"argv":["id"],"user":"","dir":""}`,
		},
	} {
		b, err := json.Marshal(tc.v)
		require.NoError(t, err)
		assert.JSONEq(t, tc.want, string(b))
		b, err = json.Marshal(tc.zero)
		require.NoError(t, err)
		assert.JSONEq(t, tc.zeroWant, string(b))
	}
}

// TestProtocolNineFields pins the ssh_key flag protocol 9 adds to a secret,
// left out when false so that the payloads of protocol 8 are unchanged, and
// round-trips both through a frame.
func TestProtocolNineFields(t *testing.T) {
	assert.Equal(t, 11, Protocol)
	for _, tc := range []struct {
		v    Secret
		want string
	}{
		{Secret{Name: "k", Value: []byte("v"), SSHKey: true}, `{"name":"k","export":false,"value":"dg==","ssh_key":true}`},
		{Secret{Name: "k", Value: []byte("v")}, `{"name":"k","export":false,"value":"dg=="}`},
	} {
		b, err := json.Marshal(tc.v)
		require.NoError(t, err)
		assert.JSONEq(t, tc.want, string(b))
		var buf bytes.Buffer
		require.NoError(t, NewEncoder(&buf).WriteJSON(TypeSetup, Setup{Secrets: []Secret{tc.v}}))
		f, err := NewDecoder(&buf).Read()
		require.NoError(t, err)
		var got Setup
		require.NoError(t, f.Unmarshal(&got))
		assert.Equal(t, []Secret{tc.v}, got.Secrets)
	}
}

func TestNewTypeNames(t *testing.T) {
	assert.Equal(t, "connect", TypeConnect.String())
	assert.Equal(t, "connected", TypeConnected.String())
	assert.Equal(t, "resize", TypeResize.String())
	assert.Equal(t, "credit", TypeCredit.String())
	assert.Equal(t, "setup", TypeSetup.String())
	assert.Equal(t, "done", TypeDone.String())
	assert.Equal(t, "freeze", TypeFreeze.String())
	assert.Equal(t, "thaw", TypeThaw.String())
	assert.Equal(t, "type 17", Type(17).String())
}

func TestExecRequestPtyFieldsOmittedWhenZero(t *testing.T) {
	b, err := json.Marshal(ExecRequest{Argv: []string{"id"}})
	require.NoError(t, err)
	assert.Equal(t, `{"argv":["id"],"user":"","dir":""}`, string(b))
	b, err = json.Marshal(ExecRequest{Argv: []string{"sh"}, Pty: true, Term: "xterm", Rows: 24, Cols: 80})
	require.NoError(t, err)
	assert.Equal(t, `{"argv":["sh"],"user":"","dir":"","pty":true,"term":"xterm","rows":24,"cols":80}`, string(b))
}

func TestControlPayloadsRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	enc, dec := NewEncoder(&buf), NewDecoder(&buf)
	require.NoError(t, enc.WriteJSON(TypeConnect, Connect{Port: 22}))
	require.NoError(t, enc.WriteJSON(TypeResize, Size{Rows: 50, Cols: 132}))
	require.NoError(t, enc.WriteJSON(TypeCredit, Credit{Bytes: StdinWindow}))
	require.NoError(t, enc.Write(Frame{Type: TypeConnected}))
	require.NoError(t, enc.WriteJSON(TypeFreeze, Freeze{Paths: []string{"/home"}}))
	require.NoError(t, enc.WriteJSON(TypeThaw, Thaw{Paths: nil}))

	var c Connect
	f, err := dec.Read()
	require.NoError(t, err)
	assert.Equal(t, TypeConnect, f.Type)
	require.NoError(t, f.Unmarshal(&c))
	assert.Equal(t, 22, c.Port)

	var s Size
	f, err = dec.Read()
	require.NoError(t, err)
	assert.Equal(t, TypeResize, f.Type)
	require.NoError(t, f.Unmarshal(&s))
	assert.Equal(t, Size{Rows: 50, Cols: 132}, s)

	var cr Credit
	f, err = dec.Read()
	require.NoError(t, err)
	assert.Equal(t, TypeCredit, f.Type)
	require.NoError(t, f.Unmarshal(&cr))
	assert.Equal(t, 262144, cr.Bytes)

	f, err = dec.Read()
	require.NoError(t, err)
	assert.Equal(t, TypeConnected, f.Type)
	assert.Nil(t, f.Payload)

	var fr Freeze
	f, err = dec.Read()
	require.NoError(t, err)
	assert.Equal(t, TypeFreeze, f.Type)
	require.NoError(t, f.Unmarshal(&fr))
	assert.Equal(t, Freeze{Paths: []string{"/home"}}, fr)

	var th Thaw
	f, err = dec.Read()
	require.NoError(t, err)
	assert.Equal(t, TypeThaw, f.Type)
	assert.Equal(t, `{"paths":null}`, string(f.Payload))
	require.NoError(t, f.Unmarshal(&th))
	assert.Nil(t, th.Paths)

	assert.Equal(t, 65536, CreditStep)
}

func TestFrameAndChunkSizes(t *testing.T) {
	assert.Equal(t, 2<<20, MaxPayload)
	assert.Equal(t, 64<<10, ChunkSize)
}

// TestFullSecretSetFitsOneFrame pins that a Setup at the secret limits, 1
// MiB of values in 64 KiB secrets, base64 in JSON, fits in one frame.
func TestFullSecretSetFitsOneFrame(t *testing.T) {
	var req Setup
	for i := range 16 {
		req.Secrets = append(req.Secrets, Secret{Name: fmt.Sprintf("SECRET_%02d", i), Export: true, Value: bytes.Repeat([]byte{0xff}, 64<<10)})
	}
	req.Mounts = []Mount{{Label: "hvm-data", Path: "/home"}}
	var buf bytes.Buffer
	require.NoError(t, NewEncoder(&buf).WriteJSON(TypeSetup, req))
	f, err := NewDecoder(&buf).Read()
	require.NoError(t, err)
	var got Setup
	require.NoError(t, f.Unmarshal(&got))
	assert.Equal(t, req, got)
}

// TestProtocolTenFields pins the environment fields protocol 10 adds to a
// Setup under their JSON names, each left out when zero so that the
// payloads of protocol 9 are unchanged, and round-trips them through a
// frame.
func TestProtocolTenFields(t *testing.T) {
	assert.Equal(t, 11, Protocol)
	req := Setup{User: "dev", ImageEnv: []string{"PATH=/opt/bin", `PS1=\$ `}, Env: []string{"A=1", "B=$A"}, Workdir: "~/app"}
	var buf bytes.Buffer
	require.NoError(t, NewEncoder(&buf).WriteJSON(TypeSetup, req))
	f, err := NewDecoder(&buf).Read()
	require.NoError(t, err)
	assert.Contains(t, string(f.Payload), `"image_env":["PATH=/opt/bin","PS1=\\$ "],"env":["A=1","B=$A"],"workdir":"~/app"`)
	var got Setup
	require.NoError(t, f.Unmarshal(&got))
	assert.Equal(t, req, got)

	b, err := json.Marshal(Setup{User: "dev"})
	require.NoError(t, err)
	assert.JSONEq(t, `{"mounts":null,"secrets":null,"user":"dev","identity":{"hostname":"","dns":null}}`, string(b))
}
