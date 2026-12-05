// kp-pac-proxy: caching proxy for PAC3 web content (textures, models, sounds).
//
// PAC3 players paste links from Dropbox, Google Drive, Discord and similar hosts. Every player that
// sees the outfit downloads the file on its own, so popular links get rate limited after a few days.
// This proxy downloads each file once, keeps it on disk and serves it to everyone.
//
//	GET|HEAD /?url=<escaped url>
//
// Hosts from the allow list are cached. Every other url gets a 302 to the original address, so PAC
// keeps working the way it did without the proxy.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type config struct {
	Listen     string
	CacheDir   string
	MaxFile    int64
	MaxCache   int64
	TTL        time.Duration
	MaxIdle    time.Duration
	AllowHosts []string
	UserAgent  string
	FetchRate  int // new upstream fetches per minute per client ip

	allowPrivate bool // tests only
}

func envStr(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

func envInt(k string, def int64) int64 {
	if v := os.Getenv(k); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n
		}
		log.Printf("bad %s=%q, using %d", k, v, def)
	}
	return def
}

func envDur(k string, def time.Duration) time.Duration {
	if v := os.Getenv(k); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
		log.Printf("bad %s=%q, using %s", k, v, def)
	}
	return def
}

const defaultHosts = "dropbox.com,dropboxusercontent.com,drive.google.com,docs.google.com,drive.usercontent.google.com," +
	"googleusercontent.com,onedrive.live.com,1drv.ms,cdn.discordapp.com,media.discordapp.net," +
	"raw.githubusercontent.com,github.com,objects.githubusercontent.com,gitlab.com,imgur.com," +
	"catbox.moe,pastebin.com,steamusercontent.com,steamuserimages-a.akamaihd.net"

func loadConfig() config {
	var hosts []string
	for _, h := range strings.Split(envStr("ALLOW_HOSTS", defaultHosts), ",") {
		if h = strings.ToLower(strings.TrimSpace(h)); h != "" {
			hosts = append(hosts, h)
		}
	}
	return config{
		Listen:     envStr("LISTEN", "127.0.0.1:8736"),
		CacheDir:   envStr("CACHE_DIR", "./cache"),
		MaxFile:    envInt("MAX_FILE_MB", 50) << 20,
		MaxCache:   envInt("MAX_CACHE_MB", 10240) << 20,
		TTL:        envDur("TTL", 7*24*time.Hour),
		MaxIdle:    envDur("MAX_IDLE", 30*24*time.Hour),
		AllowHosts: hosts,
		UserAgent:  envStr("USER_AGENT", "kp-pac-proxy/1.0"),
		FetchRate:  int(envInt("FETCH_RATE", 30)),
	}
}

// hostAllowed matches the host itself or any subdomain of an allow list entry.
func (c *config) hostAllowed(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	for _, h := range c.AllowHosts {
		if host == h || strings.HasSuffix(host, "."+h) {
			return true
		}
	}
	return false
}

// ---- SSRF guard: upstream connections only to public addresses (also after redirects) ----

func publicIP(ip net.IP) bool {
	return !(ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsInterfaceLocalMulticast() ||
		(ip.To4() != nil && ip.To4()[0] == 100 && ip.To4()[1]&0xc0 == 64)) // 100.64.0.0/10
}

func newUpstreamClient(cfg *config) *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	tr := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := net.DefaultResolver.LookupIP(ctx, "ip", host)
			if err != nil {
				return nil, err
			}
			for _, ip := range ips {
				if publicIP(ip) || cfg.allowPrivate {
					return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
				}
			}
			return nil, fmt.Errorf("blocked non-public address for %s", host)
		},
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		MaxIdleConnsPerHost:   4,
	}
	return &http.Client{
		Transport: tr,
		Timeout:   5 * time.Minute,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("too many redirects")
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return errors.New("bad redirect scheme")
			}
			return nil
		},
	}
}

// ---- cache ----

type meta struct {
	URL         string    `json:"url"`
	ContentType string    `json:"content_type"`
	Fetched     time.Time `json:"fetched"`
	Size        int64     `json:"size"`
}

type cache struct {
	dir string
	mu  sync.Mutex
	// in-flight fetches, so many players asking for the same new file cause one download
	inflight map[string]*call
}

type call struct {
	done chan struct{}
	err  error
	code int
}

func keyFor(u string) string {
	sum := sha256.Sum256([]byte(u))
	return hex.EncodeToString(sum[:])
}

