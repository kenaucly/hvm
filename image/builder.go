package image

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/kenaucly/hvm/internal/run"
)

// BuildRequest describes one workspace image build.
type BuildRequest struct {
	ContextDir string // absolute
	Dockerfile string // absolute
	Tag        string // e.g. "hvm-build/demo"
	OutputTar  string // absolute path of the flattened rootfs tarball

	HostKey       []byte // the guest's ed25519 host private key, OpenSSH PEM
	HostKeyPub    []byte // its public line
	AuthorizedKey []byte // the owner's public line, authorized for root and the default user

	Secrets       []BuildSecret // passed to the user build as BuildKit secrets
	SSH           []string      // names among Secrets also offered to the user build as ssh keys
	NoCache       bool          // build the whole user build without the cache
	NoCacheStages []string      // stages the user build reruns without the cache, unless NoCache
}

// BuildSecret is one secret the user build may mount by Name.
type BuildSecret struct {
	Name  string
	Value []byte
}

// BuildInfo is what Build reads from the user image: its default user, its
// family's Name, its {{.Config.WorkingDir}} and its {{.Config.Env}}, nil
// when the image sets none.
type BuildInfo struct {
	DefaultUser, Family, WorkDir string
	Env                          []string
}

// MaxImageEnv bounds an image's Env, counted as the length of each entry
// plus one byte.
const MaxImageEnv = 64 << 10

// imageConfig is the part of an image's {{json .Config}} Build reads.
type imageConfig struct {
	User       string
	Env        []string
	WorkingDir string
}

// removeAll removes the build secrets directory after a build; tests swap
// it to make the removal fail.
var removeAll = os.RemoveAll

// ErrNoKeys reports a BuildRequest without the three key files.
var ErrNoKeys = errors.New("ssh keys not set")

// ErrNoAgent reports a DockerBuildx without the path of the hvm-agent binary.
var ErrNoAgent = errors.New("agent binary path not set")

// DockerBuildx builds images with docker buildx on the default (docker
// driver) builder.
type DockerBuildx struct {
	Run     run.Runner
	WorkDir string // scratch dir for the generated provisioning context
	Agent   string // host path of the hvm-agent binary copied into the image; required
}

