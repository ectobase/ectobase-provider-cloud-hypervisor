// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

//go:build e2e

package durablewrites

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	corev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"
	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"
	"github.com/ectobase/ectobase/eri/socket"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/chapi"
)

const (
	active   = corev1alpha1.GrantMode_GRANT_MODE_ACTIVE
	target   = corev1alpha1.GrantMode_GRANT_MODE_MIGRATION_TARGET
	stateDir = "/var/lib/ectobase-ch"

	phRunning   = machinev1alpha1.MigrationPhase_MIGRATION_PHASE_RUNNING
	phRequested = machinev1alpha1.MigrationPhase_MIGRATION_PHASE_CANCEL_REQUESTED
	phSucceeded = machinev1alpha1.MigrationPhase_MIGRATION_PHASE_SUCCEEDED
	phFailed    = machinev1alpha1.MigrationPhase_MIGRATION_PHASE_FAILED
	phCancelled = machinev1alpha1.MigrationPhase_MIGRATION_PHASE_CANCELLED
)

func unique(prefix string) string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return prefix + "-" + hex.EncodeToString(b)
}

// environment is what the VM test set up (nix/vmtest/durable-writes.py).
type environment struct {
	CephIP, HostAIP string
	// CutOff blocklists the Ceph client whose address it is sent, from hostB.
	CutOff string
	// HostA and HostB are the block devices of each image on each host.
	HostA, HostB map[string]string
	// Cached is the "cached" case's boot disk as hostA's runtime, but not
	// its VMM, takes for a plain file.
	Cached string

	a, b machinev1alpha1.MachineRuntimeClient
}

func load(t *testing.T) *environment {
	t.Helper()
	path := os.Getenv("ECTOBASE_DW_ENV")
	if path == "" {
		t.Skip("ECTOBASE_DW_ENV is not set: run in the NixOS VM test (make test-vm-durable-writes)")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	e := &environment{}
	if err := json.Unmarshal(data, e); err != nil {
		t.Fatal(err)
	}
	dial := func(env string) machinev1alpha1.MachineRuntimeClient {
		c, err := socket.Dial("unix://" + os.Getenv(env))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return machinev1alpha1.NewMachineRuntimeClient(c)
	}
	e.a, e.b = dial("ECTOBASE_DW_HOST_A"), dial("ECTOBASE_DW_HOST_B")
	link(t, "")
	_ = exec.Command("tc", "qdisc", "del", "dev", "eth1", "root").Run()
	sh(t, "tc qdisc add dev eth1 root handle 1: prio && tc qdisc add dev eth1 parent 1:3 handle 30: netem delay 0ms && "+
		"tc filter add dev eth1 parent 1:0 protocol ip u32 match ip dst "+e.CephIP+"/32 flowid 1:3")
	t.Cleanup(func() { link(t, "") })
	return e
}

func sh(t *testing.T, cmd string) string {
	t.Helper()
	out, err := exec.Command("sh", "-c", cmd).CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v: %s", cmd, err, out)
	}
	return string(out)
}

// link sets hostA's link to Ceph, and to nothing else, to a netem setting:
// "delay 100ms", or "loss 100%" for a dead one; "" is the plain link.
func link(t *testing.T, netem string) {
	if netem == "" {
		netem = "delay 0ms"
	}
	out, err := exec.Command("sh", "-c", "tc qdisc change dev eth1 parent 1:3 handle 30: netem "+netem).CombinedOutput()
	if err != nil {
		t.Logf("tc netem %s: %v: %s", netem, err, out)
	}
	t.Logf("%s hostA's link to Ceph: %s", time.Now().Format("15:04:05.000"), netem)
}

// name is a block device's kernel name.
func name(t *testing.T, dev string) string {
	t.Helper()
	p, err := filepath.EvalSymlinks(dev)
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Base(p)
}

// inflight is the requests a block device has outstanding.
func inflight(dev string) int {
	data, err := os.ReadFile("/sys/block/" + dev + "/inflight")
	if err != nil {
		return -1
	}
	var r, w int
	_, _ = fmt.Sscan(string(data), &r, &w)
	return r + w
}

