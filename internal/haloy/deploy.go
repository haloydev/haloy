package haloy

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/haloydev/haloy/internal/apiclient"
	"github.com/haloydev/haloy/internal/apitypes"
	"github.com/haloydev/haloy/internal/cmdexec"
	"github.com/haloydev/haloy/internal/config"
	"github.com/haloydev/haloy/internal/configloader"
	"github.com/haloydev/haloy/internal/constants"
	"github.com/haloydev/haloy/internal/logging"
	"github.com/haloydev/haloy/internal/ui"
	"github.com/spf13/cobra"
	"golang.org/x/sync/errgroup"
)

func DeployAppCmd(configPath *string, flags *appCmdFlags) *cobra.Command {
	var noLogsFlag bool

	cmd := &cobra.Command{
		Use:   "deploy",
		Short: "Deploy an application",
		Long:  "Deploy an application using a haloy configuration file.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()

			rawDeployConfig, format, err := configloader.Load(ctx, *configPath, flags.targets, flags.all)
			if err != nil {
				return fmt.Errorf("unable to load config: %w", err)
			}

			resolvedDeployConfig, err := configloader.ResolveSecrets(ctx, rawDeployConfig, *configPath)
			if err != nil {
				return fmt.Errorf("failed to resolve secrets: %w", err)
			}

			rawTargets, err := configloader.ExtractTargets(rawDeployConfig, format)
			if err != nil {
				return err
			}

			resolvedTargets, err := configloader.ExtractTargets(resolvedDeployConfig, format)
			if err != nil {
				return err
			}

			for targetName := range resolvedTargets {
				target := resolvedTargets[targetName]
				if err := configloader.InterpolateEnvVars(target.Env); err != nil {
					return fmt.Errorf("target '%s': %w", targetName, err)
				}
				resolvedTargets[targetName] = target
			}

			if len(rawTargets) != len(resolvedTargets) {
				return fmt.Errorf("mismatch between raw targets (%d) and resolved targets (%d). This indicates a configuration processing error.", len(rawTargets), len(resolvedTargets))
			}

			// Filter out protected targets when using --all without --include-protected
			if flags.all && !flags.includeProtected {
				var skippedTargets []string
				for targetName, target := range rawTargets {
					if target.Protected != nil && *target.Protected {
						skippedTargets = append(skippedTargets, targetName)
						delete(rawTargets, targetName)
						delete(resolvedTargets, targetName)
					}
				}
				if len(skippedTargets) > 0 {
					ui.Warn("Skipping protected targets: %s", strings.Join(skippedTargets, ", "))
					ui.Warn("Use --include-protected to deploy these, or --targets to deploy explicitly")
				}
				if len(rawTargets) == 0 {
					return fmt.Errorf("no targets to deploy (all targets are protected)")
				}
			}

			if err := configloader.ResolveClientCAFiles(*configPath, resolvedTargets); err != nil {
				return err
			}

			for _, targetName := range slices.Sorted(maps.Keys(rawTargets)) {
				warnPublicPorts(rawTargets[targetName], rawDeployConfig.Format)
			}

			capabilities, err := checkServersAuth(ctx, resolvedTargets)
			if err != nil {
				return err
			}
			for name, target := range resolvedTargets {
				if target.RequiresClientAuth() {
					if err := requireClientAuthSupport(target.Server, capabilities[name]); err != nil {
						return err
					}
				}
			}

			builds, pushes, uploads, localBuilds := ResolveImageBuilds(resolvedTargets)

			// Check Docker availability before building
			if len(builds) > 0 {
				imageRefs := make([]string, 0, len(builds))
				for imageRef := range builds {
					imageRefs = append(imageRefs, imageRef)
				}
				if err := checkDockerAvailable(ctx, imageRefs); err != nil {
					return err
				}
			}

			for imageRef, image := range builds {
				if err := BuildImage(ctx, imageRef, image, *configPath); err != nil {
					return err
				}
			}

			// Upload images only to remote servers (skip localhost - image already in shared daemon)
			for imageRef, targetConfigs := range uploads {
				if err := UploadImage(ctx, imageRef, targetConfigs); err != nil {
					return err
				}
			}

			// Log skipped localhost uploads for visibility
			for imageRef := range localBuilds {
				ui.Info("Skipping upload for %s (localhost shares Docker daemon)", imageRef)
			}

			if len(pushes) > 0 {
				for imageRef, images := range pushes {
					for _, image := range images {
						registryServer := image.GetRegistryServer()
						ui.Info("Pushing image '%s' to %s", imageRef, registryServer)
						if err := pushImageToRegistry(ctx, imageRef, image); err != nil {
							return err
						}
					}
				}
			}

			if len(rawDeployConfig.GlobalPreDeploy) > 0 {
				for _, hookCmd := range rawDeployConfig.GlobalPreDeploy {
					if err := cmdexec.RunCommand(ctx, hookCmd, getHooksWorkDir(*configPath)); err != nil {
						return fmt.Errorf("%s hook failed: %v", config.GetFieldNameForFormat(config.DeployConfig{}, "GlobalPreDeploy", rawDeployConfig.Format), err)
					}
				}
			}

			// Group targets by server so that deployments to the same server are serialized.
			// This will prevent too many containers starting at the same time, avoids race conditions and conflicts.
			// Targets that are on different server are run in paralell to speed things up.
			servers := configloader.TargetsByServer(rawTargets)

			// Create deployment IDs per app name
			deploymentIDs := make(map[string]string)
			for _, target := range resolvedTargets {
				if _, exists := deploymentIDs[target.Name]; !exists {
					deploymentIDs[target.Name] = createDeploymentID()
				}
			}

			g, ctx := errgroup.WithContext(ctx)
			for _, targetNames := range servers {
				g.Go(func() error {
					for _, targetName := range targetNames {

						rawTargetConfig, rawTargetExists := rawTargets[targetName]
						if !rawTargetExists {
							return fmt.Errorf("could not find raw target for %s", targetName)
						}
						resolvedTargetConfig, resolvedTargetExists := resolvedTargets[targetName]
						if !resolvedTargetExists {
							return fmt.Errorf("could not find resolved target for %s", targetName)
						}

						deploymentID, deploymentIDExists := deploymentIDs[resolvedTargetConfig.Name]
						if !deploymentIDExists {
							return fmt.Errorf("could not find deployment ID for app '%s'", resolvedTargetConfig.Name)
						}

						// Preserve secret references, but snapshot the public CA so
						// rollback never depends on a file on the deploying machine.
						rawTargetConfig.Domains = resolvedTargetConfig.Domains
						rollbackDeployConfig := config.DeployConfig{
							TargetConfig:    rawTargetConfig,
							SecretProviders: rawDeployConfig.SecretProviders,
						}

						prefix := ""
						if len(rawTargets) > 1 {
							prefix = targetName
						}

						if err := deployTarget(
							ctx,
							resolvedTargetConfig,
							rollbackDeployConfig,
							*configPath,
							deploymentID,
							prefix,
							noLogsFlag,
						); err != nil {
							return err
						}

					}
					return nil
				})
			}

			if err := g.Wait(); err != nil {
				return err
			}

			if len(rawDeployConfig.GlobalPostDeploy) > 0 {
				for _, hookCmd := range rawDeployConfig.GlobalPostDeploy {
					if err := cmdexec.RunCommand(ctx, hookCmd, getHooksWorkDir(*configPath)); err != nil {
						return fmt.Errorf("%s hook failed: %v", config.GetFieldNameForFormat(config.DeployConfig{}, "GlobalPostDeploy", rawDeployConfig.Format), err)
					}
				}
			}
			return nil
		},
	}

	cmd.Flags().StringVarP(&flags.configPath, "config", "c", "", "Path to config file or directory (default: .)")
	cmd.Flags().StringSliceVarP(&flags.targets, "targets", "t", nil, "Deploy to a specific targets (comma-separated)")
	cmd.Flags().BoolVarP(&flags.all, "all", "a", false, "Deploy to all targets")
	cmd.Flags().BoolVar(&noLogsFlag, "no-logs", false, "Don't stream haloyd deployment logs")
	cmd.Flags().BoolVar(&flags.includeProtected, "include-protected", false, "Include protected targets when using --all")

	cmd.RegisterFlagCompletionFunc("targets", completeTargetNames)

	return cmd
}

