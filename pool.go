package main

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultUpstreamBase = "https://api.kilo.ai/api/gateway"
	defaultUpstreamKey  = "anonymous"
	defaultCheckURL     = "https://api.kilo.ai/api/gateway/models"
	maxLogEntries       = 150
)

type Settings struct {
	UpstreamBase     string `json:"upstreamBase"`
	UpstreamKey      string `json:"upstreamKey"`
	TorEnabled       bool   `json:"torEnabled"`
	TorAddr          string `json:"torAddr"`
	TorControl       string `json:"torControl"`
	TorPassword      string `json:"torPassword"`
	TorCookieFile    string `json:"torCookieFile"`
	LocalCooldownSec int    `json:"localCooldownSec"`
	ProxyCooldownSec int    `json:"proxyCooldownSec"`
	CheckIntervalSec int    `json:"checkIntervalSec"`
	CheckTimeoutSec  int    `json:"checkTimeoutSec"`
	CheckConcurrency int    `json:"checkConcurrency"`
	CheckURL         string `json:"checkURL"`
	RemoveAfter      int    `json:"removeAfter"`
	MaxAttempts      int    `json:"maxAttempts"`
	TorRetries       int    `json:"torRetries"`
	RequireAPIKey    bool   `json:"requireApiKey"`
}

func defaultSettings() Settings {
	return Settings{
		UpstreamBase:     defaultUpstreamBase,
		UpstreamKey:      defaultUpstreamKey,
		TorEnabled:       true,
		TorAddr:          "127.0.0.1:9050",
		TorControl:       "127.0.0.1:9051",
		TorPassword:      "",
		TorCookieFile:    "",
		LocalCooldownSec: 3600,
		ProxyCooldownSec: 90,
		CheckIntervalSec: 300,
		CheckTimeoutSec:  12,
		CheckConcurrency: 24,
		CheckURL:         defaultCheckURL,
		RemoveAfter:      2,
		MaxAttempts:      9,
		TorRetries:       3,
		RequireAPIKey:    true,
	}
}

// APIKey is a client key accepted by the router when RequireAPIKey is on.
type APIKey struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Key       string    `json:"key"`
	Disabled  bool      `json:"disabled"`
	CreatedAt time.Time `json:"createdAt"`
	LastUsed  time.Time `json:"lastUsed"`
	Uses      int64     `json:"uses"`
}

type Proxy struct {
	ID            string    `json:"id"`
	URL           string    `json:"url"`
	Status        string    `json:"status"` // unknown | alive | dead
	LatencyMs     int64     `json:"latencyMs"`
	LastChecked   time.Time `json:"lastChecked"`
	LastAlive     time.Time `json:"lastAlive"`
	FailCount     int       `json:"failCount"`
	CooldownUntil time.Time `json:"cooldownUntil"`
	Uses          int64     `json:"uses"`
	RateLimited   int64     `json:"rateLimited"`
	CreatedAt     time.Time `json:"createdAt"`
}

type Stats struct {
	Requests       int64 `json:"requests"`
	Success        int64 `json:"success"`
	Errors         int64 `json:"errors"`
	RateLimited    int64 `json:"rateLimited"`
	Retries        int64 `json:"retries"`
	LocalUsed      int64 `json:"localUsed"`
	ProxyUsed      int64 `json:"proxyUsed"`
	TorUsed        int64 `json:"torUsed"`
	Local429       int64 `json:"local429"`
	Proxy429       int64 `json:"proxy429"`
	Tor429         int64 `json:"tor429"`
	EgressSwitches int64 `json:"egressSwitches"`
	TorRotations   int64 `json:"torRotations"`
	ChecksRun      int64 `json:"checksRun"`
	ProxiesRemoved int64 `json:"proxiesRemoved"`
}

type TorState struct {
	LastRotate  time.Time `json:"lastRotate"`
	LastError   string    `json:"lastError"`
	LastSuccess bool      `json:"lastSuccess"`
}

type LogEntry struct {
	ID      int64     `json:"id"`
	Time    time.Time `json:"time"`
	Level   string    `json:"level"`
	Message string    `json:"message"`
}

