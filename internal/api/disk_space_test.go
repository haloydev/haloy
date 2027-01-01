package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/haloydev/haloy/internal/apitypes"
	"github.com/haloydev/haloy/internal/constants"
	"github.com/moby/moby/api/types/system"
	"github.com/moby/moby/client"
)

type fakeDiskSpaceProbe struct {
	infos map[string]filesystemInfo
}

func (f fakeDiskSpaceProbe) FilesystemInfo(path string) (filesystemInfo, error) {
	info, ok := f.infos[path]
	if !ok {
		return filesystemInfo{}, os.ErrNotExist
	}
	return info, nil
}

type fakeDockerInfoClient struct {
	rootDir string
}

func (f fakeDockerInfoClient) Info(context.Context, client.InfoOptions) (client.SystemInfoResult, error) {
	return client.SystemInfoResult{Info: system.Info{DockerRootDir: f.rootDir}}, nil
}

func (f fakeDockerInfoClient) Close() error {
	return nil
}

type fakeLayerStore struct {
	paths map[string]string
}

func (f fakeLayerStore) GetLayerPath(digest string) (string, error) {
	path, ok := f.paths[digest]
	if !ok {
		return "", os.ErrNotExist
	}
	return path, nil
}

func TestEnsureDiskSpaceForUpload_OnlyChecksDocker(t *testing.T) {
	dockerRoot := "/var/lib/docker"
	uploadSize := uint64(1024)
	requiredBytes := 2*uploadSize + constants.DefaultImageDiskReserve
	check := func(available uint64) error {
		return ensureDiskSpaceForUploadWithDocker(
			t.Context(),
			fakeDockerInfoClient{rootDir: dockerRoot},
			fakeDiskSpaceProbe{infos: map[string]filesystemInfo{
				dockerRoot: {Path: dockerRoot, AvailableBytes: available, DeviceID: 7},
			}},
			uploadSize,
		)
	}
	if err := check(requiredBytes); err != nil {
		t.Fatalf("expected room for a streamed upload: %v", err)
	}
	err := check(requiredBytes - 1)
	diskErr, ok := errors.AsType[*insufficientDiskSpaceError](err)
	if !ok || diskErr.Path != dockerRoot || diskErr.RequiredBytes != requiredBytes {
		t.Fatalf("err = %v, want insufficient space on %s for %d bytes", err, dockerRoot, requiredBytes)
	}
}

func TestLayeredUploadDiskSpace_MissingLayersAndDockerLoad(t *testing.T) {
	layerDir, err := layerStoragePath()
	if err != nil {
		t.Fatal(err)
	}
	const (
		dockerRoot = "/var/lib/docker"
		reserve    = constants.DefaultImageDiskReserve
		missing    = 1024
		image      = 4096
	)
	for _, tt := range []struct {
		name                  string
		layerDevice           uint64
		layerFree, dockerFree uint64
		wantPath              string
		wantRequired          uint64
	}{
		{"shared filesystem", 1, reserve + missing + 2*image, reserve + missing + 2*image, layerDir, reserve + missing + 2*image},
		{"limited cache", 2, reserve + missing, reserve + 2*image + 1, layerDir, reserve + missing},
		{"limited Docker", 2, reserve + missing + 1, reserve + 2*image, dockerRoot, reserve + 2*image},
	} {
		t.Run(tt.name, func(t *testing.T) {
			result, err := checkDiskSpaceForUploadWithDocker(t.Context(), fakeDockerInfoClient{rootDir: dockerRoot},
				fakeDiskSpaceProbe{infos: map[string]filesystemInfo{
					layerDir:   {Path: layerDir, AvailableBytes: tt.layerFree, DeviceID: tt.layerDevice},
					dockerRoot: {Path: dockerRoot, AvailableBytes: tt.dockerFree, DeviceID: 1},
				}}, missing, image)
			if err != nil || !result.OK || result.Path != tt.wantPath || result.RequiredBytes != tt.wantRequired {
				t.Fatalf("got %+v, %v, want %d bytes on %s", result, err, tt.wantRequired, tt.wantPath)
			}
		})
	}
}

