package main

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestHostAllowed(t *testing.T) {
	c := config{AllowHosts: []string{"dropbox.com", "127.0.0.1"}}
	for host, want := range map[string]bool{
		"dropbox.com": true, "www.dropbox.com": true, "DL.Dropbox.com.": true,
		"evildropbox.com": false, "dropbox.com.evil.net": false, "example.com": false,
	} {
		if got := c.hostAllowed(host); got != want {
			t.Errorf("hostAllowed(%q) = %v, want %v", host, got, want)
		}
	}
}

func TestHostAllowedAll(t *testing.T) {
	c := config{AllowHosts: []string{"*"}}
	if !c.hostAllowed("example.com") || !c.hostAllowed("a.b.c") {
		t.Fatal("* should allow every host")
	}
}

func TestPublicIP(t *testing.T) {
	for ip, want := range map[string]bool{
		"1.1.1.1": true, "162.125.1.1": true, "127.0.0.1": false, "10.1.2.3": false,
		"192.168.0.1": false, "169.254.169.254": false, "100.64.0.1": false, "::1": false, "fd00::1": false,
	} {
		if got := publicIP(net.ParseIP(ip)); got != want {
			t.Errorf("publicIP(%s) = %v, want %v", ip, got, want)
		}
	}
}

func newTestServer(t *testing.T, cfg config) *server {
	cfg.CacheDir = t.TempDir()
	if cfg.MaxFile == 0 {
		cfg.MaxFile = 1 << 20
	}
	cfg.MaxCache = 100 << 20
	cfg.TTL = time.Hour
	cfg.MaxIdle = time.Hour
	cfg.allowPrivate = true
	s := &server{cfg: cfg, cache: &cache{dir: cfg.CacheDir, inflight: map[string]*call{}},
		lim: &limiter{per: 100, slots: map[string][]time.Time{}}}
	s.up = newUpstreamClient(&s.cfg)
	return s
}

func get(s *server, method, raw string, hdr map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "/?url="+url.QueryEscape(raw), nil)
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

func TestCachesAllowedHost(t *testing.T) {
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) > 1 {
			w.WriteHeader(http.StatusTooManyRequests) // like Dropbox after a few days
			return
		}
		w.Header().Set("Content-Type", "image/png")
		io.WriteString(w, "PNGDATA")
	}))
	defer up.Close()
	s := newTestServer(t, config{AllowHosts: []string{"127.0.0.1"}})
	link := up.URL + "/s/abc/tex.png?dl=1"

	for i := 0; i < 3; i++ {
		w := get(s, http.MethodGet, link, nil)
		if w.Code != 200 || w.Body.String() != "PNGDATA" || w.Header().Get("Content-Type") != "image/png" {
			t.Fatalf("request %d: %d %q %q", i, w.Code, w.Body.String(), w.Header().Get("Content-Type"))
		}
		if w.Header().Get("Access-Control-Allow-Origin") != "*" {
			t.Fatal("missing CORS header")
		}
	}
	if hits.Load() != 1 {
		t.Fatalf("upstream hit %d times, want 1", hits.Load())
	}

	// HEAD and Range (pac.getContentLength / contentLengthFallback)
	if w := get(s, http.MethodHead, link, nil); w.Code != 200 || w.Header().Get("Content-Length") != "7" {
		t.Fatalf("HEAD: %d len=%q", w.Code, w.Header().Get("Content-Length"))
	}
	if w := get(s, http.MethodGet, link, map[string]string{"Range": "bytes=0-0"}); w.Code != 206 || w.Header().Get("Content-Range") != "bytes 0-0/7" {
		t.Fatalf("Range: %d %q", w.Code, w.Header().Get("Content-Range"))
	}

	// expired entry + upstream rate limited -> stale copy is served
	s.cfg.TTL = 0
	if w := get(s, http.MethodGet, link, nil); w.Code != 200 || w.Body.String() != "PNGDATA" {
		t.Fatalf("stale: %d %q", w.Code, w.Body.String())
	}
}

func TestRedirectsOtherHosts(t *testing.T) {
	s := newTestServer(t, config{AllowHosts: []string{"dropbox.com"}})
	w := get(s, http.MethodGet, "https://example.com/a.png", nil)
	if w.Code != http.StatusFound || w.Header().Get("Location") != "https://example.com/a.png" {
		t.Fatalf("got %d %q", w.Code, w.Header().Get("Location"))
	}
	for _, bad := range []string{"", "file:///etc/passwd", "ftp://x/y", "notaurl"} {
		if w := get(s, http.MethodGet, bad, nil); w.Code != http.StatusBadRequest {
			t.Errorf("%q: got %d, want 400", bad, w.Code)
		}
	}
}

func TestTooBigRedirects(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, strings.Repeat("x", 2000))
	}))
	defer up.Close()
	s := newTestServer(t, config{AllowHosts: []string{"127.0.0.1"}, MaxFile: 1000})
	w := get(s, http.MethodGet, up.URL+"/big.mdl", nil)
	if w.Code != http.StatusFound {
		t.Fatalf("got %d, want 302", w.Code)
	}
}

func TestBlocksPrivateUpstream(t *testing.T) {
	s := newTestServer(t, config{AllowHosts: []string{"127.0.0.1"}})
	s.cfg.allowPrivate = false
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "secret") }))
	defer up.Close()
	if w := get(s, http.MethodGet, up.URL+"/x", nil); w.Code != http.StatusBadGateway {
		t.Fatalf("got %d %q, want 502", w.Code, w.Body.String())
	}
}
