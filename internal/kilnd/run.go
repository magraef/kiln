// Package kilnd wires and runs the lightweight cacheless GitOps controller manager.
package kilnd

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"time"

	"github.com/go-logr/logr"
	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	"github.com/magraef/kiln/internal/apply"
	"github.com/magraef/kiln/internal/controller"
	"github.com/magraef/kiln/internal/krmfn/registry"
	"github.com/magraef/kiln/internal/krmfn/wasm"
	"github.com/magraef/kiln/internal/pipeline"
	"github.com/magraef/kiln/internal/source"
	"github.com/magraef/kiln/internal/ui"
	"github.com/magraef/kiln/internal/version"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

// Config holds runtime configuration flags for the kilnd controller manager.
type Config struct {
	MetricsAddr              string
	ProbeAddr                string
	PprofAddr                string
	UIAddr                   string
	IsUIReadOnly             bool
	UIDevStaticDir           string
	LogLevel                 string
	Concurrency              int
	WatchNamespace           string
	GlobalSecretNamespace    string
	CacheDir                 string
	CacheMaxBytes            int64
	IsLeaderElect            bool
	LeaderElectionID         string
	ShowVersion              bool
	IsWASMEnabled            bool
	WASMFunctionNamespace    string
	AllowUserFunctionSources bool
	WASMTimeout              time.Duration
	WASMMaxMemoryMB          uint
	WASMMaxCachedModules     int
	WASMSecretPolicy         string
}

// DefaultConfig returns a Config populated with production defaults.
func DefaultConfig() Config {
	defWASM := wasm.DefaultControllerPolicy()
	return Config{
		MetricsAddr:          ":8080",
		ProbeAddr:            ":8081",
		PprofAddr:            strings.TrimSpace(os.Getenv("KILN_PPROF_BIND_ADDRESS")),
		UIAddr:               ui.DefaultBindAddress,
		LogLevel:             defaultEnv("LOG_LEVEL", "info"),
		Concurrency:          2,
		CacheDir:             filepath.Join(os.TempDir(), "kiln-cache"),
		CacheMaxBytes:        source.DefaultCacheMaxBytes,
		LeaderElectionID:     "kilnd.kiln.dev",
		IsWASMEnabled:        defWASM.Enabled,
		WASMTimeout:          defWASM.Timeout,
		WASMMaxMemoryMB:      uint((defWASM.MaxMemoryPages * 64) / 1024),
		WASMMaxCachedModules: defWASM.MaxCachedModules,
		WASMSecretPolicy:     string(defWASM.SecretPolicy),
	}
}

