package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const version = "1.0.0"

func usage() {
	fmt.Fprintf(os.Stderr, `Kilo Router %s - OpenAI-compatible router through local IP, proxies and Tor

Usage:
  kiloproxy [serve] [flags]     Start the router and web UI
  kiloproxy check [flags]       Standalone proxy checker (Go filter tool)
  kiloproxy version             Print version

Serve flags:
  -port string    listen port (default "3002", env PORT)
  -data string    state file (default "data/state.json", env DATA_DIR)

Check flags (see "kiloproxy check -h"):
  -f FILE   proxy list file (default stdin)
  -o FILE   write alive proxies to FILE (default stdout)
  -url URL  target URL to request through each proxy
  -c N      parallel checks (default 50)
  -timeout  timeout per proxy (default 10s)

Examples:
  kiloproxy -port 3002
  kiloproxy check -f proxies.txt -o alive.txt -c 100
`, version)
}

func envOr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func main() {
	args := os.Args[1:]
	if len(args) > 0 {
		switch args[0] {
		case "check":
			os.Exit(runCheckCLI(args[1:]))
		case "version", "-version", "--version":
			fmt.Println("kiloproxy", version)
			return
		case "help", "-h", "--help":
			usage()
			return
		case "serve":
			args = args[1:]
		}
	}

	fs := flag.NewFlagSet("kiloproxy", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	port := fs.String("port", envOr("PORT", "3002"), "listen port")
	dataDir := envOr("DATA_DIR", "data")
	dataFile := fs.String("data", filepath.Join(dataDir, "state.json"), "state file path")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			usage()
			return
		}
		os.Exit(2)
	}

	log.SetFlags(log.LstdFlags)
	pool, err := NewPool(*dataFile)
	if err != nil {
		log.Fatalf("init: %v", err)
	}
	defer pool.Close()

	srv := NewServer(pool)
	httpSrv := &http.Server{
		Addr:              ":" + *port,
		Handler:           srv.Routes(),
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	ln, err := net.Listen("tcp", httpSrv.Addr)
	if err != nil {
		log.Fatalf("listen on %s: %v", httpSrv.Addr, err)
	}
	base, _ := pool.upstreamSettings()
	log.Printf("Kilo Router %s listening on http://0.0.0.0:%s (web UI: http://localhost:%s)", version, *port, *port)
	log.Printf("Upstream: %s", base)
	pool.SaveNow()

	// Initial proxy check shortly after startup.
	go func() {
		time.Sleep(700 * time.Millisecond)
		pool.StartCheck()
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-stop
		log.Printf("Shutting down...")
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(ctx)
	}()

	if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("server error: %v", err)
	}
}
