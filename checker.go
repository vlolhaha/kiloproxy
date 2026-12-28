package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

type checkResult struct {
	ID        string
	URL       string
	OK        bool
	LatencyMs int64
	Err       string
}

func buildProbeClient(rawURL string, timeout time.Duration) (*http.Client, *http.Transport, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, nil, err
	}
	tr := &http.Transport{
		DisableCompression:    true,
		ForceAttemptHTTP2:     false,
		TLSHandshakeTimeout:   timeout,
		ResponseHeaderTimeout: timeout,
		IdleConnTimeout:       5 * time.Second,
		MaxIdleConnsPerHost:   1,
	}
	dialer, err := newDialer(u, timeout)
	if err != nil {
		return nil, nil, err
	}
	if dialer != nil {
		tr.DialContext = dialer.DialContext
	} else {
		tr.Proxy = http.ProxyURL(u)
	}
	cl := &http.Client{
		Transport: tr,
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return cl, tr, nil
}

// probeProxy sends a GET request to target through the proxy. It returns the
// upstream HTTP status and latency. HTTP statuses below 500 (except 407) mean
// the proxy is alive: the request reached the upstream through it.
func probeProxy(parent context.Context, rawURL, target string, timeout time.Duration) (int, int64, error) {
	if _, err := NormalizeProxy(rawURL); err != nil {
		return 0, 0, err
	}
	cl, tr, err := buildProbeClient(rawURL, timeout)
	if err != nil {
		return 0, 0, err
	}
	defer tr.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return 0, 0, err
	}
	req.Header.Set("User-Agent", "kiloproxy-check/1.0")
	start := time.Now()
	resp, err := cl.Do(req)
	lat := time.Since(start).Milliseconds()
	if err != nil {
		return 0, lat, err
	}
	defer resp.Body.Close()
	_, _ = io.CopyN(io.Discard, resp.Body, 4096)
	if resp.StatusCode == http.StatusProxyAuthRequired {
		return resp.StatusCode, lat, errors.New("HTTP 407 proxy authentication required")
	}
	if resp.StatusCode >= 500 {
		return resp.StatusCode, lat, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return resp.StatusCode, lat, nil
}

// ---------- background / triggered checker for the server ----------

// StartCheck starts an asynchronous check of all proxies. It returns false if
// a check is already running or the pool has no proxies.
func (p *Pool) StartCheck() bool {
	p.mu.Lock()
	if p.checking || len(p.state.Proxies) == 0 {
		p.mu.Unlock()
		return false
	}
	p.checking = true
	p.checkTot = len(p.state.Proxies)
	p.checkDn = 0
	p.mu.Unlock()
	go p.runCheck()
	return true
}

type checkJob struct {
	id  string
	url string
}

func (p *Pool) runCheck() {
	p.mu.Lock()
	st := p.state.Settings
	jobs := make([]checkJob, 0, len(p.state.Proxies))
	for _, px := range p.state.Proxies {
		jobs = append(jobs, checkJob{id: px.ID, url: px.URL})
	}
	p.addLogLocked("info", fmt.Sprintf("Bắt đầu kiểm tra %d proxy...", len(jobs)))
	p.mu.Unlock()

	checkURL := st.CheckURL
	timeout := time.Duration(st.CheckTimeoutSec) * time.Second
	conc := st.CheckConcurrency
	if conc < 1 {
		conc = 1
	}
	removeAfter := st.RemoveAfter
	if removeAfter < 1 {
		removeAfter = 1
	}

	jobCh := make(chan checkJob)
	resCh := make(chan checkResult, conc)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var wg sync.WaitGroup
	for i := 0; i < conc; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobCh {
				status, lat, err := probeProxy(ctx, j.url, checkURL, timeout)
				res := checkResult{ID: j.id, URL: j.url, OK: err == nil, LatencyMs: lat}
				if err != nil {
					res.Err = err.Error()
				} else {
					res.Err = fmt.Sprintf("HTTP %d", status)
				}
				resCh <- res
			}
		}()
	}
	go func() {
		for _, j := range jobs {
			jobCh <- j
		}
		close(jobCh)
		wg.Wait()
		close(resCh)
	}()

	alive, dead, removed := 0, 0, 0
	now := time.Now()
	for res := range resCh {
		p.mu.Lock()
		p.checkDn++
		idx := p.proxyIndexLocked(res.ID)
		if idx < 0 {
			// Proxy was deleted while checking.
			p.mu.Unlock()
			continue
		}
		px := p.state.Proxies[idx]
		px.LastChecked = now
		if res.OK {
			px.Status = "alive"
			px.LatencyMs = res.LatencyMs
			px.LastAlive = now
			px.FailCount = 0
			alive++
		} else {
			dead++
			px.FailCount++
			px.Status = "dead"
			px.LatencyMs = 0
			if px.FailCount >= removeAfter {
				host := hostOf(px.URL)
				p.removeProxyLocked(px.ID)
				p.state.Stats.ProxiesRemoved++
				removed++
				p.addLogLocked("error", fmt.Sprintf("Xoá proxy chết %s (%s)", host, res.Err))
			} else {
				wasAlive := px.LastAlive.After(px.CreatedAt)
				if wasAlive {
					p.addLogLocked("warn", fmt.Sprintf("Proxy %s chết (%s), sẽ xoá nếu lỗi lần nữa", hostOf(px.URL), res.Err))
				}
			}
		}
		p.mu.Unlock()
	}

	p.mu.Lock()
	p.checking = false
	p.checkDn = p.checkTot
	p.lastChk = time.Now()
	p.state.Stats.ChecksRun++
	p.addLogLocked("info", fmt.Sprintf("Kiểm tra xong: %d sống, %d chết, đã xoá %d proxy chết", alive, dead, removed))
	p.saveLocked()
	p.dirty = false
	p.mu.Unlock()
}

