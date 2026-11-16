// Package fcapi is a minimal client for the Firecracker API, served over a
// Unix socket. It hand-writes only the calls HVM needs to configure, start,
// pause, snapshot, restore and stop a microVM and to size its balloon.
package fcapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// maxResponseBytes bounds a response body; a Firecracker answer is at most
// a few KiB, so a larger one is not Firecracker.
const maxResponseBytes = 1 << 20

// ErrResponseTooLarge reports a response body over 1 MiB.
var ErrResponseTooLarge = errors.New("response body over 1 MiB")

// Client talks to one Firecracker process through its API socket. Each
// request opens its own connection, so a Client holds nothing open between
// calls and needs no closing.
type Client struct {
	http *http.Client
}

// New returns a Client for the Firecracker API socket at socketPath.
func New(socketPath string) *Client {
	return &Client{http: &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socketPath)
		},
		DisableKeepAlives: true,
	}}}
}

// MachineConfig is the body of PUT /machine-config.
type MachineConfig struct {
	VCPUCount  int `json:"vcpu_count"`
	MemSizeMiB int `json:"mem_size_mib"`
}

// BootSource is the body of PUT /boot-source.
type BootSource struct {
	KernelImagePath string `json:"kernel_image_path"`
	BootArgs        string `json:"boot_args"`
}

// Drive is the body of PUT /drives/{drive_id}.
type Drive struct {
	DriveID      string `json:"drive_id"`
	PathOnHost   string `json:"path_on_host"`
	IsRootDevice bool   `json:"is_root_device"`
	IsReadOnly   bool   `json:"is_read_only"`
}

// NetworkInterface is the body of PUT /network-interfaces/{iface_id}.
type NetworkInterface struct {
	IfaceID     string `json:"iface_id"`
	GuestMAC    string `json:"guest_mac"`
	HostDevName string `json:"host_dev_name"`
}

// Vsock is the body of PUT /vsock: the guest's context ID and the Unix
// socket Firecracker creates for the device, as Firecracker sees it.
type Vsock struct {
	GuestCID uint32 `json:"guest_cid"`
	UDSPath  string `json:"uds_path"`
}

// Balloon is the body of PUT /balloon: the balloon's target size, whether
// the guest may deflate it when it runs out of memory, how often the device
// refreshes its statistics, 0 for never, and whether the guest reports the
// pages it frees to the host.
type Balloon struct {
	AmountMiB             int  `json:"amount_mib"`
	DeflateOnOOM          bool `json:"deflate_on_oom"`
	StatsPollingIntervalS int  `json:"stats_polling_interval_s"`
	FreePageReporting     bool `json:"free_page_reporting"`
}

// balloonUpdate is the body of PATCH /balloon.
type balloonUpdate struct {
	AmountMiB int `json:"amount_mib"`
}

// BalloonStats is the part of GET /balloon/statistics HVM reads: the
// balloon's target and actual size and the guest's own memory figures, in
// bytes.
type BalloonStats struct {
	TargetMiB       int    `json:"target_mib"`
	ActualMiB       int    `json:"actual_mib"`
	FreeMemory      uint64 `json:"free_memory"`
	TotalMemory     uint64 `json:"total_memory"`
	AvailableMemory uint64 `json:"available_memory"`
	DiskCaches      uint64 `json:"disk_caches"`
}

// FreeMiB returns the guest's free memory in whole MiB.
func (s BalloonStats) FreeMiB() int { return int(s.FreeMemory >> 20) }

// TotalMiB returns the guest's total memory in whole MiB.
func (s BalloonStats) TotalMiB() int { return int(s.TotalMemory >> 20) }

// AvailableMiB returns the guest's available memory in whole MiB.
func (s BalloonStats) AvailableMiB() int { return int(s.AvailableMemory >> 20) }

// CachesMiB returns the guest's disk caches in whole MiB.
func (s BalloonStats) CachesMiB() int { return int(s.DiskCaches >> 20) }

// InstanceInfo is the body of GET /.
type InstanceInfo struct {
	ID         string `json:"id"`
	State      string `json:"state"` // "Not started", "Running" or "Paused"
	VMMVersion string `json:"vmm_version"`
}

// SnapshotCreate is the body of PUT /snapshot/create.
type SnapshotCreate struct {
	SnapshotType string `json:"snapshot_type"` // "Full"
	SnapshotPath string `json:"snapshot_path"`
	MemFilePath  string `json:"mem_file_path"`
}

// MemBackend names the guest memory file a snapshot load reads.
type MemBackend struct {
	BackendType string `json:"backend_type"` // "File"
	BackendPath string `json:"backend_path"`
}

// SnapshotLoad is the body of PUT /snapshot/load.
type SnapshotLoad struct {
	SnapshotPath  string     `json:"snapshot_path"`
	MemBackend    MemBackend `json:"mem_backend"`
	ResumeVM      bool       `json:"resume_vm"`
	ClockRealtime bool       `json:"clock_realtime,omitempty"`
}

// The states PATCH /vm accepts.
const (
	StatePaused  = "Paused"
	StateResumed = "Resumed"
)

// APIError is a non-2xx answer from the Firecracker API.
type APIError struct {
	Status       int
	FaultMessage string // from the response body {"fault_message": "..."}
}

func (e *APIError) Error() string {
	if e.FaultMessage == "" {
		return fmt.Sprintf("firecracker API: status %d", e.Status)
	}
	return fmt.Sprintf("firecracker API: status %d: %s", e.Status, e.FaultMessage)
}

