package agent

import (
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"

	"github.com/kenaucly/hvm/agent/wire"
	"github.com/kenaucly/hvm/storage"
)

// The identity files Apply treats specially: machine-id is systemd's after
// the first boot and is never written, a change of hostname is applied to
// the kernel and a change of the network file reloads networkd.
const (
	machineIDFile = "etc/machine-id"
	hostnameFile  = "etc/hostname"
	networkFile   = "etc/systemd/network/10-eth0.network"
)

// Identifier applies a workspace's identity to the guest.
type Identifier interface {
	// Apply writes the identity files under /etc that differ from what
	// id renders, sets the kernel hostname when it changed, and reloads
	// networkd when the network file changed. Errors read
	// "identity: write /etc/hostname: <error>" or
	// "identity: networkctl reload: <error>".
	Apply(id wire.Identity) error
	// Hostname returns the hostname last applied, or the one the guest
	// booted with.
	Hostname() string
}

// OSIdentifier is the real Identifier over an os.Root on /: its zero value
// is real; the fields replace parts of it in tests. It must not be copied
// after first use.
type OSIdentifier struct {
	// root is the tree holding etc, "" meaning /.
	root string
	// sethostname sets the kernel hostname.
	sethostname func(name string) error
	// reload has networkd reload its configuration.
	reload func() error
	// hostname is the hostname last applied, else the boot hostname once
	// Hostname has read it.
	hostname atomic.Pointer[string]
}

// Apply renders id with storage.IdentityFiles and writes each file but
// etc/machine-id whose current content differs, replacing whatever is
// there with a regular file as Finalize does. It then calls sethostname
// when etc/hostname changed and reload when the network file changed. It
// holds setupMu, as Mount and WriteSecrets do.
func (o *OSIdentifier) Apply(id wire.Identity) error {
	setupMu.Lock()
	defer setupMu.Unlock()
	addr, err := netip.ParsePrefix(id.Address)
	if err != nil {
		return fmt.Errorf("identity: bad address %q", id.Address)
	}
	gw, err := netip.ParseAddr(id.Gateway)
	if err != nil {
		return fmt.Errorf("identity: bad gateway %q", id.Gateway)
	}
	sethostname, reload := o.sethostname, o.reload
	if sethostname == nil {
		sethostname = setHostname
	}
	if reload == nil {
		reload = networkctlReload
	}
	dir := o.root
	if dir == "" {
		dir = "/"
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("identity: %w", err)
	}
	defer root.Close()

	var hostnameChanged, networkChanged bool
	files := storage.IdentityFiles(storage.GuestIdentity{Hostname: id.Hostname, Addr: addr, Gateway: gw, DNS: id.DNS})
	for _, f := range files {
		if f.Rel == machineIDFile {
			continue
		}
		// A file that cannot be read, a symlink out of the root among
		// them, differs: it is replaced.
		if cur, err := readRoot(root, f.Rel); err == nil && cur == f.Content {
			continue
		}
		if err := storage.WriteFile(root, f.Rel, f.Content, f.Mode); err != nil {
			return fmt.Errorf("identity: write /%s: %w", f.Rel, err)
		}
		switch f.Rel {
		case hostnameFile:
			hostnameChanged = true
		case networkFile:
			networkChanged = true
		}
	}
	if hostnameChanged {
		if err := sethostname(id.Hostname); err != nil {
			return fmt.Errorf("identity: sethostname: %w", err)
		}
	}
	name := id.Hostname
	o.hostname.Store(&name)
	if networkChanged {
		if err := reload(); err != nil {
			return fmt.Errorf("identity: networkctl reload: %w", err)
		}
	}
	return nil
}

// Hostname returns the hostname Apply last applied or, before any Apply,
// the one the guest booted with, read once; "" when it cannot be read.
func (o *OSIdentifier) Hostname() string {
	if p := o.hostname.Load(); p != nil {
		return *p
	}
	name, _ := os.Hostname()
	o.hostname.CompareAndSwap(nil, &name)
	return *o.hostname.Load()
}

// readRoot returns the content of the file at rel under root (os.Root has
// no ReadFile before Go 1.25).
func readRoot(root *os.Root, rel string) (string, error) {
	f, err := root.Open(rel)
	if err != nil {
		return "", err
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	return string(b), err
}

// networkctlReload runs networkctl reload, its combined output in the error.
func networkctlReload() error {
	out, err := exec.Command("networkctl", "reload").CombinedOutput()
	if err != nil {
		if msg := strings.TrimSpace(string(out)); msg != "" {
			return fmt.Errorf("%w: %s", err, msg)
		}
		return err
	}
	return nil
}
