// Package spec loads and validates hvm.yaml workspace specs.
package spec

import (
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/kenaucly/hvm/api"
	"gopkg.in/yaml.v3"
)

// Workspace is the parsed contents of an hvm.yaml file.
type Workspace struct {
	Name      string    `yaml:"name"`
	Build     Build     `yaml:"build"`
	Resources Resources `yaml:"resources"`
	Network   Network   `yaml:"network"`
	Data      *Data     `yaml:"data"` // nil without the key or with a null value
	Secrets   []Secret  `yaml:"secrets"`
	Hooks     api.Hooks `yaml:"hooks"`
}

// Build locates the Dockerfile the workspace boots from.
type Build struct {
	Context    string `yaml:"context"`    // absolute after Load
	Dockerfile string `yaml:"dockerfile"` // absolute after Load
}

// Resources sizes the workspace microVM.
type Resources struct {
	VCPUs     int `yaml:"vcpus"`
	MemoryMiB int `yaml:"memory_mib"`
	DiskGiB   int `yaml:"disk_gib"`
}

// UnmarshalYAML decodes a resources mapping, refusing a value given as 0:
// with int fields a 0 would be indistinguishable from an absent value and
// take the default silently.
func (r *Resources) UnmarshalYAML(node *yaml.Node) error {
	var raw struct {
		VCPUs     *int `yaml:"vcpus"`
		MemoryMiB *int `yaml:"memory_mib"`
		DiskGiB   *int `yaml:"disk_gib"`
	}
	if err := node.Decode(&raw); err != nil {
		return err
	}
	if err := knownKeys(node, "spec.Resources", "vcpus", "memory_mib", "disk_gib"); err != nil {
		return err
	}
	for _, f := range []struct {
		key string
		p   *int
		dst *int
	}{{"vcpus", raw.VCPUs, &r.VCPUs}, {"memory_mib", raw.MemoryMiB, &r.MemoryMiB}, {"disk_gib", raw.DiskGiB, &r.DiskGiB}} {
		if f.p == nil {
			continue
		}
		if *f.p == 0 {
			return fmt.Errorf("resources.%s: must not be 0; leave it out for the default", f.key)
		}
		*f.dst = *f.p
	}
	return nil
}

// Data declares the persistent data disk: Mount is where the guest mounts
// it, SizeGiB its size.
type Data struct {
	Mount   string `yaml:"mount"`
	SizeGiB int    `yaml:"size_gib"`
}

// UnmarshalYAML decodes a data mapping, refusing a size_gib given as 0 for
// the reason Resources.UnmarshalYAML gives.
func (d *Data) UnmarshalYAML(node *yaml.Node) error {
	var raw struct {
		Mount   string `yaml:"mount"`
		SizeGiB *int   `yaml:"size_gib"`
	}
	if err := node.Decode(&raw); err != nil {
		return err
	}
	if err := knownKeys(node, "spec.Data", "mount", "size_gib"); err != nil {
		return err
	}
	d.Mount = raw.Mount
	if raw.SizeGiB != nil {
		if *raw.SizeGiB == 0 {
			return errors.New("data.size_gib: must not be 0; leave it out for the default")
		}
		d.SizeGiB = *raw.SizeGiB
	}
	return nil
}

// Network configures guest networking.
type Network struct {
	DNS []string `yaml:"dns"`
}

// Hook limits: a command is 1 to MaxHookCommand bytes and a hook holds at
// most MaxHookCommands of them.
const (
	MaxHookCommand  = 4096
	MaxHookCommands = 64
)

const (
	defaultContext    = "."
	defaultDockerfile = "Dockerfile.hvm"
	defaultVCPUs      = 2
	defaultMemoryMiB  = 2048
	defaultDiskGiB    = 10
	defaultDataMount  = "/home"
	defaultDataGiB    = 10
)

