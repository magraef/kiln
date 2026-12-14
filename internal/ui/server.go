// Package ui serves Kiln's lightweight, zero-storage HTMX + SSE controller dashboard.
package ui

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"runtime/debug"
	"strings"
	"time"

	"github.com/magraef/kiln/internal/apply"
	"github.com/magraef/kiln/internal/controller"
	"github.com/magraef/kiln/internal/pipeline"
	"github.com/magraef/kiln/internal/source"
	"github.com/magraef/kiln/internal/ui/static"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"
)

var (
	_ manager.Runnable               = (*Server)(nil)
	_ manager.LeaderElectionRunnable = (*Server)(nil)
)

// DefaultBindAddress is the default HTTP listen address for the controller UI.
const DefaultBindAddress = ":8082"

// Options configures the Kiln controller UI HTTP server.
type Options struct {
	BindAddress           string
	Version               string
	IsReadOnly            bool
	Client                client.Client
	APIReader             client.Reader
	ApplyClient           *apply.Client
	KubeClient            kubernetes.Interface
	LogFetcher            LogFetcher
	Artifacts             *source.ArtifactStore
	Runner                *pipeline.Runner
	Broker                *Broker
	Logger                *slog.Logger
	DevStaticDir          string
	GlobalSecretNamespace string
	Now                   func() time.Time
}

// Server serves the embedded HTMX dashboard and SSE event stream as a controller-runtime Runnable.
type Server struct {
	bindAddr              string
	version               string
	isReadOnly            bool
	client                client.Client
	apiReader             client.Reader
	applyClient           *apply.Client
	kubeClient            kubernetes.Interface
	logFetcher            LogFetcher
	artifacts             *source.ArtifactStore
	runner                *pipeline.Runner
	broker                *Broker
	logger                *slog.Logger
	staticFS              fs.FS
	isDevStatic           bool
	cssVersion            string
	globalSecretNamespace string
	nowFn                 func() time.Time
	handler               http.Handler
}

// New constructs a configured UI Server ready to be registered with a controller-runtime Manager.
func New(opts Options) (*Server, error) {
	if opts.Client == nil {
		return nil, errors.New("ui: controller client is required")
	}

	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}

	broker := opts.Broker
	if broker == nil {
		broker = NewBroker()
	}

	apiReader := opts.APIReader
	if apiReader == nil {
		apiReader = opts.Client
	}

	var staticFS fs.FS = static.FS
	isDevStatic := false
	if opts.DevStaticDir != "" {
		staticFS = os.DirFS(opts.DevStaticDir)
		isDevStatic = true
	}

	bindAddr := opts.BindAddress
	if bindAddr == "" {
		bindAddr = DefaultBindAddress
	}

	globalNS := strings.TrimSpace(opts.GlobalSecretNamespace)
	if globalNS == "" {
		globalNS = controller.DefaultGlobalSecretNamespace
	}

	s := &Server{
		bindAddr:              bindAddr,
		version:               opts.Version,
		isReadOnly:            opts.IsReadOnly,
		client:                opts.Client,
		apiReader:             apiReader,
		applyClient:           opts.ApplyClient,
		kubeClient:            opts.KubeClient,
		logFetcher:            opts.LogFetcher,
		artifacts:             opts.Artifacts,
		runner:                opts.Runner,
		broker:                broker,
		logger:                logger,
		staticFS:              staticFS,
		isDevStatic:           isDevStatic,
		cssVersion:            computeAssetHash(staticFS, "kiln.css"),
		globalSecretNamespace: globalNS,
		nowFn:                 opts.Now,
	}
	s.handler = s.buildHandler()
	return s, nil
}

func (s *Server) cssVersionTag() string {
	if s.isDevStatic {
		return computeAssetHash(s.staticFS, "kiln.css")
	}
	return s.cssVersion
}

func computeAssetHash(fsys fs.FS, name string) string {
	data, err := fs.ReadFile(fsys, name)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:5])
}

// Broker returns the server's SSE event broker so callers can attach it to controller informers.
func (s *Server) Broker() *Broker {
	return s.broker
}

// Handler returns the root HTTP handler (useful for testing and custom embedding).
func (s *Server) Handler() http.Handler {
	return s.handler
}

// NeedLeaderElection returns false so the UI remains reachable on every replica in HA mode.
func (s *Server) NeedLeaderElection() bool {
	return false
}

