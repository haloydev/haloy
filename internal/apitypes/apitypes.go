package apitypes

import (
	"github.com/haloydev/haloy/internal/config"
	"github.com/haloydev/haloy/internal/deploytypes"
)

type HealthResponse struct {
	Status  string `json:"status"`
	Version string `json:"version,omitempty"`
	Service string `json:"service"`
}

type DomainPolicy struct {
	DomainPolicyVersion int      `json:"domainPolicyVersion,omitempty"`
	AllowPublicHosts    []string `json:"allowPublicHosts,omitempty"`
}

type DeployRequest struct {
	DomainPolicy
	DeploymentID string              `json:"deploymentID"`
	TargetConfig config.TargetConfig `json:"targetConfig"`
	// RollbackDeployConfig preserves secret references for later resolution.
	RollbackDeployConfig config.DeployConfig `json:"rollbackDeployConfig"`
}

type RollbackRequest struct {
	DomainPolicy
	TargetDeploymentID string              `json:"targetDeploymentID"`
	NewDeploymentID    string              `json:"newDeploymentID"`
	NewTargetConfig    config.TargetConfig `json:"newTargetConfig"`
}

type RollbackTargetsResponse struct {
	Targets []deploytypes.RollbackTarget `json:"targets"`
}

type ImagePruneRequest struct {
	AppName string `json:"appName"`
	Keep    int    `json:"keep"`
	Apply   bool   `json:"apply,omitempty"`
}

type ImagePruneTag struct {
	Tag          string `json:"tag"`
	DeploymentID string `json:"deploymentId"`
}

type ImagePruneResponse struct {
	AppName              string          `json:"appName"`
	Keep                 int             `json:"keep"`
	Applied              bool            `json:"applied"`
	RunningDeploymentIDs []string        `json:"runningDeploymentIds,omitempty"`
	Tags                 []ImagePruneTag `json:"tags"`
}

type AppStatusResponse struct {
	State        string          `json:"state"`
	DeploymentID string          `json:"deploymentId"`
	ContainerIDs []string        `json:"containerIds"`
	Domains      []config.Domain `json:"domains"`
}

type ImageUploadResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
}

type VersionResponse struct {
	Version                    string   `json:"haloyd"`
	ProxyVersion               string   `json:"haloy_proxy,omitempty"`
	ProxyGeneration            int      `json:"haloy_proxy_generation,omitempty"`
	RequiredProxyGeneration    int      `json:"haloy_proxy_required_generation,omitempty"`
	ProxySchemaVersion         int      `json:"haloy_proxy_schema_version,omitempty"`
	RequiredProxySchemaVersion int      `json:"haloy_proxy_required_schema_version,omitempty"`
	ProxyCompatible            *bool    `json:"haloy_proxy_compatible,omitempty"`
	ProxyConfigHash            string   `json:"haloy_proxy_config_hash,omitempty"`
	Capabilities               []string `json:"capabilities,omitempty"`
}

type RegistryLoginRequest struct {
	Server   string `json:"server"`
	Username string `json:"username"`
	Password string `json:"password"`
}

type RegistryLogoutRequest struct {
	Server string `json:"server"`
}

type RegistryEntry struct {
	Server   string `json:"server"`
	Username string `json:"username"`
}

type RegistriesResponse struct {
	Registries []RegistryEntry `json:"registries"`
}

type ExecRequest struct {
	Command       []string `json:"command"`
	ContainerID   string   `json:"containerId,omitempty"`
	AllContainers bool     `json:"allContainers,omitempty"`
}

type ExecResult struct {
	ContainerID string `json:"containerId"`
	ExitCode    int    `json:"exitCode"`
	Stdout      string `json:"stdout"`
	Stderr      string `json:"stderr"`
	Error       string `json:"error,omitempty"`
}

type ExecResponse struct {
	Results []ExecResult `json:"results"`
}

type LayerCheckRequest struct {
	Digests []string `json:"digests"`
}

type LayerCheckResponse struct {
	Missing []string `json:"missing"`
	Exists  []string `json:"exists"`
}

type LayerUploadResponse struct {
	Digest string `json:"digest"`
	Size   int64  `json:"size"`
}

// ImageManifestEntry represents one entry in the manifest.json produced by docker
// save.
type ImageManifestEntry struct {
	Config   string   `json:"Config"`
	RepoTags []string `json:"RepoTags"`
	Layers   []string `json:"Layers"`
}

type ImageAssembleRequest struct {
	ImageRef string             `json:"imageRef"`
	Config   []byte             `json:"config"`
	Manifest ImageManifestEntry `json:"manifest"`
}

type ImageAssembleResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
}

type ImageDiskSpaceCheckRequest struct {
	UploadSizeBytes         uint64 `json:"uploadSizeBytes,omitempty"`
	LayerUploadBytes        uint64 `json:"layerUploadBytes,omitempty"`
	AssembledImageSizeBytes uint64 `json:"assembledImageSizeBytes,omitempty"`
}

type ImageDiskSpaceCheckResponse struct {
	OK             bool   `json:"ok"`
	Path           string `json:"path"`
	RequiredBytes  uint64 `json:"requiredBytes"`
	AvailableBytes uint64 `json:"availableBytes"`
}
