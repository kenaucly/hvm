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

// ReservedNames are the variables the agent sets for every exec; a secret
// may not take one of these names.
var ReservedNames = []string{"PATH", "HOME", "USER", "LANG", "TERM", "HVM_WORKSPACE"}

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

// Source says where a secret's value comes from; exactly one field is set.
type Source struct {
	Env     string `yaml:"env"`
	File    string `yaml:"file"` // absolute after Load or LoadSecrets
	Command string `yaml:"command"`
	Value   string `yaml:"value"` // hvm.secrets.yaml only
}

// kinds lists the fields of s that are set, in the order env, file,
// command, value.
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
	if k := s.kinds(); len(k) > 1 {
		return fmt.Errorf("secret %s: %s and %s given; use one", name, k[0], k[1])
	}
	return nil
}

// UnmarshalYAML decodes a source mapping, refusing unknown keys.
func (s *Source) UnmarshalYAML(node *yaml.Node) error {
	var raw struct {
		Env     string `yaml:"env"`
		File    string `yaml:"file"`
		Command string `yaml:"command"`
		Value   string `yaml:"value"`
	}
	if err := node.Decode(&raw); err != nil {
		return err
	}
	if err := knownKeys(node, "spec.Source", "env", "file", "command", "value"); err != nil {
		return err
	}
	*s = Source(raw)
	return nil
}

// Secret is one entry of hvm.yaml's secrets list.
type Secret struct {
	Name   string `yaml:"name"`
	Export bool   `yaml:"export"`
	Source `yaml:",inline"`
}

// UnmarshalYAML decodes a secrets list entry, refusing unknown keys. It
// shadows the method promoted from Source.
func (s *Secret) UnmarshalYAML(node *yaml.Node) error {
	var raw struct {
		Name    string `yaml:"name"`
		Export  bool   `yaml:"export"`
		Env     string `yaml:"env"`
		File    string `yaml:"file"`
		Command string `yaml:"command"`
		Value   string `yaml:"value"`
	}
	if err := node.Decode(&raw); err != nil {
		return err
	}
	if err := knownKeys(node, "spec.Secret", "name", "export", "env", "file", "command", "value"); err != nil {
		return err
	}
	*s = Secret{Name: raw.Name, Export: raw.Export, Source: Source{Env: raw.Env, File: raw.File, Command: raw.Command, Value: raw.Value}}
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
	}
	return errs
}

// resolveFile expands a leading ~ in p to the home directory and resolves a
// relative result against base. An empty p stays empty.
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
// strict, file paths resolved against the file's directory with ~ expanded.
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
		if s.File, err = resolveFile(name, filepath.Dir(abs), s.File); err != nil {
			errs = append(errs, err)
			continue
		}
		m[name] = s
	}
	if err := errors.Join(errs...); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return m, nil
}

// CheckOverrides fails for a name in overrides that decls does not declare.
func CheckOverrides(decls []Secret, overrides map[string]Source) error {
	declared := map[string]bool{}
	for _, d := range decls {
		declared[d.Name] = true
	}
	var undeclared []string
	for name := range overrides {
		if !declared[name] {
			undeclared = append(undeclared, name)
		}
	}
	slices.Sort(undeclared)
	var errs []error
	for _, name := range undeclared {
		errs = append(errs, fmt.Errorf("hvm.secrets.yaml: secret %s is not declared in hvm.yaml", name))
	}
	return errors.Join(errs...)
}
