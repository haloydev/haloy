package api

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/haloydev/haloy/internal/apitypes"
	"github.com/haloydev/haloy/internal/config"
	"github.com/haloydev/haloy/internal/logging"
)

func newTestAPIServerForDeploy() *APIServer {
	return &APIServer{
		logBroker: logging.NewLogBroker(),
		logLevel:  slog.LevelInfo,
	}
}

func TestHandleDeploy_InvalidJSON(t *testing.T) {
	s := newTestAPIServerForDeploy()
	h := s.handleDeploy()

	req := httptest.NewRequest(http.MethodPost, "/v1/deploy", strings.NewReader("{"))
	rr := httptest.NewRecorder()

	h.ServeHTTP(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusBadRequest)
	}
	if !strings.Contains(rr.Body.String(), "unexpected EOF") {
		t.Fatalf("body = %q, expected JSON parsing error", rr.Body.String())
	}
}

func TestHandleDeploy_MissingDeploymentID(t *testing.T) {
	s := newTestAPIServerForDeploy()
	h := s.handleDeploy()

	body := `{"targetConfig":{"name":"app","server":"example.com","image":{"repository":"nginx"}}}`
	req := httptest.NewRequest(http.MethodPost, "/v1/deploy", strings.NewReader(body))
	rr := httptest.NewRecorder()

	h.ServeHTTP(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusBadRequest)
	}
	if !strings.Contains(rr.Body.String(), "Deployment ID is required") {
		t.Fatalf("body = %q, expected missing deployment ID error", rr.Body.String())
	}
}

func TestHandleDeploy_InvalidTargetConfig(t *testing.T) {
	s := newTestAPIServerForDeploy()
	h := s.handleDeploy()

	body := `{"deploymentID":"dep-1","targetConfig":{}}`
	req := httptest.NewRequest(http.MethodPost, "/v1/deploy", strings.NewReader(body))
	rr := httptest.NewRecorder()

	h.ServeHTTP(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusBadRequest)
	}
	if !strings.Contains(rr.Body.String(), "Invalid deploy configuration") {
		t.Fatalf("body = %q, expected invalid deploy configuration error", rr.Body.String())
	}
}

func TestHandleDeploy_RejectsUnknownFields(t *testing.T) {
	s := newTestAPIServerForDeploy()
	h := s.handleDeploy()

	body := `{"deploymentID":"dep-1","targetConfig":{},"unexpected":true}`
	req := httptest.NewRequest(http.MethodPost, "/v1/deploy", strings.NewReader(body))
	rr := httptest.NewRecorder()

	h.ServeHTTP(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusBadRequest)
	}
	if !strings.Contains(rr.Body.String(), "unknown field") {
		t.Fatalf("body = %q, expected unknown field error", rr.Body.String())
	}
}

func TestApplyServerRegistryAuth(t *testing.T) {
	serverAuth := &config.RegistryAuth{
		Server:   "docker.io",
		Username: config.ValueSource{Value: "server-user"},
		Password: config.ValueSource{Value: "server-token"},
	}
	s := newTestAPIServerForDeploy()
	s.registryAuthProvider = func(image config.Image) (*config.RegistryAuth, error) {
		if image.Repository != "postgres" {
			t.Fatalf("provider image.Repository = %q, want postgres", image.Repository)
		}
		return serverAuth, nil
	}

	target := config.TargetConfig{
		Image: &config.Image{Repository: "postgres", Tag: "18"},
	}
	if err := s.applyServerRegistryAuth(&target); err != nil {
		t.Fatalf("applyServerRegistryAuth() unexpected error = %v", err)
	}
	if target.Image.RegistryAuth == nil {
		t.Fatal("RegistryAuth = nil, want server auth")
	}
	if target.Image.RegistryAuth.Username.Value != "server-user" {
		t.Fatalf("RegistryAuth.Username.Value = %q, want server-user", target.Image.RegistryAuth.Username.Value)
	}
}

func TestApplyServerRegistryAuth_DoesNotOverrideTargetAuth(t *testing.T) {
	s := newTestAPIServerForDeploy()
	s.registryAuthProvider = func(image config.Image) (*config.RegistryAuth, error) {
		t.Fatal("provider should not be called when target auth is set")
		return nil, nil
	}

	targetAuth := &config.RegistryAuth{
		Server:   "docker.io",
		Username: config.ValueSource{Value: "target-user"},
		Password: config.ValueSource{Value: "target-token"},
	}
	target := config.TargetConfig{
		Image: &config.Image{
			Repository:   "postgres",
			Tag:          "18",
			RegistryAuth: targetAuth,
		},
	}
	if err := s.applyServerRegistryAuth(&target); err != nil {
		t.Fatalf("applyServerRegistryAuth() unexpected error = %v", err)
	}
	if target.Image.RegistryAuth != targetAuth {
		t.Fatal("RegistryAuth was overridden, want target auth to win")
	}
}

