module github.com/ectobase/ectobase-provider-cloud-hypervisor

go 1.27.4

// The core, its ERI module, the apiserver-kit fork and provider-ceph (the
// end-to-end test only) are local checkouts until they are published.
replace (
	github.com/ectobase/ectobase => ../ectobase
	github.com/ectobase/ectobase-provider-ceph => ../ectobase-provider-ceph
	github.com/ectobase/ectobase/eri => ../ectobase/eri
	go.opendefense.cloud/kit => ../apiserver-kit
)

require (
	github.com/ceph/go-ceph v0.42.1
	github.com/coreos/go-systemd/v22 v22.7.0
	github.com/ectobase/ectobase-provider-ceph v0.0.0-00010101000000-000000000000
	github.com/ectobase/ectobase/eri v0.0.0-00010101000000-000000000000
	github.com/godbus/dbus/v5 v5.2.4
	golang.org/x/sys v0.51.0
	google.golang.org/grpc v1.85.1
	google.golang.org/protobuf v1.36.12
)

require (
	github.com/klauspost/compress v1.20.5 // indirect
	github.com/opencontainers/go-digest v1.0.0 // indirect
	github.com/opencontainers/image-spec v1.1.1 // indirect
	golang.org/x/net v0.60.0 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/text v0.42.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20260817212433-ac3dfec99bb1 // indirect
	oras.land/oras-go/v2 v2.7.1 // indirect
)
