// Command lsp-draft exposes a small HTTP sidecar that turns gopls completion
// results into append-only speculative drafts for llama.cpp's LSP speculative
// decoding path.
//
// It keeps one persistent gopls process alive, mirrors the committed source
// into it as an in-memory overlay (no file on disk is ever modified), asks for
// a completion at the end of the document, and returns only text that can be
// appended to the committed source unchanged.
package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"
)

func main() {
	root := flag.String("root", "", "workspace root directory used as the gopls view")
	file := flag.String("file", "", "Go source path relative to -root; the committed source is mirrored there as an in-memory overlay")
	port := flag.Int("port", 8765, "HTTP port to bind on 127.0.0.1")
	trigger := flag.String("trigger", "identifier", "completion trigger mode: selector (only after '.') or identifier (identifier prefixes and selectors)")
	goplsPath := flag.String("gopls", "gopls", "gopls executable")
	index := flag.Bool("index", false, "index mode: read the committed prompt on stdin and emit {\"receivers\":...,\"names\":...} on stdout")
	timeout := flag.Duration("timeout", 3*time.Second, "per-completion timeout")
	initTimeout := flag.Duration("init-timeout", 15*time.Second, "gopls initialize timeout")
	maxBytes := flag.Int64("max-bytes", 8<<20, "maximum accepted request body size in bytes")
	maxSuffix := flag.Int("max-suffix", 4096, "maximum returned suffix length in bytes (0 = unlimited)")
	logRequests := flag.Bool("log-requests", true, "log one summary line per draft request")
	flag.Parse()

	logger := log.New(os.Stderr, "lsp-draft: ", log.LstdFlags|log.Lmicroseconds)

	mode, err := parseTriggerMode(*trigger)
	if err != nil {
		logger.Fatalf("%v", err)
	}
	if *root == "" {
		logger.Fatal("-root is required")
	}
	if *file == "" {
		logger.Fatal("-file is required")
	}
	if *port < 1 || *port > 65535 {
		logger.Fatalf("-port must be in 1..65535, got %d", *port)
	}
	if *timeout <= 0 {
		logger.Fatal("-timeout must be positive")
	}
	if *initTimeout <= 0 {
		logger.Fatal("-init-timeout must be positive")
	}
	if *maxBytes <= 0 {
		logger.Fatal("-max-bytes must be positive")
	}
	if *maxSuffix < 0 {
		logger.Fatal("-max-suffix must be non-negative")
	}

	src, err := newLSPSource(lspConfig{
		goplsPath:   *goplsPath,
		root:        *root,
		file:        *file,
		timeout:     *timeout,
		initTimeout: *initTimeout,
		log:         logger,
		stderr:      os.Stderr,
	})
	if err != nil {
		logger.Fatalf("%v", err)
	}
	defer src.Close()

	if *index {
		prompt, err := io.ReadAll(os.Stdin)
		if err != nil {
			logger.Fatalf("read prompt: %v", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), *initTimeout+time.Minute)
		defer cancel()

		start := time.Now()
		if err := src.Warm(ctx); err != nil {
			logger.Fatalf("start gopls: %v", err)
		}
		idx, err := buildIndex(ctx, src, string(prompt))
		if err != nil {
			logger.Fatalf("index: %v", err)
		}
		if err := writeIndex(os.Stdout, idx); err != nil {
			logger.Fatalf("write index: %v", err)
		}
		logger.Printf("index receivers=%d names=%d elapsed_ms=%.1f",
			len(idx.Receivers), len(idx.Names), float64(time.Since(start))/float64(time.Millisecond))
		return
	}

	svc := newService(svcConfig{
		trigger:     mode,
		maxBytes:    *maxBytes,
		maxSuffix:   *maxSuffix,
		logRequests: *logRequests,
	}, src, logger)

	// Start gopls before the first request so process startup and initialize
	// are not charged to the first draft. Failures are retried lazily.
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), *initTimeout)
		defer cancel()
		if err := src.Warm(ctx); err != nil {
			logger.Printf("gopls warmup: %v", err)
		}
	}()

	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(*port))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		logger.Fatalf("listen %s: %v", addr, err)
	}

	srv := &http.Server{
		Handler:           svc.handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()
	logger.Printf("listening on http://%s (root=%s file=%s trigger=%s)", ln.Addr(), *root, *file, mode)

	select {
	case err := <-serveErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Fatalf("serve: %v", err)
		}
	case <-ctx.Done():
		logger.Printf("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			logger.Printf("shutdown: %v", err)
		}
	}
}
