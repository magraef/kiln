// Package apply implements Kiln's cacheless, wave-ordered Kubernetes Server-Side Apply,
// dry-run diff, and destroy engine shared by both `kiln` and `kilnd`.
package apply

import (
	"fmt"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/restmapper"
	"k8s.io/client-go/tools/clientcmd"
)

// Client bundles a cacheless dynamic Kubernetes client and resettable RESTMapper.
type Client struct {
	Dynamic  dynamic.Interface
	Mapper   meta.RESTMapper
	resetFn  func()
	restConf *rest.Config
}

// NewClient constructs a Client from an explicit dynamic.Interface and meta.RESTMapper (ideal for tests).
func NewClient(dyn dynamic.Interface, mapper meta.RESTMapper) *Client {
	return &Client{
		Dynamic: dyn,
		Mapper:  mapper,
	}
}

// NewClientFromConfig constructs a cacheless dynamic client and deferred discovery RESTMapper from a rest.Config.
func NewClientFromConfig(cfg *rest.Config) (*Client, error) {
	if cfg == nil {
		return nil, fmt.Errorf("apply: nil rest config")
	}

	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("creating dynamic kubernetes client: %w", err)
	}

	disc, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("creating discovery client: %w", err)
	}

	cachedDisc := memory.NewMemCacheClient(disc)
	mapper := restmapper.NewDeferredDiscoveryRESTMapper(cachedDisc)

	return &Client{
		Dynamic:  dyn,
		Mapper:   mapper,
		restConf: cfg,
		resetFn: func() {
			cachedDisc.Invalidate()
			mapper.Reset()
		},
	}, nil
}

// NewClientFromKubeconfig loads a Kubernetes client from kubeconfig/context (or in-cluster config fallback).
func NewClientFromKubeconfig(kubeconfigPath, kubeContext string) (*Client, error) {
	loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
	if kubeconfigPath != "" {
		loadingRules.ExplicitPath = kubeconfigPath
	}

	overrides := &clientcmd.ConfigOverrides{}
	if kubeContext != "" {
		overrides.CurrentContext = kubeContext
	}

	clientCfg := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loadingRules, overrides)
	restCfg, err := clientCfg.ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("loading kubernetes client config: %w", err)
	}

	return NewClientFromConfig(restCfg)
}

// ResetRESTMapper invalidates cached API discovery so Custom Resources defined by a newly applied CRD wave
// resolve immediately without restarting the process.
func (c *Client) ResetRESTMapper() {
	if c != nil && c.resetFn != nil {
		c.resetFn()
	}
}
