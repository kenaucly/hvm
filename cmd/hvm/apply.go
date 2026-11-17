package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/kenaucly/hvm/api"
	"github.com/kenaucly/hvm/buildctx"
	"github.com/kenaucly/hvm/client"
	"github.com/kenaucly/hvm/image"
	"github.com/kenaucly/hvm/spec"
)

// apply converges the workspace of the hvm.yaml named by -f, the one
// --name gives when it is given, to it: it
// resolves the secrets as create does, asks hvmd for the plan, sending the
// spec with the secrets' values left out and the build context's digest,
// prints it and runs its steps in order through the client calls of the
// commands of the same names, printing "apply: STEP" before each step's own
// output and "applied NAME" at the end. The plan request also carries
// image.SecretsDigest of the resolved secrets the Dockerfile mounts as
// secrets or ssh keys, an optional one that was skipped left out. The plan
// request and the secrets step carry runtimeSecrets of the list, while
// create and rebuild send it whole for the build. --dry-run stops after the
// plan. A plan that drops the data disk is refused without --drop-data. A
// failing step prints its error, then the step apply stopped at, and exits
// 1, or 125 when its connection to hvmd was lost; an interrupt exits 130
// silently, as interrupted decides it for a stream lost through a context.
func apply(ctx context.Context, ep *endpoint, args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("apply", stderr)
	dryRun := fs.Bool("dry-run", false, "print the plan and run none of it")
	dropData := fs.Bool("drop-data", false, "let a rebuild lose the data disk when the YAML no longer declares it")
	noStart := fs.Bool("no-start", false, "leave the workspace stopped")
	path, secretsPath, name, err := parseSpecFlags(fs, args, stderr)
	if err != nil {
		return err
	}
	ws, err := spec.LoadAs(path, name)
	if err != nil {
		return err
	}
	cs, ctxDir, err := buildSpec(ws)
	if err != nil {
		return err
	}
	if cs.Secrets, err = resolveSecrets(ws, filepath.Dir(path), secretsPath, ep.getenv, stderr); err != nil {
		return err
	}
	b, err := os.ReadFile(filepath.Join(ctxDir, cs.Dockerfile))
	if err != nil {
		return fmt.Errorf("build.dockerfile: %w", err)
	}
	values := make(map[string][]byte, len(cs.Secrets))
	for _, sec := range cs.Secrets {
		values[sec.Name] = sec.Value
	}
	digest, err := contextDigest(ctxDir, cs.Dockerfile, packExclude(path, secretsPath)...)
	if err != nil {
		return err
	}
	req := api.PlanRequest{Spec: cs, ContextDigest: digest, DropData: *dropData, NoStart: *noStart}
	req.BuildSecretsDigest = image.SecretsDigest(image.SecretMounts(b).Mounted(), values)
	req.Spec.Secrets = runtimeSecrets(cs.Secrets)
	for i := range req.Spec.Secrets {
		req.Spec.Secrets[i].Value = nil
	}
	plan, err := ep.client.Plan(ctx, cs.Name, req)
	if err != nil {
		return err
	}
	printPlan(stdout, cs.Name, plan)
	if *dryRun {
		return nil
	}
	if plan.DropsData != "" && !*dropData {
		return fmt.Errorf("data disk would be dropped; run with --drop-data to lose %s", plan.DropsData)
	}

	rebuild := func(ctx context.Context, cs api.CreateSpec, buildCtx io.Reader, log io.Writer) (api.Workspace, error) {
		return ep.client.Rebuild(ctx, cs.Name, cs, buildCtx, log, *dropData)
	}
	steps := map[string]func() error{
		"create": func() error {
			w, err := packAndCall(ctx, cs, ctxDir, path, secretsPath, stdout, ep.client.Create)
			if err == nil {
				printDone(stdout, "created", w)
			}
			return err
		},
		"stop": func() error {
			w, err := ep.client.Stop(ctx, cs.Name, 0)
			if err == nil {
				fmt.Fprintf(stdout, "stopped %s\n", w.Name)
			}
			return err
		},
		"rebuild": func() error {
			w, err := packAndCall(ctx, cs, ctxDir, path, secretsPath, stdout, rebuild)
			if err == nil {
				printDone(stdout, "rebuilt", w)
			}
			return err
		},
		"resize": func() error {
			// As resize does: the spec without build paths or secrets.
			w, err := ep.client.Resize(ctx, cs.Name, createSpec(ws))
			if err == nil {
				printDone(stdout, "resized", w)
			}
			return err
		},
		"secrets": func() error {
			w, unchanged, err := ep.client.SetSecrets(ctx, cs.Name, runtimeSecrets(cs.Secrets), stdout)
			if err == nil {
				printSecretsDone(stdout, w, unchanged)
			}
			return err
		},
		"start": func() error {
			w, err := ep.client.Start(ctx, cs.Name, stdout)
			if err == nil {
				fmt.Fprintf(stdout, "started %s\n", w.Name)
			}
			return err
		},
	}
	for _, st := range plan.Steps {
		if steps[st.Op] == nil {
			return fmt.Errorf("unknown plan step: %s", st.Op)
		}
	}
	for _, st := range plan.Steps {
		fmt.Fprintf(stdout, "apply: %s\n", st.Op)
		err := steps[st.Op]()
		if err == nil {
			continue
		}
		if interrupted(ctx, ep.client.Remote, false) {
			return &exitError{Code: 130} // interrupted
		}
		fmt.Fprintf(stderr, "hvm: %v\n", sshError(err))
		code := 1
		if lostConnection(err) {
			code = 125
		}
		return &exitError{Code: code, Err: fmt.Errorf("apply stopped at %s; run hvm apply again to continue", st.Op)}
	}
	fmt.Fprintf(stdout, "applied %s\n", cs.Name)
	return nil
}

