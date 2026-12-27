// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Command guestio is the disk load of the durable-writes test
// (test/durablewrites), run inside the test guest (nix/test-guest.nix, as
// /ectobase-io). It writes numbered blocks at a depth, O_DIRECT and without
// a flush, and keeps in its memory only which of them the disk said were
// done. A live migration carries that memory, so the program can tell on the
// other host which acknowledged blocks the volume lost.
//
//	guestio start [-writers N] [-pause D] [-mixed] DEV...
//	guestio status    one line: ECTOBASE-IO {json}
//	guestio verify    reads every acknowledged block back: ECTOBASE-IO-VERIFIED {json}
//
// With -mixed each disk also gets a reader (of acknowledged blocks, which it
// checks), a flusher and a discarder.
package main

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const (
	socket = "/tmp/guestio.sock"
	block  = 4096
	// The numbered blocks start behind the boot disk's ESP (63 MiB); the
	// discards have an area of their own behind them.
	blocksAt   = 64 << 20
	blocks     = 512 << 20 / block
	discardAt  = blocksAt + blocks*block
	discardOf  = 64 << 20
	discard    = 64 << 10
	blkDiscard = 0x1277
	magic      = 0x45_43_54_4f_49_4f_30_31
)

// disk is one disk under load. All of it is the program's memory: nothing
// about what was acknowledged is ever written.
type disk struct {
	dev  string
	file *os.File
	id   uint64

	mu       sync.Mutex
	next     int
	acked    []bool
	last     int // the highest acknowledged number, -1 before the first
	count    int // acknowledged blocks
	ops      map[string]int
	open     map[int]op // outstanding requests
	openID   int
	errs     int
	firstErr string
}

type op struct {
	kind  string
	since time.Time
}

// Status is a disk's state as status prints it.
type Status struct {
	Dev string `json:"dev"`
	// Next is the next number to write, Last the highest acknowledged one,
	// Acked how many are, Gaps the unacknowledged ones below Last that no
	// outstanding write explains.
	Next  int `json:"next"`
	Last  int `json:"last"`
	Acked int `json:"acked"`
	Gaps  int `json:"gaps"`
	// Ops counts the completed requests by kind.
	Ops map[string]int `json:"ops"`
	// Outstanding is the requests in flight; OldestMs the age of the oldest.
	Outstanding int    `json:"outstanding"`
	OldestMs    int64  `json:"oldestMs"`
	OldestKind  string `json:"oldestKind"`
	Errors      int    `json:"errors"`
	FirstError  string `json:"firstError,omitempty"`
}

// Verified is a disk's answer to verify.
type Verified struct {
	Dev     string `json:"dev"`
	Checked int    `json:"checked"`
	Lost    int    `json:"lost"`
	First   int    `json:"first"` // the first lost number, -1 if none
	Error   string `json:"error,omitempty"`
}

func buffer(n int) []byte {
	b, err := syscall.Mmap(-1, 0, n, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_ANON|syscall.MAP_PRIVATE)
	if err != nil {
		panic(err)
	}
	return b
}

func fill(b []byte, id uint64, n int) {
	for i := 0; i < len(b); i += 32 {
		binary.LittleEndian.PutUint64(b[i:], magic)
		binary.LittleEndian.PutUint64(b[i+8:], id)
		binary.LittleEndian.PutUint64(b[i+16:], uint64(n))
		binary.LittleEndian.PutUint64(b[i+24:], uint64(i))
	}
}

func check(b []byte, id uint64, n int) bool {
	for i := 0; i < len(b); i += 32 {
		if binary.LittleEndian.Uint64(b[i:]) != magic || binary.LittleEndian.Uint64(b[i+8:]) != id ||
			binary.LittleEndian.Uint64(b[i+16:]) != uint64(n) || binary.LittleEndian.Uint64(b[i+24:]) != uint64(i) {
			return false
		}
	}
	return true
}

// rest is a worker's pause between two requests, pause on average. With the same
// pause for all they would go in step, and the disk of a slow link would have
// nothing outstanding for that long after each round.
func rest(pause time.Duration) { time.Sleep(rand.N(2*pause + 1)) }

// do runs one request, counted as outstanding while the disk has it.
func (d *disk) do(kind string, f func() error) error {
	d.mu.Lock()
	id := d.openID
	d.openID++
	d.open[id] = op{kind, time.Now()}
	d.mu.Unlock()
	err := f()
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.open, id)
	if err != nil {
		d.errs++
		if d.firstErr == "" {
			d.firstErr = kind + ": " + err.Error()
		}
		return err
	}
	d.ops[kind]++
	return nil
}

func (d *disk) write(pause time.Duration) {
	b := buffer(block)
	for {
		d.mu.Lock()
		n := d.next
		if n == blocks {
			d.errs++
			d.firstErr = "the area for numbered blocks is full"
			d.mu.Unlock()
			return
		}
		d.next++
		d.mu.Unlock()
		fill(b, d.id, n)
		if d.do("write", func() error { _, err := d.file.WriteAt(b, blocksAt+int64(n)*block); return err }) == nil {
			d.mu.Lock()
			d.acked[n] = true
			d.count++
			d.last = max(d.last, n)
			d.mu.Unlock()
		}
		rest(pause)
	}
}

