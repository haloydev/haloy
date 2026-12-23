// Package origin validates per-domain client authentication policies shared by
// the deployment configuration and the HTTPS proxy.
package origin

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"errors"
)

const TrustedProxyCloudflare = "cloudflare"

func ValidateTrustedProxy(name string, clientAuth bool) error {
	switch name {
	case "":
		return nil
	case TrustedProxyCloudflare:
		if !clientAuth {
			return errors.New("trusted_proxy requires client_auth")
		}
		return nil
	default:
		return errors.New("trusted_proxy must be 'cloudflare' or omitted")
	}
}

// ParseClientCAs builds a pool exclusively from the supplied public CA
// certificates.
func ParseClientCAs(bundle string) (*x509.CertPool, error) {
	certs, err := ParseClientCACertificates(bundle)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	for _, cert := range certs {
		pool.AddCert(cert)
	}
	return pool, nil
}

// ParseClientCACertificates returns the certificates in a public CA bundle.
// AppendCertsFromPEM would silently skip malformed blocks, private keys and
// other unexpected material. Validity dates are not checked, because expiry
// must not invalidate a saved deployment or the proxy's whole snapshot.
func ParseClientCACertificates(bundle string) ([]*x509.Certificate, error) {
	data := bytes.TrimSpace([]byte(bundle))
	if len(data) == 0 {
		return nil, errors.New("expected at least one PEM CA certificate")
	}

	var certs []*x509.Certificate
	for len(data) > 0 {
		block, rest := pem.Decode(data)
		// Decode searches ahead for the next valid block. Check that it
		// consumed exactly one block, starting at the first byte.
		if block == nil || block.Type != "CERTIFICATE" || len(block.Headers) != 0 ||
			!bytes.HasPrefix(data, []byte("-----BEGIN CERTIFICATE-----")) ||
			bytes.Count(data[:len(data)-len(rest)], []byte("-----BEGIN ")) != 1 {
			return nil, errors.New("expected only PEM CA certificates")
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil || !cert.IsCA || (cert.KeyUsage != 0 && cert.KeyUsage&x509.KeyUsageCertSign == 0) {
			return nil, errors.New("expected a CA certificate suitable for certificate signing")
		}
		certs = append(certs, cert)
		data = bytes.TrimSpace(rest)
	}
	return certs, nil
}
