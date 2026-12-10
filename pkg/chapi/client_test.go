// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package chapi

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// call is one request the fake VMM got.
type call struct {
	method, endpoint, body string
	fds                    int
}

// fakeVMM answers on a unix socket like cloud-hypervisor: one request per
// connection, descriptors read as SCM_RIGHTS with the request.
type fakeVMM struct {
	mu      sync.Mutex
	calls   []call
	answers map[string]func(body string) (int, string)
}

func newFake(t *testing.T) (*fakeVMM, *Client) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "chapi-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "api.sock")
	lis, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lis.Close() })
	f := &fakeVMM{answers: map[string]func(string) (int, string){}}
	go func() {
		for {
			conn, err := lis.Accept()
			if err != nil {
				return
			}
			go f.serve(conn.(*net.UnixConn))
		}
	}()
	return f, New(path)
}

func (f *fakeVMM) serve(conn *net.UnixConn) {
	defer func() { _ = conn.Close() }()
	buf, oob := make([]byte, 64<<10), make([]byte, 1024)
	n, oobn, _, _, err := conn.ReadMsgUnix(buf, oob)
	if err != nil {
		return
	}
	fds := 0
	msgs, _ := syscall.ParseSocketControlMessage(oob[:oobn])
	for _, m := range msgs {
		rights, _ := syscall.ParseUnixRights(&m)
		for _, fd := range rights {
			_ = syscall.Close(fd)
		}
		fds += len(rights)
	}
	req, err := http.ReadRequest(bufio.NewReader(io.MultiReader(bytes.NewReader(buf[:n]), conn)))
	if err != nil {
		return
	}
	body, _ := io.ReadAll(req.Body)
	endpoint := strings.TrimPrefix(req.URL.Path, "/api/v1/")
	f.mu.Lock()
	f.calls = append(f.calls, call{req.Method, endpoint, string(body), fds})
	answer := f.answers[endpoint]
	f.mu.Unlock()
	code, out := http.StatusNoContent, ""
	if answer != nil {
		code, out = answer(string(body))
	}
	_, _ = fmt.Fprintf(conn, "HTTP/1.1 %d %s\r\nContent-Length: %d\r\n\r\n%s", code, http.StatusText(code), len(out), out)
}

func (f *fakeVMM) answer(endpoint string, code int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answers[endpoint] = func(string) (int, string) { return code, body }
}

func (f *fakeVMM) last() call {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[len(f.calls)-1]
}

func TestPingAndInfo(t *testing.T) {
	f, c := newFake(t)
	f.answer("vmm.ping", 200, `{"build_version":"v55.0.0","version":"55.0.0","pid":42,"features":["kvm"]}`)
	p, err := c.Ping(t.Context())
	if err != nil || p.Version != "55.0.0" || p.Pid != 42 {
		t.Fatalf("Ping = %+v, %v", p, err)
	}
	if got := f.last(); got.method != http.MethodGet || got.endpoint != "vmm.ping" {
		t.Fatalf("Ping sent %+v", got)
	}
	f.answer("vm.info", 404, `["Error from API","The VM info is not available","VM is not created"]`)
	if _, err := c.Info(t.Context()); !errors.Is(err, ErrNotCreated) {
		t.Fatalf("Info of no VM: %v, want ErrNotCreated", err)
	}
	f.answer("vm.info", 200, `{"config":{"payload":{"firmware":"/fw"},"disks":[{"id":"vol-a","vhost_user":true,"vhost_socket":"vol-a.sock"}],"net":[{"id":"if-eth0","mac":"52:54:00:00:00:01","num_queues":2,"fds":[29]}]},"state":"Running","memory_actual_size":0}`)
	info, err := c.Info(t.Context())
	if err != nil || info.State != StateRunning || info.Config.Disks[0].ID != "vol-a" || info.Config.Net[0].ID != "if-eth0" {
		t.Fatalf("Info = %+v, %v", info, err)
	}
}

func TestCreateSendsTheConfig(t *testing.T) {
	f, c := newFake(t)
	cfg := &VmConfig{
		Cpus:    &CpusConfig{BootVcpus: 2, MaxVcpus: 2},
		Memory:  &MemoryConfig{Size: 256 << 20, Shared: true},
		Payload: PayloadConfig{Firmware: "/fw/CLOUDHV.fd"},
		Disks:   []DiskConfig{{ID: "config", Path: "config.img", Readonly: true, ImageType: "Raw"}},
		Serial:  &ConsoleConfig{Mode: "Socket", Socket: "serial.sock"},
		Console: &ConsoleConfig{Mode: "Off"},
	}
	if err := c.Create(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	want := `{"cpus":{"boot_vcpus":2,"max_vcpus":2},"memory":{"size":268435456,"shared":true},"payload":{"firmware":"/fw/CLOUDHV.fd"},"disks":[{"id":"config","path":"config.img","readonly":true,"image_type":"Raw"}],"serial":{"mode":"Socket","socket":"serial.sock"},"console":{"mode":"Off"}}`
	if got := f.last(); got.method != http.MethodPut || got.endpoint != "vm.create" || got.body != want {
		t.Fatalf("Create sent %+v\nwant body %s", got, want)
	}
}

func TestAddNetPassesTheDescriptors(t *testing.T) {
	f, c := newFake(t)
	f.answer("vm.add-net", 200, `{"id":"if-eth0","bdf":"0000:00:03.0"}`)
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(); _ = w.Close() }()
	if err := c.AddNet(t.Context(), NetConfig{ID: "if-eth0", Mac: "52:54:00:00:00:01", NumQueues: 4}, []int{int(r.Fd()), int(w.Fd())}); err != nil {
		t.Fatal(err)
	}
	got := f.last()
	if got.endpoint != "vm.add-net" || got.fds != 2 || got.body != `{"id":"if-eth0","mac":"52:54:00:00:00:01","num_queues":4}` {
		t.Fatalf("AddNet sent %+v", got)
	}
}

