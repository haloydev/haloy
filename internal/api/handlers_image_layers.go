package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/haloydev/haloy/internal/apitypes"
	"github.com/haloydev/haloy/internal/docker"
	"github.com/haloydev/haloy/internal/layerstore"
	"github.com/haloydev/haloy/internal/logging"
)

// handleLayerCheck checks which layers already exist on the server
func (s *APIServer) handleLayerCheck() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req apitypes.LayerCheckRequest
		if err := decodeJSON(http.MaxBytesReader(w, r.Body, maxJSONBodyBytes), &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		if len(req.Digests) == 0 {
			http.Error(w, "digests array cannot be empty", http.StatusBadRequest)
			return
		}

		for _, digest := range req.Digests {
			if err := layerstore.ValidateDigest(digest); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
		}

		store, err := layerstore.New(s.db)
		if err != nil {
			http.Error(w, "Failed to initialize layer store", http.StatusInternalServerError)
			return
		}

		missing, exists, err := store.HasLayers(req.Digests)
		if err != nil {
			http.Error(w, fmt.Sprintf("Failed to check layers: %v", err), http.StatusInternalServerError)
			return
		}

		resp := apitypes.LayerCheckResponse{
			Missing: missing,
			Exists:  exists,
		}

		if err := encodeJSON(w, http.StatusOK, resp); err != nil {
			http.Error(w, "Failed to encode response", http.StatusInternalServerError)
			return
		}
	}
}

// handleLayerUpload receives and stores a single layer blob
func (s *APIServer) handleLayerUpload() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		digest := r.Header.Get("X-Layer-Digest")
		if digest == "" {
			http.Error(w, "X-Layer-Digest header is required", http.StatusBadRequest)
			return
		}

		if err := layerstore.ValidateDigest(digest); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		if err := s.ensureDiskSpaceOrPruneLayers(r.Context(), func() error {
			return s.ensureLayerUploadDiskSpace(r.Context(), r.ContentLength)
		}); err != nil {
			writeImageHandlerError(w, "Failed disk space preflight", err)
			return
		}

		store, err := layerstore.New(s.db)
		if err != nil {
			http.Error(w, "Failed to initialize layer store", http.StatusInternalServerError)
			return
		}

		body := http.MaxBytesReader(w, r.Body, maxLayerUploadBytes)
		size, err := store.StoreLayer(digest, body)
		if err != nil {
			if errors.Is(err, layerstore.ErrDigestMismatch) {
				http.Error(w, err.Error(), http.StatusBadRequest)
			} else if maxBytesErr, ok := errors.AsType[*http.MaxBytesError](err); ok {
				http.Error(w, fmt.Sprintf("Layer exceeds maximum size of %d bytes", maxBytesErr.Limit), http.StatusRequestEntityTooLarge)
			} else {
				http.Error(w, fmt.Sprintf("Failed to store layer: %v", err), http.StatusInternalServerError)
			}
			return
		}

		resp := apitypes.LayerUploadResponse{
			Digest: digest,
			Size:   size,
		}

		if err := encodeJSON(w, http.StatusCreated, resp); err != nil {
			http.Error(w, "Failed to encode response", http.StatusInternalServerError)
			return
		}
	}
}

// handleImageAssemble reassembles layers into a loadable tar and loads it into Docker
func (s *APIServer) handleImageAssemble() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req apitypes.ImageAssembleRequest
		if err := decodeJSON(http.MaxBytesReader(w, r.Body, maxJSONBodyBytes), &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		if req.ImageRef == "" {
			http.Error(w, "imageRef is required", http.StatusBadRequest)
			return
		}

		if len(req.Manifest.Layers) == 0 {
			http.Error(w, "manifest.layers cannot be empty", http.StatusBadRequest)
			return
		}

		store, err := layerstore.New(s.db)
		if err != nil {
			http.Error(w, "Failed to initialize layer store", http.StatusInternalServerError)
			return
		}

		// The disk space check below may prune, and slow uploads can outlast the
		// time layers are protected after being checked or stored.
		if err := store.TouchImageLayers(req.Manifest.Layers); err != nil {
			logging.NewLogger(s.logLevel, s.logBroker).Warn("Failed to mark image layers as used", "error", err)
		}

		if err := s.ensureDiskSpaceOrPruneLayers(r.Context(), func() error {
			return s.ensureAssembleDiskSpace(r.Context(), req)
		}); err != nil {
			writeImageHandlerError(w, "Failed disk space preflight", err)
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), imageLoadTimeout)
		defer cancel()

		cli, err := docker.NewClient(ctx)
		if err != nil {
			http.Error(w, "Failed to create Docker client", http.StatusInternalServerError)
			return
		}
		defer cli.Close()

		reader, writer := io.Pipe()
		assembled := make(chan error, 1)
		go func() {
			err := store.WriteImageTar(writer, req)
			writer.CloseWithError(err)
			assembled <- err
		}()

		loadErr := docker.LoadImageFromTar(ctx, cli, reader)
		// Unblock assembly if Docker stopped reading, then report the original
		// failure from either end of the pipe.
		reader.Close()
		if err := <-assembled; err != nil && (loadErr == nil || !errors.Is(err, io.ErrClosedPipe)) {
			writeImageHandlerError(w, "Failed to assemble image", err)
			return
		}
		if loadErr != nil {
			writeImageHandlerError(w, "Failed to load image", loadErr)
			return
		}

		resp := apitypes.ImageAssembleResponse{
			Success: true,
			Message: fmt.Sprintf("Image %s assembled and loaded successfully", req.ImageRef),
		}

		if err := encodeJSON(w, http.StatusOK, resp); err != nil {
			http.Error(w, "Failed to encode response", http.StatusInternalServerError)
			return
		}
	}
}
