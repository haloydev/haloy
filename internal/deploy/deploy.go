package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"

	"github.com/haloydev/haloy/internal/config"
	"github.com/haloydev/haloy/internal/docker"
	"github.com/haloydev/haloy/internal/storage"
	"github.com/moby/moby/client"
)

func DeployApp(ctx context.Context, cli *client.Client, db *storage.DB, deploymentID string, targetConfig config.TargetConfig, rawDeployConfig config.DeployConfig, logger *slog.Logger) error {
	// Domains have no secret references, so the saved and resolved lists
	// must agree. In particular, an older CLI may drop a saved mTLS policy
	// when it decodes and resubmits a rollback target.
	if (targetConfig.RequiresClientAuth() || rawDeployConfig.RequiresClientAuth()) &&
		!reflect.DeepEqual(targetConfig.Domains, rawDeployConfig.Domains) {
		return errors.New("client authentication settings differ from the rollback configuration; upgrade the Haloy CLI and check the domain settings")
	}

	imageRef := targetConfig.Image.ImageRef()

	err := docker.EnsureImageUpToDate(ctx, cli, logger, *targetConfig.Image)
	if err != nil {
		return err
	}

	newImageRef := imageRef
	if targetConfig.Image == nil || targetConfig.Image.History == nil ||
		targetConfig.Image.History.Strategy != config.HistoryStrategyNone {
		dstRef := fmt.Sprintf("%s:%s", targetConfig.Name, deploymentID)
		if imageRef != dstRef {
			if _, err := cli.ImageTag(ctx, client.ImageTagOptions{Source: imageRef, Target: dstRef}); err != nil {
				return fmt.Errorf("failed to tag image: %w", err)
			}
		}
		newImageRef = dstRef
	}

	if err := docker.CheckPublishedPortConflicts(ctx, cli, logger, targetConfig); err != nil {
		return err
	}

	if targetConfig.DeploymentStrategy == config.DeploymentStrategyReplace {
		_, err := docker.StopContainers(ctx, cli, logger, targetConfig.Name, "")
		if err != nil {
			return fmt.Errorf("failed to stop containers before starting new deployment: %w", err)
		}
		_, err = docker.RemoveContainers(ctx, cli, logger, targetConfig.Name, "")
		if err != nil {
			return fmt.Errorf("failed to remove containers before starting new deployment: %w", err)
		}
	}

	if len(targetConfig.Volumes) > 0 {
		if err := docker.EnsureVolumes(ctx, cli, logger, targetConfig.Name, targetConfig.Volumes); err != nil {
			return fmt.Errorf("failed to ensure volumes: %w", err)
		}
	}

	runResult, err := docker.RunContainer(ctx, cli, deploymentID, newImageRef, targetConfig)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("container startup timed out: %w", err)
		} else if errors.Is(err, context.Canceled) {
			logger.Warn("Deployment canceled", "error", err)
			if ctx.Err() != nil {
				return fmt.Errorf("deployment canceled: %w", ctx.Err())
			}
			return fmt.Errorf("container creation canceled: %w", err)
		}
		return err
	}

	if len(runResult) == 0 {
		return fmt.Errorf("no containers started, check logs for details")
	} else if len(runResult) == 1 {
		logger.Info(fmt.Sprintf("Container started for %s", targetConfig.Name), "containerID", runResult[0].ID, "deploymentID", deploymentID)
	} else {
		logger.Info(fmt.Sprintf("Containers started for %s (%d replicas)", targetConfig.Name, len(runResult)), "count", len(runResult), "deploymentID", deploymentID)
	}

	handleImageHistory(ctx, cli, db, rawDeployConfig, deploymentID, newImageRef, logger)

	return nil
}

func handleImageHistory(
	ctx context.Context,
	cli *client.Client,
	db *storage.DB,
	rawDeployConfig config.DeployConfig,
	deploymentID,
	newImageRef string,
	logger *slog.Logger,
) {
	image := rawDeployConfig.Image

	if image == nil {
		logger.Debug("No image configuration found, skipping history management")
		return
	}

	strategy := config.HistoryStrategyLocal
	if image.History != nil {
		strategy = image.History.Strategy
	}

	switch strategy {
	case config.HistoryStrategyNone:
		logger.Debug("History disabled, skipping cleanup and history storage")

	case config.HistoryStrategyLocal:
		if err := writeDeployConfigHistory(db, rawDeployConfig, deploymentID, newImageRef); err != nil {
			logger.Warn("Failed to write deploy config history", "error", err)
		} else {
			logger.Debug("App configuration saved to history")
		}

		if err := docker.RemoveImages(ctx, cli, logger, rawDeployConfig.Name, deploymentID, *rawDeployConfig.Image.History.Count); err != nil {
			logger.Warn("Failed to clean up old images", "error", err)
		} else {
			logger.Debug(fmt.Sprintf("Old images cleaned up, keeping %d recent images locally", *rawDeployConfig.Image.History.Count))
		}

		if _, err := docker.PruneImages(ctx, cli, logger); err != nil {
			logger.Warn("Failed to prune dangling images", "error", err)
		}

	case config.HistoryStrategyRegistry:
		if err := writeDeployConfigHistory(db, rawDeployConfig, deploymentID, newImageRef); err != nil {
			logger.Warn("Failed to write deploy config history", "error", err)
		} else {
			logger.Debug("App configuration saved to history")
		}

		if err := docker.RemoveImages(ctx, cli, logger, rawDeployConfig.Name, deploymentID, 1); err != nil {
			logger.Warn("Failed to clean up old images", "error", err)
		} else {
			logger.Debug("Old images cleaned up, registry strategy - keeping only current image locally")
		}

		if _, err := docker.PruneImages(ctx, cli, logger); err != nil {
			logger.Warn("Failed to prune dangling images", "error", err)
		}

	default:
		logger.Warn("Unknown history strategy, skipping history management", "strategy", rawDeployConfig.Image.History.Strategy)
	}
}

func writeDeployConfigHistory(db *storage.DB, rawDeployConfig config.DeployConfig, deploymentID, newImageRef string) error {
	if rawDeployConfig.Image.History == nil {
		return fmt.Errorf("image.history must be set")
	}

	if rawDeployConfig.Image.History.Strategy != config.HistoryStrategyNone && rawDeployConfig.Image.History.Count == nil {
		return fmt.Errorf("image.history.count is required for %s strategy", rawDeployConfig.Image.History.Strategy)
	}

	rawDeployConfigJSON, err := json.Marshal(rawDeployConfig)
	if err != nil {
		return fmt.Errorf("failed to convert target config to JSON: %w", err)
	}

	deployedImage := rawDeployConfig.Image
	if parts := strings.SplitN(newImageRef, ":", 2); len(parts) == 2 {
		deployedImage.Repository = parts[0]
		deployedImage.Tag = parts[1]
	}

	deployedImageJSON, err := json.Marshal(deployedImage)
	if err != nil {
		return fmt.Errorf("failed to convert deployed image to JSON: %w", err)
	}

	deployment := storage.Deployment{
		ID:              deploymentID,
		AppName:         rawDeployConfig.Name,
		RawDeployConfig: rawDeployConfigJSON,
		DeployedImage:   deployedImageJSON,
	}

	if err := db.SaveDeployment(deployment); err != nil {
		return fmt.Errorf("failed to save deployment to database: %w", err)
	}

	if err := db.PruneOldDeployments(rawDeployConfig.Name, *rawDeployConfig.Image.History.Count); err != nil {
		return fmt.Errorf("failed to prune old deployments: %w", err)
	}

	return nil
}
