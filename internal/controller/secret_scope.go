package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// DefaultGlobalSecretNamespace is the default controller namespace whose Secrets
// may be referenced globally across namespaces.
const DefaultGlobalSecretNamespace = "kiln-system"

// ErrCrossNamespaceSecretDenied is returned when a resource attempts to reference
// a Secret in another user's namespace (neither its own namespace nor the global namespace).
var ErrCrossNamespaceSecretDenied = errors.New("controller: cross-namespace secret reference denied")

// ResolveSecretNamespace validates and resolves the target namespace for a Secret reference.
// A resource in ownerNS may reference Secrets in ownerNS or in globalNS (default kiln-system),
// and is denied from referencing Secrets in any other namespace.
func ResolveSecretNamespace(ownerNS, refNS, globalNS string) (string, error) {
	owner := strings.TrimSpace(ownerNS)
	ref := strings.TrimSpace(refNS)
	global := strings.TrimSpace(globalNS)
	if global == "" {
		global = DefaultGlobalSecretNamespace
	}
	if ref == "" || ref == owner {
		return owner, nil
	}
	if ref == global {
		return global, nil
	}
	return "", fmt.Errorf(
		"%w: resource in namespace %q cannot reference secret in namespace %q (only own namespace or global namespace %q is allowed)",
		ErrCrossNamespaceSecretDenied,
		owner,
		ref,
		global,
	)
}

type deploymentNamespaceCtxKey struct{}

// WithDeploymentNamespace attaches the reconciling PackageDeployment's namespace to ctx
// so FunctionSourceAuthorizer can optionally evaluate user-namespace FunctionSources.
func WithDeploymentNamespace(ctx context.Context, namespace string) context.Context {
	return context.WithValue(ctx, deploymentNamespaceCtxKey{}, strings.TrimSpace(namespace))
}

// DeploymentNamespaceFromContext returns the PackageDeployment namespace attached to ctx, if any.
func DeploymentNamespaceFromContext(ctx context.Context) string {
	if v, ok := ctx.Value(deploymentNamespaceCtxKey{}).(string); ok {
		return v
	}
	return ""
}
