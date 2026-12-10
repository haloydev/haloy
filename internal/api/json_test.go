package api

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/haloydev/haloy/internal/apitypes"
)

func TestDecodeJSON_ValidDeployRequestWithEmbeddedFields(t *testing.T) {
	body := `{
		"deploymentID": "dep-1",
		"targetConfig": {
			"name": "web",
			"server": "example.com",
			"env": [{"name": "APP_ENV", "value": "prod"}]
		},
		"rollbackDeployConfig": {
			"name": "web",
			"image": {
				"repository": "nginx",
				"buildConfig": {
					"args": [{"name": "VERSION", "value": "1.0"}]
				}
			}
		}
	}`

	var req apitypes.DeployRequest
	if err := decodeJSON(strings.NewReader(body), &req); err != nil {
		t.Fatalf("decodeJSON() unexpected error = %v", err)
	}
	if req.DeploymentID != "dep-1" || req.TargetConfig.Name != "web" {
		t.Fatalf("unexpected decoded request: %+v", req)
	}
	if len(req.TargetConfig.Env) != 1 || req.TargetConfig.Env[0].Value != "prod" {
		t.Fatalf("embedded EnvVar.ValueSource not decoded: %+v", req.TargetConfig.Env)
	}
	if req.RollbackDeployConfig.Name != "web" {
		t.Fatalf("embedded DeployConfig.TargetConfig not decoded: %+v", req.RollbackDeployConfig)
	}
	if req.RollbackDeployConfig.Image == nil || req.RollbackDeployConfig.Image.BuildConfig == nil ||
		len(req.RollbackDeployConfig.Image.BuildConfig.Args) != 1 ||
		req.RollbackDeployConfig.Image.BuildConfig.Args[0].Value != "1.0" {
		t.Fatalf("embedded BuildArg.ValueSource not decoded: %+v", req.RollbackDeployConfig.Image)
	}
}

func TestDecodeJSON_Errors(t *testing.T) {
	tests := []struct {
		name        string
		body        string
		wantContain string
	}{
		{
			name:        "empty body",
			body:        "",
			wantContain: "must not be empty",
		},
		{
			name:        "truncated JSON",
			body:        "{",
			wantContain: "unexpected EOF",
		},
		{
			name:        "malformed syntax",
			body:        `{"appName": }`,
			wantContain: "badly-formed JSON",
		},
		{
			name:        "unknown field",
			body:        `{"appName":"web","extra":true}`,
			wantContain: "unknown field",
		},
		{
			name:        "wrong field type",
			body:        `{"appName":"web","keep":"two"}`,
			wantContain: "invalid value for the 'keep' field",
		},
		{
			name:        "duplicate keys rejected",
			body:        `{"appName":"web","appName":"other","keep":1}`,
			wantContain: "badly-formed JSON",
		},
		{
			name:        "trailing garbage rejected",
			body:        `{"appName":"web","keep":1}{"extra":true}`,
			wantContain: "badly-formed JSON",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var req apitypes.ImagePruneRequest
			err := decodeJSON(strings.NewReader(tt.body), &req)
			if err == nil {
				t.Fatalf("decodeJSON(%q) = nil, want error containing %q", tt.body, tt.wantContain)
			}
			if !strings.Contains(err.Error(), tt.wantContain) {
				t.Fatalf("decodeJSON(%q) error = %q, want substring %q", tt.body, err.Error(), tt.wantContain)
			}
		})
	}
}

func TestDecodeJSON_MaxBytesErrorPreserved(t *testing.T) {
	rr := httptest.NewRecorder()
	limited := http.MaxBytesReader(rr, io.NopCloser(strings.NewReader(`{"appName":"`+strings.Repeat("a", 64)+`"}`)), 16)

	var req apitypes.ImagePruneRequest
	err := decodeJSON(limited, &req)
	if _, ok := errors.AsType[*http.MaxBytesError](err); !ok {
		t.Fatalf("decodeJSON() error = %v (%T), want *http.MaxBytesError", err, err)
	}
}
