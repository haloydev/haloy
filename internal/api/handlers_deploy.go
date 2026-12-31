package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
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

		// stored before server registry auth is applied, so auto-updates pick up rotated credentials
		autoUpdateRequest, err := json.Marshal(req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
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

		if req.TargetConfig.Image != nil && req.TargetConfig.Image.AutoUpdate {
			err = s.db.SaveAutoUpdate(req.TargetConfig.Name, autoUpdateRequest)
		} else {
			err = s.db.DeleteAutoUpdate(req.TargetConfig.Name)
		}
		if err != nil {
			http.Error(w, fmt.Sprintf("Failed to save auto-update settings: %v", err), http.StatusInternalServerError)
			return
		}

		s.startDeploy(req)

		w.WriteHeader(http.StatusAccepted)
	}
}

// startDeploy runs the deployment in the background once no other deployment of the app is running.
func (s *APIServer) startDeploy(req apitypes.DeployRequest) {
	deploymentLogger := logging.NewDeploymentLogger(req.DeploymentID, s.logLevel, s.logBroker)

	go func() {
		lock := s.waitForAppLock(req.TargetConfig.Name, deploymentLogger)
		defer lock.Unlock()

		s.runDeploy(req, deploymentLogger)
	}()
}

// runDeploy deploys req and reports to its deployment log. The caller must hold the app lock.
func (s *APIServer) runDeploy(req apitypes.DeployRequest, deploymentLogger *slog.Logger) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultContextTimeout)
	defer cancel()

	cli, err := docker.NewClient(ctx)
	if err != nil {
		logging.LogDeploymentFailed(deploymentLogger, req.DeploymentID, req.TargetConfig.Name, "Failed to create Docker client", err)
		return
	}
	defer cli.Close()

	if err := deploy.DeployApp(ctx, cli, s.db, req.DeploymentID, req.TargetConfig, req.RollbackDeployConfig, deploymentLogger); err != nil {
		logging.LogDeploymentFailed(deploymentLogger, req.DeploymentID, req.TargetConfig.Name, "Deployment failed", err)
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

func (s *APIServer) admitDomains(w http.ResponseWriter, r *http.Request, target config.TargetConfig, id string, policy apitypes.DomainPolicy) bool {
	if code, err := s.checkDomains(r.Context(), target, id, policy); err != nil {
		http.Error(w, err.Error(), code)
		return false
	}
	return true
}

// An older CLI can discard client_auth from both copies of a deployment.
// Require an explicit policy version even on apparently public domains.
func (s *APIServer) checkDomains(ctx context.Context, target config.TargetConfig, id string, policy apitypes.DomainPolicy) (int, error) {
	if len(target.Domains) == 0 && len(policy.AllowPublicHosts) == 0 {
		return 0, nil
	}
	if policy.DomainPolicyVersion != constants.DomainPolicyVersion {
		return http.StatusBadRequest, errors.New("Upgrade the Haloy CLI before deploying or rolling back domains (domain-policy-v1 required)")
	}
	if (target.RequiresClientAuth() || len(policy.AllowPublicHosts) > 0) && !compatibleProxy(s.currentProxy(ctx)) {
		return http.StatusServiceUnavailable, errors.New("Client authentication requires a running, compatible haloy-proxy")
	}
	if s.domainPolicy == nil {
		return http.StatusServiceUnavailable, errors.New("Domain policy unavailable")
	}
	if err := s.domainPolicy(target, id, policy.AllowPublicHosts); err != nil {
		return http.StatusConflict, err
	}
	return 0, nil
}