func TestEstimateAssembledImageTarSize(t *testing.T) {
	tempDir := t.TempDir()
	layerOne := writeSizedFile(t, filepath.Join(tempDir, "layer-one.tar"), 10)
	layerTwo := writeSizedFile(t, filepath.Join(tempDir, "layer-two.tar"), 20)

	req := apitypes.ImageAssembleRequest{
		Config: []byte("config"),
		Manifest: apitypes.ImageManifestEntry{
			Config: "config.json",
			Layers: []string{
				"sha256:layerone/layer.tar",
				"sha256:layertwo/layer.tar",
			},
		},
	}

	size, err := estimateAssembledImageTarSize(fakeLayerStore{paths: map[string]string{
		"sha256:layerone": layerOne,
		"sha256:layertwo": layerTwo,
	}}, req)
	if err != nil {
		t.Fatalf("estimateAssembledImageTarSize error = %v", err)
	}

	manifestJSON, err := json.Marshal([]apitypes.ImageManifestEntry{req.Manifest})
	if err != nil {
		t.Fatalf("marshal manifest: %v", err)
	}

	want := uint64(len(req.Config) + len(manifestJSON) + 10 + 20)
	want += 2 * assembledLayerMetadataOverheadBytes
	if size != want {
		t.Fatalf("size = %d, want %d", size, want)
	}
}

func TestEnsureDiskSpaceForAssemble_UsesEstimatedTarSize(t *testing.T) {
	tempDir := t.TempDir()
	layerOne := writeSizedFile(t, filepath.Join(tempDir, "layer-one.tar"), 15)
	layerTwo := writeSizedFile(t, filepath.Join(tempDir, "layer-two.tar"), 25)

	req := apitypes.ImageAssembleRequest{
		Config: []byte("config"),
		Manifest: apitypes.ImageManifestEntry{
			Config: "config.json",
			Layers: []string{
				"sha256:layerone/layer.tar",
				"sha256:layertwo/layer.tar",
			},
		},
	}

	store := fakeLayerStore{paths: map[string]string{
		"sha256:layerone": layerOne,
		"sha256:layertwo": layerTwo,
	}}

	estimatedBytes, err := estimateAssembledImageTarSize(store, req)
	if err != nil {
		t.Fatalf("estimateAssembledImageTarSize error = %v", err)
	}

	dockerRoot := "/var/lib/docker"
	requiredBytes := 2*estimatedBytes + constants.DefaultImageDiskReserve
	err = ensureDiskSpaceForAssembleWithDocker(
		t.Context(),
		fakeDockerInfoClient{rootDir: dockerRoot},
		fakeDiskSpaceProbe{infos: map[string]filesystemInfo{
			dockerRoot: {Path: dockerRoot, AvailableBytes: requiredBytes - 1, DeviceID: 2},
		}},
		store,
		req,
	)
	diskErr, ok := errors.AsType[*insufficientDiskSpaceError](err)
	if !ok || diskErr.RequiredBytes != requiredBytes {
		t.Fatalf("err = %v, want insufficient space for %d bytes", err, requiredBytes)
	}
}

func TestWriteImageHandlerError_Uses507ForDiskSpace(t *testing.T) {
	rr := httptest.NewRecorder()

	writeImageHandlerError(rr, "Failed disk space preflight", &insufficientDiskSpaceError{
		Path:           "/tmp",
		RequiredBytes:  1024,
		AvailableBytes: 512,
	})

	if rr.Code != http.StatusInsufficientStorage {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusInsufficientStorage)
	}
	if !strings.Contains(rr.Body.String(), "insufficient disk space") {
		t.Fatalf("body = %q, want disk space error", rr.Body.String())
	}
}

func writeSizedFile(t *testing.T, path string, size int) string {
	t.Helper()

	data := bytes.Repeat([]byte("x"), size)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("write file %s: %v", path, err)
	}
	return path
}
