// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

//go:build e2e

package endtoend

import (
	"fmt"
	"os"
	"testing"

	"github.com/ceph/go-ceph/rados"
	"github.com/ceph/go-ceph/rbd"
)

// The VM test's cluster (nix/vmtest/e2e.py): its client conf and admin
// keyring.
const (
	confEnv    = "ECTOBASE_CEPH_TEST_CONF"
	keyringEnv = "ECTOBASE_CEPH_TEST_KEYRING"
	pool       = "rbd"
)

// cluster is the VM test's cluster.
type cluster struct{ conf, keyring string }

func vmCluster(t *testing.T) *cluster {
	t.Helper()
	c := &cluster{conf: os.Getenv(confEnv), keyring: os.Getenv(keyringEnv)}
	if c.conf == "" || c.keyring == "" {
		t.Skipf("%s and %s are not set: run in the NixOS VM test (make test-vm)", confEnv, keyringEnv)
	}
	return c
}

// writeImage writes data at the start of volume's image, as the admin.
// provider-ceph keeps a volume in the RBD namespace of its id, as the
// image "disk".
func (c *cluster) writeImage(t *testing.T, volume string, data []byte) {
	t.Helper()
	conn, err := rados.NewConnWithUser("admin")
	if err != nil {
		t.Fatal(err)
	}
	err = conn.ReadConfigFile(c.conf)
	if err == nil {
		err = conn.SetConfigOption("keyring", c.keyring)
	}
	if err == nil {
		err = conn.Connect()
	}
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Shutdown()
	ioctx, err := conn.OpenIOContext(pool)
	if err != nil {
		t.Fatal(err)
	}
	defer ioctx.Destroy()
	ioctx.SetNamespace(volume)
	img, err := rbd.OpenImage(ioctx, "disk", rbd.NoSnapshot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = img.Close() }()
	if n, err := img.WriteAt(data, 0); err != nil || n != len(data) {
		t.Fatal(fmt.Errorf("writing the image: %d bytes, %w", n, err))
	}
	if err := img.Flush(); err != nil {
		t.Fatal(err)
	}
}