type State struct {
	Settings          Settings   `json:"settings"`
	Proxies           []*Proxy   `json:"proxies"`
	APIKeys           []*APIKey  `json:"apiKeys"`
	NextKeyNum        int        `json:"nextKeyNum"`
	LocalBlockedUntil time.Time  `json:"localBlockedUntil"`
	LocalBlockedAt    time.Time  `json:"localBlockedAt"`
	Stats             Stats      `json:"stats"`
	Tor               TorState   `json:"tor"`
	Logs              []LogEntry `json:"logs"`
	NextProxyNum      int        `json:"nextProxyNum"`
	LogSeq            int64      `json:"logSeq"`
}

type egress struct {
	Kind    string // local | proxy | tor
	ProxyID string
	URL     string
	Label   string
}

func (e egress) Key() string {
	if e.Kind == "proxy" {
		return "proxy:" + e.ProxyID
	}
	return e.Kind
}

type Pool struct {
	mu       sync.Mutex
	state    State
	dataFile string
	rr       int
	dirty    bool
	checking bool
	checkTot int
	checkDn  int
	lastChk  time.Time
	closed   bool
	stopCh   chan struct{}
	wg       sync.WaitGroup

	clients *clientPool
	direct  *http.Client

	torMu        sync.Mutex
	torClient    *http.Client
	torTransport *http.Transport
	torCachedFor string

	inflight atomic.Int64
}

func NewPool(dataFile string) (*Pool, error) {
	p := &Pool{
		dataFile: dataFile,
		clients:  newClientPool(),
		direct:   newDirectClient(),
		stopCh:   make(chan struct{}),
	}
	p.state.Settings = defaultSettings()
	p.state.Proxies = []*Proxy{}
	p.state.APIKeys = []*APIKey{}
	p.state.Logs = []LogEntry{}

	if dataFile != "" {
		if raw, err := os.ReadFile(dataFile); err == nil {
			if err := json.Unmarshal(raw, &p.state); err != nil {
				return nil, fmt.Errorf("read state %s: %w", dataFile, err)
			}
			if p.state.Proxies == nil {
				p.state.Proxies = []*Proxy{}
			}
			if p.state.APIKeys == nil {
				p.state.APIKeys = []*APIKey{}
			}
		} else if !os.IsNotExist(err) {
			return nil, fmt.Errorf("read state %s: %w", dataFile, err)
		}
	}
	applyEnvOverrides(&p.state.Settings)
	if err := normalizeSettings(&p.state.Settings); err != nil {
		// Fall back to defaults if the saved settings are not usable.
		p.state.Settings = defaultSettings()
		applyEnvOverrides(&p.state.Settings)
	}

	p.wg.Add(1)
	go p.backgroundLoop()

	p.mu.Lock()
	p.addLogLocked("info", "Kilo Router đã khởi động")
	p.mu.Unlock()

	return p, nil
}

func applyEnvOverrides(s *Settings) {
	if v := strings.TrimSpace(os.Getenv("KILO_BASE")); v != "" {
		s.UpstreamBase = v
	}
	if v := strings.TrimSpace(os.Getenv("KILO_KEY")); v != "" {
		s.UpstreamKey = v
	}
	if v := strings.TrimSpace(os.Getenv("TOR_ADDR")); v != "" {
		s.TorAddr = v
	}
	if v := strings.TrimSpace(os.Getenv("TOR_CONTROL")); v != "" {
		s.TorControl = v
	}
	if v, ok := os.LookupEnv("TOR_PASSWORD"); ok && v != "" {
		s.TorPassword = v
	}
	if v := strings.TrimSpace(os.Getenv("TOR_COOKIE_FILE")); v != "" {
		s.TorCookieFile = v
	}
	if v := strings.TrimSpace(os.Getenv("CHECK_URL")); v != "" {
		s.CheckURL = v
	}
}