// BindFlags registers all kilnd CLI flags on fs.
func (c *Config) BindFlags(fs *flag.FlagSet) {
	fs.StringVar(&c.MetricsAddr, "metrics-bind-address", c.MetricsAddr, "Address the Prometheus metrics endpoint binds to (0 to disable)")
	fs.StringVar(&c.ProbeAddr, "health-probe-bind-address", c.ProbeAddr, "Address the /healthz and /readyz probe endpoint binds to")
	fs.StringVar(&c.PprofAddr, "pprof-bind-address", c.PprofAddr, "Optional pprof listen address (e.g. 127.0.0.1:6060; disabled by default)")
	fs.StringVar(&c.UIAddr, "ui-bind-address", c.UIAddr, "Address the embedded web UI binds to (0 to disable)")
	fs.BoolVar(&c.IsUIReadOnly, "ui-read-only", c.IsUIReadOnly, "Disable mutating sync/suspend actions in the web UI")
	fs.StringVar(&c.UIDevStaticDir, "ui-dev-static-dir", c.UIDevStaticDir, "Optional directory to serve UI static assets from disk during development")
	fs.StringVar(&c.LogLevel, "log-level", c.LogLevel, "Minimum structured log level: debug | info | warn | error")
	fs.IntVar(&c.Concurrency, "concurrency", c.Concurrency, "Maximum concurrent reconciles per controller")
	fs.StringVar(&c.WatchNamespace, "namespace", c.WatchNamespace, "Optional single namespace to watch for single-namespace tenancy mode")
	fs.StringVar(
		&c.GlobalSecretNamespace,
		"global-secret-namespace",
		c.GlobalSecretNamespace,
		"Global namespace whose Secrets can be referenced across namespaces (defaults to POD_NAMESPACE or kiln-system)",
	)
	fs.StringVar(
		&c.CacheDir,
		"cache-dir",
		c.CacheDir,
		"Directory for bounded digest-keyed artifact cache and ephemeral git worktrees",
	)
	fs.Int64Var(&c.CacheMaxBytes, "cache-max-bytes", c.CacheMaxBytes, "Maximum bytes retained in the local artifact store")
	fs.BoolVar(&c.IsLeaderElect, "leader-elect", c.IsLeaderElect, "Enable leader election for controller manager")
	fs.StringVar(&c.LeaderElectionID, "leader-election-id", c.LeaderElectionID, "Leader election lease name")
	fs.BoolVar(&c.ShowVersion, "version", c.ShowVersion, "Print kilnd version and exit")
	fs.BoolVar(&c.IsWASMEnabled, "wasm-enable", c.IsWASMEnabled, "Enable sandboxed wazero execution of custom WASI KRM functions")
	fs.StringVar(
		&c.WASMFunctionNamespace,
		"wasm-function-namespace",
		c.WASMFunctionNamespace,
		"Namespace searched for global FunctionSource CRs (defaults to --global-secret-namespace, POD_NAMESPACE, or kiln-system)",
	)
	fs.BoolVar(
		&c.AllowUserFunctionSources,
		"wasm-allow-user-function-sources",
		c.AllowUserFunctionSources,
		"Allow PackageDeployments to use FunctionSource CRs defined in their own namespace (in addition to global FunctionSources)",
	)
	fs.DurationVar(&c.WASMTimeout, "wasm-timeout", c.WASMTimeout, "Maximum execution duration per WASM KRM function invocation")
	fs.UintVar(&c.WASMMaxMemoryMB, "wasm-max-memory-mb", c.WASMMaxMemoryMB, "Maximum linear memory in MiB per WASM KRM function instance")
	fs.IntVar(
		&c.WASMMaxCachedModules,
		"wasm-max-cached-modules",
		c.WASMMaxCachedModules,
		"Maximum compiled WASM modules kept in L1 LRU memory cache",
	)
	fs.StringVar(
		&c.WASMSecretPolicy,
		"wasm-secret-policy",
		c.WASMSecretPolicy,
		"Secret handling policy for WASM functions: redact | deny | allow",
	)
}

