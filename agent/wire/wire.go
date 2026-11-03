// Package wire is the frame protocol shared by the CLI, hvmd and the guest
// agent. A frame is a type byte, a 4-byte big-endian payload length and the
// payload; control payloads are JSON, stream payloads raw bytes.
//
// The agent sends Hello first. The host's next frame picks the session: Exec
// runs a command, Connect opens a raw byte pipe to a guest TCP port once the
// agent answers Connected, Setup applies the workspace's identity and
// environment, mounts data disks, writes the secrets and ends with Done,
// Freeze syncs and freezes filesystems and Thaw thaws them and steps the
// clock forward, each ending with Done. During an exec the agent grants Stdin
// bytes with Credit frames, StdinWindow on accepting the Exec and CreditStep
// each time that many more bytes have reached the command; the host never has
// more Stdin bytes in flight than granted.
//
// An Encoder builds each frame whole and writes it in one call under its
// mutex, so goroutines may share it without interleaving frames. A Decoder
// reads the 5-byte header, checks the length against MaxPayload before
// reading any payload byte, then reads the payload.
package wire

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
)

const (
	// Protocol is the compatibility contract the agent announces in Hello.
	// 11 adds an exec request's env and its ~/ dir, which an agent of 10
	// would silently ignore or refuse.
	Protocol = 11
	// Port is the agent's vsock port.
	Port uint32 = 1024
	// MaxPayload is the longest payload a Decoder accepts or an Encoder
	// sends. A Setup carrying a full secret set needs it.
	MaxPayload = 2 << 20
	// ChunkSize is the most bytes of Stdin, Stdout or Stderr one frame
	// carries, and the unit the stdin credit window is counted in.
	ChunkSize = 64 << 10
)

// Stdin flow control, in bytes.
const (
	// StdinWindow is the credit the agent grants when it accepts an Exec.
	StdinWindow = 256 << 10
	// CreditStep is the credit each further Credit frame grants.
	CreditStep = 64 << 10
)

// headerLen is the size of a frame header: the type byte and the length.
const headerLen = 5

// ErrFrameTooLarge reports a payload over MaxPayload.
var ErrFrameTooLarge = errors.New("frame payload over 2 MiB")

// Type identifies a frame. The Decoder does not check it: an unknown type is
// the consumer's business.
type Type byte

// Frame types, with their direction and payload.
const (
	TypeHello     Type = 1  // agent -> host, JSON Hello
	TypeExec      Type = 2  // host -> agent, JSON ExecRequest
	TypeStdin     Type = 3  // host -> agent, bytes
	TypeStdinEOF  Type = 4  // host -> agent, no payload
	TypeStdout    Type = 5  // agent -> host, bytes
	TypeStderr    Type = 6  // agent -> host, bytes
	TypeExit      Type = 7  // agent -> host, JSON Exit
	TypeError     Type = 8  // agent -> host, JSON Error
	TypeConnect   Type = 9  // host -> agent, JSON Connect
	TypeConnected Type = 10 // agent -> host, no payload; raw bytes follow
	TypeResize    Type = 11 // host -> agent, JSON Size
	TypeCredit    Type = 12 // agent -> host, JSON Credit
	TypeSetup     Type = 13 // host -> agent, JSON Setup
	TypeDone      Type = 14 // agent -> host, no payload
	TypeFreeze    Type = 15 // host -> agent, JSON Freeze
	TypeThaw      Type = 16 // host -> agent, JSON Thaw
)

// String returns the type's name, or "type N" for an unknown one.
func (t Type) String() string {
	switch t {
	case TypeHello:
		return "hello"
	case TypeExec:
		return "exec"
	case TypeStdin:
		return "stdin"
	case TypeStdinEOF:
		return "stdin-eof"
	case TypeStdout:
		return "stdout"
	case TypeStderr:
		return "stderr"
	case TypeExit:
		return "exit"
	case TypeError:
		return "error"
	case TypeConnect:
		return "connect"
	case TypeConnected:
		return "connected"
	case TypeResize:
		return "resize"
	case TypeCredit:
		return "credit"
	case TypeSetup:
		return "setup"
	case TypeDone:
		return "done"
	case TypeFreeze:
		return "freeze"
	case TypeThaw:
		return "thaw"
	}
	return fmt.Sprintf("type %d", byte(t))
}