func normalizeSettings(s *Settings) error {
	s.UpstreamBase = tidyURL(s.UpstreamBase)
	if s.UpstreamBase == "" {
		s.UpstreamBase = defaultUpstreamBase
	}
	u, err := url.Parse(s.UpstreamBase)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("upstream base must be a valid http(s) URL")
	}
	s.UpstreamKey = strings.TrimSpace(s.UpstreamKey)
	if s.UpstreamKey == "" {
		s.UpstreamKey = defaultUpstreamKey
	}
	s.TorAddr = strings.TrimSpace(s.TorAddr)
	if s.TorAddr == "" {
		s.TorAddr = "127.0.0.1:9050"
	}
	if _, _, err := net.SplitHostPort(s.TorAddr); err != nil {
		return fmt.Errorf("Tor SOCKS address must be host:port")
	}
	s.TorControl = strings.TrimSpace(s.TorControl)
	if s.TorEnabled {
		if s.TorControl == "" {
			s.TorControl = "127.0.0.1:9051"
		}
		if _, _, err := net.SplitHostPort(s.TorControl); err != nil {
			return fmt.Errorf("Tor control address must be host:port")
		}
	}
	s.TorCookieFile = strings.TrimSpace(s.TorCookieFile)
	s.CheckURL = tidyURL(s.CheckURL)
	if s.CheckURL == "" {
		s.CheckURL = defaultCheckURL
	}
	cu, err := url.Parse(s.CheckURL)
	if err != nil || (cu.Scheme != "http" && cu.Scheme != "https") || cu.Host == "" {
		return fmt.Errorf("check URL must be a valid http(s) URL")
	}
	clamp := func(v *int, lo, hi int) {
		if *v < lo {
			*v = lo
		}
		if *v > hi {
			*v = hi
		}
	}
	if s.LocalCooldownSec < 0 {
		s.LocalCooldownSec = 0
	}
	if s.LocalCooldownSec > 7*24*3600 {
		s.LocalCooldownSec = 7 * 24 * 3600
	}
	clamp(&s.ProxyCooldownSec, 0, 24*3600)
	if s.CheckIntervalSec != 0 {
		clamp(&s.CheckIntervalSec, 10, 7*24*3600)
	}
	clamp(&s.CheckTimeoutSec, 1, 120)
	clamp(&s.CheckConcurrency, 1, 200)
	clamp(&s.RemoveAfter, 1, 20)
	clamp(&s.MaxAttempts, 1, 30)
	clamp(&s.TorRetries, 1, 10)
	return nil
}

func humanDuration(d time.Duration) string {
	if d < time.Second {
		return "0s"
	}
	d = d.Round(time.Second)
	if d%(24*time.Hour) == 0 {
		return fmt.Sprintf("%dd", int(d/(24*time.Hour)))
	}
	if d%time.Hour == 0 {
		return fmt.Sprintf("%dh", int(d/time.Hour))
	}
	if d%time.Minute == 0 {
		return fmt.Sprintf("%dm", int(d/time.Minute))
	}
	return d.String()
}

func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	if u.User != nil {
		return u.Host
	}
	return u.Host
}

func schemeOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Scheme
}

// ---------- persistence ----------

func (p *Pool) saveLocked() {
	if p.dataFile == "" {
		return
	}
	data, err := json.MarshalIndent(p.state, "", "  ")
	if err != nil {
		return
	}
	dir := filepath.Dir(p.dataFile)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			log.Printf("save state: %v", err)
			return
		}
	}
	tmp := p.dataFile + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		log.Printf("save state: %v", err)
		return
	}
	if err := os.Rename(tmp, p.dataFile); err != nil {
		log.Printf("save state: %v", err)
	}
}

func (p *Pool) markDirtyLocked() { p.dirty = true }

func (p *Pool) SaveNow() {
	p.mu.Lock()
	p.saveLocked()
	p.dirty = false
	p.mu.Unlock()
}

func (p *Pool) addLogLocked(level, msg string) {
	p.state.LogSeq++
	p.state.Logs = append(p.state.Logs, LogEntry{
		ID:      p.state.LogSeq,
		Time:    time.Now(),
		Level:   level,
		Message: msg,
	})
	if len(p.state.Logs) > maxLogEntries {
		p.state.Logs = append([]LogEntry(nil), p.state.Logs[len(p.state.Logs)-maxLogEntries:]...)
	}
	p.markDirtyLocked()
}

func (p *Pool) AddLog(level, msg string) {
	p.mu.Lock()
	p.addLogLocked(level, msg)
	p.mu.Unlock()
}

// Close stops the background loop and saves state.
func (p *Pool) Close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	close(p.stopCh)
	p.mu.Unlock()
	p.wg.Wait()
	p.SaveNow()
	p.clients.closeAllIdle()
	p.direct.CloseIdleConnections()
	p.closeTorIdle()
}

