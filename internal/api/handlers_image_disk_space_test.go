package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/haloydev/haloy/internal/apitypes"
	"github.com/haloydev/haloy/internal/constants"
	"github.com/haloydev/haloy/internal/storage"
)

func TestHandleImageDiskSpaceCheck_ReturnsPreflightResult(t *testing.T) {
	s := newTestAPIServerForImages()
	s.imageDiskSpaceCheck = func(context.Context, apitypes.ImageDiskSpaceCheckRequest) (diskSpaceCheckResult, error) {
		return diskSpaceCheckResult{
			OK:             true,
			Path:           "/var/lib/docker",
			RequiredBytes:  1024,
			AvailableBytes: 2048,
		}, nil
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/images/disk-space-check", strings.NewReader(`{"uploadSizeBytes":512}`))
	rr := httptest.NewRecorder()

	s.handleImageDiskSpaceCheck().ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusOK)
	}
	if !strings.Contains(rr.Body.String(), `"ok":true`) {
		t.Fatalf("body = %q, want ok response", rr.Body.String())
	}
}

func TestHandleImageDiskSpaceCheck_RechecksAfterPruning(t *testing.T) {
	tests := []struct {
		name       string
		freed      uint64
		recheckErr error
		wantStatus int
		wantOK     bool
	}{
		{name: "enough freed", freed: 1000, wantStatus: http.StatusOK, wantOK: true},
		{name: "not enough freed", freed: 10, wantStatus: http.StatusOK},
		{name: "recheck fails", freed: 1000, recheckErr: errors.New("docker down"), wantStatus: http.StatusInternalServerError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestAPIServerForImages()
			available, checks := uint64(100), 0
			s.imageDiskSpaceCheck = func(context.Context, apitypes.ImageDiskSpaceCheckRequest) (diskSpaceCheckResult, error) {
				checks++
				if checks > 1 && tt.recheckErr != nil {
					return diskSpaceCheckResult{}, tt.recheckErr
				}
				return diskSpaceCheckResult{OK: available >= 500, RequiredBytes: 500, AvailableBytes: available}, nil
			}
			s.pruneLayers = func(context.Context, *storage.DB, *slog.Logger) (int, int64, error) {
				available += tt.freed
				return 1, int64(tt.freed), nil
			}

			rr := httptest.NewRecorder()
			s.handleImageDiskSpaceCheck().ServeHTTP(rr, httptest.NewRequest(
				http.MethodPost, "/v1/images/disk-space-check", strings.NewReader(`{"uploadSizeBytes":512}`)))

			if checks != 2 {
				t.Errorf("checks = %d, want 2", checks)
			}
			if rr.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d: %s", rr.Code, tt.wantStatus, rr.Body.String())
			}
			if tt.wantStatus != http.StatusOK {
				return
			}
			var resp apitypes.ImageDiskSpaceCheckResponse
			if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			if resp.OK != tt.wantOK || resp.AvailableBytes != 100+tt.freed {
				t.Errorf("response = %+v, want OK %v with %d available", resp, tt.wantOK, 100+tt.freed)
			}
		})
	}
}

func TestHandleImageDiskSpaceCheck_RejectsMixedModes(t *testing.T) {
	s := newTestAPIServerForImages()
	req := httptest.NewRequest(
		http.MethodPost,
		"/v1/images/disk-space-check",
		strings.NewReader(`{"uploadSizeBytes":512,"assembledImageSizeBytes":1024}`),
	)
	rr := httptest.NewRecorder()

	s.handleImageDiskSpaceCheck().ServeHTTP(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusBadRequest)
	}
}

func TestHandleVersion_ReportsImagePreflightCapability(t *testing.T) {
	s := newTestAPIServerForImages()
	req := httptest.NewRequest(http.MethodGet, "/v1/version", nil)
	rr := httptest.NewRecorder()

	s.handleVersion().ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusOK)
	}
	if !strings.Contains(rr.Body.String(), constants.CapabilityImagePreflight) {
		t.Fatalf("body = %q, want %q capability", rr.Body.String(), constants.CapabilityImagePreflight)
	}
}
