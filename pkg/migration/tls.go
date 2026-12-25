// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package migration

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
)

// Group is the organization of every host's migration certificate. A cell's CA
// also issues other certificates, and a relay talks to no holder of those.
const Group = "ectobase:migration"

// Files are where this host's migration TLS files are. They change while the daemon
// runs: each migration uses what they hold when it starts.
type Files struct {
	// CA has the CAs of all cells, Cert and Key are this host's: PEM.
	CA, Cert, Key string
	// Number has the number of the bundle of CAs in CA, in decimal. "": there is none.
	Number string
}

// TLS is what the relay of one migration uses of Files: PEM.
type TLS struct {
	CA   string `json:"ca"`
	Cert string `json:"cert"`
	Key  string `json:"key"`
}

// Load reads the files, and the number of the bundle: 0 without a Number file. It
// refuses what no migration could use. The number is read before the CAs, so that a
// bundle that is replaced meanwhile is never named by a number newer than itself.
func (f Files) Load() (TLS, int64, error) {
	var number int64
	if f.Number != "" {
		data, err := os.ReadFile(f.Number)
		if err != nil {
			return TLS{}, 0, fmt.Errorf("the number of the CAs for migrations: %w", err)
		}
		if number, err = strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64); err != nil || number < 0 {
			return TLS{}, 0, fmt.Errorf("the number of the CAs for migrations: %s has no number", f.Number)
		}
	}
	var out TLS
	for _, r := range []struct {
		path string
		to   *string
	}{{f.CA, &out.CA}, {f.Cert, &out.Cert}, {f.Key, &out.Key}} {
		data, err := os.ReadFile(r.path)
		if err != nil {
			return TLS{}, 0, fmt.Errorf("the host's TLS files for migrations: %w", err)
		}
		*r.to = string(data)
	}
	_, cert, err := out.parse()
	if err != nil {
		return TLS{}, 0, fmt.Errorf("the host's TLS files for migrations: %w", err)
	}
	if err := inGroup(cert.Leaf); err != nil {
		return TLS{}, 0, fmt.Errorf("the host's TLS files for migrations: %w", err)
	}
	return out, number, nil
}

func (t TLS) parse() (*x509.CertPool, tls.Certificate, error) {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(t.CA)) {
		return nil, tls.Certificate{}, errors.New("no CA certificate")
	}
	cert, err := tls.X509KeyPair([]byte(t.Cert), []byte(t.Key))
	return pool, cert, err
}

// inGroup checks that cert was issued for migrations.
func inGroup(cert *x509.Certificate) error {
	if cert == nil || !slices.Contains(cert.Subject.Organization, Group) {
		return fmt.Errorf("the certificate is not of the group %s", Group)
	}
	return nil
}

// peerInGroup checks the other host's certificate, which the handshake has verified.
func peerInGroup(c tls.ConnectionState) error {
	if len(c.PeerCertificates) == 0 {
		return errors.New("the other host has no certificate")
	}
	return inGroup(c.PeerCertificates[0])
}

// Server is the target relay's TLS: TLS 1.3, the host's certificate, and a
// client certificate of Group from one of the CAs required.
func (t TLS) Server() (*tls.Config, error) {
	pool, cert, err := t.parse()
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		MinVersion:       tls.VersionTLS13,
		Certificates:     []tls.Certificate{cert},
		ClientCAs:        pool,
		ClientAuth:       tls.RequireAndVerifyClientCert,
		VerifyConnection: peerInGroup,
	}, nil
}

// Client is the source relay's TLS: TLS 1.3, the host's certificate, and the
// target's certificate, of Group, verified against the CAs and the endpoint's host.
func (t TLS) Client() (*tls.Config, error) {
	pool, cert, err := t.parse()
	if err != nil {
		return nil, err
	}
	return &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}, RootCAs: pool, VerifyConnection: peerInGroup}, nil
}