var (
	defaultDNS = []string{"1.1.1.1"}
	// NamePattern bounds workspace names and snapshot labels: a DNS label of
	// at most 31 characters.
	NamePattern = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,29}[a-z0-9])?$`)
	// imageOwned are the paths the image provides, which a data disk must
	// neither replace nor sit under.
	// /var/run and /var/lock are symlinks into /run on Debian and Ubuntu.
	imageOwned = []string{"/etc", "/usr", "/bin", "/sbin", "/lib", "/lib32", "/lib64", "/libx32", "/boot", "/dev", "/proc", "/sys", "/run", "/tmp", "/var/run", "/var/lock"}
)

// Load reads the hvm.yaml at path, rejects unknown keys, applies defaults,
// resolves build paths to absolute ones, and validates the result.
// A relative build.context resolves against the directory holding the file;
// a relative build.dockerfile resolves against the context.
func Load(path string) (*Workspace, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	f, err := os.Open(abs)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var w Workspace
	dec := yaml.NewDecoder(f)
	dec.KnownFields(true)
	if err := dec.Decode(&w); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	// A second document would be ignored silently; refuse it instead.
	var extra any
	if err := dec.Decode(&extra); err == nil {
		return nil, fmt.Errorf("%s: more than one YAML document", path)
	} else if !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s: %w", path, err)
	}

	w.ApplyDefaults()
	pathErr := w.resolvePaths(filepath.Dir(abs))
	if err := errors.Join(pathErr, w.Validate()); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &w, nil
}

// ApplyDefaults fills every unset field with its default: build context ".",
// Dockerfile "Dockerfile.hvm", 2 vCPUs, 2048 MiB of memory, a 10 GiB disk and
// DNS 1.1.1.1. A data key, when present, gets mount /home and a 10 GiB size;
// without the key the workspace has no data disk.
func (w *Workspace) ApplyDefaults() {
	if w.Build.Context == "" {
		w.Build.Context = defaultContext
	}
	if w.Build.Dockerfile == "" {
		w.Build.Dockerfile = defaultDockerfile
	}
	if w.Resources.VCPUs == 0 {
		w.Resources.VCPUs = defaultVCPUs
	}
	if w.Resources.MemoryMiB == 0 {
		w.Resources.MemoryMiB = defaultMemoryMiB
	}
	if w.Resources.DiskGiB == 0 {
		w.Resources.DiskGiB = defaultDiskGiB
	}
	if len(w.Network.DNS) == 0 {
		w.Network.DNS = append([]string(nil), defaultDNS...)
	}
	if w.Data != nil {
		if w.Data.Mount == "" {
			w.Data.Mount = defaultDataMount
		}
		if w.Data.SizeGiB == 0 {
			w.Data.SizeGiB = defaultDataGiB
		}
	}
}

// resolvePaths makes the build paths absolute and resolves each secret's
// file against specDir after expanding a leading ~. It returns every
// secret's error joined, leaving that secret's file as given.
func (w *Workspace) resolvePaths(specDir string) error {
	w.Build.Context = resolve(specDir, w.Build.Context)
	w.Build.Dockerfile = resolve(w.Build.Context, w.Build.Dockerfile)
	var errs []error
	for i := range w.Secrets {
		f, err := resolveFile(w.Secrets[i].Name, specDir, w.Secrets[i].File)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		w.Secrets[i].File = f
	}
	return errors.Join(errs...)
}

func resolve(base, p string) string {
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Join(base, p)
}

// Validate checks every field and returns all violations joined, each
// prefixed with the field it concerns.
func (w *Workspace) Validate() error {
	var errs []error
	if !NamePattern.MatchString(w.Name) {
		errs = append(errs, fmt.Errorf("name: must match %s, got %q", NamePattern, w.Name))
	}
	if v := w.Resources.VCPUs; v < 1 || v > 32 {
		errs = append(errs, fmt.Errorf("resources.vcpus: must be 1-32, got %d", v))
	}
	if m := w.Resources.MemoryMiB; m < 256 {
		errs = append(errs, fmt.Errorf("resources.memory_mib: must be at least 256, got %d", m))
	}
	if d := w.Resources.DiskGiB; d < 1 || d > 1024 {
		errs = append(errs, fmt.Errorf("resources.disk_gib: must be 1-1024, got %d", d))
	}
	for i, s := range w.Network.DNS {
		if _, err := netip.ParseAddr(s); err != nil {
			errs = append(errs, fmt.Errorf("network.dns[%d]: must be an IP address, got %q", i, s))
		}
	}
	if w.Data != nil {
		if err := CheckMount(w.Data.Mount); err != nil {
			errs = append(errs, err)
		}
		if g := w.Data.SizeGiB; g < 1 || g > 1024 {
			errs = append(errs, fmt.Errorf("data.size_gib: must be 1-1024, got %d", g))
		}
	}
	errs = append(errs, validateSecrets(w.Secrets)...)
	errs = append(errs, validateHooks(w.Hooks)...)
	return errors.Join(errs...)
}

// validateHooks returns the violations of the hook limits, the timeout
// first, then on_create, then on_start, then on_secrets.
func validateHooks(h api.Hooks) []error {
	var errs []error
	if h.Timeout != "" {
		if d, err := time.ParseDuration(h.Timeout); err != nil || d <= 0 {
			errs = append(errs, errors.New("hooks.timeout: must be a positive duration such as 10m"))
		}
	}
	for _, hook := range []struct {
		key  string
		cmds []string
	}{{"on_create", h.OnCreate}, {"on_start", h.OnStart}, {"on_secrets", h.OnSecrets}} {
		if n := len(hook.cmds); n > MaxHookCommands {
			errs = append(errs, fmt.Errorf("hooks.%s: %d commands is over the limit of %d", hook.key, n, MaxHookCommands))
		}
		for i, c := range hook.cmds {
			switch {
			case c == "":
				errs = append(errs, fmt.Errorf("hooks.%s[%d]: command is empty", hook.key, i))
			case len(c) > MaxHookCommand:
				errs = append(errs, fmt.Errorf("hooks.%s[%d]: command is longer than %d bytes", hook.key, i, MaxHookCommand))
			}
		}
	}
	return errs
}

// CheckMount returns the data.mount violation for p, or nil.
func CheckMount(p string) error {
	switch {
	case !filepath.IsAbs(p):
		return fmt.Errorf("data.mount: must be an absolute path, got %q", p)
	case filepath.Clean(p) != p:
		return fmt.Errorf("data.mount: must be a clean path, got %q", p)
	case p == "/":
		return errors.New("data.mount: must not be /")
	}
	for _, owned := range imageOwned {
		if p == owned {
			return fmt.Errorf("data.mount: %s is a path the image owns", p)
		}
		if strings.HasPrefix(p, owned+"/") {
			return fmt.Errorf("data.mount: %s is under %s, which the image owns", p, owned)
		}
	}
	return nil
}
