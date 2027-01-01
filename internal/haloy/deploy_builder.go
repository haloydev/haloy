package haloy

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/haloydev/haloy/internal/apiclient"
	"github.com/haloydev/haloy/internal/apitypes"
	"github.com/haloydev/haloy/internal/cmdexec"
	"github.com/haloydev/haloy/internal/config"
	"github.com/haloydev/haloy/internal/constants"
	"github.com/haloydev/haloy/internal/helpers"
	"github.com/haloydev/haloy/internal/ui"
	"golang.org/x/sync/errgroup"
)

var runCLICommandInDir = cmdexec.RunCLICommandInDir

func ResolveImageBuilds(targets map[string]config.TargetConfig) (
	builds map[string]*config.Image,
	pushes map[string][]*config.Image,
	uploads map[string][]*config.TargetConfig,
	localBuilds map[string][]*config.TargetConfig,
) {
	builds = make(map[string]*config.Image) // imageRef is key
	uploads = make(map[string][]*config.TargetConfig)
	pushes = make(map[string][]*config.Image)
	localBuilds = make(map[string][]*config.TargetConfig)

	for _, target := range targets {
		image := target.Image
		if image == nil || !image.ShouldBuild() {
			continue
		}

		imageRef := image.ImageRef()

		if _, exists := builds[imageRef]; !exists {
			builds[imageRef] = image
		}

		pushStrategy := image.GetEffectivePushStrategy()
		if pushStrategy == config.BuildPushOptionServer {
			if helpers.IsLocalhost(target.Server) {
				// Localhost: image already in shared Docker daemon after build, skip upload
				localBuilds[imageRef] = append(localBuilds[imageRef], &target)
			} else {
				uploads[imageRef] = append(uploads[imageRef], &target)
			}
		} else if pushStrategy == config.BuildPushOptionRegistry && image.RegistryAuth != nil {
			pushes[imageRef] = append(pushes[imageRef], target.Image)
		}
	}

	return builds, pushes, uploads, localBuilds
}

// BuildImage builds a Docker image using the provided image configuration
func BuildImage(ctx context.Context, imageRef string, image *config.Image, configPath string) error {
	ui.Info("Building image %s", imageRef)

	buildConfig := image.BuildConfig
	if buildConfig == nil {
		buildConfig = &config.BuildConfig{}
	}

	// Resolve context and dockerfile to absolute paths and verify they exist
	// before invoking docker, so a bad path fails with a clear error.
	paths, err := resolveBuildPaths(configPath, buildConfig)
	if err != nil {
		return err
	}

	workDir := getBuilderWorkDir(configPath)

	args := []string{"build", "-f", paths.Dockerfile}

	if buildConfig.Platform == "" {
		buildConfig.Platform = "linux/amd64" // most widely used platform and a common pitfall
	}
	args = append(args, "--platform", buildConfig.Platform)

	for _, buildArg := range buildConfig.Args {
		if buildArg.Value != "" {
			args = append(args, "--build-arg", fmt.Sprintf("%s=%s", buildArg.Name, buildArg.Value))
		} else {
			// If no value specified, pass the build arg name only (Docker will use env var)
			args = append(args, "--build-arg", buildArg.Name)
		}
	}

	// Add image tag
	args = append(args, "-t", imageRef)

	// Add build context as the last argument
	args = append(args, paths.ContextDir)

	if err := runCLICommandInDir(ctx, workDir, "docker", args...); err != nil {
		return withLocalDockerDiskFullHint(fmt.Errorf("failed to build image %s: %w", imageRef, err))
	}

	ui.Success("Built image %s", imageRef)
	return nil
}

// getBuilderWorkDir returns the directory containing the config file.
// The build context is resolved relative to this directory.
func getBuilderWorkDir(configPath string) string {
	if configPath == "" || configPath == "." {
		return "."
	}
	if stat, err := os.Stat(configPath); err == nil && stat.IsDir() {
		return configPath
	}
	return filepath.Dir(configPath)
}

