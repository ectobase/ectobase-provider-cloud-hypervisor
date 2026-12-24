// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package chapi is a client of cloud-hypervisor's REST API on a VM's API
// socket (cloud-hypervisor v55, openapi 0.3.0). Only the calls and fields
// the provider uses are modelled.
package chapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"syscall"
	"time"
)

// DefaultTimeout bounds a call whose context has no deadline.
const DefaultTimeout = 10 * time.Second

var (
	// ErrNotCreated: the VMM has no VM (vm.info answers 404).
	ErrNotCreated = errors.New("chapi: the VM is not created")
	// ErrNoDevice: vm.remove-device found no device of that id (404).
	ErrNoDevice = errors.New("chapi: no such device")
	// ErrDuplicateID: a device with that id exists (409 "not unique").
	ErrDuplicateID = errors.New("chapi: a device with that id exists")
)

// APIError is an answer outside the call's success codes.
type APIError struct {
	Endpoint string
	Status   int
	Body     string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("cloud-hypervisor %s: HTTP %d: %s", e.Endpoint, e.Status, strings.TrimSpace(e.Body))
}

// Client calls one VMM's API socket. Each call is its own connection.
type Client struct {
	socket string
	// Timeout bounds every call but the waiting ones (vm.receive-migration),
	// also when the context has a later deadline; 0 is DefaultTimeout.
	Timeout time.Duration
}

// New returns a client of the API socket at path.
func New(path string) *Client { return &Client{socket: path} }

// Socket is the API socket's path.
func (c *Client) Socket() string { return c.socket }

// do sends one request, with fds attached as SCM_RIGHTS, and decodes a
// success answer into out. wait disables c.Timeout: the call runs as long
// as ctx (vm.receive-migration answers when the migration ends).
func (c *Client) do(ctx context.Context, method, endpoint string, body any, fds []int, out any, wait bool) error {
	if !wait {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, cmpOr(c.Timeout, DefaultTimeout))
		defer cancel()
	}
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return err
		}
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", c.socket)
	if err != nil {
		return fmt.Errorf("cloud-hypervisor %s: %w", endpoint, err)
	}
	defer func() { _ = conn.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Unix(1, 0)) })
	defer stop()

	req, err := http.NewRequest(method, "http://localhost/api/v1/"+endpoint, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	var buf bytes.Buffer
	if err := req.Write(&buf); err != nil {
		return err
	}
	var oob []byte
	if len(fds) > 0 {
		oob = syscall.UnixRights(fds...)
	}
	// The descriptors go with the first bytes; a stream socket may take
	// fewer bytes than asked, so the rest follows.
	msg := buf.Bytes()
	n, _, err := conn.(*net.UnixConn).WriteMsgUnix(msg, oob, nil)
	if err == nil && n < len(msg) {
		_, err = conn.Write(msg[n:])
	}
	if err != nil {
		return fmt.Errorf("cloud-hypervisor %s: %w", endpoint, ctxErr(ctx, err))
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), req)
	if err != nil {
		return fmt.Errorf("cloud-hypervisor %s: %w", endpoint, ctxErr(ctx, err))
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return fmt.Errorf("cloud-hypervisor %s: %w", endpoint, ctxErr(ctx, err))
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		return &APIError{Endpoint: endpoint, Status: resp.StatusCode, Body: string(data)}
	}
	if out != nil && len(data) > 0 {
		return json.Unmarshal(data, out)
	}
	return nil
}

