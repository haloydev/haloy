package proxy

import (
	"bytes"
	"log"
	"log/slog"
	"strings"
	"testing"
)

func TestServerErrorWriter(t *testing.T) {
	for _, tc := range []struct {
		name, msg, level string
	}{
		{"fd exhaustion", "http: Accept error: accept tcp [::]:443: accept4: too many open files; retrying in 5ms", "ERROR"},
		{"handler panic", "http: panic serving 1.2.3.4:5: boom\ngoroutine 1", "ERROR"},
		{"scanner handshake", "http: TLS handshake error from 1.2.3.4:5: EOF", "DEBUG"},
		{"http2 preface", "http2: server: error reading preface from client 1.2.3.4:5: EOF", "DEBUG"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug}))
			log.New(&serverErrorWriter{logger: logger}, "", 0).Print(tc.msg)
			if got := out.String(); !strings.Contains(got, "level="+tc.level) || strings.Count(got, "\n") != 1 {
				t.Fatalf("want one %s line, got %q", tc.level, got)
			}
		})
	}
}
