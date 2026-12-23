package config

import (
	json "encoding/json/v2"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/haloydev/haloy/internal/constants"
)

const (
	LabelAppName         = "dev.haloy.appName"
	LabelDeploymentID    = "dev.haloy.deployment-id"
	LabelHealthCheckPath = "dev.haloy.health-check-path" // optional default to "/"
	LabelPort            = "dev.haloy.port"              // optional
	LabelMinReadySeconds = "dev.haloy.min-ready-seconds" // optional, default 0

	// Format strings for indexed canonical domains and aliases.
	// Use fmt.Sprintf(LabelDomainCanonical, index) to get "dev.haloy.domain.<index>"
	LabelDomainCanonical = "dev.haloy.domain.%d"
	// Use fmt.Sprintf(LabelDomainAlias, domainIndex, aliasIndex) to get "dev.haloy.domain.<domainIndex>.alias.<aliasIndex>"
	LabelDomainAlias = "dev.haloy.domain.%d.alias.%d"

	// Store each authenticated domain and its aliases together with their
	// policy. Older daemons ignore this label and cannot serve a public route.
	LabelAuthenticatedDomainPrefix = "dev.haloy.authenticated-domain."
	LabelAuthenticatedDomain       = LabelAuthenticatedDomainPrefix + "%d"
)

type ContainerLabels struct {
	AppName         string
	DeploymentID    string
	HealthCheckPath string
	Port            Port
	MinReadySeconds int
	Domains         []Domain
}

// Parse from docker labels to ContainerLabels struct.
func ParseContainerLabels(labels map[string]string) (*ContainerLabels, error) {
	cl := &ContainerLabels{
		AppName:      labels[LabelAppName],
		DeploymentID: labels[LabelDeploymentID],
	}

	if v, ok := labels[LabelPort]; ok {
		cl.Port = Port(v)
	} else {
		cl.Port = constants.DefaultContainerPort
	}

	// Set HealthCheckPath with default value.
	if v, ok := labels[LabelHealthCheckPath]; ok {
		cl.HealthCheckPath = v
	} else {
		cl.HealthCheckPath = constants.DefaultHealthCheckPath
	}

	if v, ok := labels[LabelMinReadySeconds]; ok {
		if parsed, err := strconv.Atoi(v); err == nil {
			cl.MinReadySeconds = parsed
		}
	}

	// Parse domains
	domainMap := make(map[int]*Domain)

	for key, value := range labels {
		var i, j int
		switch {
		case strings.HasPrefix(key, LabelAuthenticatedDomainPrefix):
			if _, err := fmt.Sscanf(key, LabelAuthenticatedDomain, &i); err != nil || i < 0 || key != fmt.Sprintf(LabelAuthenticatedDomain, i) {
				return nil, fmt.Errorf("invalid authenticated domain label %q", key)
			}
			if domainMap[i] != nil {
				return nil, fmt.Errorf("conflicting domain labels for index %d", i)
			}
			var domain Domain
			if err := json.Unmarshal([]byte(value), &domain, json.RejectUnknownMembers(true)); err != nil || domain.ClientAuth == nil {
				return nil, fmt.Errorf("invalid authenticated domain in label %q", key)
			}
			domainMap[i] = &domain
		case strings.HasPrefix(key, "dev.haloy.domain."):
			if _, err := fmt.Sscanf(key, LabelDomainCanonical, &i); err != nil || i < 0 {
				return nil, fmt.Errorf("invalid domain label %q", key)
			}
			domain := getOrCreateDomain(domainMap, i)
			if domain.ClientAuth != nil {
				return nil, fmt.Errorf("conflicting domain labels for index %d", i)
			}
			if key == fmt.Sprintf(LabelDomainCanonical, i) {
				domain.Canonical = value
				continue
			}
			if _, err := fmt.Sscanf(key, LabelDomainAlias, &i, &j); err != nil || j < 0 || key != fmt.Sprintf(LabelDomainAlias, i, j) {
				return nil, fmt.Errorf("invalid domain alias label %q", key)
			}
			domain.Aliases = append(domain.Aliases, value)
		}
	}

	// Build the sorted slice of domains.
	var indices []int
	for i := range domainMap {
		indices = append(indices, i)
	}
	sort.Ints(indices)
	for _, i := range indices {
		cl.Domains = append(cl.Domains, *domainMap[i])
	}

	// Validate the parsed labels.
	if err := cl.Validate(); err != nil {
		return nil, err
	}

	return cl, nil
}

// getOrCreateDomain returns an existing *config.Domain from domainMap or creates a new one.
func getOrCreateDomain(domainMap map[int]*Domain, idx int) *Domain {
	if domain, exists := domainMap[idx]; exists {
		return domain
	}
	domainMap[idx] = &Domain{}
	return domainMap[idx]
}

// ToLabels converts the ContainerLabels struct back to a map[string]string.
func (cl *ContainerLabels) ToLabels() map[string]string {
	labels := map[string]string{
		LabelAppName:         cl.AppName,
		LabelDeploymentID:    cl.DeploymentID,
		LabelHealthCheckPath: cl.HealthCheckPath,
		LabelPort:            cl.Port.String(),
	}

	if cl.MinReadySeconds > 0 {
		labels[LabelMinReadySeconds] = strconv.Itoa(cl.MinReadySeconds)
	}

	// Iterate through the domains slice.
	for i, domain := range cl.Domains {
		if domain.ClientAuth != nil || domain.TrustedProxy != "" {
			// Validated domains are JSON-safe strings. A marshal failure
			// leaves an invalid label, never an unauthenticated route.
			data, _ := json.Marshal(domain)
			labels[fmt.Sprintf(LabelAuthenticatedDomain, i)] = string(data)
			continue
		}

		// Set canonical domain.
		canonicalKey := fmt.Sprintf(LabelDomainCanonical, i)
		labels[canonicalKey] = domain.Canonical

		// Set aliases.
		for j, alias := range domain.Aliases {
			aliasKey := fmt.Sprintf(LabelDomainAlias, i, j)
			labels[aliasKey] = alias
		}
	}

	return labels
}

// We assume that all labels need to be present for the labels to be valid.
func (cl *ContainerLabels) Validate() error {
	if cl.AppName == "" {
		return fmt.Errorf("appName is required")
	}
	if cl.DeploymentID == "" {
		return fmt.Errorf("deploymentID is required")
	}

	if len(cl.Domains) > 0 {
		for _, domain := range cl.Domains {
			if err := domain.Validate(); err != nil {
				return fmt.Errorf("domain validation failed: %w", err)
			}
		}
	}

	if cl.Port == "" {
		return fmt.Errorf("port is required")
	}

	return nil
}
