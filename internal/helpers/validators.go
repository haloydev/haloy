package helpers

import (
	"fmt"
	"strconv"
	"strings"
)

func IsValidDomain(domain string) error {
	if len(domain) == 0 || len(domain) > 253 {
		return fmt.Errorf("domain length must be between 1 and 253 characters")
	}

	if strings.HasPrefix(domain, ".") || strings.HasSuffix(domain, ".") {
		return fmt.Errorf("domain cannot start or end with a dot")
	}

	if strings.HasPrefix(domain, "-") || strings.HasSuffix(domain, "-") {
		return fmt.Errorf("domain cannot start or end with a hyphen")
	}

	if domain == "localhost" {
		return nil
	}

	labels := strings.Split(domain, ".")
	if len(labels) < 2 {
		return fmt.Errorf("domain must have at least two labels (e.g., example.com)")
	}

	for i, label := range labels {
		if i == len(labels)-1 {
			if err := validateTLD(label); err != nil {
				return fmt.Errorf("invalid TLD '%s': %w", label, err)
			}
		} else {
			if err := validateDomainLabel(label); err != nil {
				return fmt.Errorf("invalid label '%s': %w", label, err)
			}
		}
	}

	return nil
}

func validateDomainLabel(label string) error {
	if len(label) == 0 || len(label) > 63 {
		return fmt.Errorf("label length must be between 1 and 63 characters")
	}

	if strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
		return fmt.Errorf("label cannot start or end with hyphen")
	}

	for _, r := range label {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '-') {
			return fmt.Errorf("label contains invalid character: %c", r)
		}
	}

	return nil
}

func validateTLD(tld string) error {
	if len(tld) < 2 || len(tld) > 63 {
		return fmt.Errorf("TLD length must be between 2 and 63 characters")
	}

	if strings.HasPrefix(tld, "-") || strings.HasSuffix(tld, "-") {
		return fmt.Errorf("TLD cannot start or end with hyphen")
	}

	for _, r := range tld {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9')) {
			return fmt.Errorf("TLD contains invalid character: %c", r)
		}
	}

	return nil
}

// ValidatePort checks if a port string is a valid port number (1-65535)
func ValidatePort(port string) error {
	portNum, err := strconv.Atoi(port)
	if err != nil {
		return fmt.Errorf("must be a number")
	}
	if portNum < 1 || portNum > 65535 {
		return fmt.Errorf("must be between 1 and 65535")
	}
	return nil
}