// Frame is one message of the protocol.
type Frame struct {
	Type    Type
	Payload []byte
}

// Unmarshal decodes the frame's JSON payload into v.
func (f Frame) Unmarshal(v any) error {
	return json.Unmarshal(f.Payload, v)
}

// Hello is the agent's greeting, the first frame on every connection.
type Hello struct {
	Protocol int    `json:"protocol"`
	Version  string `json:"version"`
}

// ExecRequest asks the agent to run Argv, with no shell, as User in Dir. An
// empty User means root; Dir is absolute or starts with ~/, the user's home;
// an empty Dir means the workdir the last Setup configured when it is a
// directory, else the user's home, else "/". With Pty the command runs on a
// pseudo-terminal sized Rows by Cols with TERM set to Term; an empty Term
// means xterm and a zero size means 24 by 80. Term, Rows and Cols only
// matter with Pty. Hook, when set, names the hook the command belongs to,
// on_create, on_start, on_secrets or on_data_create, and becomes HVM_HOOK
// in its environment; any other name is refused. The command's environment
// is the agent's base, then the env file Setup wrote, then the exported
// secrets, then Env, then HVM_HOOK, then TERM with Pty.
type ExecRequest struct {
	Argv []string `json:"argv"`
	User string   `json:"user"`
	Dir  string   `json:"dir"`
	Pty  bool     `json:"pty,omitempty"`
	Term string   `json:"term,omitempty"`
	Rows uint16   `json:"rows,omitempty"`
	Cols uint16   `json:"cols,omitempty"`
	Hook string   `json:"hook,omitempty"`
	// Env is NAME=value entries in order, each name a variable name, whose
	// $NAME the agent expands against the environment built so far, an
	// unknown name giving ""; an entry replaces an earlier one of its name.
	Env []string `json:"env,omitempty"`
}

// Connect asks the agent to open a raw byte pipe to Port on the guest's
// loopback.
type Connect struct {
	Port int `json:"port"`
}

// Mount asks for the ext4 filesystem labelled Label at Path.
type Mount struct {
	Label string `json:"label"`
	Path  string `json:"path"`
}

// Setup asks the agent to make the guest match it: apply Identity, then
// write the environment, then mount Mounts in order, then write exactly
// Secrets for User, the default login user ("" means root), before the host
// goes on. A zero Identity is not applied. The environment is ImageEnv, the
// image's NAME=value entries, Env, the YAML's in name order, whose $NAME
// the agent expands, and Workdir, the default directory of an exec; the
// agent writes them to /etc/hvm/env and /etc/hvm/workdir, and an empty one
// removes its file.
type Setup struct {
	Mounts   []Mount  `json:"mounts"`
	Secrets  []Secret `json:"secrets"`
	User     string   `json:"user"`
	Identity Identity `json:"identity"`
	ImageEnv []string `json:"image_env,omitempty"`
	Env      []string `json:"env,omitempty"`
	Workdir  string   `json:"workdir,omitempty"`
}

// Identity is what Finalize bakes into /etc at build time, re-asserted at
// every start so that a cloned disk takes its workspace's name and DNS.
type Identity struct {
	Hostname string   `json:"hostname"`
	DNS      []string `json:"dns"`
}

