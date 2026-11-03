package spec

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// ReservedNames are the variables the agent sets for every exec, HVM_HOOK,
// which it sets after the secrets for a hook, and the two variables of the
// in-guest ssh agent; a secret may not take one of these names.
var ReservedNames = []string{"PATH", "HOME", "USER", "LANG", "TERM", "HVM_WORKSPACE", "HVM_HOOK", "SSH_AUTH_SOCK", "SSH_AUTH_SOCK_FORWARDED"}

// SecretNamePattern is what a secret name must match.
var SecretNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// MaxSecretName is the longest secret name in bytes.
const MaxSecretName = 64

// CheckSecretName returns the first of the invalid-name, too-long and
// reserved errors for the name at index i, or nil.
func CheckSecretName(i int, name string) error {
	switch {
	case !SecretNamePattern.MatchString(name):
		return fmt.Errorf("secrets[%d].name: %q is not a valid name; use letters, digits and _", i, name)
	case len(name) > MaxSecretName:
		return fmt.Errorf("secrets[%d].name: %s is longer than %d bytes", i, name, MaxSecretName)
	case slices.Contains(ReservedNames, name):
		return fmt.Errorf("secrets[%d].name: %s is reserved", i, name)
	}
	return nil
}

// DefaultSecretMode is the permissions of a secret's copy at its path when
// the declaration gives no mode.
const DefaultSecretMode = "0600"

// secretModePattern is what a secret's mode must match: three or four octal
// digits from 0400 to 0777.
var secretModePattern = regexp.MustCompile(`^0?[4-7][0-7]{2}$`)

// guestReserved are the guest directories a secret's path must not lie in.
// /var/lib/hvm holds the agent's record of the copies it wrote.
var guestReserved = []string{"/run/hvm", "/var/lib/hvm", "/proc", "/sys", "/dev"}

// CheckSecretTarget returns the first violation of the path, owner and mode
// of the secret at index i, or nil. Path holds no newline, as the agent
// records the copies it wrote one path per line; it is absolute or starts
// with ~/, and is clean: the part after ~ for the latter. An absolute path
// must not be / and must not lie in a guestReserved directory. Owner and
// mode need path; the owner itself is checked in the guest.
func CheckSecretTarget(i int, path, owner, mode string) error {
	if path == "" {
		switch {
		case owner != "":
			return fmt.Errorf("secrets[%d].owner: needs path", i)
		case mode != "":
			return fmt.Errorf("secrets[%d].mode: needs path", i)
		}
		return nil
	}
	if strings.Contains(path, "\n") {
		return fmt.Errorf("secrets[%d].path: must not contain a newline", i)
	}
	p := path
	if strings.HasPrefix(path, "~/") {
		p = path[1:]
	}
	switch {
	case !filepath.IsAbs(p):
		return fmt.Errorf("secrets[%d].path: %q is not absolute; use /... or ~/...", i, path)
	case filepath.Clean(p) != p:
		return fmt.Errorf("secrets[%d].path: must be a clean path, got %q", i, path)
	case p == "/":
		return fmt.Errorf("secrets[%d].path: must not be /", i)
	}
	if p == path {
		for _, r := range guestReserved {
			if p == r || strings.HasPrefix(p, r+"/") {
				return fmt.Errorf("secrets[%d].path: %s is inside %s", i, path, r)
			}
		}
	}
	if mode != "" && !secretModePattern.MatchString(mode) {
		return fmt.Errorf("secrets[%d].mode: %q is not three or four octal digits from 0400 to 0777", i, mode)
	}
	return nil
}

// SecretTargets finds secrets that declare the same file. A ~/ path is
// the owner's home, so it keys on the owner as written, "" being the
// default user, and the path with the part after ~ cleaned; an absolute
// path keys on itself whatever its owner. The CLI cannot know the guest's
// home directories, so ~/a and /root/a do not collide.
type SecretTargets map[[2]string]int

