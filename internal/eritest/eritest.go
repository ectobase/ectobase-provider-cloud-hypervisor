// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package eritest serves ERI servers over a real unix socket for tests, as
// the binary does.
package eritest

import (
	"os"
	"path/filepath"
	"testing"

	"google.golang.org/grpc"

	"github.com/ectobase/ectobase/eri/conformance"
	"github.com/ectobase/ectobase/eri/socket"
)

// Serve serves register's services on a unix socket in a short directory
// under /tmp (unix socket paths are limited to 107 bytes) and returns a
// connection to it. Server and connection are closed when the test ends.
func Serve(t testing.TB, register func(*grpc.Server)) grpc.ClientConnInterface {
	t.Helper()
	srv := grpc.NewServer()
	register(srv)
	return ServeOn(t, srv)
}

// ServeOn serves srv as Serve does; the caller may Stop it earlier.
func ServeOn(t testing.TB, srv *grpc.Server) grpc.ClientConnInterface {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "eri-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	endpoint := "unix://" + filepath.Join(dir, "eri.sock")
	lis, err := socket.Listen(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	conn, err := socket.Dial(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// Dialer returns a conformance.Dialer that always answers cc.
func Dialer(cc grpc.ClientConnInterface) conformance.Dialer {
	return func(*testing.T) grpc.ClientConnInterface { return cc }
}
