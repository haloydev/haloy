package haloy

import (
	"context"
	"crypto/x509"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/haloydev/haloy/internal/apiclient"
	"github.com/haloydev/haloy/internal/apitypes"
	"github.com/haloydev/haloy/internal/config"
	"github.com/haloydev/haloy/internal/origin"
	"github.com/haloydev/haloy/internal/ui"
)

const clientCAExpiryNotice = 30 * 24 * time.Hour

// A rotated CA often keeps its name, so the date tells the two apart.
func describeClientCA(cert *x509.Certificate) string {
	name := cert.Subject.String()
	if name == "" {
		name = fmt.Sprintf("serial %x", cert.SerialNumber)
	}
	return fmt.Sprintf("%q (expires %s)", name, cert.NotAfter.UTC().Format(time.DateOnly))
}

// Bundles are validated before they get here, or come from a server that
// validated them. Skip anything unreadable, since the callers only advise.
func clientCAs(domain config.Domain) []*x509.Certificate {
	if domain.ClientAuth == nil {
		return nil
	}
	certs, err := origin.ParseClientCACertificates(domain.ClientAuth.CAPEM)
	if err != nil {
		return nil
	}
	return certs
}

// Targets and replicas can repeat the same domain, so drop duplicate lines.
func appendUnique(lines []string, line string) []string {
	if slices.Contains(lines, line) {
		return lines
	}
	return append(lines, line)
}

func clientCASummary(domains []config.Domain) []string {
	var lines []string
	for _, domain := range domains {
		for _, cert := range clientCAs(domain) {
			lines = appendUnique(lines, fmt.Sprintf("Client CA for %s: %s", domain.Canonical, describeClientCA(cert)))
		}
	}
	return lines
}

func clientCAExpiryWarnings(domains []config.Domain, now time.Time) []string {
	var warnings []string
	for _, domain := range domains {
		for _, cert := range clientCAs(domain) {
			var problem string
			switch {
			case now.After(cert.NotAfter):
				problem = "has expired and can no longer verify client certificates"
			case now.Before(cert.NotBefore):
				problem = fmt.Sprintf("cannot verify client certificates until %s", cert.NotBefore.UTC().Format(time.RFC3339))
			case cert.NotAfter.Sub(now) < clientCAExpiryNotice:
				problem = "expires soon. Rotate it before then, or clients that depend on it will be rejected"
			default:
				continue
			}
			warnings = appendUnique(warnings, fmt.Sprintf("%s: client CA %s %s", domain.Canonical, describeClientCA(cert), problem))
		}
	}
	return warnings
}

func warnClientCAExpiry(targets map[string]config.TargetConfig) {
	var domains []config.Domain
	for _, name := range slices.Sorted(maps.Keys(targets)) {
		domains = append(domains, targets[name].Domains...)
	}
	for _, warning := range clientCAExpiryWarnings(domains, time.Now()) {
		ui.Warn("%s", warning)
	}
}

// clientCAChangeWarnings compares hostnames that require client certificates
// both now and after the rollback. The server already refuses to drop mTLS
// from a hostname without explicit authorization.
func clientCAChangeWarnings(current, restored []config.Domain) []string {
	trusted := make(map[string][]*x509.Certificate)
	for _, domain := range current {
		certs := clientCAs(domain)
		for _, host := range append([]string{domain.Canonical}, domain.Aliases...) {
			trusted[strings.ToLower(host)] = certs
		}
	}
	var warnings []string
	for _, domain := range restored {
		after := clientCAs(domain)
		for _, host := range append([]string{domain.Canonical}, domain.Aliases...) {
			before := trusted[strings.ToLower(host)]
			if len(before) == 0 || len(after) == 0 {
				continue
			}
			for _, cert := range before {
				if !slices.ContainsFunc(after, cert.Equal) {
					warnings = appendUnique(warnings, fmt.Sprintf("%s: this rollback stops trusting client CA %s. Clients that depend on it will be rejected", host, describeClientCA(cert)))
				}
			}
			for _, cert := range after {
				if !slices.ContainsFunc(before, cert.Equal) {
					warnings = appendUnique(warnings, fmt.Sprintf("%s: this rollback trusts client CA %s, which the current deployment does not", host, describeClientCA(cert)))
				}
			}
		}
	}
	return warnings
}

// A rollback restores the CA saved with the old deployment, which can undo a
// rotation. This is advice only: a failed lookup must not block recovery.
func warnClientCAChanges(ctx context.Context, api *apiclient.APIClient, appName string, restored config.TargetConfig, prefix string) {
	if !restored.RequiresClientAuth() {
		return
	}
	pui := &ui.PrefixedUI{Prefix: prefix}
	status, err := api.GetJSON[apitypes.AppStatusResponse](ctx, fmt.Sprintf("status/%s", appName))
	if err != nil {
		pui.Warn("Unable to check whether this rollback changes the trusted client CA: %v", err)
		return
	}
	for _, warning := range clientCAChangeWarnings(status.Domains, restored.Domains) {
		pui.Warn("%s", warning)
	}
}