// Older daemons may ignore unknown domain fields. Never send a protected
// deployment to a server that has not confirmed support.
func checkClientAuthSupport(ctx context.Context, api *apiclient.APIClient, target *config.TargetConfig) error {
	if !target.RequiresClientAuth() {
		return nil
	}
	return requireClientAuthSupport(target.Server, getServerCapabilities(ctx, api))
}

func requireClientAuthSupport(server string, capabilities serverCapabilities) error {
	if !hasCapability(capabilities, constants.CapabilityClientAuth) {
		return fmt.Errorf("server %s: cannot confirm domain client authentication support; check haloyd and haloy-proxy versions and health", server)
	}
	return nil
}

func deployTarget(
	ctx context.Context,
	targetConfig config.TargetConfig,
	rollbackDeployConfig config.DeployConfig,
	configPath, deploymentID, prefix string,
	noLogs bool,
) error {
	format := targetConfig.Format
	server := targetConfig.Server
	preDeploy := targetConfig.PreDeploy
	postDeploy := targetConfig.PostDeploy

	pui := &ui.PrefixedUI{Prefix: prefix}

	if len(preDeploy) > 0 {
		for _, hookCmd := range preDeploy {
			if err := cmdexec.RunCommand(ctx, hookCmd, getHooksWorkDir(configPath)); err != nil {
				return &PrefixedError{Err: fmt.Errorf("%s hook failed: %v", config.GetFieldNameForFormat(config.DeployConfig{}, "PreDeploy", format), err), Prefix: prefix}
			}
		}
	}

	token, err := getToken(&targetConfig, server)
	if err != nil {
		return &PrefixedError{Err: fmt.Errorf("unable to get token: %w", err), Prefix: prefix}
	}

	// Send the deploy request
	api, err := apiclient.New(server, token)
	if err != nil {
		return &PrefixedError{Err: fmt.Errorf("unable to create API client: %w", err), Prefix: prefix}
	}

	if err := checkClientAuthSupport(ctx, api, &targetConfig); err != nil {
		return &PrefixedError{Err: err, Prefix: prefix}
	}

	request := apitypes.DeployRequest{
		TargetConfig:         targetConfig,
		RollbackDeployConfig: rollbackDeployConfig,
		DeploymentID:         deploymentID,
	}

	pui.Info("Deployment started for %s", targetConfig.Name)

	err = api.Post(ctx, "deploy", request, nil)
	if err != nil {
		return &PrefixedError{Err: err, Prefix: prefix}
	}

	if !noLogs {
		streamPath := fmt.Sprintf("deploy/%s/logs", deploymentID)

		streamHandler := func(data string) bool {
			var logEntry logging.LogEntry
			if err := json.Unmarshal([]byte(data), &logEntry); err != nil {
				pui.Warn("failed to unmarshal json: %v", err)
				return false // we don't stop on these errors.
			}

			ui.DisplayLogEntry(logEntry, prefix)

			// If deployment is complete we'll return true to signal stream should stop
			return logEntry.IsDeploymentComplete
		}

		api.Stream(ctx, streamPath, streamHandler)
	}

	if len(postDeploy) > 0 {
		for _, hookCmd := range postDeploy {
			if err := cmdexec.RunCommand(ctx, hookCmd, getHooksWorkDir(configPath)); err != nil {
				return &PrefixedError{Err: fmt.Errorf("%s hook failed: %v", config.GetFieldNameForFormat(config.DeployConfig{}, "PostDeploy", format), err), Prefix: prefix}
			}
		}
	}
	return nil
}