// Run initializes all controller dependencies, reconcilers, metrics, and optional UI, then blocks until ctx ends.
func Run(ctx context.Context, cfg Config) error {
	verInfo := version.Current()
	if cfg.ShowVersion {
		_, _ = fmt.Fprintln(os.Stdout, verInfo.Format("kilnd"))
		return nil
	}

	level, err := parseLogLevel(cfg.LogLevel)
	if err != nil {
		return err
	}

	jsonHandler := slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level})
	logger := slog.New(jsonHandler)
	slog.SetDefault(logger)
	logrLogger := logr.FromSlogHandler(jsonHandler)
	ctrl.SetLogger(logrLogger)
	klog.SetLogger(logrLogger)

	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		return fmt.Errorf("registering corev1 scheme: %w", err)
	}
	if err := kilnv1alpha1.AddToScheme(scheme); err != nil {
		return fmt.Errorf("registering kiln v1alpha1 scheme: %w", err)
	}

	restCfg, err := ctrl.GetConfig()
	if err != nil {
		return fmt.Errorf("loading kubeconfig: %w", err)
	}

	applyClient, err := apply.NewClientFromConfig(restCfg)
	if err != nil {
		return fmt.Errorf("initializing cacheless apply client: %w", err)
	}

	artifacts, err := source.NewArtifactStore(filepath.Join(cfg.CacheDir, "artifacts"), cfg.CacheMaxBytes)
	if err != nil {
		return fmt.Errorf("initializing artifact store: %w", err)
	}

	cacheOpts := cache.Options{
		DefaultTransform:            cache.TransformStripManagedFields(),
		ReaderFailOnMissingInformer: true,
	}
	if cfg.WatchNamespace != "" {
		cacheOpts.DefaultNamespaces = map[string]cache.Config{
			cfg.WatchNamespace: {},
		}
	}

	mgr, err := ctrl.NewManager(restCfg, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: cfg.MetricsAddr},
		HealthProbeBindAddress: cfg.ProbeAddr,
		PprofBindAddress:       cfg.PprofAddr,
		LeaderElection:         cfg.IsLeaderElect,
		LeaderElectionID:       cfg.LeaderElectionID,
		Cache:                  cacheOpts,
		Client: client.Options{
			Cache: &client.CacheOptions{
				// Never cache Secrets in memory; all Secret reads go directly through mgr.GetAPIReader().
				DisableFor: []client.Object{&corev1.Secret{}},
			},
		},
	})
	if err != nil {
		return fmt.Errorf("creating controller manager: %w", err)
	}

	controller.RegisterMetrics(metrics.Registry)

	globalNS := resolveGlobalNamespace(cfg.GlobalSecretNamespace)

	srcReconciler := &controller.PackageSourceReconciler{
		Client:                  mgr.GetClient(),
		APIReader:               mgr.GetAPIReader(),
		Artifacts:               artifacts,
		GitWorkDir:              filepath.Join(cfg.CacheDir, "git"),
		Recorder:                mgr.GetEventRecorderFor("kilnd-source-controller"),
		Logger:                  logger,
		MaxConcurrentReconciles: cfg.Concurrency,
		GlobalSecretNamespace:   globalNS,
	}
	if err := srcReconciler.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("setting up package source controller: %w", err)
	}

	var runnerOpts []pipeline.Option
	if cfg.IsWASMEnabled {
		wasmRes, err := buildWASMResolver(ctx, cfg, globalNS, mgr.GetAPIReader(), logger)
		if err != nil {
			return err
		}
		defer func() {
			closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if closeErr := wasmRes.Close(closeCtx); closeErr != nil {
				logger.WarnContext(closeCtx, "failed closing wasm resolver", "error", closeErr)
			}
		}()
		runnerOpts = append(runnerOpts, pipeline.WithResolver(registry.NewChainResolver(registry.Default(), wasmRes)))
	}

	runner := pipeline.New(runnerOpts...)
	depReconciler := &controller.PackageDeploymentReconciler{
		Client:                  mgr.GetClient(),
		APIReader:               mgr.GetAPIReader(),
		ApplyClient:             applyClient,
		Artifacts:               artifacts,
		GitWorkDir:              filepath.Join(cfg.CacheDir, "git"),
		Runner:                  runner,
		Recorder:                mgr.GetEventRecorderFor("kilnd-deployment-controller"),
		Logger:                  logger,
		MaxConcurrentReconciles: cfg.Concurrency,
		GlobalSecretNamespace:   globalNS,
	}
	if err := depReconciler.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("setting up package deployment controller: %w", err)
	}

	if cfg.UIAddr != "" && cfg.UIAddr != "0" {
		ui.RegisterMetrics(metrics.Registry)
		kubeClient, err := kubernetes.NewForConfig(restCfg)
		if err != nil {
			return fmt.Errorf("initializing kubernetes client for ui: %w", err)
		}
		uiServer, err := ui.New(ui.Options{
			BindAddress:           cfg.UIAddr,
			Version:               verInfo.Version,
			IsReadOnly:            cfg.IsUIReadOnly,
			Client:                mgr.GetClient(),
			APIReader:             mgr.GetAPIReader(),
			ApplyClient:           applyClient,
			KubeClient:            kubeClient,
			Artifacts:             artifacts,
			Runner:                runner,
			Logger:                logger,
			DevStaticDir:          cfg.UIDevStaticDir,
			GlobalSecretNamespace: globalNS,
		})
		if err != nil {
			return fmt.Errorf("initializing ui server: %w", err)
		}
		if err := uiServer.Broker().AttachToManager(ctx, mgr); err != nil {
			return fmt.Errorf("attaching ui sse broker to manager informers: %w", err)
		}
		if err := mgr.Add(uiServer); err != nil {
			return fmt.Errorf("registering ui server with manager: %w", err)
		}
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return fmt.Errorf("registering healthz check: %w", err)
	}
	if err := mgr.AddReadyzCheck("readyz", func(req *http.Request) error {
		checkCtx, cancel := context.WithTimeout(req.Context(), 2*time.Second)
		defer cancel()
		if !mgr.GetCache().WaitForCacheSync(checkCtx) {
			return errors.New("informer cache not synced")
		}
		return nil
	}); err != nil {
		return fmt.Errorf("registering readyz check: %w", err)
	}

	logger.InfoContext(ctx, "starting kilnd controller manager",
		"version", verInfo.Version,
		"commit", verInfo.Commit,
		"metrics_addr", cfg.MetricsAddr,
		"probe_addr", cfg.ProbeAddr,
		"pprof_addr", cfg.PprofAddr,
		"ui_addr", cfg.UIAddr,
		"ui_read_only", cfg.IsUIReadOnly,
		"concurrency", cfg.Concurrency,
		"namespace", cfg.WatchNamespace,
		"gomemlimit", debug.SetMemoryLimit(-1),
	)

	if err := mgr.Start(ctx); err != nil {
		return fmt.Errorf("running controller manager: %w", err)
	}
	return nil
}