// WaitReady polls GET /version every 10ms until it answers 200, or returns
// the context's error once ctx is done.
func (c *Client) WaitReady(ctx context.Context) error {
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		if status, _, err := c.send(ctx, http.MethodGet, "/version", nil); err == nil && status == http.StatusOK {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

// PutMachineConfig sets the vCPU count and memory size.
func (c *Client) PutMachineConfig(ctx context.Context, m MachineConfig) error {
	return c.put(ctx, "/machine-config", m)
}

// PutBootSource sets the kernel image and boot arguments.
func (c *Client) PutBootSource(ctx context.Context, b BootSource) error {
	return c.put(ctx, "/boot-source", b)
}

// PutDrive attaches a block device.
func (c *Client) PutDrive(ctx context.Context, d Drive) error {
	return c.put(ctx, "/drives/"+url.PathEscape(d.DriveID), d)
}

// PutNetworkInterface attaches a network interface backed by a host tap.
func (c *Client) PutNetworkInterface(ctx context.Context, n NetworkInterface) error {
	return c.put(ctx, "/network-interfaces/"+url.PathEscape(n.IfaceID), n)
}

// PutVsock attaches a vsock device backed by a Unix socket on the host.
func (c *Client) PutVsock(ctx context.Context, v Vsock) error {
	return c.put(ctx, "/vsock", v)
}

// PutBalloon attaches a balloon device; Firecracker accepts it only before
// the microVM starts.
func (c *Client) PutBalloon(ctx context.Context, b Balloon) error {
	return c.put(ctx, "/balloon", b)
}

// PatchBalloon sets the attached balloon's target size.
func (c *Client) PatchBalloon(ctx context.Context, amountMiB int) error {
	return c.patch(ctx, "/balloon", balloonUpdate{AmountMiB: amountMiB})
}

// GetBalloonStats returns the attached balloon's size and the guest's memory
// figures, as the device last polled them.
func (c *Client) GetBalloonStats(ctx context.Context) (BalloonStats, error) {
	var st BalloonStats
	err := c.get(ctx, "/balloon/statistics", &st)
	return st, err
}

// GetInstanceInfo returns the instance's ID, state and Firecracker version.
func (c *Client) GetInstanceInfo(ctx context.Context) (InstanceInfo, error) {
	var info InstanceInfo
	err := c.get(ctx, "/", &info)
	return info, err
}

// get sends GET path and decodes the JSON answer into v, turning any non-2xx
// answer into an *APIError.
func (c *Client) get(ctx context.Context, path string, v any) error {
	status, resp, err := c.send(ctx, http.MethodGet, path, nil)
	if err != nil {
		return fmt.Errorf("GET %s: %w", path, err)
	}
	if status < 200 || status > 299 {
		return fmt.Errorf("GET %s: %w", path, newAPIError(status, resp))
	}
	if err := json.Unmarshal(resp, v); err != nil {
		return fmt.Errorf("GET %s: %w", path, err)
	}
	return nil
}

type action struct {
	ActionType string `json:"action_type"`
}

// Start boots the configured microVM.
func (c *Client) Start(ctx context.Context) error {
	return c.put(ctx, "/actions", action{ActionType: "InstanceStart"})
}

// SendCtrlAltDel asks the guest to shut down.
func (c *Client) SendCtrlAltDel(ctx context.Context) error {
	return c.put(ctx, "/actions", action{ActionType: "SendCtrlAltDel"})
}

type vmState struct {
	State string `json:"state"`
}

// PatchVMState pauses the running microVM with StatePaused or resumes the
// paused one with StateResumed.
func (c *Client) PatchVMState(ctx context.Context, state string) error {
	return c.patch(ctx, "/vm", vmState{State: state})
}

// CreateSnapshot writes the paused microVM's state and memory to files.
func (c *Client) CreateSnapshot(ctx context.Context, p SnapshotCreate) error {
	return c.put(ctx, "/snapshot/create", p)
}

// LoadSnapshot restores a microVM from a snapshot; Firecracker accepts it
// only before any configuration call.
func (c *Client) LoadSnapshot(ctx context.Context, p SnapshotLoad) error {
	return c.put(ctx, "/snapshot/load", p)
}

// put sends v as JSON with PUT.
func (c *Client) put(ctx context.Context, path string, v any) error {
	return c.write(ctx, http.MethodPut, path, v)
}

// patch sends v as JSON with PATCH.
func (c *Client) patch(ctx context.Context, path string, v any) error {
	return c.write(ctx, http.MethodPatch, path, v)
}

// write sends v as JSON with method and turns any non-2xx answer into an
// *APIError.
func (c *Client) write(ctx context.Context, method, path string, v any) error {
	body, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	status, resp, err := c.send(ctx, method, path, body)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	if status < 200 || status > 299 {
		return fmt.Errorf("%s %s: %w", method, path, newAPIError(status, resp))
	}
	return nil
}

// send performs one request and returns the status code and response body,
// failing with ErrResponseTooLarge past maxResponseBytes.
func (c *Client) send(ctx context.Context, method, path string, body []byte) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, "http://firecracker"+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return 0, nil, err
	}
	if len(b) > maxResponseBytes {
		return 0, nil, ErrResponseTooLarge
	}
	return resp.StatusCode, b, nil
}

// newAPIError reads fault_message from a Firecracker error body, falling back
// to the trimmed raw body when it is not JSON or carries no message.
func newAPIError(status int, body []byte) *APIError {
	var fault struct {
		FaultMessage string `json:"fault_message"`
	}
	if json.Unmarshal(body, &fault) == nil && fault.FaultMessage != "" {
		return &APIError{Status: status, FaultMessage: fault.FaultMessage}
	}
	return &APIError{Status: status, FaultMessage: strings.TrimSpace(string(body))}
}
