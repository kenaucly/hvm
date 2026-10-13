// Package contexts stores the named remote hosts that hvm can drive over ssh,
// in one YAML file per user, and which of them is current.
package contexts

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"

	"gopkg.in/yaml.v3"
)

// DefaultSocket is hvmd's socket on a host, used when a context names none.
const DefaultSocket = "/run/hvm/hvmd.sock"

// Default is the implicit local context: it is never stored and means the
// local socket.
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
}

// file is the YAML shape of the contexts file.
type file struct {
	Current  string                 `yaml:"current,omitempty"`
	Contexts map[string]fileContext `yaml:"contexts,omitempty"`
}

// fileContext is one entry of the contexts file.
type fileContext struct {
	SSH    string `yaml:"ssh"`
	Socket string `yaml:"socket"`
}

// Path is the contexts file for this environment: $XDG_CONFIG_HOME/hvm/contexts.yaml,
// else $HOME/.config/hvm/contexts.yaml; an error when neither variable is set.
func Path(getenv func(string) string) (string, error) {
	if dir := getenv("XDG_CONFIG_HOME"); dir != "" {
		return filepath.Join(dir, "hvm", "contexts.yaml"), nil
	}
	if home := getenv("HOME"); home != "" {
		return filepath.Join(home, ".config", "hvm", "contexts.yaml"), nil
	}
	return "", errors.New("neither $XDG_CONFIG_HOME nor $HOME is set")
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
	path     string
	current  string // "" means Default
	contexts map[string]Context
}

// Load reads path; a missing file is an empty store. Every error reads
// "contexts file PATH: ...". Entries are validated as by Add.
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
		return nil, s.fileError(err)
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
		u, err := ParseURL(fc.SSH)
		if err != nil {
			return nil, s.fileError(err)
		}
		c := Context{SSH: u, Socket: fc.Socket}
		if err := check(name, &c); err != nil {
			return nil, s.fileError(err)
		}
		s.contexts[name] = c
	}
	return s, nil
}

// fileError prefixes err with the contexts file's path.
func (s *Store) fileError(err error) error {
	return fmt.Errorf("contexts file %s: %w", s.path, err)
}

// Save writes the store to its file atomically, through a temp file in the
// same directory, with mode 0600, creating the directory with mode 0700.
func (s *Store) Save() error {
	f := file{Current: s.current, Contexts: map[string]fileContext{}}
	for name, c := range s.contexts {
		f.Contexts[name] = fileContext{SSH: c.SSH.String(), Socket: c.Socket}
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
