package image

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/kenaucly/hvm/internal/run"
)

// BuildRequest describes one workspace image build.
type BuildRequest struct {
	ContextDir string // absolute
	Dockerfile string // absolute
	Tag        string // e.g. "hvm-build/demo"
	OutputTar  string // absolute path of the flattened rootfs tarball
}

// ErrNoAgent reports a DockerBuildx without the path of the hvm-agent binary.
var ErrNoAgent = errors.New("agent binary path not set")

// DockerBuildx builds images with docker buildx on the default (docker driver) builder.
type DockerBuildx struct {
	Run     run.Runner
	WorkDir string // scratch dir for the generated provisioning context
	Agent   string // host path of the hvm-agent binary copied into the image; required
}

// Build loads the user's image as <Tag>:user, then builds the provisioning
// layer on top of it and exports the result as a flat tarball at OutputTar.
func (b DockerBuildx) Build(ctx context.Context, req BuildRequest) error {
	if b.Agent == "" {
		return ErrNoAgent
	}
	userRef := req.Tag + ":user"
	if err := b.Run.Run(ctx, "docker", "buildx", "build", "--builder", "default",
		"--load", "-t", userRef, "-f", req.Dockerfile, req.ContextDir); err != nil {
		return fmt.Errorf("build user image: %w", err)
	}
	provisionDir := filepath.Join(b.WorkDir, "provision")
	if err := writeProvisionContext(provisionDir, userRef, b.Agent); err != nil {
		return err
	}
	if err := b.Run.Run(ctx, "docker", "buildx", "build", "--builder", "default",
		"--output", "type=tar,dest="+req.OutputTar, provisionDir); err != nil {
		return fmt.Errorf("build provisioning layer: %w", err)
	}
	return nil
}

// writeProvisionContext writes the provisioning build context into dir: the
// Dockerfile layering on baseRef, autologin.conf, a 0755 copy of the agent
// binary at agentPath as hvm-agent, and hvm-agent.service.
func writeProvisionContext(dir, baseRef, agentPath string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create provisioning context: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(ProvisionDockerfile(baseRef)), 0o644); err != nil {
		return fmt.Errorf("write provisioning Dockerfile: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "autologin.conf"), autologinConf, 0o644); err != nil {
		return fmt.Errorf("write autologin.conf: %w", err)
	}
	agent, err := os.ReadFile(agentPath)
	if err != nil {
		return fmt.Errorf("copy hvm-agent: %w", err)
	}
	agentCopy := filepath.Join(dir, "hvm-agent")
	if err := os.WriteFile(agentCopy, agent, 0o755); err != nil {
		return fmt.Errorf("copy hvm-agent: %w", err)
	}
	// WriteFile's mode is subject to the umask and kept for an existing file.
	if err := os.Chmod(agentCopy, 0o755); err != nil {
		return fmt.Errorf("copy hvm-agent: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "hvm-agent.service"), agentUnit, 0o644); err != nil {
		return fmt.Errorf("write hvm-agent.service: %w", err)
	}
	return nil
}