func (p *Pool) backgroundLoop() {
	defer p.wg.Done()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	lastPeriodic := time.Now()
	for {
		select {
		case <-p.stopCh:
			return
		case <-ticker.C:
		}
		now := time.Now()
		var interval, proxies int
		checking := false

		p.mu.Lock()
		// Local IP cooldown expiry.
		if !p.state.LocalBlockedUntil.IsZero() && !now.Before(p.state.LocalBlockedUntil) {
			p.state.LocalBlockedUntil = time.Time{}
			p.addLogLocked("info", "Local IP đã hết thời gian cooldown → ưu tiên local trở lại")
		}
		if p.dirty {
			p.saveLocked()
			p.dirty = false
		}
		interval = p.state.Settings.CheckIntervalSec
		proxies = len(p.state.Proxies)
		checking = p.checking
		p.mu.Unlock()

		if interval > 0 && proxies > 0 && !checking && time.Since(lastPeriodic) >= time.Duration(interval)*time.Second {
			if p.StartCheck() {
				lastPeriodic = now
			} else {
				lastPeriodic = now
			}
		}
	}
}

// ---------- proxy management ----------

func (p *Pool) AddProxies(lines []string) (added int, dup int, invalid []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	existing := make(map[string]bool, len(p.state.Proxies))
	for _, px := range p.state.Proxies {
		existing[px.URL] = true
	}
	seen := make(map[string]bool)
	now := time.Now()
	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		norm, err := NormalizeProxy(line)
		if err != nil {
			invalid = append(invalid, line+" ("+err.Error()+")")
			continue
		}
		if existing[norm] || seen[norm] {
			dup++
			continue
		}
		seen[norm] = true
		p.state.NextProxyNum++
		p.state.Proxies = append(p.state.Proxies, &Proxy{
			ID:        fmt.Sprintf("p%d", p.state.NextProxyNum),
			URL:       norm,
			Status:    "unknown",
			CreatedAt: now,
		})
		added++
	}
	if added > 0 {
		p.addLogLocked("info", fmt.Sprintf("Đã thêm %d proxy (%d trùng, %d lỗi)", added, dup, len(invalid)))
	}
	return
}

func (p *Pool) findProxyLocked(id string) *Proxy {
	for _, px := range p.state.Proxies {
		if px.ID == id {
			return px
		}
	}
	return nil
}

func (p *Pool) proxyIndexLocked(id string) int {
	for i, px := range p.state.Proxies {
		if px.ID == id {
			return i
		}
	}
	return -1
}

func (p *Pool) removeProxyLocked(id string) bool {
	idx := p.proxyIndexLocked(id)
	if idx < 0 {
		return false
	}
	u := p.state.Proxies[idx].URL
	p.state.Proxies = append(p.state.Proxies[:idx], p.state.Proxies[idx+1:]...)
	if p.rr >= len(p.state.Proxies) {
		p.rr = 0
	}
	p.clients.remove(id)
	p.markDirtyLocked()
	_ = u
	return true
}

func (p *Pool) DeleteProxy(id string) bool {
	p.mu.Lock()
	px := p.findProxyLocked(id)
	var host string
	if px != nil {
		host = hostOf(px.URL)
	}
	ok := p.removeProxyLocked(id)
	if ok {
		p.addLogLocked("info", "Đã xoá proxy "+host)
	}
	p.mu.Unlock()
	if ok {
		p.SaveNow()
	}
	return ok
}

func (p *Pool) ClearProxies() int {
	p.mu.Lock()
	n := len(p.state.Proxies)
	ids := make([]string, 0, n)
	for _, px := range p.state.Proxies {
		ids = append(ids, px.ID)
	}
	p.state.Proxies = []*Proxy{}
	p.rr = 0
	p.addLogLocked("info", fmt.Sprintf("Đã xoá tất cả %d proxy", n))
	p.mu.Unlock()
	for _, id := range ids {
		p.clients.remove(id)
	}
	p.SaveNow()
	return n
}

// PruneDead removes every proxy that is marked dead.
func (p *Pool) PruneDead() int {
	p.mu.Lock()
	kept := make([]*Proxy, 0, len(p.state.Proxies))
	removed := 0
	var removedIDs []string
	for _, px := range p.state.Proxies {
		if px.Status == "dead" {
			removed++
			removedIDs = append(removedIDs, px.ID)
			continue
		}
		kept = append(kept, px)
	}
	p.state.Proxies = kept
	if p.rr >= len(kept) {
		p.rr = 0
	}
	if removed > 0 {
		p.state.Stats.ProxiesRemoved += int64(removed)
		p.addLogLocked("info", fmt.Sprintf("Đã lọc và xoá %d proxy chết", removed))
	}
	p.mu.Unlock()
	for _, id := range removedIDs {
		p.clients.remove(id)
	}
	if removed > 0 {
		p.SaveNow()
	}
	return removed
}