// Build builds <Tag>:user, reads its config with one docker image inspect
// of {{json .Config}} and its family from /etc/os-release, read with cat in
// a throwaway container without network, builds the provisioning layer for
// that family and user and returns a BuildInfo: the user is the config's
// User trimmed and cut at the first colon, "" when the image sets none, the
// family its Name, the working directory WorkingDir and the env Env as the
// image sets them. A numeric user is resolved to its name by running getent
// in <Tag>:user, and kept as digits when that fails. An inspect that fails
// or does not decode returns "read image config: <error>", and an Env whose
// entries take more than MaxImageEnv bytes, each counted with one byte
// more, fails with "image env is over 64 KiB" before the user's lookup and
// the os-release read.
// A cat of /etc/os-release that fails, as in an image without cat, returns
// "read os-release: <error>"; an os-release no family claims fails with
// Detect's error, wrapping ErrUnsupported. All of these fail before the
// provisioning context is written. The result is exported as a flat
// tarball at OutputTar.
// A provisioning stage that fails after printing an "hvm: " line, as the
// Include and default-user checks do, is reported as
// "build provisioning layer: <that line>", the runner's error wrapped.
// The user build alone gets each of Secrets as --secret id=NAME,src=PATH,
// its value written to a 0600 file under <WorkDir>/secrets for the build's
// duration, then --ssh NAME=PATH, the same file, for each name of SSH that
// names one of Secrets, in SSH order, then --no-cache when NoCache is set,
// else --no-cache-filter=STAGE for each of NoCacheStages in order. The
// caller passes in NoCacheStages the closure SecretMounts reports, the
// stages that mount a secret or an ssh key and every stage depending on
// one of them, since BuildKit serves a COPY --from of a rerun stage from
// the cache keyed by the step's definition and a filter naming the
// mounting stage alone would copy a previous build's output.
// The secrets directory is removed when Build returns; a removal that fails
// after a build that succeeded fails the build with
// "build user image: remove build secrets: <error>", since a value left on
// disk is worse than a lost image, and after a build that failed is joined
// to the build's error.
func (b DockerBuildx) Build(ctx context.Context, req BuildRequest) (info BuildInfo, err error) {
	if len(req.HostKey) == 0 || len(req.HostKeyPub) == 0 || len(req.AuthorizedKey) == 0 {
		return BuildInfo{}, ErrNoKeys
	}
	if b.Agent == "" {
		return BuildInfo{}, ErrNoAgent
	}
	secretsDir := filepath.Join(b.WorkDir, "secrets")
	defer func() {
		rerr := removeAll(secretsDir)
		if rerr == nil {
			return
		}
		if err == nil {
			info = BuildInfo{}
			err = fmt.Errorf("build user image: remove build secrets: %w", rerr)
			return
		}
		err = errors.Join(err, fmt.Errorf("remove build secrets: %w", rerr))
	}()
	if err := writeBuildSecrets(secretsDir, req.Secrets); err != nil {
		return BuildInfo{}, err
	}
	userRef := req.Tag + ":user"
	args := []string{"buildx", "build", "--builder", "default",
		"--load", "-t", userRef, "-f", req.Dockerfile}
	for _, s := range req.Secrets {
		args = append(args, "--secret", "id="+s.Name+",src="+filepath.Join(secretsDir, s.Name))
	}
	for _, name := range req.SSH {
		if hasSecret(req.Secrets, name) {
			args = append(args, "--ssh", name+"="+filepath.Join(secretsDir, name))
		}
	}
	if req.NoCache {
		args = append(args, "--no-cache")
	} else {
		for _, stage := range req.NoCacheStages {
			args = append(args, "--no-cache-filter="+stage)
		}
	}
	if err := b.Run.Run(ctx, "docker", append(args, req.ContextDir)...); err != nil {
		return BuildInfo{}, fmt.Errorf("build user image: %w", err)
	}
	out, err := b.Run.Output(ctx, "docker", "image", "inspect", "--format", "{{json .Config}}", userRef)
	if err != nil {
		return BuildInfo{}, fmt.Errorf("read image config: %w", err)
	}
	var cfg imageConfig
	if err := json.Unmarshal(out, &cfg); err != nil {
		return BuildInfo{}, fmt.Errorf("read image config: %w", err)
	}
	size := 0
	for _, e := range cfg.Env {
		size += len(e) + 1
	}
	if size > MaxImageEnv {
		return BuildInfo{}, errors.New("image env is over 64 KiB")
	}
	defaultUser := parseDefaultUser([]byte(cfg.User))
	if isUID(defaultUser) {
		defaultUser = b.userName(ctx, userRef, defaultUser)
	}
	out, err = b.Run.Output(ctx, "docker", "run", "--rm", "--network", "none",
		"--entrypoint", "cat", userRef, "/etc/os-release")
	if err != nil {
		return BuildInfo{}, fmt.Errorf("read os-release: %w", err)
	}
	f, err := Detect(out)
	if err != nil {
		return BuildInfo{}, err
	}
	provisionDir := filepath.Join(b.WorkDir, "provision")
	if err := writeProvisionContext(provisionDir, userRef, b.Agent, defaultUser, f, req); err != nil {
		return BuildInfo{}, err
	}
	if err := b.Run.Run(ctx, "docker", "buildx", "build", "--builder", "default",
		"--output", "type=tar,dest="+req.OutputTar, provisionDir); err != nil {
		if msg, ok := hvmLine(err); ok {
			return BuildInfo{}, &stageError{msg: msg, err: err}
		}
		return BuildInfo{}, fmt.Errorf("build provisioning layer: %w", err)
	}
	return BuildInfo{DefaultUser: defaultUser, Family: f.Name, WorkDir: cfg.WorkingDir, Env: cfg.Env}, nil
}

// hasSecret reports whether secrets holds one named name.
func hasSecret(secrets []BuildSecret, name string) bool {
	for _, s := range secrets {
		if s.Name == name {
			return true
		}
	}
	return false
}

// writeBuildSecrets makes dir with mode 0700, after removing what is there,
// and writes each secret's value into it as a 0600 file named after it.
func writeBuildSecrets(dir string, secrets []BuildSecret) error {
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("write build secrets: %w", err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("write build secrets: %w", err)
	}
	for _, s := range secrets {
		if err := writeFileMode(filepath.Join(dir, s.Name), s.Value, 0o600); err != nil {
			return fmt.Errorf("write build secret %s: %w", s.Name, err)
		}
	}
	return nil
}

// stageError names the hvm: line a failed provisioning stage printed and
// wraps the runner's error, whose stderr tail the line was found in, for
// errors.Is and errors.As.
type stageError struct {
	msg string
	err error
}

func (e *stageError) Error() string { return "build provisioning layer: " + e.msg }
func (e *stageError) Unwrap() error { return e.err }