// imageUploadResponseTimeout bounds the wait for a response once a request is
// sent. The server loads the image into Docker before responding, which it
// allows to take up to 10 minutes (imageLoadTimeout in internal/api), so this
// must be longer. It matches the proxy's apiResponseHeaderTimeout.
const imageUploadResponseTimeout = 15 * time.Minute

// UploadImage uploads a Docker image to the specified server
// It tries layer-based upload first (efficient), falls back to full tar upload.
// Interrupting the command cancels the upload, so that the temporary files are
// removed.
func UploadImage(ctx context.Context, imageRef string, resolvedTargetConfigs []*config.TargetConfig) error {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	// A second interrupt exits immediately.
	context.AfterFunc(ctx, stop)

	err := uploadImage(ctx, imageRef, resolvedTargetConfigs)
	if ctx.Err() != nil {
		return fmt.Errorf("image upload interrupted: %w", ctx.Err())
	}
	return err
}

func uploadImage(ctx context.Context, imageRef string, resolvedTargetConfigs []*config.TargetConfig) error {
	// docker save may write to a temporary file of its own next to the image
	// tar, so remove the whole directory afterwards.
	tempDir, err := os.MkdirTemp("", "haloy-upload-*")
	if err != nil {
		return fmt.Errorf("failed to create temporary directory: %w", err)
	}
	defer os.RemoveAll(tempDir)
	tempPath := filepath.Join(tempDir, "image.tar")

	if err := saveImageTar(ctx, imageRef, tempPath); err != nil {
		return withLocalDockerDiskFullHint(fmt.Errorf("failed to save image to tar: %w", err))
	}

	tempInfo, err := os.Stat(tempPath)
	if err != nil {
		return fmt.Errorf("failed to stat image tar: %w", err)
	}

	for _, resolvedDeployConfig := range resolvedTargetConfigs {
		token, err := getToken(resolvedDeployConfig, resolvedDeployConfig.Server)
		if err != nil {
			return fmt.Errorf("failed to get authentication token: %w", err)
		}

		api, err := apiclient.NewWithTimeout(resolvedDeployConfig.Server, token, imageUploadResponseTimeout)
		if err != nil {
			return fmt.Errorf("failed to create API client: %w", err)
		}

		capabilities := getServerCapabilities(ctx, api)
		supportsLayerUpload := hasCapability(capabilities, constants.CapabilityLayerUpload)
		supportsImagePreflight := hasCapability(capabilities, constants.CapabilityImagePreflight)

		if supportsLayerUpload {
			ui.Info("Pushing image %s to %s", imageRef, resolvedDeployConfig.Server)
			if err := uploadImageLayered(ctx, api, imageRef, tempPath, supportsImagePreflight); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				ui.Warn("Layer-based push failed, falling back to full push: %v", err)
				if supportsImagePreflight {
					if err := reportFullUploadDiskSpace(ctx, api, uint64(tempInfo.Size())); err != nil {
						return withImagePruneHint(err, *resolvedDeployConfig)
					}
				}
				if err := api.PostFile(ctx, "images/upload", "image", tempPath); err != nil {
					return withImagePruneHint(fmt.Errorf("failed to upload image: %w", err), *resolvedDeployConfig)
				}
			}
		} else {
			ui.Info("Pushing image %s to %s", imageRef, resolvedDeployConfig.Server)
			if supportsImagePreflight {
				if err := reportFullUploadDiskSpace(ctx, api, uint64(tempInfo.Size())); err != nil {
					return withImagePruneHint(err, *resolvedDeployConfig)
				}
			}
			if err := api.PostFile(ctx, "images/upload", "image", tempPath); err != nil {
				return withImagePruneHint(fmt.Errorf("failed to upload image: %w", err), *resolvedDeployConfig)
			}
		}
	}

	return nil
}

func saveImageTar(ctx context.Context, imageRef, tarPath string) error {
	return runCLICommandInDir(ctx, ".", "docker", "save", "-o", tarPath, imageRef)
}

