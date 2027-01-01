package configloader

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/go-viper/mapstructure/v2"
	"github.com/haloydev/haloy/internal/config"
	"github.com/haloydev/haloy/internal/constants"
	"github.com/haloydev/haloy/internal/ui"
	"github.com/jinzhu/copier"
	"github.com/knadh/koanf/providers/file"
	"github.com/knadh/koanf/v2"
)

func Load(
	ctx context.Context,
	configPath string,
	targets []string,
	allTargets bool,
) (deployConfig config.DeployConfig, format string, err error) {
	rawDeployConfig, format, err := LoadRawDeployConfig(configPath)
	if err != nil {
		return config.DeployConfig{}, "", err
	}

	rawDeployConfig.Format = format

	if len(rawDeployConfig.Targets) > 0 {
		if len(targets) == 0 && !allTargets {
			return config.DeployConfig{}, "", errors.New("multiple targets available, please specify targets with --targets or use --all")
		}

		if len(targets) > 0 {
			filteredTargets := make(map[string]*config.TargetConfig)
			for _, targetName := range targets {
				if _, exists := rawDeployConfig.Targets[targetName]; exists {
					filteredTargets[targetName] = rawDeployConfig.Targets[targetName]
				} else {
					return config.DeployConfig{}, "", fmt.Errorf("target '%s' not found in configuration", targetName)
				}
			}
			rawDeployConfig.Targets = filteredTargets
		}

	} else {
		if len(targets) > 0 || allTargets {
			return config.DeployConfig{}, "", errors.New("the --targets and --all flags are not applicable for a single-target configuration file")
		}
	}

	return rawDeployConfig, format, nil
}

func mergeImage(targetConfig config.TargetConfig, images map[string]*config.Image, baseImage *config.Image) (*config.Image, error) {
	if err := targetConfig.ValidateImageSelection(targetConfig.Format); err != nil {
		return nil, err
	}

	if targetConfig.Image != nil {
		if baseImage != nil {
			merged := *baseImage
			if targetConfig.Image.Repository != "" {
				merged.Repository = targetConfig.Image.Repository
			}
			if targetConfig.Image.Tag != "" {
				merged.Tag = targetConfig.Image.Tag
			}
			if targetConfig.Image.PullPolicy != "" {
				merged.PullPolicy = targetConfig.Image.PullPolicy
			}
			if targetConfig.Image.History != nil {
				merged.History = targetConfig.Image.History
			}
			if targetConfig.Image.RegistryAuth != nil {
				merged.RegistryAuth = targetConfig.Image.RegistryAuth
			}
			if targetConfig.Image.Build != nil {
				merged.Build = targetConfig.Image.Build
			}
			if targetConfig.Image.BuildConfig != nil {
				merged.BuildConfig = targetConfig.Image.BuildConfig
			}
			return &merged, nil
		}
		return targetConfig.Image, nil
	}

	if targetConfig.ImageKey != "" {
		if images == nil {
			return nil, fmt.Errorf("named image '%s' specified but no images map defined", targetConfig.ImageKey)
		}
		img, exists := images[targetConfig.ImageKey]
		if !exists || img == nil {
			return nil, fmt.Errorf("named image '%s' not found in images map", targetConfig.ImageKey)
		}
		// A private copy isolates defaults and build arguments from other
		// targets.
		var resolved config.Image
		if err := copier.CopyWithOption(&resolved, img, copier.Option{DeepCopy: true}); err != nil {
			return nil, fmt.Errorf("copy named image '%s': %w", targetConfig.ImageKey, err)
		}
		return &resolved, nil
	}

	if baseImage != nil {
		return baseImage, nil
	}

	return nil, nil
}

func mergeEnvArrays(deployConfigEnv, targetConfigEnv []config.EnvVar) []config.EnvVar {
	if len(targetConfigEnv) == 0 {
		return deployConfigEnv
	}

	if len(deployConfigEnv) == 0 {
		return targetConfigEnv
	}

	mergedMap := make(map[string]config.EnvVar)

	for _, envVar := range deployConfigEnv {
		mergedMap[envVar.Name] = envVar
	}

	for _, envVar := range targetConfigEnv {
		mergedMap[envVar.Name] = envVar
	}

	mergedEnv := make([]config.EnvVar, 0, len(mergedMap))

	// Overrides retain their base positions. New variables follow in target order.
	for _, envVar := range deployConfigEnv {
		if mergedEnvVar, exists := mergedMap[envVar.Name]; exists {
			mergedEnv = append(mergedEnv, mergedEnvVar)
			delete(mergedMap, envVar.Name)
		}
	}

	for _, envVar := range targetConfigEnv {
		if mergedEnvVar, exists := mergedMap[envVar.Name]; exists {
			mergedEnv = append(mergedEnv, mergedEnvVar)
			delete(mergedMap, envVar.Name)
		}
	}

	return mergedEnv
}

