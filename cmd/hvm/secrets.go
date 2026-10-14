package main

import (
	"context"
	"fmt"
	"io"
	"path/filepath"

	"github.com/kenaucly/hvm/api"
	"github.com/kenaucly/hvm/secrets"
	"github.com/kenaucly/hvm/spec"
)

// secretsCmd resolves the secrets of the hvm.yaml named by -f on this
// machine and stores them with hvmd, which delivers them at once to a
// running workspace.
func secretsCmd(ctx context.Context, ep *endpoint, args []string, stdout, stderr io.Writer) error {
	path, secretsPath, err := specFlags("secrets", args, stderr)
	if err != nil {
		return err
	}
	ws, err := spec.Load(path)
	if err != nil {
		return err
	}
	list, err := resolveSecrets(ws, filepath.Dir(path), secretsPath, ep.getenv, stderr)
	if err != nil {
		return err
	}
	w, err := ep.client.SetSecrets(ctx, ws.Name, list)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "secrets of %s updated\n", w.Name)
	if w.State == "running" {
		fmt.Fprintln(stdout, "delivered")
	}
	return nil
}

// resolveSecrets loads secretsPath when it is not "" and resolves ws's
// declarations with getenv and ShellRunner(stderr); dir is hvm.yaml's
// directory, where command sources run.
func resolveSecrets(ws *spec.Workspace, dir, secretsPath string, getenv func(string) string, stderr io.Writer) ([]api.Secret, error) {
	var overrides map[string]spec.Source
	if secretsPath != "" {
		var err error
		if overrides, err = spec.LoadSecrets(secretsPath); err != nil {
			return nil, err
		}
	}
	return secrets.Resolve(dir, ws.Secrets, overrides, getenv, secrets.ShellRunner(stderr))
}