// Secret is one runtime secret: a file named Name under /run/hvm/secrets
// holding Value and, with Export, an environment variable Name of login
// shells and exec sessions. With Path, an absolute path or one starting
// with ~/ for Owner's home, the agent also writes a copy there, owned by
// Owner, "" meaning the Setup's User, with the permission bits Mode, 0
// meaning 0600. With SSHKey, the value is an unencrypted private key,
// OpenSSH or PEM, the agent also loads into its ssh agent under the
// secret's name.
type Secret struct {
	Name   string `json:"name"`
	Export bool   `json:"export"`
	Value  []byte `json:"value"`
	Path   string `json:"path,omitempty"`
	Owner  string `json:"owner,omitempty"`
	Mode   uint32 `json:"mode,omitempty"`
	SSHKey bool   `json:"ssh_key,omitempty"`
}

// Freeze asks the agent to flush every filesystem and freeze the ones at
// Paths, the data mounts, in order, so that a snapshot taken after the reply
// leaves disks a cold boot recovers with nothing committed lost. The root
// filesystem is only flushed, never frozen. Answered with Done or Error.
type Freeze struct {
	Paths []string `json:"paths"`
}

// Thaw undoes a Freeze of the mounts at Paths, thawing them in order, then
// steps the guest's clock forward to Now, the host's time in Unix
// nanoseconds when the request was built, if the guest is behind by more
// than a second; 0 means no step. Answered with Done or Error.
type Thaw struct {
	Paths []string `json:"paths"`
	Now   int64    `json:"now,omitempty"`
}

// Size is a terminal size, carried by a Resize frame.
type Size struct {
	Rows uint16 `json:"rows"`
	Cols uint16 `json:"cols"`
}

// Credit grants the host Bytes more bytes of Stdin.
type Credit struct {
	Bytes int `json:"bytes"`
}

// Exit carries the exit code of the command the agent ran.
type Exit struct {
	Code int `json:"code"`
}

// Error reports why the agent could not run or finish a command.
type Error struct {
	Message string `json:"message"`
}

// Encoder writes frames to a writer. It is safe for concurrent use.
type Encoder struct {
	w  io.Writer
	mu sync.Mutex
}

// NewEncoder returns an Encoder writing to w.
func NewEncoder(w io.Writer) *Encoder {
	return &Encoder{w: w}
}

// Write sends f, header and payload in a single call to the underlying
// writer. A payload over MaxPayload fails with ErrFrameTooLarge and writes
// nothing.
func (e *Encoder) Write(f Frame) error {
	if len(f.Payload) > MaxPayload {
		return ErrFrameTooLarge
	}
	buf := make([]byte, headerLen+len(f.Payload))
	buf[0] = byte(f.Type)
	binary.BigEndian.PutUint32(buf[1:headerLen], uint32(len(f.Payload)))
	copy(buf[headerLen:], f.Payload)

	e.mu.Lock()
	defer e.mu.Unlock()
	_, err := e.w.Write(buf)
	return err
}

// WriteJSON sends a frame of type t whose payload is v encoded as JSON.
func (e *Encoder) WriteJSON(t Type, v any) error {
	payload, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return e.Write(Frame{Type: t, Payload: payload})
}

// Decoder reads frames from a reader. It is not safe for concurrent use.
type Decoder struct {
	r io.Reader
}

// NewDecoder returns a Decoder reading from r.
func NewDecoder(r io.Reader) *Decoder {
	return &Decoder{r: r}
}

// Read returns the next frame. It returns io.EOF only when the reader ends at
// a frame boundary and io.ErrUnexpectedEOF when it ends mid-frame. A length
// over MaxPayload fails with ErrFrameTooLarge before any payload byte is
// read. The payload of an empty frame is nil.
func (d *Decoder) Read() (Frame, error) {
	var hdr [headerLen]byte
	if _, err := io.ReadFull(d.r, hdr[:]); err != nil {
		return Frame{}, err
	}
	f := Frame{Type: Type(hdr[0])}
	n := binary.BigEndian.Uint32(hdr[1:])
	if n > MaxPayload {
		return Frame{}, ErrFrameTooLarge
	}
	if n == 0 {
		return f, nil
	}
	f.Payload = make([]byte, n)
	if _, err := io.ReadFull(d.r, f.Payload); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return Frame{}, err
	}
	return f, nil
}
