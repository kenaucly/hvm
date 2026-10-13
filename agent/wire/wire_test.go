package wire

import (
	"bytes"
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
	hdr := []byte{5, 0, 1, 0, 1} // length 65537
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
