package cdc

import (
	"cmp"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
)

var errHandshake = errors.New("TLS handshake failed")

// parseTLS reads sslmode and sslrootcert with libpq's meaning.
func (d *dsn) parseTLS(q url.Values) error {
	mode, root := q.Get("sslmode"), q.Get("sslrootcert")
	if root == "system" {
		if mode != "" && mode != "verify-full" {
			return fmt.Errorf("sslrootcert=system needs sslmode=verify-full, not %s", mode)
		}
		mode, root = "verify-full", ""
	}
	d.sslmode = cmp.Or(mode, "prefer")
	switch d.sslmode {
	case "disable", "prefer", "require", "verify-ca", "verify-full":
	default:
		return fmt.Errorf("sslmode=%s is not supported, use disable, prefer, require, verify-ca or verify-full", mode)
	}
	if d.network == "unix" {
		d.sslmode = "disable"
	}
	if root == "" || d.sslmode == "disable" || d.sslmode == "prefer" {
		return nil
	}
	pem, err := os.ReadFile(root)
	if err != nil {
		return fmt.Errorf("sslrootcert: %w", err)
	}
	d.roots = x509.NewCertPool()
	if !d.roots.AppendCertsFromPEM(pem) {
		return fmt.Errorf("sslrootcert: no certificate in %s", root)
	}
	if d.sslmode == "require" {
		d.sslmode = "verify-ca"
	}
	return nil
}

// startTLS asks the server for TLS. With prefer, a refusal leaves the
// connection as it was.
func startTLS(nc net.Conn, d dsn) (net.Conn, error) {
	if _, err := nc.Write([]byte{0, 0, 0, 8, 0x04, 0xd2, 0x16, 0x2f}); err != nil {
		return nil, netError{err}
	}
	var answer [1]byte
	if _, err := io.ReadFull(nc, answer[:]); err != nil {
		return nil, netError{err}
	}
	if answer[0] != 'S' {
		if d.sslmode == "prefer" {
			return nc, nil
		}
		return nil, fmt.Errorf("sslmode=%s, but the server does not accept TLS", d.sslmode)
	}
	cfg := &tls.Config{ServerName: d.host, RootCAs: d.roots}
	if d.sslmode != "verify-full" {
		// verify-ca checks the chain itself below, without the host name.
		cfg.InsecureSkipVerify = true
	}
	if d.sslmode == "verify-ca" {
		cfg.VerifyConnection = func(s tls.ConnectionState) error {
			opts := x509.VerifyOptions{Roots: d.roots, Intermediates: x509.NewCertPool()}
			for _, c := range s.PeerCertificates[1:] {
				opts.Intermediates.AddCert(c)
			}
			if _, err := s.PeerCertificates[0].Verify(opts); err != nil {
				return &tls.CertificateVerificationError{UnverifiedCertificates: s.PeerCertificates, Err: err}
			}
			return nil
		}
	}
	t := tls.Client(nc, cfg)
	err := t.Handshake()
	if _, bad := errors.AsType[*tls.CertificateVerificationError](err); bad {
		return nil, fmt.Errorf("sslmode=%s: %w", d.sslmode, err) // trying again cannot help
	}
	if err != nil {
		return nil, netError{fmt.Errorf("%w: %w", errHandshake, err)}
	}
	return t, nil
}