// hvmLineRE matches a line the provisioning stage printed, as buildx
// streams it: "#14 0.215 hvm: <message>" in the progress output and
// "0.215 hvm: <message>" in the failure summary. Lines echoing the
// Dockerfile's own echo 'hvm: ...' source carry no timestamp. The capture
// stops at a CR or LF; the \r? lets a CRLF line end match, since $ in
// multiline mode matches only before an LF.
var hvmLineRE = regexp.MustCompile(`(?m)^(?:#\d+ )?\d+\.\d+ hvm: ([^\r\n]*)\r?$`)

// hvmLine returns the message of the first line in err's text that the
// provisioning stage printed with an "hvm: " prefix, trimmed, and whether
// there was one; an empty message counts as none.
func hvmLine(err error) (string, bool) {
	m := hvmLineRE.FindStringSubmatch(err.Error())
	if m == nil {
		return "", false
	}
	msg := strings.TrimSpace(m[1])
	return msg, msg != ""
}

// parseDefaultUser returns the user part of an image's Config.User,
// which may be "user", "uid", "user:group" or "uid:gid": out trimmed and cut
// at the first colon.
func parseDefaultUser(out []byte) string {
	user, _, _ := strings.Cut(strings.TrimSpace(string(out)), ":")
	return user
}

// isUID reports whether user is a non-empty run of ASCII digits.
func isUID(user string) bool {
	if user == "" {
		return false
	}
	for _, c := range user {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// userName returns the name of uid in the image ref, read with getent in a
// throwaway container without network, or uid itself when the lookup fails
// or prints no valid user name: one matching userNameRE of at most 32 bytes.
// A uid with no passwd entry then fails the provisioning stage's own getent
// check.
func (b DockerBuildx) userName(ctx context.Context, ref, uid string) string {
	out, err := b.Run.Output(ctx, "docker", "run", "--rm", "--network", "none",
		"--entrypoint", "getent", ref, "passwd", uid)
	if err != nil {
		return uid
	}
	name, _, _ := strings.Cut(strings.TrimSpace(string(out)), ":")
	if len(name) > 32 || !userNameRE.MatchString(name) {
		return uid
	}
	return name
}

// userNameRE matches a user name the provisioning stage may quote into its
// Dockerfile: a letter or underscore, then letters, digits, dots, underscores
// and hyphens, with an optional final dollar sign.
var userNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9._-]*\$?$`)

// writeProvisionContext writes the provisioning build context into dir: the
// Dockerfile layering on baseRef for the family f and defaultUser,
// autologin.conf, hvm.conf, hvm-env.sh, hvm-secrets.sh, req's host keypair
// as ssh_host_ed25519_key (0600) and .pub and its owner key as authorized_key,
// a 0755 copy of the agent binary at agentPath as hvm-agent, and
// hvm-agent.service. Files are 0644 unless noted.
func writeProvisionContext(dir, baseRef, agentPath, defaultUser string, f Family, req BuildRequest) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create provisioning context: %w", err)
	}
	for _, file := range []struct {
		name string
		data []byte
		mode os.FileMode
	}{
		{"Dockerfile", []byte(ProvisionDockerfile(f, baseRef, defaultUser)), 0o644},
		{"autologin.conf", autologinConf, 0o644},
		{"hvm.conf", sshdConf, 0o644},
		{"hvm-env.sh", envProfile, 0o644},
		{"hvm-secrets.sh", secretsProfile, 0o644},
		{"ssh_host_ed25519_key", req.HostKey, 0o600},
		{"ssh_host_ed25519_key.pub", req.HostKeyPub, 0o644},
		{"authorized_key", req.AuthorizedKey, 0o644},
		{"hvm-agent.service", agentUnit, 0o644},
	} {
		if err := writeFileMode(filepath.Join(dir, file.name), file.data, file.mode); err != nil {
			return fmt.Errorf("write %s: %w", file.name, err)
		}
	}
	agent, err := os.ReadFile(agentPath)
	if err != nil {
		return fmt.Errorf("copy hvm-agent: %w", err)
	}
	if err := writeFileMode(filepath.Join(dir, "hvm-agent"), agent, 0o755); err != nil {
		return fmt.Errorf("copy hvm-agent: %w", err)
	}
	return nil
}

// writeFileMode writes data to path and sets its mode to perm. WriteFile's
// mode is subject to the umask and kept for an existing file, hence the
// Chmod.
func writeFileMode(path string, data []byte, perm os.FileMode) error {
	if err := os.WriteFile(path, data, perm); err != nil {
		return err
	}
	return os.Chmod(path, perm)
}