// getServerCapabilities returns the server capability set. It falls back to no capabilities on error.
func getServerCapabilities(ctx context.Context, api *apiclient.APIClient) serverCapabilities {
	version, err := api.GetJSON[apitypes.VersionResponse](ctx, "version")
	if err != nil {
		return nil
	}

	return capabilitySet(version)
}

type serverCapabilities map[string]struct{}

func capabilitySet(version apitypes.VersionResponse) serverCapabilities {
	capabilities := make(serverCapabilities, len(version.Capabilities))
	for _, capability := range version.Capabilities {
		capabilities[capability] = struct{}{}
	}
	return capabilities
}

func hasCapability(capabilities serverCapabilities, capability string) bool {
	_, ok := capabilities[capability]
	return ok
}

// uploadImageLayered uploads an image using layer-based transfer
func uploadImageLayered(ctx context.Context, api *apiclient.APIClient, imageRef, tarPath string, supportsImagePreflight bool) error {
	// Parse the image tar to extract manifest, config, and layers
	manifest, configData, layers, err := parseImageTar(tarPath)
	if err != nil {
		return fmt.Errorf("failed to parse image tar: %w", err)
	}

	// Legacy docker save layouts name layer directories by chain ID, not content
	// digest, so server-side digest verification can never succeed. Bail out
	// before uploading anything; the caller falls back to a full tar upload.
	if !hasContentAddressedLayers(manifest) {
		return fmt.Errorf("image tar uses a legacy docker save layout without content digests")
	}

	// Extract layer digests for checking
	digests := make([]string, 0, len(layers))
	for digest := range layers {
		digests = append(digests, digest)
	}

	// Check which layers the server already has
	checkReq := apitypes.LayerCheckRequest{Digests: digests}
	checkResp, err := api.PostJSON[apitypes.LayerCheckResponse](ctx, "images/layers/check", checkReq)
	if err != nil {
		return fmt.Errorf("failed to check layers: %w", err)
	}

	// Report cache status
	cachedCount := len(checkResp.Exists)
	totalCount := len(digests)
	missingCount := len(checkResp.Missing)
	var missingLayerBytes uint64
	for _, digest := range checkResp.Missing {
		if info, ok := layers[digest]; ok && info.size > 0 {
			missingLayerBytes += uint64(info.size)
		}
	}

	if supportsImagePreflight {
		assembleReq := apitypes.ImageAssembleRequest{
			ImageRef: imageRef,
			Config:   configData,
			Manifest: manifest,
		}

		assembledImageSizeBytes, err := estimateClientAssembledImageSize(assembleReq, layers)
		if err != nil {
			return fmt.Errorf("failed to estimate assembled image size: %w", err)
		}

		if err := reportLayeredUploadDiskSpace(ctx, api, missingLayerBytes, assembledImageSizeBytes); err != nil {
			return err
		}
	}

	if missingCount == 0 {
		ui.Info("Server has %d/%d layers cached", cachedCount, totalCount)
	} else {
		if cachedCount > 0 {
			ui.Info("Server has %d/%d layers cached, uploading %d", cachedCount, totalCount, missingCount)
		}

		// Calculate total bytes to upload
		var totalBytes int64
		for _, digest := range checkResp.Missing {
			if info, ok := layers[digest]; ok {
				totalBytes += info.size
			}
		}

		// Create progress bar
		progress := ui.NewProgressBar(ui.ProgressBarConfig{
			Description: "Uploading layers",
			TotalBytes:  totalBytes,
			TotalItems:  missingCount,
			ShowBytes:   true,
		})

		// Upload missing layers in parallel
		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(4) // Max 4 concurrent uploads

		for _, digest := range checkResp.Missing {
			layerInfo, ok := layers[digest]
			if !ok {
				progress.Finish()
				return fmt.Errorf("layer %s not found in tar", digest)
			}

			g.Go(func() error {
				if err := uploadLayerWithRetry(gctx, api, tarPath, layerInfo, digest, progress); err != nil {
					return err
				}
				progress.CompleteItem()
				return nil
			})
		}

		if err := g.Wait(); err != nil {
			progress.Finish()
			return err
		}

		progress.Finish()
		ui.Success("Uploaded %d layers", missingCount)
	}

	// Assemble the image on the server
	assembleReq := apitypes.ImageAssembleRequest{
		ImageRef: imageRef,
		Config:   configData,
		Manifest: manifest,
	}

	if _, err := api.PostJSON[apitypes.ImageAssembleResponse](ctx, "images/layers/assemble", assembleReq); err != nil {
		return fmt.Errorf("failed to assemble image: %w", err)
	}

	return nil
}

