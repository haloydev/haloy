package haloy

import (
	"context"
	"fmt"
	"strings"

	"github.com/haloydev/haloy/internal/apiclient"
	"github.com/haloydev/haloy/internal/config"
	"github.com/haloydev/haloy/internal/configloader"
	"github.com/haloydev/haloy/internal/ui"
	"github.com/spf13/cobra"
	"golang.org/x/sync/errgroup"
)

func StopAppCmd(configPath *string, flags *appCmdFlags) *cobra.Command {
	var serverFlag string
	var removeContainersFlag bool
	var removeVolumesFlag bool

	cmd := &cobra.Command{
		Use:   "stop",
		Short: "Stop an application's running containers",
		Long:  "Stop all running containers for an application using a haloy configuration file.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if serverFlag != "" {
				return stopApp(ctx, nil, serverFlag, "", removeContainersFlag, removeVolumesFlag, "")
			}

			rawDeployConfig, format, err := configloader.Load(ctx, *configPath, flags.targets, flags.all)
			if err != nil {
				return fmt.Errorf("unable to load config: %w", err)
			}

			resolvedDeployConfig, err := configloader.ResolveSecrets(ctx, rawDeployConfig, *configPath)
			if err != nil {
				return fmt.Errorf("failed to resolve secrets: %w", err)
			}

			targets, err := configloader.ExtractTargets(resolvedDeployConfig, format)
			if err != nil {
				return err
			}

			g, ctx := errgroup.WithContext(ctx)
			for _, target := range targets {
				g.Go(func() error {
					prefix := ""
					if len(targets) > 1 {
						prefix = target.TargetName
					}
					return stopApp(ctx, &target, target.Server, target.Name, removeContainersFlag, removeVolumesFlag, prefix)
				})
			}

			if err := g.Wait(); err != nil {
				return err
			}

			ui.Info("%s", stopInfoMessage(flags.targets, flags.all))

			return nil
		},
	}

	cmd.Flags().StringVarP(&flags.configPath, "config", "c", "", "Path to config file or directory (default: .)")
	cmd.Flags().StringVarP(&serverFlag, "server", "s", "", "Haloy server URL (overrides config)")
	cmd.Flags().StringSliceVarP(&flags.targets, "targets", "t", nil, "Stop app on specific targets (comma-separated)")
	cmd.Flags().BoolVarP(&flags.all, "all", "a", false, "Stop app on all targets")
	cmd.Flags().BoolVarP(&removeContainersFlag, "remove-containers", "r", false, "Remove containers after stopping them")
	cmd.Flags().BoolVar(&removeVolumesFlag, "remove-volumes", false, "Remove volumes after stopping (requires --remove-containers)")

	cmd.RegisterFlagCompletionFunc("targets", completeTargetNames)

	return cmd
}

func stopInfoMessage(targets []string, allTargets bool) string {
	return fmt.Sprintf("Stop operation started. Use '%s' to check whether containers are still running.", stopStatusCommand(targets, allTargets))
}

func stopStatusCommand(targets []string, allTargets bool) string {
	if allTargets {
		return "haloy status --all"
	}
	if len(targets) > 0 {
		return fmt.Sprintf("haloy status -t %s", strings.Join(targets, ","))
	}
	return "haloy status"
}

func stopApp(ctx context.Context, targetConfig *config.TargetConfig, targetServer, appName string, removeContainers, removeVolumes bool, prefix string) error {
	ui.Info("Stopping application: %s using server %s", appName, targetServer)

	token, err := getToken(targetConfig, targetServer)
	if err != nil {
		return &PrefixedError{Err: fmt.Errorf("unable to get token: %w", err), Prefix: prefix}
	}

	api, err := apiclient.New(targetServer, token)
	if err != nil {
		return &PrefixedError{Err: fmt.Errorf("unable to create API client: %w", err), Prefix: prefix}
	}
	path := fmt.Sprintf("stop/%s", appName)

	if removeVolumes && !removeContainers {
		return &PrefixedError{Err: fmt.Errorf("--remove-volumes requires --remove-containers"), Prefix: prefix}
	}

	var queryParams []string
	if removeContainers {
		queryParams = append(queryParams, "remove-containers=true")
	}
	if removeVolumes {
		queryParams = append(queryParams, "remove-volumes=true")
	}
	if len(queryParams) > 0 {
		path += "?" + strings.Join(queryParams, "&")
	}

	if err := api.Post(ctx, path, nil, nil); err != nil {
		return &PrefixedError{Err: fmt.Errorf("failed to stop app: %w", err), Prefix: prefix}
	}

	return nil
}