func TestApplyServerRegistryAuth_DoesNotApplyToServerBuild(t *testing.T) {
	s := newTestAPIServerForDeploy()
	s.registryAuthProvider = func(image config.Image) (*config.RegistryAuth, error) {
		t.Fatal("provider should not be called for images uploaded from local builds")
		return nil, nil
	}

	target := config.TargetConfig{
		Image: &config.Image{
			Repository: "my-app",
			Build:      new(true),
		},
	}
	if err := s.applyServerRegistryAuth(&target); err != nil {
		t.Fatalf("applyServerRegistryAuth() unexpected error = %v", err)
	}
	if target.Image.RegistryAuth != nil {
		t.Fatal("RegistryAuth was set for a server build, want nil")
	}
}

func TestClientAuthRequiresRunningProxy(t *testing.T) {
	ca, err := os.ReadFile("../configloader/testdata/client-ca.pem")
	if err != nil {
		t.Fatal(err)
	}
	target := config.TargetConfig{
		Name: "app", Server: "example.com",
		Domains: []config.Domain{{Canonical: "app.example.com", ClientAuth: &config.ClientAuth{CAPEM: string(ca)}}},
	}
	s := newTestAPIServerForDeploy()
	for _, tt := range []struct {
		path    string
		handler http.HandlerFunc
		body    any
	}{
		{"/v1/deploy", s.handleDeploy(), apitypes.DeployRequest{DomainPolicy: apitypes.DomainPolicy{DomainPolicyVersion: 1}, DeploymentID: "new", TargetConfig: target}},
		{"/v1/rollback", s.handleRollback(), apitypes.RollbackRequest{DomainPolicy: apitypes.DomainPolicy{DomainPolicyVersion: 1}, TargetDeploymentID: "old", NewDeploymentID: "new", NewTargetConfig: target}},
	} {
		t.Run(tt.path, func(t *testing.T) {
			body, err := json.Marshal(tt.body)
			if err != nil {
				t.Fatal(err)
			}
			rr := httptest.NewRecorder()
			tt.handler.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, tt.path, bytes.NewReader(body)))
			if rr.Code != http.StatusServiceUnavailable || !strings.Contains(rr.Body.String(), "haloy-proxy") {
				t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
			}
		})
	}
}

func TestDomainPolicyAdmission(t *testing.T) {
	s := newTestAPIServerForDeploy()
	target := config.TargetConfig{Name: "app", Server: "example.com", Domains: []config.Domain{{Canonical: "app.example.com"}}}
	for _, tc := range []struct {
		handler http.HandlerFunc
		body    any
	}{
		{s.handleDeploy(), apitypes.DeployRequest{DeploymentID: "new", TargetConfig: target}},
		{s.handleRollback(), apitypes.RollbackRequest{NewDeploymentID: "new", TargetDeploymentID: "old", NewTargetConfig: target}},
	} {
		body, err := json.Marshal(tc.body)
		if err != nil {
			t.Fatal(err)
		}
		rr := httptest.NewRecorder()
		tc.handler.ServeHTTP(rr, httptest.NewRequest("POST", "/", bytes.NewReader(body)))
		if rr.Code != 400 || !strings.Contains(rr.Body.String(), "Upgrade the Haloy CLI") {
			t.Fatalf("legacy request: %d %s", rr.Code, rr.Body.String())
		}
	}
	r := httptest.NewRequest("POST", "/", nil)
	if !s.admitDomains(httptest.NewRecorder(), r, config.TargetConfig{}, "id", apitypes.DomainPolicy{}) {
		t.Fatal("rejected domainless target")
	}
	s.SetDomainPolicyFunc(func(c config.TargetConfig, id string, hosts []string) error { return os.ErrPermission })
	w := httptest.NewRecorder()
	if s.admitDomains(w, r, target, "id", apitypes.DomainPolicy{DomainPolicyVersion: 1}) || w.Code != 409 {
		t.Fatalf("policy failure ignored: %d", w.Code)
	}
}
