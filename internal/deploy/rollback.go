package deploy

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"

	"github.com/haloydev/haloy/internal/config"
	"github.com/haloydev/haloy/internal/deploytypes"
	"github.com/haloydev/haloy/internal/docker"
	"github.com/haloydev/haloy/internal/storage"
	"github.com/moby/moby/client"
)

func RollbackApp(ctx context.Context, cli *client.Client, db *storage.DB, targetConfig config.TargetConfig, targetDeploymentID, newDeploymentID string, logger *slog.Logger) error {
	appName := targetConfig.Name

	targets, err := GetRollbackTargets(ctx, cli, db, appName)
	if err != nil {
		return err
	}

	if len(targets) == 0 {
		return fmt.Errorf("there are no images to rollback to for %s", appName)
	}

	for _, target := range targets {
		if target.DeploymentID == targetDeploymentID {
			if target.RawDeployConfig == nil {
				return fmt.Errorf("no raw deploy config stored for app %s: %w", appName, err)
			}
			if err := DeployApp(ctx, cli, db, newDeploymentID, targetConfig, *target.RawDeployConfig, logger); err != nil {
				return fmt.Errorf("failed to deploy app %s: %w", appName, err)
			}

			return nil
		}
	}

	return fmt.Errorf("deployment ID '%s' not found for app '%s'", targetDeploymentID, appName)
}

// GetRollbackTargets retrieves and sorts all available rollback targets for the specified app.
func GetRollbackTargets(ctx context.Context, cli *client.Client, db *storage.DB, appName string) (targets []deploytypes.RollbackTarget, err error) {
	if appName == "" {
		return targets, fmt.Errorf("app name cannot be empty")
	}

	deployments, err := db.GetDeploymentHistory(appName, 50)
	if err != nil {
		return targets, fmt.Errorf("failed to get deployment history: %w", err)
	}

	runningDeploymentID, _ := getRunningDeploymentID(ctx, cli, appName)

	for _, deployment := range deployments {
		deployedImage, err := deployment.GetDeployedImage()
		if err != nil {
			continue
		}

		if deployedImage.History != nil && deployedImage.History.Strategy == config.HistoryStrategyNone {
			continue
		}

		imageRef, err := deployment.GetImageRef()
		if err != nil {
			continue
		}

		strategy := config.HistoryStrategyLocal
		if deployedImage.History != nil {
			strategy = deployedImage.History.Strategy
		}

		available, err := isImageAvailable(ctx, cli, imageRef, strategy)
		if err != nil || !available {
			continue
		}

		var rawDeployConfig config.DeployConfig
		if err := json.Unmarshal(deployment.RawDeployConfig, &rawDeployConfig); err != nil {
			continue
		}

		rawDeployConfig.Image = &deployedImage

		if deployment.ID == runningDeploymentID {
			continue
		}

		target := deploytypes.RollbackTarget{
			DeploymentID:    deployment.ID,
			ImageRef:        imageRef,
			RawDeployConfig: &rawDeployConfig,
		}

		targets = append(targets, target)
	}

	return targets, nil
}

func isImageAvailable(ctx context.Context, cli *client.Client, imageRef string, strategy config.HistoryStrategy) (bool, error) {
	switch strategy {
	case config.HistoryStrategyLocal:
		_, err := cli.ImageInspect(ctx, imageRef)
		return err == nil, nil

	case config.HistoryStrategyRegistry:
		return true, nil // Assume registry images are available

	case config.HistoryStrategyNone:
		return false, nil

	default:
		return false, fmt.Errorf("unknown strategy: %s", strategy)
	}
}

func getRunningDeploymentID(ctx context.Context, cli *client.Client, appName string) (string, error) {
	ContainerList, err := docker.GetAppContainers(ctx, cli, false, appName)
	if err != nil {
		return "", err
	}

	if len(ContainerList) == 0 {
		return "", fmt.Errorf("no running containers found for app %s", appName)
	}

	deploymentIDs := make([]string, 0, len(ContainerList))
	for _, container := range ContainerList {
		id := container.Labels[config.LabelDeploymentID]
		if id != "" {
			deploymentIDs = append(deploymentIDs, id)
		}
	}
	if len(deploymentIDs) == 0 {
		return "", fmt.Errorf("no deployment IDs found in running containers for app %s", appName)
	}

	sort.Slice(deploymentIDs, func(i, j int) bool {
		return deploymentIDs[i] > deploymentIDs[j]
	})

	return deploymentIDs[0], nil
}
