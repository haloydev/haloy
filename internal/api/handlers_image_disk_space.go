package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/haloydev/haloy/internal/apitypes"
)

func (s *APIServer) handleImageDiskSpaceCheck() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req apitypes.ImageDiskSpaceCheckRequest
		if err := decodeJSON(r.Body, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		fullUploadMode := req.UploadSizeBytes > 0
		layeredMode := req.AssembledImageSizeBytes > 0

		if fullUploadMode == layeredMode {
			http.Error(w, "exactly one of uploadSizeBytes or assembledImageSizeBytes is required", http.StatusBadRequest)
			return
		}

		if fullUploadMode && req.LayerUploadBytes > 0 {
			http.Error(w, "layerUploadBytes is only valid with assembledImageSizeBytes", http.StatusBadRequest)
			return
		}

		// Runs again after pruning, so it must measure the disk on every call.
		var result diskSpaceCheckResult
		err := s.ensureDiskSpaceOrPruneLayers(r.Context(), func() error {
			var err error
			result, err = s.checkImageDiskSpace(r.Context(), req)
			if err != nil {
				return err
			}
			return result.Err()
		})
		// Insufficient space is reported in the response body, not as an error.
		if _, insufficient := errors.AsType[*insufficientDiskSpaceError](err); err != nil && !insufficient {
			writeImageHandlerError(w, "Failed disk space preflight", err)
			return
		}

		resp := apitypes.ImageDiskSpaceCheckResponse{
			OK:             result.OK,
			Path:           result.Path,
			RequiredBytes:  result.RequiredBytes,
			AvailableBytes: result.AvailableBytes,
		}

		if err := encodeJSON(w, http.StatusOK, resp); err != nil {
			http.Error(w, "Failed to encode response", http.StatusInternalServerError)
			return
		}
	}
}

func (s *APIServer) checkImageDiskSpace(ctx context.Context, req apitypes.ImageDiskSpaceCheckRequest) (diskSpaceCheckResult, error) {
	if s.imageDiskSpaceCheck != nil {
		return s.imageDiskSpaceCheck(ctx, req)
	}
	if req.UploadSizeBytes > 0 {
		return checkDiskSpaceForUpload(ctx, osDiskSpaceProbe{}, req.UploadSizeBytes)
	}
	return checkDiskSpaceForLayeredUpload(ctx, osDiskSpaceProbe{}, req.LayerUploadBytes, req.AssembledImageSizeBytes)
}
