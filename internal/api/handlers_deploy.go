package api

import (
	"context"
	"fmt"
	"net/http"

	"github.com/haloydev/haloy/internal/apitypes"
	"github.com/haloydev/haloy/internal/config"
	"github.com/haloydev/haloy/internal/constants"
	"github.com/haloydev/haloy/internal/deploy"
	"github.com/haloydev/haloy/internal/docker"
	"github.com/haloydev/haloy/internal/logging"
)

// handleDeploy returns an http.HandlerFunc for deploying an app.
func (s *APIServer) handleDeploy() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req apitypes.DeployRequest

		if err := decodeJSON(r.Body, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		if req.DeploymentID == "" {
			http.Error(w, "Deployment ID is required", http.StatusBadRequest)
			return
		}

		if err := s.applyServerRegistryAuth(&req.TargetConfig); err != nil {
			http.Error(w, fmt.Sprintf("Failed to resolve server registry authentication: %v", err), http.StatusInternalServerError)
			return
		}

		if err := req.TargetConfig.Validate(req.TargetConfig.Format); err != nil {
			http.Error(w, fmt.Sprintf("Invalid deploy configuration: %v", err), http.StatusBadRequest)
			return
		}

		if !s.admitDomains(w, r, req.TargetConfig, req.DeploymentID, req.DomainPolicy) {
			return
		}

		deploymentLogger := logging.NewDeploymentLogger(req.DeploymentID, s.logLevel, s.logBroker)

		ctx, cancel := context.WithTimeout(context.Background(), defaultContextTimeout)

		go func() {
			defer cancel()

			cli, err := docker.NewClient(ctx)
			if err != nil {
				logging.LogDeploymentFailed(deploymentLogger, req.DeploymentID, req.TargetConfig.Name, "Failed to create Docker client", err)
				return
			}
			defer cli.Close()

			if err := deploy.DeployApp(ctx, cli, s.db, req.DeploymentID, req.TargetConfig, req.RollbackDeployConfig, deploymentLogger); err != nil {
				logging.LogDeploymentFailed(deploymentLogger, req.DeploymentID, req.TargetConfig.Name, "Deployment failed", err)
				return
			}
		}()

		w.WriteHeader(http.StatusAccepted)
	}
}

// handleDeploymentLogs handles SSE connections for deployment logs
func (s *APIServer) handleDeploymentLogs() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		deploymentID := r.PathValue("deploymentID")
		if deploymentID == "" {
			http.Error(w, "deployment ID is required", http.StatusBadRequest)
			return
		}

		// Subscribe to logs for this deployment ID
		// Don't pass request context - use background context with manual cleanup
		logChan := s.logBroker.SubscribeDeployment(deploymentID)

		streamConfig := sseStreamConfig{
			logChan: logChan,
			cleanup: func() { s.logBroker.UnsubscribeDeployment(deploymentID) },
			shouldTerminate: func(logEntry logging.LogEntry) bool {
				return logEntry.IsDeploymentComplete || logEntry.IsDeploymentFailed
			},
		}

		streamSSELogs(w, r, streamConfig)
	}
}

// An older CLI can discard client_auth from both copies of a deployment.
// Require an explicit policy version even on apparently public domains.
func (s *APIServer) admitDomains(w http.ResponseWriter, r *http.Request, target config.TargetConfig, id string, policy apitypes.DomainPolicy) bool {
	if len(target.Domains) == 0 && len(policy.AllowPublicHosts) == 0 {
		return true
	}
	if policy.DomainPolicyVersion != constants.DomainPolicyVersion {
		http.Error(w, "Upgrade the Haloy CLI before deploying or rolling back domains (domain-policy-v1 required)", http.StatusBadRequest)
		return false
	}
	if (target.RequiresClientAuth() || len(policy.AllowPublicHosts) > 0) && !compatibleProxy(s.currentProxy(r.Context())) {
		http.Error(w, "Client authentication requires a running, compatible haloy-proxy", http.StatusServiceUnavailable)
		return false
	}
	if s.domainPolicy == nil {
		http.Error(w, "Domain policy unavailable", http.StatusServiceUnavailable)
		return false
	}
	if err := s.domainPolicy(target, id, policy.AllowPublicHosts); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return false
	}
	return true
}
