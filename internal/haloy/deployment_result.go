package haloy

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/haloydev/haloy/internal/apiclient"
	"github.com/haloydev/haloy/internal/apitypes"
	"github.com/haloydev/haloy/internal/config"
	"github.com/haloydev/haloy/internal/constants"
	"github.com/haloydev/haloy/internal/logging"
	"github.com/haloydev/haloy/internal/ui"
	"github.com/spf13/cobra"
)

func deploymentFlags(cmd *cobra.Command, quiet *bool, allow *[]string) {
	cmd.Flags().BoolVar(quiet, "no-logs", false, "Wait for the deployment result without displaying logs")
	cmd.Flags().StringArrayVar(allow, "allow-public-host", nil, "Allow removal of mTLS for this exact hostname (repeat for each hostname and alias)")
}

// Scope each authorization to a single selected target, including on multi-server deployments.
func domainPolicies(targets map[string]config.TargetConfig, allow []string) (map[string]apitypes.DomainPolicy, error) {
	policies := make(map[string]apitypes.DomainPolicy)
	public := make(map[string][]string)
	for name, target := range targets {
		if len(target.Domains) == 0 {
			continue
		}
		policies[name] = apitypes.DomainPolicy{DomainPolicyVersion: constants.DomainPolicyVersion}
		for _, d := range target.Domains {
			if d.ClientAuth != nil {
				continue
			}
			for _, h := range append([]string{d.Canonical}, d.Aliases...) {
				host := strings.ToLower(h)
				public[host] = append(public[host], name)
			}
		}
	}
	for _, h := range allow {
		host := strings.ToLower(h)
		if len(public[host]) != 1 {
			return nil, fmt.Errorf("--allow-public-host %q must match a public hostname on exactly one selected target", h)
		}
		name := public[host][0]
		policy := policies[name]
		policy.AllowPublicHosts = append(policy.AllowPublicHosts, host)
		policies[name] = policy
	}
	return policies, nil
}

func checkDomainSupport(target config.TargetConfig, caps serverCapabilities) error {
	if target.RequiresClientAuth() && !hasCapability(caps, constants.CapabilityClientAuth) {
		return fmt.Errorf("server %s: cannot confirm domain client authentication support; check haloyd and haloy-proxy versions and health", target.Server)
	}
	if len(target.Domains) > 0 && !hasCapability(caps, constants.CapabilityDomainPolicy) {
		return fmt.Errorf("server %s: upgrade haloyd before deploying domains (%s required)", target.Server, constants.CapabilityDomainPolicy)
	}
	return nil
}

// Allow for image retrieval, event batching, and the daemon's 15-minute update
// deadline. SSE keepalives alone cannot establish deployment success.
func waitForDeployment(ctx context.Context, api *apiclient.APIClient, id, prefix string, quiet bool) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Minute)
	defer cancel()
	var result error
	var success bool
	err := api.Stream(ctx, "deploy/"+id+"/logs", func(data string) bool {
		var entry logging.LogEntry
		if err := json.Unmarshal([]byte(data), &entry); err != nil {
			result = fmt.Errorf("invalid deployment event: %w", err)
			return true
		}
		if entry.DeploymentID != id {
			result = fmt.Errorf("unexpected deployment ID %q in stream for %s", entry.DeploymentID, id)
			return true
		}
		if entry.IsDeploymentFailed || entry.IsDeploymentComplete && !entry.IsDeploymentSuccess {
			msg := entry.Message
			if detail, ok := entry.Fields["error"].(string); ok && detail != "" {
				msg += ": " + detail
			}
			result = fmt.Errorf("deployment %s failed: %s", id, msg)
			return true
		}
		if !quiet {
			ui.DisplayLogEntry(entry, prefix)
		}
		success = entry.IsDeploymentComplete && entry.IsDeploymentSuccess
		return success
	})
	if err != nil {
		return fmt.Errorf("waiting for deployment %s: %w", id, err)
	}
	if result != nil {
		return result
	}
	if !success {
		return fmt.Errorf("stream closed before deployment %s was confirmed", id)
	}
	return nil
}
