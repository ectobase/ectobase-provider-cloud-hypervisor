// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package chtest

import (
	"os"
	"os/signal"
	"sync"
	"testing"

	"golang.org/x/sys/unix"
)

// HoldOpen makes the next open of the file path by another process wait, as on a storage
// that does not answer: until release, or for as long as the kernel waits for the holder
// of a lease (/proc/sys/fs/lease-break-time, 45 seconds). opening is closed once that open
// waits. Nobody may have the file open, and one test at a time may hold one.
func HoldOpen(t testing.TB, path string) (opening <-chan struct{}, release func()) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	// The kernel tells the holder of the lease that somebody opens the file.
	sig, c := make(chan os.Signal, 1), make(chan struct{})
	signal.Notify(sig, unix.SIGIO)
	if _, err := unix.FcntlInt(f.Fd(), unix.F_SETLEASE, unix.F_WRLCK); err != nil {
		t.Fatalf("a lease on %s: %v", path, err)
	}
	done := make(chan struct{})
	go func() {
		select {
		case <-sig:
			close(c)
		case <-done:
		}
	}()
	release = sync.OnceFunc(func() {
		signal.Stop(sig)
		close(done)
		_ = f.Close() // and with it the lease
	})
	t.Cleanup(release)
	return c, release
}