// MergeToTarget combines target and global settings, then applies defaults and
// resolves build arguments.
func MergeToTarget(deployConfig config.DeployConfig, targetConfig config.TargetConfig, targetName, format string) (config.TargetConfig, error) {
	var tc config.TargetConfig
	if err := copier.Copy(&tc, &targetConfig); err != nil {
		return config.TargetConfig{}, fmt.Errorf("failed to deep copy target config for merging: %w", err)
	}

	tc.TargetName = targetName
	tc.Format = format

	if tc.Name == "" {
		tc.Name = targetName
	}

	if tc.Preset == "" {
		tc.Preset = deployConfig.Preset
	}

	mergedImage, err := mergeImage(tc, deployConfig.Images, deployConfig.Image)
	if err != nil {
		return config.TargetConfig{}, fmt.Errorf("failed to resolve image for target '%s': %w", targetName, err)
	}
	tc.Image = mergedImage
	tc.ImageKey = ""

	if tc.Server == "" {
		tc.Server = deployConfig.Server
	}

	if tc.APIToken == nil {
		tc.APIToken = deployConfig.APIToken
	}

	if tc.DeploymentStrategy == "" {
		tc.DeploymentStrategy = deployConfig.DeploymentStrategy
	}

	if tc.NamingStrategy == "" {
		tc.NamingStrategy = deployConfig.NamingStrategy
	}

	if tc.Protected == nil {
		tc.Protected = deployConfig.Protected
	}

	if tc.Domains == nil {
		tc.Domains = deployConfig.Domains
	}

	if len(targetConfig.Env) > 0 || len(deployConfig.Env) > 0 {
		mergedEnv := mergeEnvArrays(deployConfig.Env, targetConfig.Env)
		tc.Env = mergedEnv
	} else if tc.Env == nil {
		tc.Env = deployConfig.Env
	}

	if tc.HealthCheckPath == "" {
		tc.HealthCheckPath = deployConfig.HealthCheckPath
	}

	if tc.Port == "" {
		tc.Port = deployConfig.Port
	}

	if tc.Replicas == nil {
		tc.Replicas = deployConfig.Replicas
	}

	if tc.MinReadySeconds == nil {
		tc.MinReadySeconds = deployConfig.MinReadySeconds
	}

	if tc.Network == "" {
		tc.Network = deployConfig.Network
	}

	if tc.Volumes == nil {
		tc.Volumes = deployConfig.Volumes
	}

	if tc.Ports == nil {
		tc.Ports = deployConfig.Ports
	}

	if tc.PreDeploy == nil {
		tc.PreDeploy = deployConfig.PreDeploy
	}

	if tc.PostDeploy == nil {
		tc.PostDeploy = deployConfig.PostDeploy
	}

	if err := applyPreset(&tc); err != nil {
		return config.TargetConfig{}, err
	}

	normalizeTargetConfig(&tc)

	if err := mergeBuildArgsFromEnv(&tc); err != nil {
		return config.TargetConfig{}, err
	}

	return tc, nil
}

func applyPreset(tc *config.TargetConfig) error {
	switch tc.Preset {
	case "":
		return nil
	case config.PresetDatabase:
		if tc.DeploymentStrategy == "" {
			tc.DeploymentStrategy = config.DeploymentStrategyReplace
		}
		if tc.NamingStrategy == "" {
			tc.NamingStrategy = config.NamingStrategyStatic
		}

		if tc.Image != nil && tc.Image.History == nil {
			tc.Image.History = &config.ImageHistory{
				Strategy: config.HistoryStrategyNone,
			}
		}
		if tc.Image != nil && tc.Image.PullPolicy == "" {
			tc.Image.PullPolicy = config.PullPolicyIfMissing
		}

		tc.Protected = new(true)

	case config.PresetService:
		if tc.DeploymentStrategy == "" {
			tc.DeploymentStrategy = config.DeploymentStrategyReplace
		}
		if tc.NamingStrategy == "" {
			tc.NamingStrategy = config.NamingStrategyStatic
		}

		if tc.Image != nil && tc.Image.History == nil {
			tc.Image.History = &config.ImageHistory{
				Strategy: config.HistoryStrategyNone,
			}
		}
		if tc.Image != nil && tc.Image.PullPolicy == "" {
			tc.Image.PullPolicy = config.PullPolicyIfMissing
		}

	}
	return nil
}