const clientAssembledLayerMetadataOverheadBytes uint64 = 4096

func reportFullUploadDiskSpace(ctx context.Context, api *apiclient.APIClient, uploadSizeBytes uint64) error {
	return reportImageDiskSpace(ctx, api, apitypes.ImageDiskSpaceCheckRequest{
		UploadSizeBytes: uploadSizeBytes,
	})
}

func reportLayeredUploadDiskSpace(ctx context.Context, api *apiclient.APIClient, layerUploadBytes, assembledImageSizeBytes uint64) error {
	return reportImageDiskSpace(ctx, api, apitypes.ImageDiskSpaceCheckRequest{
		LayerUploadBytes:        layerUploadBytes,
		AssembledImageSizeBytes: assembledImageSizeBytes,
	})
}

func reportImageDiskSpace(ctx context.Context, api *apiclient.APIClient, req apitypes.ImageDiskSpaceCheckRequest) error {
	resp, err := api.PostJSON[apitypes.ImageDiskSpaceCheckResponse](ctx, "images/disk-space-check", req)
	if err != nil {
		return fmt.Errorf("failed to check server disk space: %w", err)
	}

	ui.Info("%s", formatDiskSpaceEstimateMessage(req, resp))

	if !resp.OK {
		return fmt.Errorf(
			"server disk space too low on %s: need %s free, have %s free",
			resp.Path,
			helpers.FormatBinaryBytes(resp.RequiredBytes),
			helpers.FormatBinaryBytes(resp.AvailableBytes),
		)
	}

	return nil
}

func formatDiskSpaceEstimateMessage(req apitypes.ImageDiskSpaceCheckRequest, resp apitypes.ImageDiskSpaceCheckResponse) string {
	return fmt.Sprintf(
		"Server disk space estimate: need %s, have %s free (%s)",
		helpers.FormatBinaryBytes(resp.RequiredBytes),
		helpers.FormatBinaryBytes(resp.AvailableBytes),
		describeDiskSpaceEstimate(req),
	)
}

func describeDiskSpaceEstimate(req apitypes.ImageDiskSpaceCheckRequest) string {
	reserve := helpers.FormatBinaryBytes(constants.DefaultImageDiskReserve)

	if req.LayerUploadBytes > 0 {
		return fmt.Sprintf("includes missing layer upload, Docker load, and %s reserve", reserve)
	}
	return fmt.Sprintf("includes Docker load and %s reserve", reserve)
}

func estimateClientAssembledImageSize(req apitypes.ImageAssembleRequest, layers map[string]layerInfo) (uint64, error) {
	manifestJSON, err := json.Marshal([]apitypes.ImageManifestEntry{req.Manifest})
	if err != nil {
		return 0, fmt.Errorf("marshal manifest: %w", err)
	}

	total := uint64(len(req.Config)) + uint64(len(manifestJSON))

	for _, layerPath := range req.Manifest.Layers {
		digest := extractDigestFromPath(layerPath)
		info, ok := layers[digest]
		if !ok {
			return 0, fmt.Errorf("layer %s not found in tar metadata", digest)
		}
		if info.size < 0 {
			return 0, fmt.Errorf("layer %s has negative size", digest)
		}

		total += uint64(info.size)
		total += clientAssembledLayerMetadataOverheadBytes
	}

	return total, nil
}

const layerUploadMaxRetries = 2

var layerUploadInitialBackoff = 2 * time.Second // shortened in tests

// layerUploadStatusError is an upload rejected by the server with an HTTP status.
type layerUploadStatusError struct {
	digest     string
	statusCode int
	body       string
}