// ---------- API keys ----------

func randomAPIKey() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "kr-" + hex.EncodeToString(b), nil
}

type APIKeyView struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Key       string    `json:"key"`
	Disabled  bool      `json:"disabled"`
	CreatedAt time.Time `json:"createdAt"`
	LastUsed  time.Time `json:"lastUsed"`
	Uses      int64     `json:"uses"`
}

// AddAPIKey creates a new client API key.
func (p *Pool) AddAPIKey(name string) (*APIKey, error) {
	name = strings.TrimSpace(name)
	if len(name) > 60 {
		name = name[:60]
	}
	key, err := randomAPIKey()
	if err != nil {
		return nil, fmt.Errorf("generate key: %w", err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.state.APIKeys) >= 50 {
		return nil, fmt.Errorf("too many API keys (max 50)")
	}
	p.state.NextKeyNum++
	if name == "" {
		name = fmt.Sprintf("Key %d", p.state.NextKeyNum)
	}
	k := &APIKey{
		ID:        fmt.Sprintf("k%d", p.state.NextKeyNum),
		Name:      name,
		Key:       key,
		CreatedAt: time.Now(),
	}
	p.state.APIKeys = append(p.state.APIKeys, k)
	p.addLogLocked("info", "Đã tạo API key: "+name)
	cp := *k
	return &cp, nil
}

func (p *Pool) findAPIKeyLocked(id string) *APIKey {
	for _, k := range p.state.APIKeys {
		if k.ID == id {
			return k
		}
	}
	return nil
}

func (p *Pool) DeleteAPIKey(id string) bool {
	p.mu.Lock()
	ok := false
	for i, k := range p.state.APIKeys {
		if k.ID == id {
			p.state.APIKeys = append(p.state.APIKeys[:i], p.state.APIKeys[i+1:]...)
			p.addLogLocked("info", "Đã xoá API key: "+k.Name)
			ok = true
			break
		}
	}
	p.mu.Unlock()
	if ok {
		p.SaveNow()
	}
	return ok
}

func (p *Pool) ToggleAPIKey(id string) (*APIKey, bool) {
	p.mu.Lock()
	k := p.findAPIKeyLocked(id)
	if k == nil {
		p.mu.Unlock()
		return nil, false
	}
	k.Disabled = !k.Disabled
	state := "bật"
	if k.Disabled {
		state = "tắt"
	}
	p.addLogLocked("info", fmt.Sprintf("Đã %s API key: %s", state, k.Name))
	cp := *k
	p.mu.Unlock()
	p.SaveNow()
	return &cp, true
}

// RequireAPIKey reports whether client requests must present a valid key.
func (p *Pool) RequireAPIKey() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.state.Settings.RequireAPIKey
}

// Authenticate checks a client token. It returns the key that matched, if any.
func (p *Pool) Authenticate(token string) bool {
	token = strings.TrimSpace(token)
	if token == "" {
		return false
	}
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.state.Settings.RequireAPIKey {
		return true
	}
	matched := -1
	for i, k := range p.state.APIKeys {
		if k.Disabled || len(k.Key) != len(token) {
			continue
		}
		if subtle.ConstantTimeCompare([]byte(k.Key), []byte(token)) == 1 {
			matched = i
		}
	}
	if matched < 0 {
		return false
	}
	k := p.state.APIKeys[matched]
	k.Uses++
	k.LastUsed = now
	p.dirty = true
	return true
}

// PatchSettings merges a partial settings object over the current settings.
func (p *Pool) PatchSettings(patch func(*Settings)) (Settings, error) {
	p.mu.Lock()
	next := p.state.Settings
	p.mu.Unlock()
	patch(&next)
	if err := normalizeSettings(&next); err != nil {
		return Settings{}, err
	}
	p.mu.Lock()
	p.state.Settings = next
	p.addLogLocked("info", "Đã cập nhật cài đặt")
	p.mu.Unlock()
	p.SaveNow()
	return next, nil
}

