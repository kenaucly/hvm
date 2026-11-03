// Package secrets resolves the secrets an hvm.yaml declares into the values
// the CLI sends to hvmd, and checks a list of them; hvmd repeats the check on
// what it receives.
package secrets

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"

	"github.com/kenaucly/hvm/api"
	"github.com/kenaucly/hvm/internal/sshkey"
	"github.com/kenaucly/hvm/spec"
)

// MaxValue is the largest secret value in bytes.
const MaxValue = 64 << 10

// MaxTotal is the largest sum of a workspace's secret values in bytes.
const MaxTotal = 1 << 20

// maxCommand is the most of a command's output kept: MaxValue+1 bytes after
// the trailing newline is trimmed, enough for Check to see a value over
// MaxValue without the rest being held.
const maxCommand = MaxValue + 2

// Runner runs a command source: sh -c command in dir, returning stdout.
type Runner func(command, dir string) ([]byte, error)

// ShellRunner returns the Runner production uses, stderr passed to w and
// stdin from /dev/null; a non-zero exit is an *exec.ExitError. It keeps the
// first maxCommand bytes of stdout and discards the rest, so the command
// still runs to its end.
func ShellRunner(w io.Writer) Runner {
	return func(command, dir string) ([]byte, error) {
		out := &cappedBuffer{max: maxCommand}
		cmd := exec.Command("sh", "-c", command)
		cmd.Dir = dir
		cmd.Stdout = out
		cmd.Stderr = w
		err := cmd.Run()
		return out.buf.Bytes(), err
	}
}

// cappedBuffer keeps the first max bytes written to it and takes the rest
// without keeping it.
type cappedBuffer struct {
	buf bytes.Buffer
	max int
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if room := c.max - c.buf.Len(); room > 0 {
		c.buf.Write(p[:min(room, len(p))])
	}
	return len(p), nil
}

// Resolve resolves every declared secret, overrides first, then the
// declaration's own source, then env(name). dir is hvm.yaml's directory.
// A source with a passphrase gives a key decrypted with it, failing an
// optional secret too when the passphrase is wrong. An optional secret
// whose source or passphrase does not resolve is left out, its name added
// to skipped in declaration order; it fails on the first required secret
// it cannot resolve, and finishes with Check.
func Resolve(dir string, decls []spec.Secret, overrides map[string]spec.Source, env func(string) string, run Runner) (list []api.Secret, skipped []string, err error) {
	if err := spec.CheckOverrides(decls, overrides); err != nil {
		return nil, nil, err
	}
	list = make([]api.Secret, 0, len(decls))
	for _, d := range decls {
		src := source(d, overrides)
		v, passphrase, err := resolveWithPassphrase(src, dir, env, run)
		switch {
		case err != nil && d.Optional:
			skipped = append(skipped, d.Name)
			continue
		case err != nil:
			return nil, nil, fmt.Errorf("secret %s: %w", d.Name, err)
		}
		if v, err = decrypt(src, v, passphrase, d.Name); err != nil {
			return nil, nil, fmt.Errorf("secret %s: %w", d.Name, err)
		}
		list = append(list, api.Secret{Name: d.Name, Export: d.Export, SSHKey: d.SSHKey, BuildOnly: d.BuildOnly, Path: d.Path, Owner: d.Owner, Mode: d.Mode, Value: v})
	}
	if err := Check(list); err != nil {
		return nil, nil, err
	}
	return list, skipped, nil
}

// Status is whether one declared secret resolves on this machine, as Report
// gives it: never the value. Source is "env NAME", "file /abs/path",
// "command" or "value", and Passphrase the same for the source's
// passphrase, "" when it has none; Err is nil when the source resolves,
// else the resolve error without the "secret NAME: " prefix, a
// passphrase's prefixed "passphrase: ". For a secret flagged ssh_key whose
// source resolves, Err is sshkey.ErrWrongPassphrase when the passphrase
// does not decrypt the key, or the sentinel of sshkey.ParsePrivate when
// the value does not parse, and Optional is then false, as Resolve fails
// on it whether or not the declaration is optional.
type Status struct {
	Name       string
	Source     string
	Passphrase string
	Optional   bool
	Err        error
}

// Report resolves every declared secret as Resolve does, without stopping
// at a failure, and returns one Status per declaration in order. Values are
// read and dropped; a command source runs once. Its error is only
// CheckOverrides'.
func Report(dir string, decls []spec.Secret, overrides map[string]spec.Source, env func(string) string, run Runner) ([]Status, error) {
	if err := spec.CheckOverrides(decls, overrides); err != nil {
		return nil, err
	}
	list := make([]Status, 0, len(decls))
	for _, d := range decls {
		src := source(d, overrides)
		v, passphrase, err := resolveWithPassphrase(src, dir, env, run)
		optional := d.Optional
		if err == nil {
			if v, err = decrypt(src, v, passphrase, d.Name); err != nil {
				optional = false
			}
		}
		if err == nil && d.SSHKey {
			if _, err = sshkey.ParsePrivate(v); err != nil {
				optional = false
			}
		}
		st := Status{Name: d.Name, Source: describe(src), Optional: optional, Err: err}
		if src.Passphrase != nil {
			st.Passphrase = describe(*src.Passphrase)
		}
		list = append(list, st)
	}
	return list, nil
}