func normalizeTargetConfig(tc *config.TargetConfig) {
	if tc.Server == "" {
		tc.Server = "localhost"
	}

	if tc.Image == nil {
		tc.Image = &config.Image{
			Repository: tc.Name,
			Build:      new(true),
		}
	}

	if tc.Image.Repository == "" {
		// An empty repository uses the local build defaults.
		tc.Image.Repository = tc.Name
		if tc.Image.Build == nil && tc.Image.BuildConfig == nil {
			tc.Image.Build = new(true)
		}
	}

	if tc.Image.Repository == tc.Name &&
		!tc.Image.ShouldBuild() && tc.Image.RegistryAuth == nil {
		ui.Warn("image '%s' matches the app name but will be pulled from a registry, not built locally.\n"+
			"  If you intended to build locally, remove the 'image' field or set 'build: true'.", tc.Name)
	}

	if tc.Image.History == nil {
		tc.Image.History = &config.ImageHistory{
			Strategy: config.HistoryStrategyLocal,
			Count:    new(int(constants.DefaultDeploymentsToKeep)),
		}
	} else {
		if tc.Image.History.Strategy == "" {
			tc.Image.History.Strategy = config.HistoryStrategyLocal
		}
		if tc.Image.History.Strategy == config.HistoryStrategyLocal && tc.Image.History.Count == nil {
			tc.Image.History.Count = new(int(constants.DefaultDeploymentsToKeep))
		}
	}

	// Without a domain the proxy has no route to switch during a rolling deployment.
	if tc.DeploymentStrategy == "" && len(tc.Domains) == 0 {
		tc.DeploymentStrategy = config.DeploymentStrategyReplace
	}

	// A host port can be bound by only one container at a time, so the new
	// container of a rolling deploy could not start while the old one runs.
	if tc.DeploymentStrategy == "" && len(tc.Ports) > 0 {
		tc.DeploymentStrategy = config.DeploymentStrategyReplace
	}

	if tc.DeploymentStrategy == "" {
		tc.DeploymentStrategy = config.DeploymentStrategyRolling
	}

	if tc.HealthCheckPath == "" {
		tc.HealthCheckPath = constants.DefaultHealthCheckPath
	}

	if tc.Port == "" {
		tc.Port = config.Port(constants.DefaultContainerPort)
	}

	if tc.Replicas == nil {
		tc.Replicas = new(constants.DefaultReplicas)
	}

	if tc.MinReadySeconds == nil {
		tc.MinReadySeconds = new(constants.DefaultMinReadySeconds)
	}
}

// mergeBuildArgsFromEnv fills in build arguments from marked environment variables.
// Explicit arguments take precedence.
func mergeBuildArgsFromEnv(tc *config.TargetConfig) error {
	if tc.Image == nil || !tc.Image.ShouldBuild() {
		return nil
	}

	var envBuildArgs []config.EnvVar
	for _, env := range tc.Env {
		if env.BuildArg {
			envBuildArgs = append(envBuildArgs, env)
		}
	}

	if len(envBuildArgs) == 0 {
		return nil
	}

	if tc.Image.BuildConfig == nil {
		tc.Image.BuildConfig = &config.BuildConfig{}
	}

	existingArgs := make(map[string]struct{})
	for _, arg := range tc.Image.BuildConfig.Args {
		existingArgs[arg.Name] = struct{}{}
	}

	for _, env := range envBuildArgs {
		if _, exists := existingArgs[env.Name]; exists {
			continue
		}

		tc.Image.BuildConfig.Args = append(tc.Image.BuildConfig.Args, config.BuildArg{
			Name:        env.Name,
			ValueSource: env.ValueSource,
		})
	}

	return nil
}

func TargetsByServer(targets map[string]config.TargetConfig) map[string][]string {
	servers := make(map[string][]string)
	for targetName, target := range targets {
		servers[target.Server] = append(servers[target.Server], targetName)
	}
	return servers
}

func ExtractTargets(deployConfig config.DeployConfig, format string) (map[string]config.TargetConfig, error) {
	if err := deployConfig.Validate(); err != nil {
		return nil, err
	}

	extractedTargetConfigs := make(map[string]config.TargetConfig)

	if len(deployConfig.Targets) > 0 {
		for targetName, target := range deployConfig.Targets {
			mergedTargetConfig, err := MergeToTarget(deployConfig, *target, targetName, format)
			if err != nil {
				return nil, fmt.Errorf("failed to resolve target '%s': %w", targetName, err)
			}

			if err := mergedTargetConfig.ValidateLocal(format); err != nil {
				return nil, fmt.Errorf("validation failed for target '%s': %w", targetName, err)
			}
			extractedTargetConfigs[targetName] = mergedTargetConfig
		}
		if err := checkPublishedPortConflicts(extractedTargetConfigs); err != nil {
			return nil, err
		}
	} else {
		mergedSingleTargetConfig, err := MergeToTarget(deployConfig, deployConfig.TargetConfig, deployConfig.Name, format)
		if err != nil {
			return nil, fmt.Errorf("failed to merge config: %w", err)
		}
		if err := mergedSingleTargetConfig.ValidateLocal(format); err != nil {
			return nil, fmt.Errorf("config invalid: %w", err)
		}
		extractedTargetConfigs[deployConfig.Name] = mergedSingleTargetConfig
	}

	return extractedTargetConfigs, nil
}

