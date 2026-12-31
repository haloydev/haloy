package api

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/haloydev/haloy/internal/apitypes"
	"github.com/haloydev/haloy/internal/config"
	"github.com/haloydev/haloy/internal/docker"
	"github.com/haloydev/haloy/internal/logging"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"github.com/oklog/ulid"
)

// autoUpdateGracePeriod leaves recently deployed apps alone, so an auto-update
// does not replace a manual deploy that was made from a newer config.
const autoUpdateGracePeriod = time.Hour

// AutoUpdate redeploys running apps with image.auto_update whose tag points to a new image.
func (s *APIServer) AutoUpdate(ctx context.Context) {
	updates, err := s.db.AutoUpdates()
	if err != nil {
		s.logger.Warn("Failed to load auto-update apps", "error", err)
		return
	}
	if len(updates) == 0 {
		return
	}

	cli, err := docker.NewClient(ctx)
	if err != nil {
		s.logger.Warn("Failed to create Docker client for auto-update", "error", err)
		return
	}
	defer cli.Close()

	for _, update := range updates {
		var req apitypes.DeployRequest
		if err := json.Unmarshal(update.Request, &req); err != nil {
			s.logger.Warn("Failed to decode auto-update request", "error", err)
			continue
		}
		if err := s.autoUpdate(ctx, cli, req, update.AttemptedImage); err != nil {
			s.logger.Warn("Auto-update failed", "app", req.TargetConfig.Name, "error", err)
		}
	}
}

// autoUpdate pulls the app's image and redeploys req if the running containers use an older one.
func (s *APIServer) autoUpdate(ctx context.Context, cli *client.Client, req apitypes.DeployRequest, attemptedImage string) error {
	// another deployment is running, the next run checks again
	lock := s.appLock(req.TargetConfig.Name)
	if !lock.TryLock() {
		return nil
	}
	defer lock.Unlock()

	containers, err := docker.GetAppContainers(ctx, cli, false, req.TargetConfig.Name)
	if err != nil {
		return err
	}
	// stopped apps stay stopped
	if len(containers) == 0 {
		return nil
	}
	if deployedWithin(containers, autoUpdateGracePeriod) {
		return nil
	}

	if err := s.applyServerRegistryAuth(&req.TargetConfig); err != nil {
		return err
	}
	image := *req.TargetConfig.Image
	if err := docker.EnsureImageUpToDate(ctx, cli, s.logger, image); err != nil {
		return err
	}
	latest, err := cli.ImageInspect(ctx, image.ImageRef())
	if err != nil {
		return err
	}
	outdated := slices.ContainsFunc(containers, func(c container.Summary) bool { return c.ImageID != latest.ID })
	if !outdated {
		return nil
	}
	// the app is not running the image auto-update already deployed, so that deployment failed
	if latest.ID == attemptedImage {
		s.logger.Debug("Skipping auto-update to an image that failed before", "app", req.TargetConfig.Name, "image", image.ImageRef())
		return nil
	}

	req.DeploymentID = strings.ToLower(ulid.MustNew(ulid.Now(), rand.Reader).String())
	if _, err := s.checkDomains(ctx, req.TargetConfig, req.DeploymentID, req.DomainPolicy); err != nil {
		return err
	}

	if err := s.db.SetAutoUpdateAttempt(req.TargetConfig.Name, latest.ID); err != nil {
		return err
	}

	s.logger.Info("Auto-updating app to new image", "app", req.TargetConfig.Name, "image", image.ImageRef(), "deploymentID", req.DeploymentID)
	s.runDeploy(req, logging.NewDeploymentLogger(req.DeploymentID, s.logLevel, s.logBroker))
	return nil
}

// deployedWithin reports whether a container belongs to a deployment younger than d.
func deployedWithin(containers []container.Summary, d time.Duration) bool {
	return slices.ContainsFunc(containers, func(c container.Summary) bool {
		id, err := ulid.Parse(c.Labels[config.LabelDeploymentID])
		return err == nil && time.Since(ulid.Time(id.Time())) < d
	})
}
