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
	"strings"
	"time"

	"github.com/magraef/kiln/internal/apply"
	"github.com/magraef/kiln/internal/pipeline"
	"github.com/magraef/kiln/internal/source"
	"github.com/magraef/kiln/internal/ui/static"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// DefaultBindAddress is the default HTTP listen address for the controller UI.
const DefaultBindAddress = ":8082"

// Options configures the Kiln controller UI HTTP server.
type Options struct {
	BindAddress  string
	Version      string
	IsReadOnly   bool
	Client       client.Client
	APIReader    client.Reader
	ApplyClient  *apply.Client
	KubeClient   kubernetes.Interface
	LogFetcher   LogFetcher
	Artifacts    *source.ArtifactStore
	Runner       *pipeline.Runner
	Broker       *Broker
	Logger       *slog.Logger
	DevStaticDir string
	Now          func() time.Time
}

// Server serves the embedded HTMX dashboard and SSE event stream as a controller-runtime Runnable.
type Server struct {
	bindAddr    string
	version     string
	isReadOnly  bool
	client      client.Client
	apiReader   client.Reader
	applyClient *apply.Client
	kubeClient  kubernetes.Interface
	logFetcher  LogFetcher
	artifacts   *source.ArtifactStore
	runner      *pipeline.Runner
	broker      *Broker
	logger      *slog.Logger
	staticFS    fs.FS
	isDevStatic bool
	cssVersion  string
	nowFn       func() time.Time
	handler     http.Handler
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

	s := &Server{
		bindAddr:    bindAddr,
		version:     opts.Version,
		isReadOnly:  opts.IsReadOnly,
		client:      opts.Client,
		apiReader:   apiReader,
		applyClient: opts.ApplyClient,
		kubeClient:  opts.KubeClient,
		logFetcher:  opts.LogFetcher,
		artifacts:   opts.Artifacts,
		runner:      opts.Runner,
		broker:      broker,
		logger:      logger,
		staticFS:    staticFS,
		isDevStatic: isDevStatic,
		cssVersion:  computeAssetHash(staticFS, "kiln.css"),
		nowFn:       opts.Now,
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
	}

	errCh := make(chan error, 1)
	go func() {
		s.logger.Info("starting kilnd ui server",
			"address", ln.Addr().String(),
			"readOnly", s.isReadOnly,
		)
		if serveErr := httpSrv.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		if err != nil {
			return fmt.Errorf("ui: serving http: %w", err)
		}
		return nil
	case <-ctx.Done():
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

func (s *Server) withMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "same-origin")

		if r.Method == http.MethodPost {
			if s.isReadOnly {
				http.Error(w, "ui is running in read-only mode", http.StatusForbidden)
				return
			}
			if !isTrustedActionRequest(r) {
				http.Error(w, "forbidden cross-origin action request", http.StatusForbidden)
				return
			}
		}

		next.ServeHTTP(w, r)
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