// source returns the source d resolves from: its override, else its own,
// else the variable named after it, the passphrase kept with it.
func source(d spec.Secret, overrides map[string]spec.Source) spec.Source {
	src, ok := overrides[d.Name]
	if !ok {
		src = d.Source
	}
	if src.Kind() == "" {
		src = spec.Source{Env: d.Name, Passphrase: src.Passphrase}
	}
	return src
}

// resolveWithPassphrase reads the value src names and, when src has a
// passphrase, the passphrase, else nil. A passphrase from a file loses one
// trailing newline, as a command's output does; one that does not resolve,
// is empty or is over MaxValue fails with an error prefixed "passphrase: ".
func resolveWithPassphrase(src spec.Source, dir string, env func(string) string, run Runner) (value, passphrase []byte, err error) {
	value, err = resolveOne(src, dir, env, run)
	if err != nil || src.Passphrase == nil {
		return value, nil, err
	}
	if passphrase, err = resolveOne(*src.Passphrase, dir, env, run); err != nil {
		return nil, nil, fmt.Errorf("passphrase: %w", err)
	}
	if src.Passphrase.Kind() == "file" {
		passphrase = bytes.TrimSuffix(passphrase, []byte("\n"))
	}
	if len(passphrase) == 0 {
		return nil, nil, errors.New("passphrase: value is empty")
	}
	if len(passphrase) > MaxValue {
		return nil, nil, fmt.Errorf("passphrase: value is longer than %d KiB", MaxValue>>10)
	}
	return value, passphrase, nil
}

// decrypt returns v decrypted with passphrase by sshkey.Decrypt, the key
// carrying comment, when src has a passphrase, and v as it is otherwise or
// when v is over MaxValue, which Check reports. It clears passphrase.
func decrypt(src spec.Source, v, passphrase []byte, comment string) ([]byte, error) {
	defer clear(passphrase)
	if src.Passphrase == nil || len(v) > MaxValue {
		return v, nil
	}
	return sshkey.Decrypt(v, passphrase, comment)
}

// describe renders src for Report without its value or command line.
func describe(src spec.Source) string {
	switch k := src.Kind(); k {
	case "env":
		return "env " + src.Env
	case "file":
		return "file " + src.File
	default:
		return k
	}
}

// resolveOne reads the value src names.
func resolveOne(src spec.Source, dir string, env func(string) string, run Runner) ([]byte, error) {
	switch src.Kind() {
	case "env":
		v := env(src.Env)
		if v == "" {
			return nil, fmt.Errorf("variable %s is not set", src.Env)
		}
		return []byte(v), nil
	case "file":
		f, err := os.Open(src.File)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		return io.ReadAll(io.LimitReader(f, MaxValue+1))
	case "command":
		out, err := run(src.Command, dir)
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() >= 0 {
			return nil, fmt.Errorf("command exited with status %d", exit.ExitCode())
		} else if err != nil {
			return nil, fmt.Errorf("command: %w", err)
		}
		out = bytes.TrimSuffix(out[:min(len(out), maxCommand)], []byte("\n"))
		if len(out) == 0 {
			return nil, errors.New("command printed nothing")
		}
		return out, nil
	default:
		return []byte(src.Value), nil
	}
}

// Check validates names, uniqueness, reserved names, the target fields and
// their uniqueness, the NUL rule for exported values, both size limits and
// that a value flagged ssh_key is an unencrypted private key, OpenSSH or
// PEM, parsed only when it is within the size limit so an oversized value
// gets the one error; the CLI and hvmd both call it.
func Check(list []api.Secret) error {
	var errs []error
	seen := map[string]bool{}
	targets := spec.SecretTargets{}
	total := 0
	for i, s := range list {
		if err := spec.CheckSecretName(i, s.Name); err != nil {
			errs = append(errs, err)
		} else if seen[s.Name] {
			errs = append(errs, fmt.Errorf("secrets[%d].name: %s is declared twice", i, s.Name))
		}
		seen[s.Name] = true
		if err := spec.CheckSecretTarget(i, s.Path, s.Owner, s.Mode); err != nil {
			errs = append(errs, err)
		} else if err := targets.Check(i, s.Path, s.Owner); err != nil {
			errs = append(errs, err)
		}
		if s.Export && bytes.IndexByte(s.Value, 0) >= 0 {
			errs = append(errs, fmt.Errorf("secret %s: exported value contains a NUL byte", s.Name))
		}
		if len(s.Value) > MaxValue {
			errs = append(errs, fmt.Errorf("secret %s: %d KiB is over the %d KiB limit", s.Name, (len(s.Value)+1023)/1024, MaxValue>>10))
		} else if s.SSHKey {
			if _, err := sshkey.ParsePrivate(s.Value); err != nil {
				errs = append(errs, fmt.Errorf("secret %s: %w", s.Name, err))
			}
		}
		total += len(s.Value)
	}
	if total > MaxTotal {
		// Rounded up, so a total just over the limit does not print 1.0.
		mib := math.Ceil(float64(total)*10/(1<<20)) / 10
		errs = append(errs, fmt.Errorf("secrets: %.1f MiB in all is over the %d MiB limit", mib, MaxTotal>>20))
	}
	return errors.Join(errs...)
}
