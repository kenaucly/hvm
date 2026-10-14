package client

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/kenaucly/hvm/api"
)

// Connect opens a byte pipe to port of the workspace name's guest and
// returns it; the caller closes it, and ctx bounds the request only. A
// non-101 answer is an *Error.
func (c *Client) Connect(ctx context.Context, name string, port int) (io.ReadWriteCloser, error) {
	body, err := json.Marshal(api.ConnectRequest{Port: port})
	if err != nil {
		return nil, fmt.Errorf("connect: encode request: %w", err)
	}
	return c.upgrade(ctx, workspacePath(name, "connect"), api.ConnectUpgrade, body)
}

// SSHKey returns the caller's (or Owner's) ssh keypair.
func (c *Client) SSHKey(ctx context.Context) (api.SSHKey, error) {
	var key api.SSHKey
	err := c.call(ctx, http.MethodGet, api.PathSSHKey, nil, &key)
	return key, err
}
