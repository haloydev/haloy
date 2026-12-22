package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCloudflarePeerAndVisitor(t *testing.T) {
	const peer = "104.16.0.1:1234"
	for _, tt := range []struct {
		peer     string
		visitors []string
		want     string
	}{
		{peer, []string{"203.0.113.7"}, "203.0.113.7"},
		{"[2606:4700::1]:5678", []string{"2001:0db8:0::A"}, "2001:db8::a"},
		{"[::ffff:104.16.0.1]:1234", []string{"::ffff:203.0.113.7"}, "203.0.113.7"},
		{"104.15.255.255:1234", []string{"203.0.113.7"}, ""},
		{"[2606:4701::1]:5678", []string{"203.0.113.7"}, ""},
		{"bad-peer", []string{"203.0.113.7"}, ""},
		{peer, nil, ""},
		{peer, []string{""}, ""},
		{peer, []string{"203.0.113.7", "203.0.113.7"}, ""},
		{peer, []string{"203.0.113.7, 203.0.113.8"}, ""},
		{peer, []string{"203.0.113.7:443"}, ""},
		{peer, []string{"2001:db8::1%zone"}, ""},
	} {
		r := httptest.NewRequest(http.MethodGet, "https://app.example.com/", nil)
		r.RemoteAddr = tt.peer
		for _, v := range tt.visitors {
			r.Header.Add("CF-Connecting-IP", v)
		}
		if ok := validateCloudflareRequest(r); ok != (tt.want != "") || ok && r.Header.Get("CF-Connecting-IP") != tt.want {
			t.Errorf("peer %q visitor %q: accepted = %v, normalized = %q, want %q", tt.peer, tt.visitors, ok, r.Header.Get("CF-Connecting-IP"), tt.want)
		}
	}
}

func TestCloudflareForwarding(t *testing.T) {
	ca, client := testClientIdentity(t)
	const host = "app.example.com"
	spoofed := []string{
		"Forwarded", "X-Real-IP", "True-Client-IP", "CF-Connecting-IPv6", "CF-Pseudo-IPv4",
		"Client-IP", "X-Client-IP", "X-Cluster-Client-IP", "Fastly-Client-IP", "X-Original-Forwarded-For",
		"X_FORWARDED_FOR", "X_Forwarded_Host", "X_Forwarded_Proto", "X-Forwarded_Proto",
		"X_Real-IP", "CF_Connecting_IP", "X-Envoy-External-Address",
	}
	h := http.Header{}
	h.Set("CF-Connecting-IP", "2001:0db8::A")
	h.Set("X-Forwarded-For", "127.0.0.1, 104.16.0.1")
	h.Set("X-Forwarded-Host", "untrusted.example.com")
	h.Set("X-Forwarded-Proto", "http")
	for _, name := range spoofed {
		h.Set(name, "127.0.0.1")
	}

	server, update := testOriginProxy(t, func(w http.ResponseWriter, r *http.Request) {
		if values := r.Header.Values("X-Forwarded-For"); len(values) != 1 || values[0] != "2001:db8::a" {
			t.Errorf("X-Forwarded-For = %v, want single visitor IP", values)
		}
		if r.Header.Get("X-Forwarded-Host") != host || r.Header.Get("X-Forwarded-Proto") != "https" {
			t.Errorf("unexpected forwarding headers: %v", r.Header)
		}
		for _, name := range append(spoofed, "CF-Connecting-IP") {
			if r.Header.Values(name) != nil {
				t.Errorf("leaked %s", name)
			}
		}
		if isWebSocketUpgrade(r) {
			conn, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			io.WriteString(conn, upgradeResponse)
		}
	}, "[2606:4700::1]:1234")
	update(ca, "cloudflare")
	tr := originTransport(t, host, client)
	if resp := originRequest(t, server, tr, host, nil, 403); resp.Close {
		t.Fatal("missing visitor header should not close a verified connection")
	}
	originRequest(t, server, tr, host, h, 200)
	h.Set("Connection", "Upgrade")
	h.Set("Upgrade", "websocket")
	originRequest(t, server, tr, host, h, 101)
	h.Add("CF-Connecting-IP", "192.0.2.2")
	originRequest(t, server, tr, host, h, 403)

	direct, requireEdge := testOriginProxy(t, func(http.ResponseWriter, *http.Request) {
		t.Error("non-Cloudflare peer reached backend")
	}, "")
	requireEdge(ca, "cloudflare")
	h.Set("CF-Connecting-IP", "203.0.113.5")
	originRequest(t, direct, tr, host, h, 403)
}