// Check returns "secrets[i].path: duplicate of secrets[j]" when the secret
// at an earlier index j declared the same file as path for owner, and
// otherwise notes it for i and returns nil. An empty path is never a
// duplicate.
func (t SecretTargets) Check(i int, path, owner string) error {
	if path == "" {
		return nil
	}
	key := [2]string{"", path}
	if strings.HasPrefix(path, "~/") {
		key = [2]string{owner, "~" + filepath.Clean(path[1:])}
	}
	if j, ok := t[key]; ok {
		return fmt.Errorf("secrets[%d].path: duplicate of secrets[%d]", i, j)
	}
	t[key] = i
	return nil
}

// Source says where a secret's value comes from; exactly one of Env, File,
// Command and Value is set. Passphrase, allowed only on a secret flagged
// ssh_key, is the source of the passphrase the CLI decrypts the key with;
// it is not a kind of the source and has no Passphrase of its own.
type Source struct {
	Env        string  `yaml:"env"`
	File       string  `yaml:"file"` // absolute after Load or LoadSecrets
	Command    string  `yaml:"command"`
	Value      string  `yaml:"value"` // hvm.secrets.yaml only
	Passphrase *Source `yaml:"passphrase"`
}

// kinds lists the fields of s that are set, in the order env, file,
// command, value; Passphrase is not one of them.
func (s Source) kinds() []string {
	var k []string
	for _, f := range []struct{ name, v string }{{"env", s.Env}, {"file", s.File}, {"command", s.Command}, {"value", s.Value}} {
		if f.v != "" {
			k = append(k, f.name)
		}
	}
	return k
}

// Kind returns "env", "file", "command", "value" or "" for an empty Source.
func (s Source) Kind() string {
	if k := s.kinds(); len(k) > 0 {
		return k[0]
	}
	return ""
}

// checkOne returns the violation for a secret named name whose source sets
// more than one field, or nil.
func (s Source) checkOne(name string) error {
	return s.checkKinds("secret " + name)
}

// checkKinds returns "prefix: K1 and K2 given; use one" when s sets more
// than one field, or nil.
func (s Source) checkKinds(prefix string) error {
	if k := s.kinds(); len(k) > 1 {
		return fmt.Errorf("%s: %s and %s given; use one", prefix, k[0], k[1])
	}
	return nil
}

// checkPassphrase returns the first violation of s as a passphrase source,
// each message starting with prefix: a passphrase of its own, no field set,
// more than one, or an env that is not a variable name; nil for a nil s.
func (s *Source) checkPassphrase(prefix string) error {
	switch {
	case s == nil:
		return nil
	case s.Passphrase != nil:
		return fmt.Errorf("%s: passphrase is not allowed here", prefix)
	case s.Kind() == "":
		return fmt.Errorf("%s: one of env, file, command, value is required", prefix)
	}
	if err := s.checkKinds(prefix); err != nil {
		return err
	}
	if s.Env != "" && !SecretNamePattern.MatchString(s.Env) {
		return fmt.Errorf("%s: env %q is not a valid variable name; use letters, digits and _", prefix, s.Env)
	}
	return nil
}

// UnmarshalYAML decodes a source mapping, refusing unknown keys. A nested
// passphrase decodes with this method too; checkPassphrase refuses one
// under a passphrase.
func (s *Source) UnmarshalYAML(node *yaml.Node) error {
	var raw struct {
		Env        string  `yaml:"env"`
		File       string  `yaml:"file"`
		Command    string  `yaml:"command"`
		Value      string  `yaml:"value"`
		Passphrase *Source `yaml:"passphrase"`
	}
	if err := node.Decode(&raw); err != nil {
		return err
	}
	if err := knownKeys(node, "spec.Source", "env", "file", "command", "value", "passphrase"); err != nil {
		return err
	}
	*s = Source(raw)
	return nil
}

