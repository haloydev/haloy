package api

import (
	"context"
	"net/http"
	"time"

	"github.com/haloydev/haloy/internal/apitypes"
	"github.com/haloydev/haloy/internal/constants"
	"github.com/haloydev/haloy/internal/proxywire"
)

// Only advertise client authentication when the running proxy enforces it.
// Check again on deployment in case the proxy changed after CLI preflight.
func (s *APIServer) currentProxy(ctx context.Context) *proxywire.Status {
	if s.proxyStatus == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	status, err := s.proxyStatus(ctx)
	if err != nil {
		return nil
	}
	return status
}

func compatibleProxy(status *proxywire.Status) bool {
	return status != nil && proxywire.IsProxyCompatible(status.Generation, status.SchemaVersion)
}

func (s *APIServer) handleVersion() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		response := apitypes.VersionResponse{
			Version:                    constants.Version,
			RequiredProxyGeneration:    proxywire.ProxyGeneration,
			RequiredProxySchemaVersion: proxywire.SchemaVersion,
			Capabilities:               []string{constants.CapabilityLayerUpload, constants.CapabilityImagePreflight, constants.CapabilityDomainPolicy},
		}

		if status := s.currentProxy(r.Context()); status != nil {
			response.ProxyVersion = status.Version
			response.ProxyGeneration = proxywire.NormalizeProxyGeneration(status.Generation)
			response.ProxySchemaVersion = status.SchemaVersion
			response.ProxyCompatible = new(compatibleProxy(status))
			response.ProxyConfigHash = status.ConfigHash
			if *response.ProxyCompatible {
				response.Capabilities = append(response.Capabilities, constants.CapabilityClientAuth)
			}
		}

		encodeJSON(w, http.StatusOK, response)
	}
}