func buildWASMResolver(
	ctx context.Context,
	cfg Config,
	globalNS string,
	apiReader client.Reader,
	logger *slog.Logger,
) (*wasm.Resolver, error) {
	secPolicy, err := wasm.ParseSecretPolicy(cfg.WASMSecretPolicy)
	if err != nil {
		return nil, fmt.Errorf("parsing --wasm-secret-policy: %w", err)
	}
	fnNS := strings.TrimSpace(cfg.WASMFunctionNamespace)
	if fnNS == "" {
		fnNS = globalNS
	}

	wasmPolicy := wasm.DefaultControllerPolicy()
	wasmPolicy.Enabled = true
	if cfg.WASMTimeout > 0 {
		wasmPolicy.Timeout = cfg.WASMTimeout
	}
	if cfg.WASMMaxMemoryMB > 0 {
		wasmPolicy.MaxMemoryPages = uint32(cfg.WASMMaxMemoryMB) * 16
	}
	if cfg.WASMMaxCachedModules > 0 {
		wasmPolicy.MaxCachedModules = cfg.WASMMaxCachedModules
	}
	wasmPolicy.SecretPolicy = secPolicy

	wasm.RegisterMetrics(metrics.Registry)
	wasmRes, err := wasm.NewResolver(ctx, wasm.ResolverOptions{
		Policy:   wasmPolicy,
		CacheDir: cfg.CacheDir,
		Logger:   logger,
		SourceAuthorizer: controller.NewFunctionSourceAuthorizer(apiReader, controller.FunctionSourceAuthorizerOptions{
			GlobalNamespace:     fnNS,
			AllowUserNamespaces: cfg.AllowUserFunctionSources,
			DefaultPolicy:       wasmPolicy,
		}),
	})
	if err != nil {
		return nil, fmt.Errorf("initializing wazero wasm resolver: %w", err)
	}

	logger.InfoContext(ctx, "enabled sandboxed wazero wasm krm functions",
		"function_source_namespace", fnNS,
		"allow_user_function_sources", cfg.AllowUserFunctionSources,
		"secret_policy", secPolicy,
	)
	return wasmRes, nil
}

func resolveGlobalNamespace(flagVal string) string {
	if trimmed := strings.TrimSpace(flagVal); trimmed != "" {
		return trimmed
	}
	if envVal := strings.TrimSpace(os.Getenv("POD_NAMESPACE")); envVal != "" {
		return envVal
	}
	return controller.DefaultGlobalSecretNamespace
}

func parseLogLevel(raw string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "info":
		return slog.LevelInfo, nil
	case "debug":
		return slog.LevelDebug, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return slog.LevelInfo, fmt.Errorf("invalid --log-level %q: expected debug, info, warn, or error", raw)
	}
}

func defaultEnv(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}
