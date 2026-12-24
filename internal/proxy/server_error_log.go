package proxy

import (
	"bytes"
	"log/slog"
)

// serverErrorWriter routes net/http's internal error log for the public HTTPS
// listener into slog. Scanners and dropped connections constantly trigger
// handshake and HTTP/2 preface errors, so those stay at debug level. The rest,
// such as accept failures from file descriptor exhaustion and handler panics,
// needs operator attention.
type serverErrorWriter struct {
	logger *slog.Logger
}

var noisyServerErrors = [][]byte{
	[]byte("http: TLS handshake error"),
	[]byte("http2: "),
}

func (w *serverErrorWriter) Write(b []byte) (int, error) {
	msg := bytes.TrimSpace(b)
	for _, prefix := range noisyServerErrors {
		if bytes.HasPrefix(msg, prefix) {
			w.logger.Debug("HTTPS connection error", "error", string(msg))
			return len(b), nil
		}
	}
	w.logger.Error("HTTPS server error", "error", string(msg))
	return len(b), nil
}