func TestErrors(t *testing.T) {
	f, c := newFake(t)
	f.answer("vm.add-disk", 409, `["Error from API","The disk could not be added to the VM","Failed to validate config","Identifier vol-a is not unique"]`)
	if err := c.AddDisk(t.Context(), DiskConfig{ID: "vol-a", Path: "vol-a.img", ImageType: "Raw"}); !errors.Is(err, ErrDuplicateID) {
		t.Fatalf("AddDisk of a taken id: %v, want ErrDuplicateID", err)
	}
	f.answer("vm.remove-device", 404, `["Error from API","The device could not be removed from the VM","Error from device manager","Failed to find device corresponding to the given identifier: nope"]`)
	if err := c.RemoveDevice(t.Context(), "nope"); !errors.Is(err, ErrNoDevice) {
		t.Fatalf("RemoveDevice of an unknown id: %v, want ErrNoDevice", err)
	}
	f.answer("vm.power-button", 500, `["Error from API","Error triggering power button","VM is not running"]`)
	var e *APIError
	if err := c.PowerButton(t.Context()); !errors.As(err, &e) || e.Status != 500 || !strings.Contains(e.Error(), "VM is not running") {
		t.Fatalf("PowerButton of a stopped VM: %v", err)
	}
	if got := f.last(); got.body != "" {
		t.Fatalf("PowerButton sent a body %q", got.body)
	}
}

func TestTimeout(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "chapi-")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	lis, err := net.Listen("unix", filepath.Join(dir, "api.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lis.Close() }()
	// A VMM that accepts and never answers, as one busy receiving a migration.
	go func() {
		for {
			conn, err := lis.Accept()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
		}
	}()
	c := New(filepath.Join(dir, "api.sock"))
	c.Timeout = 200 * time.Millisecond
	start := time.Now()
	if _, err := c.Ping(context.Background()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Ping of a VMM that never answers: %v, want DeadlineExceeded", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("Ping took %v", d)
	}
}

func TestALargeRequestIsSentWhole(t *testing.T) {
	f, c := newFake(t)
	c.Timeout = 10 * time.Second
	path := strings.Repeat("x", 8<<20) // far more than a socket buffer
	if err := c.AddDisk(t.Context(), DiskConfig{ID: "vol-big", Path: path}); err != nil {
		t.Fatal(err)
	}
	if got := f.last(); !strings.Contains(got.body, path) {
		t.Fatalf("the VMM got %d bytes of body", len(got.body))
	}
}

func TestTimeoutCapsALaterDeadline(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "chapi-")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	lis, err := net.Listen("unix", filepath.Join(dir, "api.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lis.Close() }()
	go func() {
		for {
			conn, err := lis.Accept()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
		}
	}()
	c := New(filepath.Join(dir, "api.sock"))
	c.Timeout = 200 * time.Millisecond
	ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
	defer cancel()
	start := time.Now()
	if _, err := c.Ping(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Ping of a VMM that never answers: %v, want DeadlineExceeded", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("Ping with an hour's deadline took %v, past the client's Timeout", d)
	}
}

// A removed device leaves the config at once, and the device tree once the
// guest ejected it.
func TestInfoHas(t *testing.T) {
	f, c := newFake(t)
	f.answer("vm.info", 200, `{"config":{"payload":{"firmware":"/fw"},"disks":[{"id":"vol-a","path":"vol-a.img"}]},"state":"Running",`+
		`"device_tree":{"vol-a":{"id":"vol-a","children":[],"pci_bdf":"0000:00:04.0"},"vol-b":{"id":"vol-b","children":[],"pci_bdf":"0000:00:05.0"}}}`)
	info, err := c.Info(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]bool{"vol-a": true, "vol-b": true, "vol-c": false} {
		if got := info.Has(id); got != want {
			t.Errorf("Has(%s) = %v, want %v", id, got, want)
		}
	}
	if d := info.Disk("vol-a"); d == nil || d.Path != "vol-a.img" {
		t.Errorf("Disk(vol-a) = %+v", d)
	}
	if d := info.Disk("vol-b"); d != nil {
		t.Errorf("Disk(vol-b) = %+v, want none: it is being ejected", d)
	}
}
