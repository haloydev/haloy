package api

import (
	"context"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"time"

	"github.com/haloydev/haloy/internal/apitypes"
	"github.com/haloydev/haloy/internal/docker"
)

func (s *APIServer) handleImageUpload() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := s.ensureDiskSpaceOrPruneLayers(r.Context(), func() error {
			return s.ensureUploadDiskSpace(r.Context(), r.ContentLength)
		}); err != nil {
			writeImageHandlerError(w, "Failed disk space preflight", err)
			return
		}

		// ParseMultipartForm would spool large uploads to disk.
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

		filename := part.FileName()
		if !strings.HasSuffix(filename, ".tar") {
			http.Error(w, "File must be a .tar archive", http.StatusBadRequest)
			return
		}

		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()

		cli, err := docker.NewClient(ctx)
		if err != nil {
			http.Error(w, "Failed to create Docker client", http.StatusInternalServerError)
			return
		}
		defer cli.Close()

		// The Docker timeout restarts as data arrives so large uploads get the full
		// load window after the last read. The proxy handles stalled client reads.
		timer := time.AfterFunc(imageLoadTimeout, cancel)
		defer timer.Stop()
		if err := docker.LoadImageFromTar(ctx, cli, imageUploadReader{part, timer}); err != nil {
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

// Closing the multipart part would drain even a rejected upload.
type imageUploadReader struct {
	part  *multipart.Part
	timer *time.Timer
}

func (r imageUploadReader) Read(p []byte) (int, error) {
	n, err := r.part.Read(p)
	if n > 0 || err == io.EOF {
		r.timer.Reset(imageLoadTimeout)
	}
	return n, err
}
