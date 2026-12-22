package proxy

import (
	"crypto/tls"
	"crypto/x509"
	"strings"
)

func (p *Proxy) newTLSConfig(roots *x509.CertPool) *tls.Config {
	cfg := &tls.Config{
		NextProtos: []string{"h2", "http/1.1"},
		MinVersion: tls.VersionTLS12,
	}
	if p.certLoader != nil {
		cfg.GetCertificate = p.certLoader.GetCertificate
	}
	if roots == nil {
		cfg.GetConfigForClient = p.getConfigForClient
	} else {
		cfg.ClientAuth = tls.RequireAndVerifyClientCert
		cfg.ClientCAs = roots
		// Never resume a ticket issued under a different SNI or CA policy.
		cfg.SessionTicketsDisabled = true
	}
	return cfg
}

// getConfigForClient selects a prebuilt config by SNI. Returning nil leaves
// the listener's existing certificate selection and public TLS policy intact.
func (p *Proxy) getConfigForClient(hello *tls.ClientHelloInfo) (*tls.Config, error) {
	if route := p.compiled.Load().hosts[strings.ToLower(hello.ServerName)]; route != nil {
		return route.clientTLS, nil
	}
	return nil, nil
}

// A keep-alive connection or HTTP/2 stream can outlive a routing update.
// Require a verified handshake and recheck the chain against the current CA.
func verifyClient(state *tls.ConnectionState, roots *x509.CertPool) bool {
	if len(state.VerifiedChains) == 0 || len(state.PeerCertificates) == 0 {
		return false
	}
	opts := x509.VerifyOptions{
		Roots:     roots,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	if len(state.PeerCertificates) > 1 {
		opts.Intermediates = x509.NewCertPool()
		for _, cert := range state.PeerCertificates[1:] {
			opts.Intermediates.AddCert(cert)
		}
	}
	_, err := state.PeerCertificates[0].Verify(opts)
	return err == nil
}
