package manager

import (
	"path/filepath"
	"strconv"
)

// keyPath returns where ownerUID's ssh key lives: <DataDir>/keys/<uid>/id_ed25519,
// with its public line beside it as id_ed25519.pub. It outlives the
// owner's workspaces.
func (m *Manager) keyPath(ownerUID int) string {
	return filepath.Join(m.cfg.DataDir, "keys", strconv.Itoa(ownerUID), "id_ed25519")
}

// hostKeyPath returns where the ssh host key of the workspace in dir lives:
// <dir>/ssh_host_ed25519_key, with its public line beside it as .pub.
func hostKeyPath(dir string) string {
	return filepath.Join(dir, "ssh_host_ed25519_key")
}
