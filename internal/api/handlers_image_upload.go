package api

import (
	"context"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"strings"

	"github.com/haloydev/haloy/internal/apitypes"
	"github.com/haloydev/haloy/internal/config"
	"github.com/haloydev/haloy/internal/docker"
)

// handleImageUpload handles uploading Docker image tar files
func (s *APIServer) handleImageUpload() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := s.ensureDiskSpaceOrPruneLayers(r.Context(), func() error {
			return s.ensureUploadDiskSpace(r.Context(), r.ContentLength)
		}); err != nil {
			writeImageHandlerError(w, "Failed disk space preflight", err)
			return
		}

		// Stream the multipart body directly to the temp file instead of letting
		// ParseMultipartForm spool a second copy to the OS temp dir first.
		reader, err := r.MultipartReader()
		if err != nil {
			http.Error(w, "Failed to parse multipart form", http.StatusBadRequest)
			return
		}

		var part *multipart.Part
		for {
			p, err := reader.NextPart()
			if err == io.EOF {
				http.Error(w, "Missing 'image' file in form data", http.StatusBadRequest)
				return
			}
			if err != nil {
				http.Error(w, "Failed to parse multipart form", http.StatusBadRequest)
				return
			}
			if p.FormName() == "image" {
				part = p
				break
			}
		}
		defer part.Close()

		// Validate file extension
		filename := part.FileName()
		if !strings.HasSuffix(filename, ".tar") {
			http.Error(w, "File must be a .tar archive", http.StatusBadRequest)
			return
		}

		// Create temporary file, we defer delete it
		tempDir, err := config.EnsureImageTempDir()
		if err != nil {
			http.Error(w, "Failed to prepare temporary directory", http.StatusInternalServerError)
			return
		}

		tempFile, err := os.CreateTemp(tempDir, config.UploadedImageTempGlob)
		if err != nil {
			http.Error(w, "Failed to create temporary file", http.StatusInternalServerError)
			return
		}
		defer func() {
			os.Remove(tempFile.Name())
		}()
		defer tempFile.Close()

		// Copy uploaded data to temp file
		_, err = io.Copy(tempFile, part)
		if err != nil {
			http.Error(w, "Failed to save uploaded file", http.StatusInternalServerError)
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

		if err := docker.LoadImageFromTar(ctx, cli, tempFile.Name()); err != nil {
			writeImageHandlerError(w, "Failed to load image", err)
			return
		}

		response := apitypes.ImageUploadResponse{
			Success: true,
			Message: fmt.Sprintf("Image loaded successfully from %s", filename),
		}

		if err := encodeJSON(w, http.StatusAccepted, response); err != nil {
			http.Error(w, "Failed to encode response", http.StatusInternalServerError)
			return
		}
	}
}
