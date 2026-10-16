package agent

import (
	"fmt"
	"io"
	"os"
	"sync/atomic"

	"github.com/kenaucly/hvm/agent/wire"
	"github.com/kenaucly/hvm/storage"
)

// The identity files Apply treats specially: machine-id is systemd's after
// the first boot and is never written, and a change of hostname is applied
// to the kernel.
const (
	machineIDFile = "etc/machine-id"
	hostnameFile  = "etc/hostname"
)

// Identifier applies a workspace's identity to the guest.
type Identifier interface {
	// Apply writes the identity files under /etc that differ from what
	// id renders and sets the kernel hostname when it changed. Errors read
	// "identity: write /etc/hostname: <error>" or
	// "identity: sethostname: <error>".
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
	// kernelHostname reads the kernel hostname.
	kernelHostname func() (string, error)
	// sethostname sets the kernel hostname.
	sethostname func(name string) error
	// hostname is the hostname last applied, else the boot hostname once
	// Hostname has read it.
	hostname atomic.Pointer[string]
}

// Apply renders id with storage.IdentityFiles and writes each file but
// etc/machine-id whose current content differs, replacing whatever is
// there with a regular file as Finalize does. It then calls sethostname
// when etc/hostname changed or the kernel hostname differs from id's. It
// holds setupMu, as Mount and WriteSecrets do.
func (o *OSIdentifier) Apply(id wire.Identity) error {
	setupMu.Lock()
	defer setupMu.Unlock()
	kernelHostname, sethostname := o.kernelHostname, o.sethostname
	if kernelHostname == nil {
		kernelHostname = os.Hostname
	}
	if sethostname == nil {
		sethostname = setHostname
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

	var hostnameChanged bool
	files := storage.IdentityFiles(storage.GuestIdentity{Hostname: id.Hostname, DNS: id.DNS})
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
		if f.Rel == hostnameFile {
			hostnameChanged = true
		}
	}
	// The kernel hostname is checked too: an earlier Apply may have written
	// etc/hostname and failed before setting it, and a resumed snapshot
	// keeps the kernel's name whatever the disk says.
	if kernel, err := kernelHostname(); hostnameChanged || err != nil || kernel != id.Hostname {
		if err := sethostname(id.Hostname); err != nil {
			return fmt.Errorf("identity: sethostname: %w", err)
		}
	}
	name := id.Hostname
	o.hostname.Store(&name)
	return nil
}

// Hostname returns the hostname Apply last applied or, before any Apply,
// the one the guest booted with, read once; "" when it cannot be read.
func (o *OSIdentifier) Hostname() string {
	if p := o.hostname.Load(); p != nil {
		return *p
	}
	kernelHostname := o.kernelHostname
	if kernelHostname == nil {
		kernelHostname = os.Hostname
	}
	name, _ := kernelHostname()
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
