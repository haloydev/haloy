package config

import (
	"maps"
	"strings"
	"testing"
)

func TestClientConfig_AddServer(t *testing.T) {
	tests := []struct {
		name        string
		initial     ClientConfig
		url         string
		tokenEnv    string
		force       bool
		expectError bool
		errMsg      string
		expected    map[string]ServerConfig
	}{
		{
			name:     "add new server to empty config",
			initial:  ClientConfig{},
			url:      "https://api.example.com",
			tokenEnv: "API_TOKEN",
			force:    false,
			expected: map[string]ServerConfig{
				"api.example.com": {TokenEnv: "API_TOKEN"},
			},
		},
		{
			name: "add new server to existing config",
			initial: ClientConfig{
				Servers: map[string]ServerConfig{
					"existing.com": {TokenEnv: "EXISTING_TOKEN"},
				},
			},
			url:      "new.example.com",
			tokenEnv: "NEW_TOKEN",
			force:    false,
			expected: map[string]ServerConfig{
				"existing.com":    {TokenEnv: "EXISTING_TOKEN"},
				"new.example.com": {TokenEnv: "NEW_TOKEN"},
			},
		},
		{
			name: "existing server is rejected without force",
			initial: ClientConfig{
				Servers: map[string]ServerConfig{"existing.com": {TokenEnv: "EXISTING_TOKEN"}},
			},
			url:         "https://existing.com",
			tokenEnv:    "NEW_TOKEN",
			expectError: true,
			errMsg:      "already exists",
			expected:    map[string]ServerConfig{"existing.com": {TokenEnv: "EXISTING_TOKEN"}},
		},
		{
			name: "force replaces existing server",
			initial: ClientConfig{
				Servers: map[string]ServerConfig{"existing.com": {TokenEnv: "EXISTING_TOKEN"}},
			},
			url:      "existing.com",
			tokenEnv: "NEW_TOKEN",
			force:    true,
			expected: map[string]ServerConfig{"existing.com": {TokenEnv: "NEW_TOKEN"}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := tt.initial
			err := config.AddServer(tt.url, tt.tokenEnv, tt.force)

			if tt.expectError {
				if err == nil {
					t.Errorf("AddServer() expected error but got none")
				} else if tt.errMsg != "" && !strings.Contains(err.Error(), tt.errMsg) {
					t.Errorf("AddServer() error = %v, expected to contain %v", err, tt.errMsg)
				}
			} else if err != nil {
				t.Errorf("AddServer() unexpected error = %v", err)
			}
			if !maps.Equal(config.Servers, tt.expected) {
				t.Errorf("AddServer() servers = %v, expected %v", config.Servers, tt.expected)
			}
		})
	}
}