// Start runs the HTTP server until ctx is cancelled, then performs a graceful shutdown.
func (s *Server) Start(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.bindAddr)
	if err != nil {
		return fmt.Errorf("ui: listening on %s: %w", s.bindAddr, err)
	}

	httpSrv := &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ErrorLog:          slog.NewLogLogger(s.logger.Handler(), slog.LevelError),
	}

	errCh := make(chan error, 1)
	go func() {
		defer func() {
			if rec := recover(); rec != nil {
				s.logger.ErrorContext(ctx, "panic in kilnd ui server",
					"panic", rec,
					"stack", string(debug.Stack()),
				)
				errCh <- fmt.Errorf("ui server panic: %v", rec)
			}
			close(errCh)
		}()
		s.logger.InfoContext(ctx, "starting kilnd ui server",
			"address", ln.Addr().String(),
			"read_only", s.isReadOnly,
		)
		if serveErr := httpSrv.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
		}
	}()

	select {
	case err := <-errCh:
		if err != nil {
			return fmt.Errorf("ui: serving http: %w", err)
		}
		return nil
	case <-ctx.Done():
		s.broker.Close()
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := httpSrv.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("ui: shutting down http server: %w", err)
		}
		return nil
	}
}

func (s *Server) now() time.Time {
	if s.nowFn != nil {
		return s.nowFn()
	}
	return time.Now()
}

func (s *Server) buildHandler() http.Handler {
	mux := http.NewServeMux()
	s.registerRoutes(mux)
	return s.withMiddleware(mux)
}

type statusResponseWriter struct {
	http.ResponseWriter
	statusCode int
}

func (w *statusResponseWriter) WriteHeader(code int) {
	if w.statusCode == 0 {
		w.statusCode = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *statusResponseWriter) Flush() {
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func statusClass(code int) string {
	switch {
	case code >= 500:
		return "5xx"
	case code >= 400:
		return "4xx"
	case code >= 300:
		return "3xx"
	default:
		return "2xx"
	}
}

func (s *Server) withMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusResponseWriter{ResponseWriter: w}

		defer func() {
			if rec := recover(); rec != nil {
				s.logger.ErrorContext(r.Context(), "panic serving ui http request",
					"method", r.Method,
					"path", r.URL.Path,
					"panic", rec,
					"stack", string(debug.Stack()),
				)
				if sw.statusCode == 0 {
					http.Error(sw, "internal server error", http.StatusInternalServerError)
				}
			}

			code := sw.statusCode
			if code == 0 {
				code = http.StatusOK
			}
			route := r.Pattern
			if route == "" {
				route = "unmatched"
			}
			isSSE := r.URL.Path == "/events"
			uiHTTPRequestsTotal.WithLabelValues(r.Method, route, statusClass(code)).Inc()
			if !isSSE {
				uiHTTPRequestDurationSeconds.WithLabelValues(r.Method, route).Observe(time.Since(start).Seconds())
			}

			durationMS := time.Since(start).Milliseconds()
			switch {
			case code >= 500:
				s.logger.ErrorContext(r.Context(), "ui http request failed",
					"method", r.Method,
					"route", route,
					"status", code,
					"duration_ms", durationMS,
				)
			case code >= 400:
				s.logger.WarnContext(r.Context(), "ui http request rejected",
					"method", r.Method,
					"route", route,
					"status", code,
					"duration_ms", durationMS,
				)
			case strings.HasPrefix(r.URL.Path, "/static/"):
				s.logger.DebugContext(r.Context(), "ui static asset served",
					"method", r.Method,
					"route", route,
					"status", code,
					"duration_ms", durationMS,
				)
			default:
				s.logger.InfoContext(r.Context(), "ui http request",
					"method", r.Method,
					"route", route,
					"status", code,
					"duration_ms", durationMS,
				)
			}
		}()

		sw.Header().Set("X-Content-Type-Options", "nosniff")
		sw.Header().Set("X-Frame-Options", "DENY")
		sw.Header().Set("Referrer-Policy", "same-origin")

		if r.Method == http.MethodPost {
			if s.isReadOnly {
				http.Error(sw, "ui is running in read-only mode", http.StatusForbidden)
				return
			}
			if !isTrustedActionRequest(r) {
				http.Error(sw, "forbidden cross-origin action request", http.StatusForbidden)
				return
			}
		}

		next.ServeHTTP(sw, r)
	})
}

// isTrustedActionRequest provides lightweight CSRF protection for unauthenticated HTMX POST actions.
func isTrustedActionRequest(r *http.Request) bool {
	if !strings.EqualFold(r.Header.Get("HX-Request"), "true") {
		return false
	}
	fetchSite := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")))
	if fetchSite != "" && fetchSite != "same-origin" && fetchSite != "same-site" && fetchSite != "none" {
		return false
	}
	return true
}