// ---------- standalone check tool: kiloproxy check ----------

func runCheckCLI(args []string) int {
	fs := flag.NewFlagSet("check", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	filePath := fs.String("f", "", "file with proxy list (one per line); default is stdin")
	outPath := fs.String("o", "", "write alive proxies to this file (default stdout)")
	target := fs.String("url", defaultCheckURL, "URL requested through each proxy")
	conc := fs.Int("c", 50, "number of parallel checks")
	timeout := fs.Duration("timeout", 10*time.Second, "timeout per proxy")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 && *filePath == "" {
		*filePath = fs.Arg(0)
	}

	var reader io.Reader = os.Stdin
	if *filePath != "" {
		f, err := os.Open(*filePath)
		if err != nil {
			fmt.Fprintln(os.Stderr, "open input:", err)
			return 1
		}
		defer f.Close()
		reader = f
	}

	type item struct {
		raw string
		url string
	}
	var items []item
	seen := map[string]bool{}
	invalid := 0
	sc := bufio.NewScanner(reader)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		norm, err := NormalizeProxy(line)
		if err != nil {
			invalid++
			fmt.Fprintf(os.Stderr, "invalid proxy %q: %v\n", line, err)
			continue
		}
		if seen[norm] {
			continue
		}
		seen[norm] = true
		items = append(items, item{raw: line, url: norm})
	}
	if err := sc.Err(); err != nil {
		fmt.Fprintln(os.Stderr, "read input:", err)
		return 1
	}
	if len(items) == 0 {
		fmt.Fprintln(os.Stderr, "no valid proxy in input")
		return 1
	}
	if *conc < 1 {
		*conc = 1
	}

	ctx := context.Background()
	sem := make(chan struct{}, *conc)
	var wg sync.WaitGroup
	type cliResult struct {
		url string
		ok  bool
		lat int64
		err string
	}
	results := make([]cliResult, len(items))
	start := time.Now()
	for i, it := range items {
		wg.Add(1)
		go func(i int, raw string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			status, lat, err := probeProxy(ctx, raw, *target, *timeout)
			res := cliResult{url: items[i].url, ok: err == nil, lat: lat}
			if err != nil {
				res.err = err.Error()
			} else {
				res.err = fmt.Sprintf("HTTP %d", status)
			}
			results[i] = res
		}(i, it.url)
	}
	wg.Wait()

	alive := make([]string, 0, len(items))
	for _, r := range results {
		if r.ok {
			alive = append(alive, r.url)
		}
	}
	outText := ""
	if len(alive) > 0 {
		outText = strings.Join(alive, "\n") + "\n"
	}
	if *outPath != "" {
		if err := os.WriteFile(*outPath, []byte(outText), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, "write output:", err)
			return 1
		}
	} else {
		fmt.Print(outText)
	}
	fmt.Fprintf(os.Stderr, "Checked %d proxies in %s: %d alive, %d dead, %d invalid. Alive list written to %s\n",
		len(items), time.Since(start).Round(100*time.Millisecond), len(alive), len(items)-len(alive), invalid, func() string {
			if *outPath != "" {
				return *outPath
			}
			return "stdout"
		}())
	return 0
}
