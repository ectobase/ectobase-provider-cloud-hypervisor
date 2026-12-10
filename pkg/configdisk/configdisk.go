// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package configdisk builds a machine's config disk: a small vfat image
// with its user data, built with dosfstools and mtools, without mounting.
// Ignition JSON goes on an OpenStack config drive (label config-2), which
// Ignition (platform openstack) and cloud-init read; anything else on a
// NoCloud seed (label cidata). The image is deterministic: the same user
// data and metadata give the same bytes, so a migration target or a
// recreation rebuilds the same disk.
package configdisk

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

// MaxUserData is the largest user data a config disk takes.
const MaxUserData = 1 << 20

// imageKiB is the image's size: 1 MiB of user data and the metadata fit a
// 2 MiB FAT12 file system with room to spare.
const imageKiB = 2048

// The labels the guests look for.
const (
	LabelNoCloud     = "cidata"
	LabelConfigDrive = "config-2"
)

// Fixed volume id and timestamps make the image deterministic.
const (
	volumeID = "0ec70000"
	// sourceDateEpoch is 1980-01-02T00:00:00Z: FAT has no earlier dates.
	sourceDateEpoch = "315619200"
)

// Meta is the instance metadata: a stable instance id and the hostname.
type Meta struct {
	InstanceID string
	Hostname   string
}

// Format is the kind of config disk.
type Format int

const (
	// NoCloud is a cidata seed: user-data and meta-data.
	NoCloud Format = iota
	// ConfigDrive is an OpenStack config drive: openstack/latest/user_data
	// and meta_data.json.
	ConfigDrive
)

// Detect picks the format of userData: Ignition JSON, an object whose
// "ignition" object has a "version" string, is a ConfigDrive; anything
// else, including nothing, is NoCloud.
func Detect(userData []byte) Format {
	var doc struct {
		Ignition *struct {
			Version *string `json:"version"`
		} `json:"ignition"`
	}
	if json.Unmarshal(userData, &doc) == nil && doc.Ignition != nil && doc.Ignition.Version != nil {
		return ConfigDrive
	}
	return NoCloud
}

// Builder runs the tools. Empty names are looked up on PATH.
type Builder struct {
	MkfsVfat string
	Mmd      string
	Mcopy    string
}

func or(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// Build writes the config disk of userData and meta to path, atomically
// (the image is fsynced before the rename, its directory after).
// User data over MaxUserData is an error the caller reports as
// InvalidArgument.
func (b Builder) Build(ctx context.Context, path string, userData []byte, meta Meta) error {
	if len(userData) > MaxUserData {
		return fmt.Errorf("user data is %d bytes, more than %d", len(userData), MaxUserData)
	}
	tmp, err := os.MkdirTemp(filepath.Dir(path), ".configdisk-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	img := filepath.Join(tmp, "config.img")

	label, dirs, files := LabelNoCloud, []string(nil), map[string][]byte{}
	switch Detect(userData) {
	case ConfigDrive:
		md, err := json.Marshal(map[string]string{"uuid": meta.InstanceID, "hostname": meta.Hostname})
		if err != nil {
			return err
		}
		label = LabelConfigDrive
		dirs = []string{"::openstack", "::openstack/latest"}
		files["::openstack/latest/user_data"] = userData
		files["::openstack/latest/meta_data.json"] = md
	default:
		files["::user-data"] = userData
		// JSON strings are YAML double-quoted scalars: a value cannot
		// break out of its line.
		files["::meta-data"] = fmt.Appendf(nil, "instance-id: %s\nlocal-hostname: %s\n", quote(meta.InstanceID), quote(meta.Hostname))
	}

	env := []string{"PATH=" + os.Getenv("PATH"), "TZ=UTC", "SOURCE_DATE_EPOCH=" + sourceDateEpoch, "MTOOLSRC=/dev/null", "MTOOLS_SKIP_CHECK=1"}
	run := func(name string, args ...string) error {
		cmd := exec.CommandContext(ctx, name, args...)
		cmd.Env = env
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("%s %v: %w: %s", name, args, err, bytes.TrimSpace(out.Bytes()))
		}
		return nil
	}
	if err := run(or(b.MkfsVfat, "mkfs.vfat"), "-C", img, fmt.Sprint(imageKiB), "-n", label, "--invariant", "-i", volumeID); err != nil {
		return err
	}
	if len(dirs) > 0 {
		if err := run(or(b.Mmd, "mmd"), append([]string{"-i", img}, dirs...)...); err != nil {
			return err
		}
	}
	// A fixed order: mcopy allocates clusters in the order files arrive.
	names := []string{"::user-data", "::meta-data", "::openstack/latest/user_data", "::openstack/latest/meta_data.json"}
	for i, name := range names {
		data, ok := files[name]
		if !ok {
			continue
		}
		src := filepath.Join(tmp, fmt.Sprintf("f%d", i))
		if err := os.WriteFile(src, data, 0o600); err != nil {
			return err
		}
		if err := run(or(b.Mcopy, "mcopy"), "-i", img, src, name); err != nil {
			return err
		}
	}
	if err := os.Chmod(img, 0o600); err != nil {
		return err
	}
	if err := syncPath(img); err != nil {
		return err
	}
	if err := os.Rename(img, path); err != nil {
		return err
	}
	return syncPath(filepath.Dir(path))
}

// quote is s as a JSON string, which YAML reads as a double-quoted scalar.
func quote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// syncPath fsyncs the file or directory at path.
func syncPath(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	return f.Sync()
}