// client is the address of hostA's Ceph client that has image mapped, once it reaches Ceph.
// An earlier case's dead link ended its connection: TCP tries again after a pause that
// grows to two minutes. The address is the kernel's own: the image's watch names it too,
// but krbd renews that at its leisure.
func (e *environment) client(t *testing.T, image string) string {
	t.Helper()
	read := make(chan error, 1)
	go func() {
		out, err := exec.Command("dd", "if="+e.HostA[image], "of=/dev/null", "bs=4096", "count=1", "iflag=direct").CombinedOutput()
		if err != nil {
			err = fmt.Errorf("%w: %s", err, out)
		}
		read <- err
	}()
	select {
	case err := <-read:
		if err != nil {
			t.Fatalf("hostA reads %s: %v", image, err)
		}
	case <-time.After(3 * time.Minute):
		t.Fatalf("hostA does not reach Ceph: a read of %s has no answer after 3 minutes", image)
	}
	dev := name(t, e.HostA[image])
	if below, _ := filepath.Glob("/sys/block/" + dev + "/slaves/rbd*"); len(below) == 1 {
		dev = filepath.Base(below[0]) // the "dm-linear" cases
	}
	addr := strings.TrimSpace(sh(t, "cat /sys/bus/rbd/devices/"+strings.TrimPrefix(dev, "rbd")+"/client_addr"))
	if !strings.HasPrefix(addr, e.HostAIP+":") {
		t.Fatalf("the client of %s on hostA is %q, want one of %s", image, addr, e.HostAIP)
	}
	return addr
}

// cutOff blocklists Ceph clients, through hostB.
func (e *environment) cutOff(t *testing.T, addrs ...string) {
	t.Helper()
	for _, a := range addrs {
		c, err := net.DialTimeout("tcp", e.CutOff, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = fmt.Fprintln(c, a)
		out, _ := io.ReadAll(c)
		_ = c.Close()
		if !bytes.Contains(out, []byte("blocklisting")) {
			t.Fatalf("blocklisting %s: %s", a, out)
		}
	}
}

// console is a Console session on a machine's guest.
type console struct {
	stream machinev1alpha1.MachineRuntime_ConsoleClient
	mu     sync.Mutex
	out    strings.Builder
}

func attach(t *testing.T, mr machinev1alpha1.MachineRuntimeClient, ref *machinev1alpha1.MachineRef) *console {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	stream, err := mr.Console(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&machinev1alpha1.ConsoleRequest{Input: &machinev1alpha1.ConsoleRequest_Start{Start: &machinev1alpha1.ConsoleStart{Ref: ref}}}); err != nil {
		t.Fatal(err)
	}
	c := &console{stream: stream}
	go func() {
		for {
			resp, err := stream.Recv()
			if err != nil {
				return
			}
			c.mu.Lock()
			c.out.Write(resp.GetStdout())
			c.mu.Unlock()
		}
	}()
	return c
}

func (c *console) text() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.out.String()
}

func (c *console) send(line string) error {
	return c.stream.Send(&machinev1alpha1.ConsoleRequest{Input: &machinev1alpha1.ConsoleRequest_Stdin{Stdin: []byte(line + "\n")}})
}

// ask sends line until re matches the output that follows, and returns the
// match's first group.
func (c *console) ask(line string, re *regexp.Regexp, timeout time.Duration) (string, error) {
	from := len(c.text())
	deadline := time.Now().Add(timeout)
	for {
		if err := c.send(line); err != nil {
			return "", err
		}
		again := time.Now().Add(max(timeout/4, 5*time.Second))
		for time.Now().Before(again) {
			if m := re.FindStringSubmatch(c.text()[from:]); m != nil {
				return m[1], nil
			}
			time.Sleep(20 * time.Millisecond)
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("no answer to %q within %s; got:\n%s", line, timeout, c.text()[from:])
		}
	}
}

// diskLoad is a disk's load as the guest reports it (test/guestio Status).
type diskLoad struct {
	Dev         string
	Next, Last  int
	Acked, Gaps int
	Ops         map[string]int
	Outstanding int
	OldestMs    int64
	OldestKind  string
	Errors      int
	FirstError  string
}

type verified struct {
	Dev                  string
	Checked, Lost, First int
	Error                string
}

var (
	reHere     = regexp.MustCompile(`(DISK-HERE)`)
	reStatus   = regexp.MustCompile(`ECTOBASE-IO (\[.*\])\r?\n`)
	reVerified = regexp.MustCompile(`ECTOBASE-IO-VERIFIED (\[.*\])\r?\n`)
)

func (c *console) status(timeout time.Duration) ([]diskLoad, error) {
	out, err := c.ask("/ectobase-io status", reStatus, timeout)
	if err != nil {
		return nil, err
	}
	var s []diskLoad
	return s, json.Unmarshal([]byte(out), &s)
}

func (c *console) mustStatus(t *testing.T) []diskLoad {
	t.Helper()
	s, err := c.status(time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (c *console) verify(t *testing.T) []verified {
	t.Helper()
	out, err := c.ask("/ectobase-io verify", reVerified, 4*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	var v []verified
	if err := json.Unmarshal([]byte(out), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func events(id string) []chapi.Event {
	ev, _ := chapi.ReadEvents(filepath.Join(stateDir, "vm", id, "events.json"))
	return ev
}

// marker reports whether the source relay of machine id left the marker.
func marker(id, name string) bool {
	_, err := os.Stat(filepath.Join(stateDir, "vm", id, name))
	return err == nil
}
