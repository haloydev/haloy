package proxy

import (
	"io"
	"net/http"
)

// stickyEOFBody keeps returning io.EOF once the request body has been fully
// read.
//
// For requests with a Content-Length, http.Transport reads once more after the
// last byte to detect excess data. If the backend is already responding by
// then, net/http has closed the inbound HTTP/1 body and that read fails with
// ErrBodyReadAfterClose instead of io.EOF. The transport treats this as a
// failed upload and closes the backend connection, truncating the response.
type stickyEOFBody struct {
	io.ReadCloser
	eof bool
}

func (b *stickyEOFBody) Read(p []byte) (int, error) {
	if b.eof {
		return 0, io.EOF
	}
	n, err := b.ReadCloser.Read(p)
	b.eof = err == io.EOF
	return n, err
}

// withStickyEOF returns r, or a shallow copy with a wrapped body if it has one.
// The caller's request is left untouched.
func withStickyEOF(r *http.Request) *http.Request {
	if r.Body == nil || r.Body == http.NoBody || r.ContentLength == 0 {
		return r
	}
	body := r.Body
	r = r.WithContext(r.Context())
	r.Body = &stickyEOFBody{ReadCloser: body}
	return r
}
