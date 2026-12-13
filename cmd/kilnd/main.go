// Command kilnd is the ultra-lightweight cacheless GitOps controller for Kpt packages.
// It deliberately never imports `internal/importer`, `helm.sh/helm`, or `sigs.k8s.io/kustomize/api`.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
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
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

func main() {
	var (
		metricsAddr                  string
		probeAddr                    string
		uiAddr                       string
		uiReadOnly                   bool
		uiDevStaticDir               string
		concurrency                  int
		watchNamespace               string
		globalSecretNamespace        string
		cacheDir                     string
		cacheMaxBytes                int64
		leaderElect                  bool
		leaderElectionID             string
		showVersion                  bool
		wasmEnable                   bool
		wasmFunctionNamespace        string
		wasmAllowUserFunctionSources bool
		wasmTimeout                  time.Duration
		wasmMaxMemoryMB              uint
		wasmMaxCachedModules         int
		wasmSecretPolicy             string
	)

	defWasm := wasm.DefaultControllerPolicy()
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "Address the Prometheus metrics endpoint binds to (0 to disable)")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "Address the /healthz and /readyz probe endpoint binds to")
	flag.StringVar(&uiAddr, "ui-bind-address", ui.DefaultBindAddress, "Address the embedded web UI binds to (0 to disable)")
	flag.BoolVar(&uiReadOnly, "ui-read-only", false, "Disable mutating sync/suspend actions in the web UI")
	flag.StringVar(&uiDevStaticDir, "ui-dev-static-dir", "", "Optional directory to serve UI static assets from disk during development")
	flag.IntVar(&concurrency, "concurrency", 2, "Maximum concurrent reconciles per controller")
	flag.StringVar(&watchNamespace, "namespace", "", "Optional single namespace to watch for single-namespace tenancy mode")
	flag.StringVar(&globalSecretNamespace, "global-secret-namespace", "", "Global namespace whose Secrets can be referenced across namespaces (defaults to POD_NAMESPACE or kiln-system)")
	flag.StringVar(&cacheDir, "cache-dir", filepath.Join(os.TempDir(), "kiln-cache"), "Directory for bounded digest-keyed artifact cache and ephemeral git worktrees")
	flag.Int64Var(&cacheMaxBytes, "cache-max-bytes", source.DefaultCacheMaxBytes, "Maximum bytes retained in the local artifact store")
	flag.BoolVar(&leaderElect, "leader-elect", false, "Enable leader election for controller manager")
	flag.StringVar(&leaderElectionID, "leader-election-id", "kilnd.kiln.dev", "Leader election lease name")
	flag.BoolVar(&showVersion, "version", false, "Print kilnd version and exit")
	flag.BoolVar(&wasmEnable, "wasm-enable", defWasm.Enabled, "Enable sandboxed wazero execution of custom WASI KRM functions")
	flag.StringVar(&wasmFunctionNamespace, "wasm-function-namespace", "", "Namespace searched for global FunctionSource CRs (defaults to --global-secret-namespace, POD_NAMESPACE, or kiln-system)")
	flag.BoolVar(&wasmAllowUserFunctionSources, "wasm-allow-user-function-sources", false, "Allow PackageDeployments to use FunctionSource CRs defined in their own namespace (in addition to global FunctionSources)")
	flag.DurationVar(&wasmTimeout, "wasm-timeout", defWasm.Timeout, "Maximum execution duration per WASM KRM function invocation")
	flag.UintVar(&wasmMaxMemoryMB, "wasm-max-memory-mb", uint((defWasm.MaxMemoryPages*64)/1024), "Maximum linear memory in MiB per WASM KRM function instance")
	flag.IntVar(&wasmMaxCachedModules, "wasm-max-cached-modules", defWasm.MaxCachedModules, "Maximum compiled WASM modules kept in L1 LRU memory cache")
	flag.StringVar(&wasmSecretPolicy, "wasm-secret-policy", string(defWasm.SecretPolicy), "Secret handling policy for WASM functions: redact | deny | allow")
	flag.Parse()

	verInfo := version.Current()
	if showVersion {
		_, _ = fmt.Fprintln(os.Stdout, verInfo.Format("kilnd"))
		return
	}

	jsonHandler := slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo})
	logger := slog.New(jsonHandler)
	slog.SetDefault(logger)
	ctrl.SetLogger(logr.FromSlogHandler(jsonHandler))

	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		logger.Error("failed to register corev1 scheme", "error", err)
		os.Exit(1)
	}
	if err := kilnv1alpha1.AddToScheme(scheme); err != nil {
		logger.Error("failed to register kiln v1alpha1 scheme", "error", err)
		os.Exit(1)
	}

	restCfg, err := ctrl.GetConfig()
	if err != nil {
		logger.Error("failed to load kubeconfig", "error", err)
		os.Exit(1)
	}

	applyClient, err := apply.NewClientFromConfig(restCfg)
	if err != nil {
		logger.Error("failed to initialize cacheless apply client", "error", err)
		os.Exit(1)
	}

	artifacts, err := source.NewArtifactStore(filepath.Join(cacheDir, "artifacts"), cacheMaxBytes)
	if err != nil {
		logger.Error("failed to initialize artifact store", "error", err)
		os.Exit(1)
	}

	cacheOpts := cache.Options{
		DefaultTransform:            cache.TransformStripManagedFields(),
		ReaderFailOnMissingInformer: true,
	}
	if watchNamespace != "" {
		cacheOpts.DefaultNamespaces = map[string]cache.Config{
			watchNamespace: {},
		}
	}

	mgr, err := ctrl.NewManager(restCfg, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         leaderElect,
		LeaderElectionID:       leaderElectionID,
		Cache:                  cacheOpts,
		Client: client.Options{
			Cache: &client.CacheOptions{
				// Never cache Secrets in memory; all Secret reads go directly through mgr.GetAPIReader().
				DisableFor: []client.Object{&corev1.Secret{}},
			},
		},
	})
	if err != nil {
		logger.Error("failed to create controller manager", "error", err)
		os.Exit(1)
	}

	globalNS := strings.TrimSpace(globalSecretNamespace)
	if globalNS == "" {
		globalNS = strings.TrimSpace(os.Getenv("POD_NAMESPACE"))
	}
	if globalNS == "" {
		globalNS = controller.DefaultGlobalSecretNamespace
	}

	srcReconciler := &controller.PackageSourceReconciler{
		Client:                  mgr.GetClient(),
		APIReader:               mgr.GetAPIReader(),
		Artifacts:               artifacts,
		GitWorkDir:              filepath.Join(cacheDir, "git"),
		Recorder:                mgr.GetEventRecorderFor("kilnd-source-controller"),
		Logger:                  logger,
		MaxConcurrentReconciles: concurrency,
		GlobalSecretNamespace:   globalNS,
	}
	if err := srcReconciler.SetupWithManager(mgr); err != nil {
		logger.Error("failed to setup PackageSource controller", "error", err)
		os.Exit(1)
	}

	var runnerOpts []pipeline.Option
	if wasmEnable {
		secPolicy, err := wasm.ParseSecretPolicy(wasmSecretPolicy)
		if err != nil {
			logger.Error("invalid --wasm-secret-policy", "error", err)
			os.Exit(1)
		}
		fnNS := strings.TrimSpace(wasmFunctionNamespace)
		if fnNS == "" {
			fnNS = globalNS
		}
		wasmPolicy := wasm.DefaultControllerPolicy()
		wasmPolicy.Enabled = true
		if wasmTimeout > 0 {
			wasmPolicy.Timeout = wasmTimeout
		}
		if wasmMaxMemoryMB > 0 {
			wasmPolicy.MaxMemoryPages = uint32(wasmMaxMemoryMB) * 16
		}
		if wasmMaxCachedModules > 0 {
			wasmPolicy.MaxCachedModules = wasmMaxCachedModules
		}
		wasmPolicy.SecretPolicy = secPolicy

		wasm.RegisterMetrics(ctrlmetrics.Registry)
		wasmRes, err := wasm.NewResolver(context.Background(), wasm.ResolverOptions{
			Policy:   wasmPolicy,
			CacheDir: cacheDir,
			Logger:   logger,
			SourceAuthorizer: controller.NewFunctionSourceAuthorizer(mgr.GetAPIReader(), controller.FunctionSourceAuthorizerOptions{
				GlobalNamespace:     fnNS,
				AllowUserNamespaces: wasmAllowUserFunctionSources,
				DefaultPolicy:       wasmPolicy,
			}),
		})
		if err != nil {
			logger.Error("failed to initialize wazero WASM resolver", "error", err)
			os.Exit(1)
		}
		defer func() {
			_ = wasmRes.Close(context.Background())
		}()
		runnerOpts = append(runnerOpts, pipeline.WithResolver(registry.NewChainResolver(registry.Default(), wasmRes)))
		logger.Info("enabled sandboxed wazero WASM KRM functions", "function_source_namespace", fnNS, "allow_user_function_sources", wasmAllowUserFunctionSources, "secret_policy", secPolicy)
	}

	runner := pipeline.New(runnerOpts...)
	depReconciler := &controller.PackageDeploymentReconciler{
		Client:                  mgr.GetClient(),
		APIReader:               mgr.GetAPIReader(),
		ApplyClient:             applyClient,
		Artifacts:               artifacts,
		GitWorkDir:              filepath.Join(cacheDir, "git"),
		Runner:                  runner,
		Recorder:                mgr.GetEventRecorderFor("kilnd-deployment-controller"),
		Logger:                  logger,
		MaxConcurrentReconciles: concurrency,
		GlobalSecretNamespace:   globalNS,
	}
	if err := depReconciler.SetupWithManager(mgr); err != nil {
		logger.Error("failed to setup PackageDeployment controller", "error", err)
		os.Exit(1)
	}

	if uiAddr != "" && uiAddr != "0" {
		kubeClient, err := kubernetes.NewForConfig(restCfg)
		if err != nil {
			logger.Error("failed to initialize kubernetes client for ui", "error", err)
			os.Exit(1)
		}
		uiServer, err := ui.New(ui.Options{
			BindAddress:  uiAddr,
			Version:      verInfo.Version,
			IsReadOnly:   uiReadOnly,
			Client:       mgr.GetClient(),
			APIReader:    mgr.GetAPIReader(),
			ApplyClient:  applyClient,
			KubeClient:   kubeClient,
			Artifacts:    artifacts,
			Runner:       runner,
			Logger:       logger,
			DevStaticDir: uiDevStaticDir,
		})
		if err != nil {
			logger.Error("failed to initialize ui server", "error", err)
			os.Exit(1)
		}
		if err := uiServer.Broker().AttachToManager(context.Background(), mgr); err != nil {
			logger.Error("failed to attach ui sse broker to manager informers", "error", err)
			os.Exit(1)
		}
		if err := mgr.Add(uiServer); err != nil {
			logger.Error("failed to register ui server with manager", "error", err)
			os.Exit(1)
		}
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		logger.Error("failed to register healthz check", "error", err)
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		logger.Error("failed to register readyz check", "error", err)
		os.Exit(1)
	}

	logger.Info("starting kilnd controller manager",
		"version", verInfo.Version,
		"commit", verInfo.Commit,
		"metricsAddr", metricsAddr,
		"probeAddr", probeAddr,
		"uiAddr", uiAddr,
		"uiReadOnly", uiReadOnly,
		"concurrency", concurrency,
		"namespace", watchNamespace,
		"gomemlimit", debug.SetMemoryLimit(-1),
	)

	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		logger.Error("kilnd controller manager exited with error", "error", err)
		os.Exit(1)
	}
}
