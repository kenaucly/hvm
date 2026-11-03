package manager

import (
	"context"
	"path/filepath"
	"strconv"

	"github.com/kenaucly/hvm/api"
	"github.com/kenaucly/hvm/internal/sshkey"
)

// SSHKey returns ownerUID's keypair, generating it when the owner has none
// yet.
func (m *Manager) SSHKey(ctx context.Context, ownerUID int) (api.SSHKey, error) {
	priv, pub, err := sshkey.Ensure(m.keyPath(ownerUID), ownerKeyComment(ownerUID))
	if err != nil {
		return api.SSHKey{}, err
	}
	return api.SSHKey{Private: string(priv), Public: string(pub)}, nil
}

// ownerKeyComment is the comment of ownerUID's key: "hvm owner <uid>".
func ownerKeyComment(ownerUID int) string {
	return "hvm owner " + strconv.Itoa(ownerUID)
}

// keyPath returns where ownerUID's ssh key lives:
// <DataDir>/keys/<uid>/id_ed25519, with its public line beside it as
// id_ed25519.pub. It outlives the owner's workspaces.
func (m *Manager) keyPath(ownerUID int) string {
	return filepath.Join(m.cfg.DataDir, "keys", strconv.Itoa(ownerUID), "id_ed25519")
}

// hostKeyPath returns where the ssh host key of the workspace in dir lives:
// <dir>/ssh_host_ed25519_key, with its public line beside it as .pub.
func hostKeyPath(dir string) string {
	return filepath.Join(dir, "ssh_host_ed25519_key")
}