// checkPublishedPortConflicts rejects two targets on the same server that
// publish the same host port: the second deploy would fail to start its
// container after the first one already holds the port.
func checkPublishedPortConflicts(targets map[string]config.TargetConfig) error {
	type owner struct {
		target string
		port   config.PublishedPort
	}
	byServer := make(map[string][]owner)

	targetNames := slices.Sorted(maps.Keys(targets))
	for _, targetName := range targetNames {
		target := targets[targetName]
		ports, err := config.ParsePortSpecs(target.Ports)
		if err != nil {
			return fmt.Errorf("validation failed for target '%s': %w", targetName, err)
		}
		for _, p := range ports {
			for _, existing := range byServer[target.Server] {
				if p.Overlaps(existing.port) {
					return fmt.Errorf("targets '%s' and '%s' both publish host port %s on server %s", existing.target, targetName, p.HostAddr(), target.Server)
				}
			}
			byServer[target.Server] = append(byServer[target.Server], owner{target: targetName, port: p})
		}
	}
	return nil
}

func LoadRawDeployConfig(configPath string) (config.DeployConfig, string, error) {
	configFile, err := FindConfigFile(configPath)
	if err != nil {
		return config.DeployConfig{}, "", err
	}

	format, err := config.GetConfigFormat(configFile)
	if err != nil {
		return config.DeployConfig{}, "", err
	}

	parser, err := config.GetConfigParser(format)
	if err != nil {
		return config.DeployConfig{}, "", err
	}

	k := koanf.New(".")
	if err := k.Load(file.Provider(configFile), parser); err != nil {
		return config.DeployConfig{}, "", EnhanceConfigError(configFile, format, err)
	}

	configKeys := k.Keys()
	deployConfigType := reflect.TypeFor[config.DeployConfig]()

	if err := config.CheckUnknownFields(deployConfigType, configKeys, format); err != nil {
		return config.DeployConfig{}, "", err
	}

	var deployConfig config.DeployConfig
	decoderConfig := &mapstructure.DecoderConfig{
		TagName: format,
		Result:  &deployConfig,
		Squash:  true,
		DecodeHook: mapstructure.ComposeDecodeHookFunc(
			config.PortDecodeHook(),
			config.ImageDecodeHook(),
			config.DomainDecodeHook(format),
		),
	}

	unmarshalConf := koanf.UnmarshalConf{
		Tag:           format,
		DecoderConfig: decoderConfig,
	}

	if err := k.UnmarshalWithConf("", &deployConfig, unmarshalConf); err != nil {
		return config.DeployConfig{}, "", fmt.Errorf("failed to unmarshal config: %w", err)
	}

	return deployConfig, format, nil
}

var (
	supportedExtensions  = []string{".json", ".yaml", ".yml", ".toml"}
	supportedConfigNames = []string{"haloy.json", "haloy.yaml", "haloy.yml", "haloy.toml"}
)

// FindConfigFile resolves a config file or searches a directory. An empty path selects
// the current directory.
func FindConfigFile(path string) (string, error) {
	if path == "" {
		path = "."
	}

	absPath, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("failed to get absolute path: %w", err)
	}

	stat, err := os.Stat(absPath)
	if err != nil {
		return "", fmt.Errorf("config file not found in path '%s'", absPath)
	}

	if !stat.IsDir() {
		ext := filepath.Ext(absPath)
		if !slices.Contains(supportedExtensions, ext) {
			return "", fmt.Errorf("file %s is not a valid haloy config file (must be .json, .yaml, .yml, or .toml)", absPath)
		}
		return absPath, nil
	}

	for _, configName := range supportedConfigNames {
		configPath := filepath.Join(absPath, configName)
		if _, err := os.Stat(configPath); err == nil {
			return configPath, nil
		}
	}

	dirName := path
	if path == "." {
		if cwd, err := os.Getwd(); err == nil {
			dirName = filepath.Base(cwd)
		}
	}

	return "", fmt.Errorf("no haloy config file found in directory %s (looking for: %s)",
		dirName, strings.Join(supportedConfigNames, ", "))
}