func (c *cache) paths(key string) (data, metaPath string) {
	d := filepath.Join(c.dir, key[:2])
	return filepath.Join(d, key), filepath.Join(d, key+".json")
}

func (c *cache) readMeta(key string) (*meta, error) {
	_, mp := c.paths(key)
	b, err := os.ReadFile(mp)
	if err != nil {
		return nil, err
	}
	var m meta
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

type tooBigError struct{}

func (tooBigError) Error() string { return "file too big" }

type upstreamError struct{ code int }

func (e upstreamError) Error() string { return fmt.Sprintf("upstream returned %d", e.code) }

func (c *cache) fetch(ctx context.Context, cl *http.Client, cfg *config, key, raw string) error {
	c.mu.Lock()
	if other, ok := c.inflight[key]; ok {
		c.mu.Unlock()
		select {
		case <-other.done:
			return other.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	cur := &call{done: make(chan struct{})}
	c.inflight[key] = cur
	c.mu.Unlock()

	// detached from the request context: one impatient client must not cancel the download for others
	cur.err = c.download(context.Background(), cl, cfg, key, raw)
	close(cur.done)

	c.mu.Lock()
	delete(c.inflight, key)
	c.mu.Unlock()
	return cur.err
}

func (c *cache) download(ctx context.Context, cl *http.Client, cfg *config, key, raw string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", cfg.UserAgent)
	resp, err := cl.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return upstreamError{resp.StatusCode}
	}
	if resp.ContentLength > cfg.MaxFile {
		return tooBigError{}
	}

	dataPath, metaPath := c.paths(key)
	if err := os.MkdirAll(filepath.Dir(dataPath), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dataPath), key+".tmp*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	n, err := io.Copy(tmp, io.LimitReader(resp.Body, cfg.MaxFile+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if n > cfg.MaxFile {
		return tooBigError{}
	}

	m := meta{URL: raw, ContentType: resp.Header.Get("Content-Type"), Fetched: time.Now(), Size: n}
	mb, _ := json.Marshal(m)
	if err := os.WriteFile(metaPath+".tmp", mb, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), dataPath); err != nil {
		return err
	}
	return os.Rename(metaPath+".tmp", metaPath)
}

// evict removes entries idle longer than MaxIdle, then the least recently used ones until the cache
// is below 90% of MaxCache. Last use is the data file's mtime (touched on every hit).
func (c *cache) evict(cfg *config) {
	type ent struct {
		path string
		size int64
		used time.Time
	}
	var ents []ent
	var total int64
	_ = filepath.WalkDir(c.dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		name := d.Name()
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if strings.Contains(name, ".tmp") {
			if time.Since(info.ModTime()) > time.Hour {
				os.Remove(p)
			}
			return nil
		}
		if strings.HasSuffix(name, ".json") {
			return nil
		}
		ents = append(ents, ent{p, info.Size(), info.ModTime()})
		total += info.Size()
		return nil
	})
	sort.Slice(ents, func(i, j int) bool { return ents[i].used.Before(ents[j].used) })
	limit := cfg.MaxCache / 10 * 9
	over := total > cfg.MaxCache
	removed := 0
	for _, e := range ents { // oldest first
		if time.Since(e.used) < cfg.MaxIdle && !(over && total > limit) {
			break
		}
		os.Remove(e.path)
		os.Remove(e.path + ".json")
		total -= e.size
		removed++
	}
	if removed > 0 {
		log.Printf("evict: removed %d entries, cache now %d MB", removed, total>>20)
	}
}

// ---- rate limit for new upstream fetches (cache hits are never limited) ----

type limiter struct {
	mu    sync.Mutex
	per   int
	slots map[string][]time.Time
}

func (l *limiter) allow(ip string) bool {
	if l.per <= 0 {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	ts := l.slots[ip][:0]
	for _, t := range l.slots[ip] {
		if now.Sub(t) < time.Minute {
			ts = append(ts, t)
		}
	}
	if len(ts) >= l.per {
		l.slots[ip] = ts
		return false
	}
	l.slots[ip] = append(ts, now)
	return true
}

func (l *limiter) cleanup() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for ip, ts := range l.slots {
		if len(ts) == 0 || time.Since(ts[len(ts)-1]) > time.Minute {
			delete(l.slots, ip)
		}
	}
}