// ctxErr prefers the context's error to the I/O error it caused.
func ctxErr(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func cmpOr(a, b time.Duration) time.Duration {
	if a != 0 {
		return a
	}
	return b
}

// Ping is vmm.ping: the VMM answers.
func (c *Client) Ping(ctx context.Context) (*PingResponse, error) {
	var out PingResponse
	if err := c.do(ctx, http.MethodGet, "vmm.ping", nil, nil, &out, false); err != nil {
		return nil, err
	}
	return &out, nil
}

// Info is vm.info; ErrNotCreated when the VMM has no VM.
func (c *Client) Info(ctx context.Context) (*VmInfo, error) {
	var out VmInfo
	err := c.do(ctx, http.MethodGet, "vm.info", nil, nil, &out, false)
	if e := (*APIError)(nil); errors.As(err, &e) && e.Status == http.StatusNotFound {
		return nil, ErrNotCreated
	}
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// Create is vm.create. It ignores passed descriptors: nets with descriptors
// are added afterwards with AddNet.
func (c *Client) Create(ctx context.Context, cfg *VmConfig) error {
	return c.do(ctx, http.MethodPut, "vm.create", cfg, nil, nil, false)
}

// Boot is vm.boot.
func (c *Client) Boot(ctx context.Context) error {
	return c.do(ctx, http.MethodPut, "vm.boot", nil, nil, nil, false)
}

// Shutdown is vm.shutdown: the VM stops at once and is Created again.
func (c *Client) Shutdown(ctx context.Context) error {
	return c.do(ctx, http.MethodPut, "vm.shutdown", nil, nil, nil, false)
}

// PowerButton is vm.power-button: an ACPI power button press.
func (c *Client) PowerButton(ctx context.Context) error {
	return c.do(ctx, http.MethodPut, "vm.power-button", nil, nil, nil, false)
}

// Delete is vm.delete: the VMM keeps running without a VM.
func (c *Client) Delete(ctx context.Context) error {
	return c.do(ctx, http.MethodPut, "vm.delete", nil, nil, nil, false)
}

// ShutdownVMM is vmm.shutdown: the VMM process exits.
func (c *Client) ShutdownVMM(ctx context.Context) error {
	return c.do(ctx, http.MethodPut, "vmm.shutdown", nil, nil, nil, false)
}

// AddDisk is vm.add-disk, hot (200) or, while the VM is not running, cold
// (204). ErrDuplicateID when the id is taken.
func (c *Client) AddDisk(ctx context.Context, d DiskConfig) error {
	return duplicate(c.do(ctx, http.MethodPut, "vm.add-disk", d, nil, nil, false))
}

// AddNet is vm.add-net with fds (a tap's queue descriptors) passed as
// SCM_RIGHTS. ErrDuplicateID when the id is taken.
func (c *Client) AddNet(ctx context.Context, n NetConfig, fds []int) error {
	return duplicate(c.do(ctx, http.MethodPut, "vm.add-net", n, fds, nil, false))
}

// duplicate maps CH's 409 for a taken id to ErrDuplicateID.
func duplicate(err error) error {
	if e := (*APIError)(nil); errors.As(err, &e) && e.Status == http.StatusConflict && strings.Contains(e.Body, "not unique") {
		return ErrDuplicateID
	}
	return err
}

// RemoveDevice is vm.remove-device. A running guest ejects the device
// asynchronously; ErrNoDevice when no device has the id.
func (c *Client) RemoveDevice(ctx context.Context, id string) error {
	err := c.do(ctx, http.MethodPut, "vm.remove-device", DeviceID{ID: id}, nil, nil, false)
	if e := (*APIError)(nil); errors.As(err, &e) && e.Status == http.StatusNotFound {
		return ErrNoDevice
	}
	return err
}

// SendMigration is vm.send-migration. It only starts the migration; the
// outcome is in the event monitor's file (LastMigrationEvent).
func (c *Client) SendMigration(ctx context.Context, d SendMigrationData) error {
	return c.do(ctx, http.MethodPut, "vm.send-migration", d, nil, nil, false)
}

// ReceiveMigration is vm.receive-migration, with fds for d.ExternalFds. It
// answers when the migration ends, and the VMM answers no other call until
// then: it runs as long as ctx.
func (c *Client) ReceiveMigration(ctx context.Context, d ReceiveMigrationData, fds []int) error {
	return c.do(ctx, http.MethodPut, "vm.receive-migration", d, fds, nil, true)
}

// CancelMigration is vm.cancel-migration, on a best effort basis: the
// outcome is in the event monitor's file.
func (c *Client) CancelMigration(ctx context.Context) error {
	return c.do(ctx, http.MethodPut, "vm.cancel-migration", nil, nil, nil, false)
}

// Resume is vm.resume: a paused VM runs. A VM that is not paused refuses
// it (InvalidStateTransition, as an APIError).
func (c *Client) Resume(ctx context.Context) error {
	return c.do(ctx, http.MethodPut, "vm.resume", nil, nil, nil, false)
}

// Pause is vm.pause: the vCPUs stop, then every disk is given up to 30 s to
// finish its requests. It fails when one does not, and the vCPUs stay
// stopped though the VM stays Running; a further Pause drains again. The VMM
// answers no other call meanwhile: it runs as long as ctx.
func (c *Client) Pause(ctx context.Context) error {
	return c.do(ctx, http.MethodPut, "vm.pause", nil, nil, nil, true)
}