func (d *disk) read(pause time.Duration) {
	b := buffer(block)
	for ; ; rest(pause) {
		d.mu.Lock()
		n := -1
		if d.last >= 0 {
			if n = rand.IntN(d.last + 1); !d.acked[n] {
				n = -1
			}
		}
		d.mu.Unlock()
		if n < 0 {
			continue
		}
		_ = d.do("read", func() error {
			if _, err := d.file.ReadAt(b, blocksAt+int64(n)*block); err != nil {
				return err
			}
			if !check(b, d.id, n) {
				return fmt.Errorf("block %d was acknowledged and reads otherwise", n)
			}
			return nil
		})
	}
}

func (d *disk) flush(pause time.Duration) {
	for ; ; rest(pause) {
		_ = d.do("flush", func() error { return syscall.Fdatasync(int(d.file.Fd())) })
	}
}

func (d *disk) discard(pause time.Duration) {
	for i := 0; ; i = (i + 1) % (discardOf / discard) {
		r := [2]uint64{uint64(discardAt + i*discard), discard}
		_ = d.do("discard", func() error {
			if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, d.file.Fd(), blkDiscard, uintptr(unsafe.Pointer(&r))); e != 0 {
				return e
			}
			return nil
		})
		rest(pause)
	}
}

func (d *disk) status() Status {
	d.mu.Lock()
	defer d.mu.Unlock()
	s := Status{Dev: d.dev, Next: d.next, Last: d.last, Acked: d.count, Ops: map[string]int{}, Outstanding: len(d.open), Errors: d.errs, FirstError: d.firstErr}
	for k, v := range d.ops {
		s.Ops[k] = v
	}
	writes := 0
	for _, o := range d.open {
		if age := time.Since(o.since).Milliseconds(); age >= s.OldestMs {
			s.OldestMs, s.OldestKind = age, o.kind
		}
		if o.kind == "write" {
			writes++
		}
	}
	// A number taken and neither acknowledged nor outstanding is a gap. One
	// may be between the two for a moment (taken, not issued yet).
	s.Gaps = max(d.next-d.count-writes, 0)
	return s
}

func (d *disk) verify() Verified {
	d.mu.Lock()
	acked := append([]bool(nil), d.acked[:d.next]...)
	d.mu.Unlock()
	v := Verified{Dev: d.dev, First: -1}
	const batch = 64
	b := buffer(batch * block)
	defer func() { _ = syscall.Munmap(b) }()
	for at := 0; at < len(acked); at += batch {
		if _, err := d.file.ReadAt(b, blocksAt+int64(at)*block); err != nil {
			v.Error = err.Error()
			return v
		}
		for i := 0; i < batch && at+i < len(acked); i++ {
			if !acked[at+i] {
				continue
			}
			v.Checked++
			if !check(b[i*block:(i+1)*block], d.id, at+i) {
				v.Lost++
				if v.First < 0 {
					v.First = at + i
				}
			}
		}
	}
	return v
}

func serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	writers := fs.Int("writers", 16, "writers of numbered blocks per disk")
	pause := fs.Duration("pause", 5*time.Millisecond, "each worker's pause between two requests, on average")
	mixed := fs.Bool("mixed", false, "read, flush and discard too")
	_ = fs.Parse(args)
	var disks []*disk
	for i, dev := range fs.Args() {
		f, err := os.OpenFile(dev, os.O_RDWR|syscall.O_DIRECT, 0)
		if err != nil {
			return err
		}
		disks = append(disks, &disk{dev: dev, file: f, id: uint64(i + 1), acked: make([]bool, blocks), last: -1, ops: map[string]int{}, open: map[int]op{}})
	}
	_ = os.Remove(socket)
	ln, err := net.Listen("unix", socket)
	if err != nil {
		return err
	}
	for _, d := range disks {
		for range *writers {
			go d.write(*pause)
		}
		if *mixed {
			go d.read(*pause)
			go d.flush(*pause)
			go d.discard(*pause)
		}
	}
	for {
		c, err := ln.Accept()
		if err != nil {
			return err
		}
		go func() {
			defer func() { _ = c.Close() }()
			q := make([]byte, 16)
			n, _ := c.Read(q)
			var out any
			switch string(q[:n]) {
			case "status":
				var s []Status
				for _, d := range disks {
					s = append(s, d.status())
				}
				out = s
			case "verify":
				var s []Verified
				for _, d := range disks {
					s = append(s, d.verify())
				}
				out = s
			}
			_ = json.NewEncoder(c).Encode(out)
		}()
	}
}

func ask(q string) (string, error) {
	c, err := net.Dial("unix", socket)
	if err != nil {
		return "", err
	}
	defer func() { _ = c.Close() }()
	if _, err := io.WriteString(c, q); err != nil {
		return "", err
	}
	out, err := io.ReadAll(c)
	return string(out), err
}

func run() error {
	if len(os.Args) < 2 {
		return errors.New("usage: guestio start|status|verify")
	}
	switch os.Args[1] {
	case "serve":
		return serve(os.Args[2:])
	case "start":
		// The console's shell must not hold it: it goes on in the background.
		cmd := exec.Command(os.Args[0], append([]string{"serve"}, os.Args[2:]...)...)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		return cmd.Start()
	case "status", "verify":
		out, err := ask(os.Args[1])
		if err != nil {
			return err
		}
		tag := map[string]string{"status": "ECTOBASE-IO", "verify": "ECTOBASE-IO-VERIFIED"}[os.Args[1]]
		fmt.Printf("%s %s", tag, out)
		return nil
	}
	return fmt.Errorf("unknown command %s", os.Args[1])
}

func main() {
	if err := run(); err != nil {
		fmt.Println("ECTOBASE-IO-ERROR", err)
		os.Exit(1)
	}
}