// ---------- egress selection & reporting ----------

func (p *Pool) pickEgress(tried map[string]bool, allowTor bool) (egress, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	localFree := !now.Before(p.state.LocalBlockedUntil)
	if localFree && !tried["local"] {
		p.state.Stats.LocalUsed++
		return egress{Kind: "local", Label: "local"}, true
	}
	n := len(p.state.Proxies)
	for i := 0; i < n; i++ {
		idx := (p.rr + i) % n
		px := p.state.Proxies[idx]
		if px.Status != "alive" || now.Before(px.CooldownUntil) {
			continue
		}
		key := "proxy:" + px.ID
		if tried[key] {
			continue
		}
		p.rr = (idx + 1) % n
		px.Uses++
		p.state.Stats.ProxyUsed++
		return egress{Kind: "proxy", ProxyID: px.ID, URL: px.URL, Label: "proxy " + hostOf(px.URL)}, true
	}
	if p.state.Settings.TorEnabled && allowTor && !tried["tor"] {
		p.state.Stats.TorUsed++
		return egress{Kind: "tor", Label: "tor"}, true
	}
	// Last resort: try local again even during cooldown.
	if !tried["local"] {
		p.state.Stats.LocalUsed++
		return egress{Kind: "local", Label: "local"}, true
	}
	return egress{}, false
}

func (p *Pool) report429(eg egress) {
	now := time.Now()
	if eg.Kind == "tor" {
		p.mu.Lock()
		p.state.Stats.RateLimited++
		p.state.Stats.Tor429++
		p.state.Stats.EgressSwitches++
		p.addLogLocked("warn", "Tor exit bị 429 → đổi Tor circuit")
		p.mu.Unlock()
		_ = p.rotateTor()
		p.closeTorIdle()
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.state.Stats.RateLimited++
	p.state.Stats.EgressSwitches++
	switch eg.Kind {
	case "local":
		p.state.Stats.Local429++
		cd := time.Duration(p.state.Settings.LocalCooldownSec) * time.Second
		wasBlocked := now.Before(p.state.LocalBlockedUntil)
		p.state.LocalBlockedAt = now
		p.state.LocalBlockedUntil = now.Add(cd)
		if !wasBlocked {
			p.addLogLocked("warn", fmt.Sprintf("Local IP bị 429 → chuyển sang proxy/Tor, thử lại local sau %s", humanDuration(cd)))
		}
	case "proxy":
		p.state.Stats.Proxy429++
		if px := p.findProxyLocked(eg.ProxyID); px != nil {
			cd := time.Duration(p.state.Settings.ProxyCooldownSec) * time.Second
			px.CooldownUntil = now.Add(cd)
			px.RateLimited++
			p.addLogLocked("warn", fmt.Sprintf("Proxy %s bị 429 → đổi sang egress khác (cooldown %s)", hostOf(px.URL), humanDuration(cd)))
		}
	}
}

func (p *Pool) reportTransportError(eg egress, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.state.Stats.Errors++
	switch eg.Kind {
	case "proxy":
		px := p.findProxyLocked(eg.ProxyID)
		if px == nil {
			return
		}
		px.FailCount++
		threshold := p.state.Settings.RemoveAfter
		if threshold < 1 {
			threshold = 1
		}
		if px.FailCount >= threshold {
			host := hostOf(px.URL)
			p.removeProxyLocked(px.ID)
			p.state.Stats.ProxiesRemoved++
			p.addLogLocked("error", fmt.Sprintf("Proxy %s lỗi kết nối (%v) → đã xoá proxy chết", host, err))
		} else {
			px.Status = "dead"
			p.addLogLocked("warn", fmt.Sprintf("Proxy %s lỗi kết nối (%v) → tạm bỏ, sẽ kiểm tra lại", hostOf(px.URL), err))
		}
	case "tor":
		p.addLogLocked("error", "Lỗi kết nối qua Tor: "+err.Error())
	case "local":
		p.addLogLocked("error", "Lỗi kết nối local: "+err.Error())
	}
}

func (p *Pool) reportSuccess(eg egress) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.state.Stats.Success++
	if eg.Kind == "proxy" {
		if px := p.findProxyLocked(eg.ProxyID); px != nil {
			px.FailCount = 0
			px.Status = "alive"
			px.LastAlive = time.Now()
		}
	}
}

