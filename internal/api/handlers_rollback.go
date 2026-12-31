package api

import (
	"context"
	"fmt"
	"net/http"

	"github.com/haloydev/haloy/internal/apitypes"
	"github.com/haloydev/haloy/internal/deploy"
	"github.com/haloydev/haloy/internal/docker"
	"github.com/haloydev/haloy/internal/logging"
)

func (s *APIServer) handleRollback() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req apitypes.RollbackRequest
		if err := decodeJSON(r.Body, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		deployConfig := req.NewTargetConfig

		if req.TargetDeploymentID == "" {
			http.Error(w, "Target deployment ID is required", http.StatusBadRequest)
			return
		}
		if req.NewDeploymentID == "" {
			http.Error(w, "New deployment ID is required", http.StatusBadRequest)
			return
		}

		if err := s.applyServerRegistryAuth(&deployConfig); err != nil {
			http.Error(w, fmt.Sprintf("Failed to resolve server registry authentication: %v", err), http.StatusInternalServerError)
			return
		}

		if err := deployConfig.Validate(deployConfig.Format); err != nil {
			http.Error(w, fmt.Sprintf("Invalid deploy configuration: %v", err), http.StatusBadRequest)
			return
		}

		if !s.admitDomains(w, r, deployConfig, req.NewDeploymentID, req.DomainPolicy) {
			return
		}

		// a rollback pins the app until the next deploy
		if err := s.db.DeleteAutoUpdate(deployConfig.Name); err != nil {
			http.Error(w, fmt.Sprintf("Failed to clear auto-update settings: %v", err), http.StatusInternalServerError)
			return
		}

		deploymentLogger := logging.NewDeploymentLogger(req.NewDeploymentID, s.logLevel, s.logBroker)

		go func() {
			lock := s.waitForAppLock(deployConfig.Name, deploymentLogger)
			defer lock.Unlock()

			ctx := context.Background()
			ctx, cancel := context.WithTimeout(ctx, defaultContextTimeout)
			defer cancel()

			cli, err := docker.NewClient(ctx)
			if err != nil {
				logging.LogDeploymentFailed(deploymentLogger, req.NewDeploymentID, deployConfig.Name, "Failed to create Docker client", err)
				return
			}
			defer cli.Close()

			if err := deploy.RollbackApp(ctx, cli, s.db, deployConfig, req.TargetDeploymentID, req.NewDeploymentID, deploymentLogger); err != nil {
				logging.LogDeploymentFailed(deploymentLogger, req.NewDeploymentID, deployConfig.Name, "Rollback failed", err)
				return
			}
			deploymentLogger.Info("Rollback initiated", "app", deployConfig.Name, "deploymentID", req.NewDeploymentID)
		}()

		w.WriteHeader(http.StatusAccepted)
	}
}

func (s *APIServer) handleRollbackTargets() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		appName := r.PathValue("appName")
		if appName == "" {
			http.Error(w, "App name is required", http.StatusBadRequest)
			return
		}

		ctx := r.Context()
		ctx, cancel := context.WithTimeout(ctx, defaultContextTimeout)
		defer cancel()

		cli, err := docker.NewClient(ctx)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		defer cli.Close()

		targets, err := deploy.GetRollbackTargets(ctx, cli, s.db, appName)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		response := apitypes.RollbackTargetsResponse{
			Targets: targets,
		}

		encodeJSON(w, http.StatusOK, response)
	}
}