func clientIP(r *http.Request) string {
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		if xr := r.Header.Get("X-Real-IP"); xr != "" {
			return xr
		}
	}
	return host
}

// ---- http ----

type server struct {
	cfg   config
	cache *cache
	up    *http.Client
	lim   *limiter
}

func (s *server) serveCached(w http.ResponseWriter, r *http.Request, key string, m *meta) bool {
	dataPath, _ := s.cache.paths(key)
	f, err := os.Open(dataPath)
	if err != nil {
		return false
	}
	defer f.Close()
	now := time.Now()
	_ = os.Chtimes(dataPath, now, now) // last use, for eviction
	if m.ContentType != "" {
		w.Header().Set("Content-Type", m.ContentType)
	}
	w.Header().Set("ETag", fmt.Sprintf("%q", key[:16]+"-"+strconv.FormatInt(m.Fetched.Unix(), 36)))
	w.Header().Set("Cache-Control", "public, max-age=3600")
	http.ServeContent(w, r, "", m.Fetched, f)
	return true
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*") // pac webaudio fetches from a CEF page (XHR)
	switch {
	case r.URL.Path == "/healthz":
		io.WriteString(w, "ok\n")
		return
	case r.Method == http.MethodOptions:
		w.Header().Set("Access-Control-Allow-Methods", "GET, HEAD")
		w.Header().Set("Access-Control-Allow-Headers", "Range")
		w.WriteHeader(http.StatusNoContent)
		return
	case r.Method != http.MethodGet && r.Method != http.MethodHead:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	raw := r.URL.Query().Get("url")
	u, err := url.Parse(raw)
	if raw == "" || err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		http.Error(w, "missing or bad url parameter", http.StatusBadRequest)
		return
	}
	if !s.cfg.hostAllowed(u.Hostname()) {
		http.Redirect(w, r, raw, http.StatusFound)
		return
	}

	key := keyFor(raw)
	m, _ := s.cache.readMeta(key)
	fresh := m != nil && time.Since(m.Fetched) < s.cfg.TTL
	if fresh && s.serveCached(w, r, key, m) {
		return
	}

	if !s.lim.allow(clientIP(r)) {
		if m != nil && s.serveCached(w, r, key, m) {
			return
		}
		http.Error(w, "too many new downloads, try again in a minute", http.StatusTooManyRequests)
		return
	}

	err = s.cache.fetch(r.Context(), s.up, &s.cfg, key, raw)
	if err == nil {
		if m, _ = s.cache.readMeta(key); m != nil && s.serveCached(w, r, key, m) {
			log.Printf("fetched %s (%d KB)", u.Host, m.Size>>10)
			return
		}
		err = errors.New("cache read failed")
	}

	// upstream failed: an old copy is better than nothing (this is the whole point for rate limited links)
	if m != nil && s.serveCached(w, r, key, m) {
		log.Printf("stale %s: %v", u.Host, err)
		return
	}
	var tb tooBigError
	var ue upstreamError
	switch {
	case errors.As(err, &tb):
		http.Redirect(w, r, raw, http.StatusFound) // too big to cache: let the client decide
	case errors.As(err, &ue):
		log.Printf("upstream %s: %v", u.Host, err)
		http.Error(w, err.Error(), ue.code)
	default:
		log.Printf("fetch %s: %v", u.Host, err)
		http.Error(w, "upstream fetch failed", http.StatusBadGateway)
	}
}

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("kp-pac-proxy: ")
	cfg := loadConfig()
	if err := os.MkdirAll(cfg.CacheDir, 0o755); err != nil {
		log.Fatal(err)
	}

	s := &server{
		cfg:   cfg,
		cache: &cache{dir: cfg.CacheDir, inflight: map[string]*call{}},
		lim:   &limiter{per: cfg.FetchRate, slots: map[string][]time.Time{}},
	}
	s.up = newUpstreamClient(&s.cfg)

	go func() {
		for {
			s.cache.evict(&s.cfg)
			s.lim.cleanup()
			time.Sleep(10 * time.Minute)
		}
	}()

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           s,
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      10 * time.Minute,
	}
	go func() {
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
		<-ch
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		srv.Shutdown(ctx)
	}()

	log.Printf("listening on %s, cache %s (%d MB max, %d MB per file, ttl %s), %d allowed hosts",
		cfg.Listen, cfg.CacheDir, cfg.MaxCache>>20, cfg.MaxFile>>20, cfg.TTL, len(cfg.AllowHosts))
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}