// printPlan prints p for the workspace name: "plan for NAME:" and one line
// per step indented two spaces, "op: reason" or the bare op without a
// reason, or "no changes for NAME" when p holds no step but start, followed
// by its indented start line when it holds that.
func printPlan(w io.Writer, name string, p api.Plan) {
	if len(p.Steps) == 0 || len(p.Steps) == 1 && p.Steps[0].Op == "start" {
		fmt.Fprintf(w, "no changes for %s\n", name)
	} else {
		fmt.Fprintf(w, "plan for %s:\n", name)
	}
	for _, st := range p.Steps {
		if st.Reason == "" {
			fmt.Fprintf(w, "  %s\n", st.Op)
		} else {
			fmt.Fprintf(w, "  %s: %s\n", st.Op, st.Reason)
		}
	}
}

// contextDigest returns buildctx.Digest of the build context ctxDir, packed
// through a pipe as packAndCall packs it, leaving out exclude, with the
// Dockerfile at the context path dockerfile: the digest hvmd computes over
// the same stream.
func contextDigest(ctxDir, dockerfile string, exclude ...string) (string, error) {
	pr, pw := io.Pipe()
	// Closing the read side when Digest returns ends a Pack still writing.
	defer pr.Close()
	go func() { pw.CloseWithError(buildctx.Pack(ctxDir, pw, exclude...)) }()
	digest, err := buildctx.Digest(pr, dockerfile)
	if err != nil {
		return "", fmt.Errorf("build context: %w", err)
	}
	return digest, nil
}

// lostConnection reports whether err is a connection to hvmd broken under
// a step, closed before an answer, a stream or body cut short or a reset
// socket, rather than an error hvmd answered with. A stream that ends
// cleanly without a result is readEvents' own error, wrapping no EOF.
func lostConnection(err error) bool {
	var hvmdErr *client.Error
	if errors.As(err, &hvmdErr) {
		return false
	}
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE)
}
