package haloy

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/haloydev/haloy/internal/config"
	"github.com/haloydev/haloy/internal/ui"
	"github.com/spf13/cobra"
)

type appCmdFlags struct {
	configPath       string
	targets          []string
	all              bool
	includeProtected bool
}

func (f *appCmdFlags) validateTargetFlags() error {
	if len(f.targets) > 0 && f.all {
		return errors.New("cannot specify both --targets and --all flags; use one or the other")
	}
	return nil
}

func isDirectSubcommand(cmd *cobra.Command) bool {
	return cmd.Parent() != nil && cmd.Parent().Name() == "haloy"
}

func NewRootCmd() *cobra.Command {
	appFlags := &appCmdFlags{}
	resolvedConfigPath := "."

	cmd := &cobra.Command{
		Use:   "haloy",
		Short: "haloy builds and runs Docker containers based on a YAML config",
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			if isDirectSubcommand(cmd) && (cmd.Name() == "completion" || cmd.Name() == "version" || cmd.Name() == "__progress-demo") {
				return nil
			}

			config.LoadHaloyEnvFiles()

			if cmd.Parent() != nil && cmd.Parent().Name() == "server" && cmd.Name() != "version" && cmd.Name() != "logs" {
				return nil
			}

			if err := appFlags.validateTargetFlags(); err != nil {
				return err
			}

			if appFlags.configPath != "" {
				resolvedConfigPath = appFlags.configPath
			}

			configDir := resolvedConfigPath
			if stat, err := os.Stat(resolvedConfigPath); err == nil && !stat.IsDir() {
				configDir = filepath.Dir(resolvedConfigPath)
			}
			config.LoadEnvFilesFromDir(configDir)

			config.LoadEnvFilesForTargets(appFlags.targets)

			return nil
		},
		SilenceErrors: true,
		SilenceUsage:  true,
	}

	validateCmd := ValidateDeployConfigCmd(&resolvedConfigPath)
	validateCmd.Flags().StringVarP(&appFlags.configPath, "config", "c", "", "Path to config file or directory (default: .)")

	cmd.AddCommand(
		DeployAppCmd(&resolvedConfigPath, appFlags),
		PruneImagesCmd(&resolvedConfigPath, appFlags),
		RollbackTargetsCmd(&resolvedConfigPath, appFlags),
		RollbackAppCmd(&resolvedConfigPath, appFlags),
		LogsCmd(&resolvedConfigPath, appFlags),
		StatusAppCmd(&resolvedConfigPath, appFlags),
		StopAppCmd(&resolvedConfigPath, appFlags),
		ExecCmd(&resolvedConfigPath, appFlags),
		TargetsCmd(&resolvedConfigPath, appFlags),
		TunnelCmd(&resolvedConfigPath, appFlags),
		ServerCmd(&resolvedConfigPath, appFlags),

		validateCmd,

		CompletionCmd(),
		ProgressDemoCmd(),
		VersionCmd(),
	)

	return cmd
}

func Execute() int {
	rootCmd := NewRootCmd()
	if err := rootCmd.Execute(); err != nil {
		if prefixedErr, ok := errors.AsType[*PrefixedError](err); ok {
			pui := &ui.PrefixedUI{Prefix: prefixedErr.GetPrefix()}
			pui.Error("%v", err)
		} else {
			ui.Error("%v", err)
		}
		return 1
	}
	return 0
}
