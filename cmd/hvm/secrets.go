package main

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"text/tabwriter"

	"github.com/kenaucly/hvm/api"
	"github.com/kenaucly/hvm/secrets"
	"github.com/kenaucly/hvm/spec"
)

// secretsCmd resolves the secrets of the hvm.yaml named by -f on this
// machine and stores them with hvmd, for the workspace --name gives when it
// is given, which delivers them at once to a
// running workspace, printing the stream's log lines, the on_secrets hook's
// output, before its own two lines, or before the one line saying the set
// is unchanged when hvmd found nothing to do. It sends runtimeSecrets of
// the list: a build-only secret never reaches hvmd's secrets route. An
// interrupt exits 130 silently, as interrupted decides it for a stream lost
// through a context. --check never reaches here: run hands it to checkCmd
// before resolving the endpoint.
func secretsCmd(ctx context.Context, ep *endpoint, args []string, stdout, stderr io.Writer) error {
	path, secretsPath, name, _, err := secretsFlags(args, stderr)
	if err != nil {
		return err
	}
	ws, err := spec.LoadAs(path, name)
	if err != nil {
		return err
	}
	list, err := resolveSecrets(ws, filepath.Dir(path), secretsPath, ep.getenv, stderr)
	if err != nil {
		return err
	}
	w, unchanged, err := ep.client.SetSecrets(ctx, ws.Name, runtimeSecrets(list), stdout)
	if err != nil && interrupted(ctx, ep.client.Remote, false) {
		return &exitError{Code: 130} // interrupted
	}
	if err != nil {
		return err
	}
	printSecretsDone(stdout, w, unchanged)
	return nil
}

// checkCmd runs hvm secrets --check, the secrets verb's args after it,
// without an endpoint: it parses args as secretsCmd does and, when --check
// is among them, reports through checkSecrets whether each secret resolves
// on this machine, reading the environment through getenv. It is not
// handled without --check, and a command line that does not parse, or
// whose --name checkNameFlag refuses, is handled with its error, the usage
// printed once for the former. With --check the name is only what lets a
// YAML without one load.
func checkCmd(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) (handled bool, err error) {
	path, secretsPath, name, check, err := secretsFlags(args, stderr)
	if err != nil {
		return true, err
	}
	if !check {
		return false, nil
	}
	ws, err := spec.LoadAs(path, name)
	if err != nil {
		return true, err
	}
	return true, checkSecrets(ws, filepath.Dir(path), secretsPath, getenv, stdout, stderr)
}

// runtimeSecrets returns the entries of list that are not build-only, each
// as it is, its SSHKey flag included: the secrets hvmd stores and delivers
// to the guest.
func runtimeSecrets(list []api.Secret) []api.Secret {
	var out []api.Secret
	for _, sec := range list {
		if !sec.BuildOnly {
			out = append(out, sec)
		}
	}
	return out
}

// printSecretsDone prints a secrets update's completion: "secrets of NAME
// unchanged" when hvmd found nothing to do, else "secrets of NAME updated"
// and, when w is running, "delivered".
func printSecretsDone(stdout io.Writer, w api.Workspace, unchanged bool) {
	if unchanged {
		fmt.Fprintf(stdout, "secrets of %s unchanged\n", w.Name)
		return
	}
	fmt.Fprintf(stdout, "secrets of %s updated\n", w.Name)
	if w.State == "running" {
		fmt.Fprintln(stdout, "delivered")
	}
}

// secretsFlags parses the -f, --secrets and --name flags as parseSpecFlags
// does, and --check.
func secretsFlags(args []string, stderr io.Writer) (path, secretsPath, name string, check bool, err error) {
	fs := newFlagSet("secrets", stderr)
	c := fs.Bool("check", false, "report whether each secret resolves on this machine, without values and without contacting hvmd")
	path, secretsPath, name, err = parseSpecFlags(fs, args, stderr)
	return path, secretsPath, name, *c, err
}

// checkSecrets prints to stdout a NAME SOURCE STATUS table of whether each
// of ws's secrets resolves on this machine, never a value or a passphrase,
// SOURCE naming a passphrase's source after the secret's, and returns
// exit status 1 with no message when a required one does not. The other
// arguments are resolveSecrets'.
func checkSecrets(ws *spec.Workspace, dir, secretsPath string, getenv func(string) string, stdout, stderr io.Writer) error {
	overrides, err := loadOverrides(secretsPath)
	if err != nil {
		return err
	}
	list, err := secrets.Report(dir, ws.Secrets, overrides, getenv, secrets.ShellRunner(stderr))
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(stdout, 0, 8, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tSOURCE\tSTATUS")
	missing := false
	for _, st := range list {
		status := "ok"
		switch {
		case st.Err != nil && st.Optional:
			status = "optional, missing: " + st.Err.Error()
		case st.Err != nil:
			status = "missing: " + st.Err.Error()
			missing = true
		}
		src := st.Source
		if st.Passphrase != "" {
			src += " + passphrase " + st.Passphrase
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\n", st.Name, src, status)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if missing {
		return &exitError{Code: 1}
	}
	return nil
}

// resolveSecrets loads secretsPath when it is not "" and resolves ws's
// declarations with getenv and ShellRunner(stderr), printing on stderr a
// line for each optional secret left out; dir is hvm.yaml's directory,
// where command sources run.
func resolveSecrets(ws *spec.Workspace, dir, secretsPath string, getenv func(string) string, stderr io.Writer) ([]api.Secret, error) {
	overrides, err := loadOverrides(secretsPath)
	if err != nil {
		return nil, err
	}
	list, skipped, err := secrets.Resolve(dir, ws.Secrets, overrides, getenv, secrets.ShellRunner(stderr))
	if err != nil {
		return nil, err
	}
	for _, name := range skipped {
		fmt.Fprintf(stderr, "secret %s: not set, skipped\n", name)
	}
	return list, nil
}

// loadOverrides loads the secrets file at secretsPath, or returns none when
// secretsPath is "".
func loadOverrides(secretsPath string) (map[string]spec.Source, error) {
	if secretsPath == "" {
		return nil, nil
	}
	return spec.LoadSecrets(secretsPath)
}