func getHooksWorkDir(configPath string) string {
	workDir := "."
	if configPath != "." {
		// If a specific config path was provided, use its directory
		if stat, err := os.Stat(configPath); err == nil {
			if stat.IsDir() {
				workDir = configPath
			} else {
				workDir = filepath.Dir(configPath)
			}
		}
	}
	return workDir
}

// checkDockerAvailable verifies Docker daemon is running using a shell command.
// This avoids importing the Docker client library which adds significant binary bloat.
func checkDockerAvailable(ctx context.Context, imageRefs []string) error {
	cmd := exec.CommandContext(ctx, "docker", "info")
	cmd.Stdout = nil
	cmd.Stderr = nil
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("Docker is not running. Required to build: %s", strings.Join(imageRefs, ", "))
	}
	return nil
}

// pushImageToRegistry pushes an image to a container registry using shell commands.
// This avoids importing the Docker client library which adds significant binary bloat.
func pushImageToRegistry(ctx context.Context, imageRef string, image *config.Image) error {
	if image.RegistryAuth == nil {
		return fmt.Errorf("no registry authentication configured for image %s", imageRef)
	}

	server := image.GetRegistryServer()

	// Check for empty credentials before attempting login
	if image.RegistryAuth.Password.Value == "" {
		return fmt.Errorf("registry password is empty for image %s - check that the environment variable is set and the .env file is being loaded", imageRef)
	}

	loginCmd := exec.CommandContext(ctx, "docker", "login", server, "-u", image.RegistryAuth.Username.Value, "-p", image.RegistryAuth.Password.Value)
	if output, err := loginCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("docker login to %s failed: %w\n%s", server, err, string(output))
	}

	pushCmd := exec.CommandContext(ctx, "docker", "push", imageRef)
	var stdoutBuf, stderrBuf strings.Builder
	pushCmd.Stdout = &stdoutBuf
	pushCmd.Stderr = &stderrBuf

	err := pushCmd.Run()

	var cached, pushed, mounted int
	for line := range strings.SplitSeq(stdoutBuf.String(), "\n") {
		switch {
		case strings.Contains(line, "Layer already exists"):
			cached++
		case strings.Contains(line, ": Pushed"):
			pushed++
		case strings.Contains(line, "Mounted from"):
			mounted++
		}
	}

	if err != nil {
		stderrStr := strings.TrimSpace(stderrBuf.String())
		errMsg := fmt.Sprintf("failed to push image %s", imageRef)
		if stderrStr != "" {
			errMsg = fmt.Sprintf("failed to push image %s: %s", imageRef, stderrStr)
		}

		stderrLower := strings.ToLower(stderrStr)
		if strings.Contains(stderrLower, "denied") || strings.Contains(stderrLower, "unauthorized") {
			errMsg += "\n\nHint: This usually means your registry credentials are incorrect or expired.\nCheck your registryAuth username and password configuration."
		} else if strings.Contains(stderrLower, "not found") {
			errMsg += "\n\nHint: The repository may not exist. Ensure the image name is correct and the repository exists on the registry."
		}

		return fmt.Errorf("%s", errMsg)
	}

	total := cached + pushed + mounted
	if total > 0 {
		parts := []string{}
		if cached > 0 {
			parts = append(parts, fmt.Sprintf("%d cached", cached))
		}
		if pushed > 0 {
			parts = append(parts, fmt.Sprintf("%d pushed", pushed))
		}
		if mounted > 0 {
			parts = append(parts, fmt.Sprintf("%d mounted", mounted))
		}
		ui.Success("Pushed image (%s)", strings.Join(parts, ", "))
	} else {
		ui.Success("Pushed image")
	}

	return nil
}