func (p *Pool) beginRequest() {
	p.inflight.Add(1)
	p.mu.Lock()
	p.state.Stats.Requests++
	p.mu.Unlock()
}

func (p *Pool) endRequest() { p.inflight.Add(-1) }

// clientForEgress returns the HTTP client to use for one egress.
func (p *Pool) clientForEgress(eg egress) (*http.Client, error) {
	switch eg.Kind {
	case "local":
		return p.direct, nil
	case "proxy":
		return p.clients.clientForProxy(eg.ProxyID, eg.URL)
	case "tor":
		return p.getTorClient()
	}
	return nil, fmt.Errorf("unknown egress %q", eg.Kind)
}

func (p *Pool) getTorClient() (*http.Client, error) {
	p.mu.Lock()
	addr := p.state.Settings.TorAddr
	enabled := p.state.Settings.TorEnabled
	p.mu.Unlock()
	if !enabled {
		return nil, fmt.Errorf("Tor is disabled")
	}
	p.torMu.Lock()
	defer p.torMu.Unlock()
	if p.torClient != nil && p.torCachedFor == addr {
		return p.torClient, nil
	}
	cl, tr, err := torClient(addr)
	if err != nil {
		return nil, err
	}
	if p.torTransport != nil {
		p.torTransport.CloseIdleConnections()
	}
	p.torClient, p.torTransport, p.torCachedFor = cl, tr, addr
	return cl, nil
}

func (p *Pool) closeTorIdle() {
	p.torMu.Lock()
	if p.torTransport != nil {
		p.torTransport.CloseIdleConnections()
	}
	p.torMu.Unlock()
}

func (p *Pool) rotateTor() error {
	p.mu.Lock()
	st := p.state.Settings
	p.mu.Unlock()
	err := torNewNym(st.TorControl, st.TorPassword, st.TorCookieFile)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.state.Stats.TorRotations++
	if err != nil {
		p.state.Tor.LastError = err.Error()
		p.state.Tor.LastSuccess = false
		p.addLogLocked("error", "Đổi Tor circuit thất bại: "+err.Error())
		return err
	}
	p.state.Tor.LastRotate = time.Now()
	p.state.Tor.LastError = ""
	p.state.Tor.LastSuccess = true
	p.addLogLocked("info", "Đã đổi Tor circuit (SIGNAL NEWNYM)")
	return nil
}

// RotateTorNow is used by the admin API.
func (p *Pool) RotateTorNow() error {
	err := p.rotateTor()
	p.closeTorIdle()
	p.SaveNow()
	return err
}

func (p *Pool) ResetLocalCooldown() {
	p.mu.Lock()
	was := !p.state.LocalBlockedUntil.IsZero()
	p.state.LocalBlockedUntil = time.Time{}
	p.state.LocalBlockedAt = time.Time{}
	if was {
		p.addLogLocked("info", "Đã xoá cooldown local IP (thủ công)")
	}
	p.mu.Unlock()
	p.SaveNow()
}

func (p *Pool) torEnabled() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.state.Settings.TorEnabled
}

func (p *Pool) torRetries() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.state.Settings.TorRetries
}

func (p *Pool) maxAttempts() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := p.state.Settings.MaxAttempts
	if n < 1 {
		n = 1
	}
	return n
}

func (p *Pool) upstreamTarget(requestURI string) string {
	p.mu.Lock()
	base := p.state.Settings.UpstreamBase
	p.mu.Unlock()
	if !strings.HasPrefix(requestURI, "/") {
		requestURI = "/" + requestURI
	}
	return tidyURL(base) + requestURI
}

func (p *Pool) upstreamKey() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.state.Settings.UpstreamKey
}

// ---------- snapshot for the web UI ----------

type ProxyView struct {
	ID          string    `json:"id"`
	URL         string    `json:"url"`
	Host        string    `json:"host"`
	Scheme      string    `json:"scheme"`
	Status      string    `json:"status"`
	LatencyMs   int64     `json:"latencyMs"`
	LastChecked time.Time `json:"lastChecked"`
	LastAlive   time.Time `json:"lastAlive"`
	FailCount   int       `json:"failCount"`
	CooldownSec int       `json:"cooldownSec"`
	Uses        int64     `json:"uses"`
	RateLimited int64     `json:"rateLimited"`
	CreatedAt   time.Time `json:"createdAt"`
}