// Secret is one entry of hvm.yaml's secrets list. Optional skips a source
// that does not resolve instead of failing; Path is where the guest keeps a
// copy of the value, owned by Owner with permissions Mode. SSHKey says the
// value is a private key, OpenSSH or PEM, for the in-guest ssh agent,
// unencrypted unless Passphrase names the source of its passphrase, which
// the CLI decrypts it with. BuildOnly says only the image build sees the
// value, never the guest.
type Secret struct {
	Name      string `yaml:"name"`
	Export    bool   `yaml:"export"`
	Optional  bool   `yaml:"optional"`
	Path      string `yaml:"path"`
	Owner     string `yaml:"owner"`
	Mode      string `yaml:"mode"`
	SSHKey    bool   `yaml:"ssh_key"`
	BuildOnly bool   `yaml:"build_only"`
	Source    `yaml:",inline"`
}

// UnmarshalYAML decodes a secrets list entry, refusing unknown keys. It
// shadows the method promoted from Source.
func (s *Secret) UnmarshalYAML(node *yaml.Node) error {
	var raw struct {
		Name       string  `yaml:"name"`
		Export     bool    `yaml:"export"`
		Optional   bool    `yaml:"optional"`
		Path       string  `yaml:"path"`
		Owner      string  `yaml:"owner"`
		Mode       string  `yaml:"mode"`
		SSHKey     bool    `yaml:"ssh_key"`
		BuildOnly  bool    `yaml:"build_only"`
		Env        string  `yaml:"env"`
		File       string  `yaml:"file"`
		Command    string  `yaml:"command"`
		Value      string  `yaml:"value"`
		Passphrase *Source `yaml:"passphrase"`
	}
	if err := node.Decode(&raw); err != nil {
		return err
	}
	if err := knownKeys(node, "spec.Secret", "name", "export", "optional", "path", "owner", "mode", "ssh_key", "build_only", "env", "file", "command", "value", "passphrase"); err != nil {
		return err
	}
	*s = Secret{
		Name: raw.Name, Export: raw.Export, Optional: raw.Optional,
		Path: raw.Path, Owner: raw.Owner, Mode: raw.Mode, SSHKey: raw.SSHKey, BuildOnly: raw.BuildOnly,
		Source: Source{Env: raw.Env, File: raw.File, Command: raw.Command, Value: raw.Value, Passphrase: raw.Passphrase},
	}
	return nil
}

// knownKeys refuses a key of the mapping node that is not in keys, since
// node.Decode does not know the decoder's KnownFields setting.
func knownKeys(node *yaml.Node, typ string, keys ...string) error {
	if node.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		if k := node.Content[i].Value; !slices.Contains(keys, k) {
			return fmt.Errorf("line %d: field %s not found in type %s", node.Content[i].Line, k, typ)
		}
	}
	return nil
}

// validateSecrets returns the violations of the secrets list of hvm.yaml.
func validateSecrets(secrets []Secret) []error {
	var errs []error
	seen := map[string]bool{}
	targets := SecretTargets{}
	for i, s := range secrets {
		if err := CheckSecretName(i, s.Name); err != nil {
			errs = append(errs, err)
		} else if seen[s.Name] {
			errs = append(errs, fmt.Errorf("secrets[%d].name: %s is declared twice", i, s.Name))
		}
		seen[s.Name] = true
		if err := s.checkOne(s.Name); err != nil {
			errs = append(errs, err)
		}
		if s.Env != "" && !SecretNamePattern.MatchString(s.Env) {
			errs = append(errs, fmt.Errorf("secrets[%d].env: %q is not a valid variable name; use letters, digits and _", i, s.Env))
		}
		if s.Value != "" {
			errs = append(errs, fmt.Errorf("secret %s: value is not allowed here; put it in hvm.secrets.yaml", s.Name))
		}
		if s.Passphrase != nil && !s.SSHKey {
			errs = append(errs, fmt.Errorf("secrets[%d].passphrase: needs ssh_key", i))
		} else if err := s.Passphrase.checkPassphrase(fmt.Sprintf("secrets[%d].passphrase", i)); err != nil {
			errs = append(errs, err)
		} else if s.Passphrase != nil && s.Passphrase.Value != "" {
			errs = append(errs, fmt.Errorf("secret %s: passphrase: value is not allowed here; put it in hvm.secrets.yaml", s.Name))
		}
		if s.BuildOnly && (s.Export || s.Path != "" || s.Owner != "" || s.Mode != "" || s.SSHKey) {
			errs = append(errs, fmt.Errorf("secrets[%d]: build_only takes no export, path, owner, mode or ssh_key", i))
		} else if err := CheckSecretTarget(i, s.Path, s.Owner, s.Mode); err != nil {
			errs = append(errs, err)
		} else if err := targets.Check(i, s.Path, s.Owner); err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}

// resolveFile expands a leading ~ in p to the home directory and resolves a
// relative result against base, its error prefixed "secret name: ". An
// empty p stays empty.
func resolveFile(name, base, p string) (string, error) {
	if p == "" {
		return "", nil
	}
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("secret %s: %w", name, err)
		}
		p = filepath.Join(home, p[1:])
	}
	return resolve(base, p), nil
}