func (e *layerUploadStatusError) Error() string {
	return fmt.Sprintf("failed to upload layer %s: server returned %d: %s", e.digest, e.statusCode, e.body)
}

// isRetryableLayerUploadError reports whether uploading the layer again could
// succeed. Most 4xx responses (bad digest, oversized layer) are deterministic,
// and a server answers 507 only after pruning did not free enough space.
func isRetryableLayerUploadError(err error) bool {
	statusErr, ok := errors.AsType[*layerUploadStatusError](err)
	if !ok {
		return true
	}
	switch statusErr.statusCode {
	case http.StatusTooManyRequests:
		return true
	case http.StatusInsufficientStorage:
		return false
	default:
		return statusErr.statusCode >= 500
	}
}

func uploadLayerWithRetry(ctx context.Context, api *apiclient.APIClient, tarPath string, info layerInfo, digest string, progress *ui.ProgressBar) error {
	var lastErr error
	backoff := layerUploadInitialBackoff

	for attempt := range layerUploadMaxRetries + 1 {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(backoff):
			}
			backoff *= 2
		}

		lastErr = uploadSingleLayer(ctx, api, tarPath, info, digest, progress)
		if lastErr == nil {
			return nil
		}

		if ctx.Err() != nil {
			return ctx.Err()
		}

		if !isRetryableLayerUploadError(lastErr) {
			return lastErr
		}
	}

	return lastErr
}

func uploadSingleLayer(ctx context.Context, api *apiclient.APIClient, tarPath string, info layerInfo, digest string, progress *ui.ProgressBar) error {
	layerReader, err := openLayerFromTar(tarPath, info.tarPath)
	if err != nil {
		return fmt.Errorf("failed to open layer %s: %w", digest, err)
	}

	trackedReader := &progressReader{
		reader:   layerReader,
		progress: progress,
	}

	// Roll back this attempt's progress on failure so a retry doesn't double-count.
	fail := func(err error) error {
		progress.Add(-trackedReader.count.Load())
		return err
	}

	req, err := api.NewRequest(ctx, "POST", "images/layers", trackedReader)
	if err != nil {
		layerReader.Close()
		return fail(fmt.Errorf("failed to create request for layer %s: %w", digest, err))
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("X-Layer-Digest", digest)
	// Without a length the body is sent chunked and the server skips its disk space check.
	req.ContentLength = info.size

	resp, err := api.Do(req)
	layerReader.Close()
	if err != nil {
		return fail(fmt.Errorf("failed to upload layer %s: %w", digest, err))
	}

	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return fail(&layerUploadStatusError{
			digest:     digest,
			statusCode: resp.StatusCode,
			body:       string(body),
		})
	}
	resp.Body.Close()
	return nil
}

// layerInfo holds information about a layer in the tar
type layerInfo struct {
	digest  string
	tarPath string // path within the tar file
	size    int64
}

