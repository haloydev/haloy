package origin

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"strings"
	"testing"
)

func certificatePEM(t *testing.T, isCA bool, usage x509.KeyUsage) string {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		BasicConstraintsValid: true,
		IsCA:                  isCA,
		KeyUsage:              usage,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func TestParseClientCAs(t *testing.T) {
	ca := certificatePEM(t, true, x509.KeyUsageCertSign)
	second := certificatePEM(t, true, 0)
	pool, err := ParseClientCAs(" \n" + ca + "\t\n" + strings.ReplaceAll(second, "\n", "\r\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := x509.NewCertPool()
	want.AppendCertsFromPEM([]byte(ca + second))
	if !pool.Equal(want) {
		t.Error("pool should contain only the two supplied CAs")
	}

	key := "-----BEGIN PRIVATE KEY-----\nc2VjcmV0\n-----END PRIVATE KEY-----\n"
	for name, input := range map[string]string{
		"empty":                 "  ",
		"path":                  "/srv/client-ca.pem",
		"leaf":                  certificatePEM(t, false, x509.KeyUsageDigitalSignature),
		"wrong key usage":       certificatePEM(t, true, x509.KeyUsageDigitalSignature),
		"invalid DER":           "-----BEGIN CERTIFICATE-----\nYQ==\n-----END CERTIFICATE-----",
		"skipped corrupt block": "-----BEGIN CERTIFICATE-----\n!\n" + ca,
		"truncated block":       ca + "-----BEGIN CERTIFICATE-----",
		"key before":            key + ca,
		"key after":             ca + key,
		"headers":               strings.Replace(ca, "\n", "\nComment: text\n\n", 1),
		"preamble":              "comment\n" + ca,
		"interleaved text":      ca + "comment\n" + second,
		"trailing text":         ca + "comment",
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := ParseClientCAs(input); err == nil || got != nil {
				t.Fatal("accepted an invalid CA bundle")
			}
		})
	}
}

func TestValidateTrustedProxy(t *testing.T) {
	for _, tc := range []struct {
		name        string
		auth, valid bool
	}{
		{"", false, true},
		{"", true, true},
		{"cloudflare", false, false},
		{"cloudflare", true, true},
		{"other", true, false},
	} {
		if err := ValidateTrustedProxy(tc.name, tc.auth); (err == nil) != tc.valid {
			t.Errorf("ValidateTrustedProxy(%q, %t) = %v", tc.name, tc.auth, err)
		}
	}
}
