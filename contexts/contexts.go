// Package contexts stores the named remote hosts that hvm can drive over ssh,
// in one YAML file per user, and which of them is current.
package contexts

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// DefaultSocket is hvmd's socket on a host, used when a context names none.
const DefaultSocket = "/run/hvm/hvmd.sock"

// Default is the implicit local context: it means the local socket and is
// never stored as a Context; the file may hold an entry for it that sets only
// its user.
const Default = "default"

// ErrNotFound is the error for a context name that is not stored, wrapped as
// `unknown context "x"`.
var ErrNotFound = errors.New("unknown context")

// ErrExists is the error for adding a name that is already stored, wrapped as
// `context already exists: "x"`.
var ErrExists = errors.New("context already exists")

// namePattern is the workspace name rule of package spec.
var namePattern = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,29}[a-z0-9])?$`) // a DNS label of at most 31 characters

// Context is a remote host reached over ssh.
type Context struct {
	SSH    *url.URL // ssh://[user@]host[:port]
	Socket string   // absolute path of hvmd's socket on that host
	User   string   // the guest user hvm ssh logs in as, "" for the image's default
}

// file is the YAML shape of the contexts file.
type file struct {
	Current  string                 `yaml:"current,omitempty"`
	Contexts map[string]fileContext `yaml:"contexts,omitempty"`
}

// fileContext is one entry of the contexts file. The Default entry has only
// User, so SSH and Socket are omitted when empty.
type fileContext struct {
	SSH    string `yaml:"ssh,omitempty"`
	Socket string `yaml:"socket,omitempty"`
	User   string `yaml:"user,omitempty"`
}

// ConfigDir is hvm's configuration directory: $XDG_CONFIG_HOME/hvm, else
// $HOME/.config/hvm; an error when neither variable is set.
func ConfigDir(getenv func(string) string) (string, error) {
	if dir := getenv("XDG_CONFIG_HOME"); dir != "" {
		return filepath.Join(dir, "hvm"), nil
	}
	if home := getenv("HOME"); home != "" {
		return filepath.Join(home, ".config", "hvm"), nil
	}
	return "", errors.New("neither $XDG_CONFIG_HOME nor $HOME is set")
}

// Path is the contexts file for this environment: contexts.yaml in ConfigDir.
func Path(getenv func(string) string) (string, error) {
	dir, err := ConfigDir(getenv)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "contexts.yaml"), nil
}

// ParseURL validates an ssh URL: scheme ssh, a host, optional user and port,
// no password, path, query or fragment.
func ParseURL(s string) (*url.URL, error) {
	u, err := url.Parse(s)
	if err != nil {
		var uerr *url.Error
		if errors.As(err, &uerr) {
			err = uerr.Err
		}
		return nil, fmt.Errorf("ssh url %q: %w", s, err)
	}
	if err := checkURL(u); err != nil {
		return nil, fmt.Errorf("ssh url %q: %w", s, err)
	}
	return u, nil
}

// checkURL applies ParseURL's rules to a parsed URL.
func checkURL(u *url.URL) error {
	switch {
	case u.Scheme != "ssh":
		return errors.New("scheme must be ssh")
	case u.Hostname() == "":
		return errors.New("missing host")
	case u.Opaque != "" || u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "":
		return errors.New("path, query and fragment are not allowed")
	}
	if u.User != nil {
		if _, ok := u.User.Password(); ok {
			return errors.New("password not supported")
		}
	}
	return nil
}

// ValidName reports whether name may name a context (the workspace name rule).
func ValidName(name string) bool {
	return namePattern.MatchString(name)
}

// check validates a context to be stored as name and fills in its default
// socket.
func check(name string, c *Context) error {
	if name == Default || !ValidName(name) {
		return fmt.Errorf("invalid context name %q", name)
	}
	if c.SSH == nil {
		return errors.New("missing ssh url")
	}
	if err := checkURL(c.SSH); err != nil {
		return fmt.Errorf("ssh url %q: %w", c.SSH, err)
	}
	if c.Socket == "" {
		c.Socket = DefaultSocket
	}
	if !path.IsAbs(c.Socket) {
		return fmt.Errorf("socket %q: not an absolute path", c.Socket)
	}
	return nil
}

// Store is the contents of one contexts file.
type Store struct {
	path        string
	current     string // "" means Default
	contexts    map[string]Context
	defaultUser string   // the Default entry's user, "" when there is none
	unknown     []string // the file's fields this hvm does not know, sorted
}

// Load reads path; a missing file is an empty store. Every error reads
// "contexts file PATH: ...". Entries are validated as by Add, except the
// Default entry, which may set only its user. Fields this hvm does not know
// are ignored and listed by Unknown.
func Load(path string) (*Store, error) {
	s := &Store{path: path, contexts: map[string]Context{}}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, s.fileError(err)
	}
	var f file
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&f); err != nil && err != io.EOF {
		// A file a newer hvm wrote may hold fields this one does not know:
		// it is read without them, and Save refuses to drop them.
		if s.unknown = unknownFields(b); len(s.unknown) == 0 {
			return nil, s.fileError(err)
		}
		f = file{}
		if err := yaml.Unmarshal(b, &f); err != nil {
			return nil, s.fileError(err)
		}
	}
	if f.Current != Default {
		s.current = f.Current
	}
	names := make([]string, 0, len(f.Contexts))
	for name := range f.Contexts {
		names = append(names, name)
	}
	sort.Strings(names) // the first bad entry in name order is the one reported
	for _, name := range names {
		fc := f.Contexts[name]
		if name == Default {
			if fc.SSH != "" || fc.Socket != "" {
				return nil, s.fileError(fmt.Errorf("context %q: only user may be set", name))
			}
			s.defaultUser = fc.User
			continue
		}
		u, err := ParseURL(fc.SSH)
		if err != nil {
			return nil, s.fileError(err)
		}
		c := Context{SSH: u, Socket: fc.Socket, User: fc.User}
		if err := check(name, &c); err != nil {
			return nil, s.fileError(err)
		}
		s.contexts[name] = c
	}
	return s, nil
}

// unknownFields returns the keys of the YAML document b outside the file's
// shape, as sorted dotted paths: top-level keys other than current and
// contexts, and keys of a context entry other than ssh, socket and user. It
// returns nil for a document it cannot parse or that is not a mapping.
func unknownFields(b []byte) []string {
	var doc yaml.Node
	if err := yaml.Unmarshal(b, &doc); err != nil || len(doc.Content) == 0 {
		return nil
	}
	var unknown []string
	top := doc.Content[0]
	for k, v := range mappingPairs(top) {
		switch k.Value {
		case "current":
		case "contexts":
			for name, entry := range mappingPairs(v) {
				for field := range mappingPairs(entry) {
					switch field.Value {
					case "ssh", "socket", "user":
					default:
						unknown = append(unknown, "contexts."+name.Value+"."+field.Value)
					}
				}
			}
		default:
			unknown = append(unknown, k.Value)
		}
	}
	sort.Strings(unknown)
	return unknown
}

// mappingPairs yields the key and value nodes of n when n is a mapping, and
// nothing otherwise.
func mappingPairs(n *yaml.Node) iter.Seq2[*yaml.Node, *yaml.Node] {
	return func(yield func(*yaml.Node, *yaml.Node) bool) {
		if n.Kind != yaml.MappingNode {
			return
		}
		for i := 0; i+1 < len(n.Content); i += 2 {
			if !yield(n.Content[i], n.Content[i+1]) {
				return
			}
		}
	}
}

// Unknown returns the fields of the file this hvm does not know, as
// sorted dotted paths such as "theme" or "contexts.box.color".
func (s *Store) Unknown() []string {
	return s.unknown
}

// fileError prefixes err with the contexts file's path.
func (s *Store) fileError(err error) error {
	return fmt.Errorf("contexts file %s: %w", s.path, err)
}

// Save writes the store to its file atomically, through a temp file in the
// same directory, with mode 0600, creating the directory with mode 0700. The
// Default entry is written when its user is set. A store loaded with fields
// this hvm does not know is not written, so they are never dropped.
func (s *Store) Save() error {
	if len(s.unknown) > 0 {
		return s.fileError(fmt.Errorf("fields this hvm does not know: %s; upgrade hvm to change contexts", strings.Join(s.unknown, ", ")))
	}
	f := file{Current: s.current, Contexts: map[string]fileContext{}}
	for name, c := range s.contexts {
		f.Contexts[name] = fileContext{SSH: c.SSH.String(), Socket: c.Socket, User: c.User}
	}
	if s.defaultUser != "" {
		f.Contexts[Default] = fileContext{User: s.defaultUser}
	}
	b, err := yaml.Marshal(f)
	if err != nil {
		return s.fileError(err)
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return s.fileError(err)
	}
	tmp, err := os.CreateTemp(dir, ".contexts-*")
	if err != nil {
		return s.fileError(err)
	}
	defer os.Remove(tmp.Name()) // fails harmlessly once renamed
	_, err = tmp.Write(b)
	if err == nil {
		err = tmp.Chmod(0o600)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), s.path)
	}
	if err != nil {
		return s.fileError(err)
	}
	return nil
}

// Add stores c as name, its socket defaulting to DefaultSocket. It fails with
// ErrExists for a stored name and with a validation error for an invalid
// name, Default, an invalid ssh URL or a relative socket.
func (s *Store) Add(name string, c Context) error {
	if _, ok := s.contexts[name]; ok {
		return fmt.Errorf("%w: %q", ErrExists, name)
	}
	if err := check(name, &c); err != nil {
		return err
	}
	s.contexts[name] = c
	return nil
}

// Remove forgets name, making Default current if name was. It fails with
// ErrNotFound for a name not stored and refuses Default.
func (s *Store) Remove(name string) error {
	if name == Default {
		return fmt.Errorf("invalid context name %q", name)
	}
	if _, ok := s.contexts[name]; !ok {
		return notFound(name)
	}
	delete(s.contexts, name)
	if s.current == name {
		s.current = ""
	}
	return nil
}

// Use makes name current: Default or a stored context, else ErrNotFound.
func (s *Store) Use(name string) error {
	if name == Default {
		s.current = ""
		return nil
	}
	if _, ok := s.contexts[name]; !ok {
		return notFound(name)
	}
	s.current = name
	return nil
}

// Get returns the stored context name, or ErrNotFound. Default is never
// stored, so it is ErrNotFound too; callers special-case it.
func (s *Store) Get(name string) (Context, error) {
	c, ok := s.contexts[name]
	if !ok {
		return Context{}, notFound(name)
	}
	return c, nil
}

// DefaultUser is the user of the Default entry, "" when there is none.
func (s *Store) DefaultUser() string {
	return s.defaultUser
}

// Current is the name of the current context, Default when none is set. It
// is returned as the file has it, even if no such context is stored.
func (s *Store) Current() string {
	if s.current == "" {
		return Default
	}
	return s.current
}

// Names lists Default, then the stored contexts sorted by name.
func (s *Store) Names() []string {
	names := make([]string, 0, len(s.contexts))
	for name := range s.contexts {
		names = append(names, name)
	}
	sort.Strings(names)
	return append([]string{Default}, names...)
}

// notFound is ErrNotFound for name.
func notFound(name string) error {
	return fmt.Errorf("%w %q", ErrNotFound, name)
}