// LoadSecrets reads an hvm.secrets.yaml: a mapping from name to Source,
// strict, file paths, a passphrase's too, resolved against the file's
// directory with ~ expanded.
// A missing file is the os.Open error, which wraps fs.ErrNotExist.
func LoadSecrets(path string) (map[string]Source, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	f, err := os.Open(abs)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	m := map[string]Source{}
	dec := yaml.NewDecoder(f)
	dec.KnownFields(true)
	if err := dec.Decode(&m); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	var extra any
	if err := dec.Decode(&extra); err == nil {
		return nil, fmt.Errorf("%s: more than one YAML document", path)
	} else if !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s: %w", path, err)
	}

	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	slices.Sort(names)
	var errs []error
	for _, name := range names {
		s := m[name]
		if s.Kind() == "" {
			errs = append(errs, fmt.Errorf("secret %s: one of env, file, command, value is required", name))
			continue
		}
		if err := s.checkOne(name); err != nil {
			errs = append(errs, err)
			continue
		}
		if s.Env != "" && !SecretNamePattern.MatchString(s.Env) {
			errs = append(errs, fmt.Errorf("secret %s: env %q is not a valid variable name; use letters, digits and _", name, s.Env))
			continue
		}
		if err := s.Passphrase.checkPassphrase("secret " + name + ": passphrase"); err != nil {
			errs = append(errs, err)
			continue
		}
		if s.File, err = resolveFile(name, filepath.Dir(abs), s.File); err != nil {
			errs = append(errs, err)
			continue
		}
		if s.Passphrase != nil {
			p := *s.Passphrase
			if p.File, err = resolveFile(name+": passphrase", filepath.Dir(abs), p.File); err != nil {
				errs = append(errs, err)
				continue
			}
			s.Passphrase = &p
		}
		m[name] = s
	}
	if err := errors.Join(errs...); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return m, nil
}

// CheckOverrides fails for a name in overrides that decls does not declare,
// and for an override with a passphrase whose declaration is not flagged
// ssh_key; LoadSecrets has checked the rest of an override's passphrase.
func CheckOverrides(decls []Secret, overrides map[string]Source) error {
	declared := map[string]*Secret{}
	for i := range decls {
		declared[decls[i].Name] = &decls[i]
	}
	names := make([]string, 0, len(overrides))
	for name := range overrides {
		names = append(names, name)
	}
	slices.Sort(names)
	var errs []error
	for _, name := range names {
		switch d := declared[name]; {
		case d == nil:
			errs = append(errs, fmt.Errorf("hvm.secrets.yaml: secret %s is not declared in hvm.yaml", name))
		case overrides[name].Passphrase != nil && !d.SSHKey:
			errs = append(errs, fmt.Errorf("hvm.secrets.yaml: secret %s: passphrase: needs ssh_key", name))
		}
	}
	return errors.Join(errs...)
}