type LocalView struct {
	Blocked      bool      `json:"blocked"`
	BlockedUntil time.Time `json:"blockedUntil"`
	BlockedAt    time.Time `json:"blockedAt"`
	RemainingSec int       `json:"remainingSec"`
	CooldownSec  int       `json:"cooldownSec"`
}

type TorView struct {
	Enabled     bool      `json:"enabled"`
	Addr        string    `json:"addr"`
	Control     string    `json:"control"`
	LastRotate  time.Time `json:"lastRotate"`
	LastError   string    `json:"lastError"`
	LastSuccess bool      `json:"lastSuccess"`
}

type StatsView struct {
	Stats
	InFlight int64 `json:"inFlight"`
}

type StateView struct {
	Settings   Settings     `json:"settings"`
	Proxies    []ProxyView  `json:"proxies"`
	APIKeys    []APIKeyView `json:"apiKeys"`
	Local      LocalView    `json:"local"`
	Tor        TorView      `json:"tor"`
	Stats      StatsView    `json:"stats"`
	Logs       []LogEntry   `json:"logs"`
	Checking   bool         `json:"checking"`
	CheckTotal int          `json:"checkTotal"`
	CheckDone  int          `json:"checkDone"`
	LastCheck  time.Time    `json:"lastCheck"`
	ServerTime time.Time    `json:"serverTime"`
}

func (p *Pool) Snapshot() StateView {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	v := StateView{
		Settings:   p.state.Settings,
		Proxies:    make([]ProxyView, 0, len(p.state.Proxies)),
		APIKeys:    make([]APIKeyView, 0, len(p.state.APIKeys)),
		Checking:   p.checking,
		CheckTotal: p.checkTot,
		CheckDone:  p.checkDn,
		LastCheck:  p.lastChk,
		ServerTime: now,
	}
	for _, px := range p.state.Proxies {
		cd := 0
		if now.Before(px.CooldownUntil) {
			cd = int(px.CooldownUntil.Sub(now).Seconds() + 0.999)
		}
		v.Proxies = append(v.Proxies, ProxyView{
			ID:          px.ID,
			URL:         px.URL,
			Host:        hostOf(px.URL),
			Scheme:      schemeOf(px.URL),
			Status:      px.Status,
			LatencyMs:   px.LatencyMs,
			LastChecked: px.LastChecked,
			LastAlive:   px.LastAlive,
			FailCount:   px.FailCount,
			CooldownSec: cd,
			Uses:        px.Uses,
			RateLimited: px.RateLimited,
			CreatedAt:   px.CreatedAt,
		})
	}
	for _, k := range p.state.APIKeys {
		v.APIKeys = append(v.APIKeys, APIKeyView{
			ID:        k.ID,
			Name:      k.Name,
			Key:       k.Key,
			Disabled:  k.Disabled,
			CreatedAt: k.CreatedAt,
			LastUsed:  k.LastUsed,
			Uses:      k.Uses,
		})
	}
	rem := 0
	if now.Before(p.state.LocalBlockedUntil) {
		rem = int(p.state.LocalBlockedUntil.Sub(now).Seconds() + 0.999)
	}
	v.Local = LocalView{
		Blocked:      now.Before(p.state.LocalBlockedUntil),
		BlockedUntil: p.state.LocalBlockedUntil,
		BlockedAt:    p.state.LocalBlockedAt,
		RemainingSec: rem,
		CooldownSec:  p.state.Settings.LocalCooldownSec,
	}
	v.Tor = TorView{
		Enabled:     p.state.Settings.TorEnabled,
		Addr:        p.state.Settings.TorAddr,
		Control:     p.state.Settings.TorControl,
		LastRotate:  p.state.Tor.LastRotate,
		LastError:   p.state.Tor.LastError,
		LastSuccess: p.state.Tor.LastSuccess,
	}
	v.Stats = StatsView{Stats: p.state.Stats, InFlight: p.inflight.Load()}
	v.Logs = make([]LogEntry, 0, len(p.state.Logs))
	for i := len(p.state.Logs) - 1; i >= 0; i-- {
		v.Logs = append(v.Logs, p.state.Logs[i])
	}
	return v
}

func (p *Pool) upstreamSettings() (base, key string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.state.Settings.UpstreamBase, p.state.Settings.UpstreamKey
}