// parseImageTar extracts manifest, config, and layer info from a docker save tar
func parseImageTar(tarPath string) (apitypes.ImageManifestEntry, []byte, map[string]layerInfo, error) {
	file, err := os.Open(tarPath)
	if err != nil {
		return apitypes.ImageManifestEntry{}, nil, nil, err
	}
	defer file.Close()

	tr := tar.NewReader(file)

	var manifestData []byte
	var configData []byte
	var manifest apitypes.ImageManifestEntry
	configName := ""
	layers := make(map[string]layerInfo)

	// First pass: read manifest to know what to look for
	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return apitypes.ImageManifestEntry{}, nil, nil, err
		}

		if header.Name == "manifest.json" {
			manifestData, err = io.ReadAll(tr)
			if err != nil {
				return apitypes.ImageManifestEntry{}, nil, nil, err
			}

			var manifests []apitypes.ImageManifestEntry
			if err := json.Unmarshal(manifestData, &manifests); err != nil {
				return apitypes.ImageManifestEntry{}, nil, nil, err
			}
			if len(manifests) == 0 {
				return apitypes.ImageManifestEntry{}, nil, nil, fmt.Errorf("empty manifest")
			}
			manifest = manifests[0]
			configName = manifest.Config

			// Map layer paths to their digests
			for _, layerPath := range manifest.Layers {
				digest := extractDigestFromPath(layerPath)
				layers[digest] = layerInfo{
					digest:  digest,
					tarPath: layerPath,
				}
			}
			break
		}
	}

	if manifestData == nil {
		return apitypes.ImageManifestEntry{}, nil, nil, fmt.Errorf("manifest.json not found in tar")
	}

	// Second pass: read config and get layer sizes
	file.Seek(0, 0)
	tr = tar.NewReader(file)

	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return apitypes.ImageManifestEntry{}, nil, nil, err
		}

		// Read config
		if header.Name == configName {
			configData, err = io.ReadAll(tr)
			if err != nil {
				return apitypes.ImageManifestEntry{}, nil, nil, err
			}
		}

		// Update layer sizes
		for digest, info := range layers {
			if header.Name == info.tarPath {
				info.size = header.Size
				layers[digest] = info
			}
		}
	}

	if configData == nil {
		return apitypes.ImageManifestEntry{}, nil, nil, fmt.Errorf("config %s not found in tar", configName)
	}

	return manifest, configData, layers, nil
}

// hasContentAddressedLayers reports whether every manifest layer path encodes a
// content digest (buildkit OCI blobs or sha256:-prefixed directories). Legacy
// docker save layouts use chain IDs as directory names, which are not content
// digests and cannot pass server-side verification.
func hasContentAddressedLayers(manifest apitypes.ImageManifestEntry) bool {
	for _, layerPath := range manifest.Layers {
		dir := path.Dir(layerPath)
		switch {
		case dir == "blobs/sha256":
		case strings.HasPrefix(dir, "blobs/sha256/"):
		case strings.HasPrefix(dir, "sha256:"):
		default:
			return false
		}
	}
	return true
}

// extractDigestFromPath extracts the sha256 digest from a layer path
func extractDigestFromPath(layerPath string) string {
	dir := path.Dir(layerPath)

	// Handle modern Docker buildkit OCI format: blobs/sha256/<hash>
	if dir == "blobs/sha256" {
		hash := path.Base(layerPath)
		return "sha256:" + hash
	}

	// Handle older buildkit format: blobs/sha256/<hash>/layer.tar
	if after, ok := strings.CutPrefix(dir, "blobs/sha256/"); ok {
		hash := after
		return "sha256:" + hash
	}

	// Handle legacy format: sha256:<hash>/layer.tar
	if strings.HasPrefix(dir, "sha256:") {
		return dir
	}

	// Handle simple format: <hash>/layer.tar
	return "sha256:" + dir
}

// openLayerFromTar opens a specific layer from the tar file for streaming
func openLayerFromTar(tarPath, layerPath string) (io.ReadCloser, error) {
	file, err := os.Open(tarPath)
	if err != nil {
		return nil, err
	}

	tr := tar.NewReader(file)
	for {
		header, err := tr.Next()
		if err == io.EOF {
			file.Close()
			return nil, fmt.Errorf("layer %s not found in tar", layerPath)
		}
		if err != nil {
			file.Close()
			return nil, err
		}

		if header.Name == layerPath {
			// Return a reader that closes the underlying file when done
			return &layerReader{Reader: tr, closer: file}, nil
		}
	}
}

// layerReader wraps a tar reader and closes the underlying file when closed
type layerReader struct {
	io.Reader
	closer io.Closer
}

func (r *layerReader) Close() error {
	return r.closer.Close()
}

// progressReader wraps a reader and reports bytes read to a progress bar.
// count tracks bytes reported so a failed attempt can be rolled back.
type progressReader struct {
	reader   io.Reader
	progress *ui.ProgressBar
	count    atomic.Int64
}

func (r *progressReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	if n > 0 {
		r.count.Add(int64(n))
		r.progress.Add(int64(n))
	}
	return n, err
}
