// Package wasm executes custom user-authored WASI (wasm32-wasip1) KRM functions
// in-process inside a pure-Go wazero sandbox with zero container or CGO dependencies.
package wasm

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"
	"time"
)

var (
	// ErrPolicyDenied is returned when a WASM image violates trust policy (disabled, unlisted registry, or unpinned digest).
	ErrPolicyDenied = errors.New("wasm: function denied by policy")
	// ErrTimeout is returned when a WASM function exceeds Policy.Timeout.
	ErrTimeout = errors.New("wasm: execution timed out")
	// ErrOutputLimitExceeded is returned when a WASM function writes more than Policy.MaxOutputBytes to stdout.
	ErrOutputLimitExceeded = errors.New("wasm: stdout output limit exceeded")
	// ErrSecretPolicyDenied is returned when SecretPolicyDeny blocks passing Secrets to a WASM function.
	ErrSecretPolicyDenied = errors.New("wasm: secret policy denies passing Secret resources to external function")
)

// SecretPolicy controls how Kubernetes Secret resources are handled across the WASM trust boundary.
type SecretPolicy string

const (
	// SecretPolicyDeny fails closed if any Secret resource is present when invoking a WASM function.
	SecretPolicyDeny SecretPolicy = "deny"
	// SecretPolicyRedact strips Secret resources before invoking WASM and restores them afterward.
	SecretPolicyRedact SecretPolicy = "redact"
	// SecretPolicyAllow passes all resources (including Secrets) to the WASM function.
	SecretPolicyAllow SecretPolicy = "allow"
)

// ParseSecretPolicy validates a secret policy string.
func ParseSecretPolicy(raw string) (SecretPolicy, error) {
	switch SecretPolicy(strings.ToLower(strings.TrimSpace(raw))) {
	case "", SecretPolicyRedact:
		return SecretPolicyRedact, nil
	case SecretPolicyDeny:
		return SecretPolicyDeny, nil
	case SecretPolicyAllow:
		return SecretPolicyAllow, nil
	default:
		return "", fmt.Errorf("invalid wasm secret policy %q (expected redact, deny, or allow)", raw)
	}
}

// Policy defines security, resource, and supply-chain limits for WASM KRM functions.
type Policy struct {
	Enabled           bool
	AllowedRegistries []string
	RequireDigest     bool
	Timeout           time.Duration
	MaxMemoryPages    uint32 // 64 KiB per WASM linear memory page
	MaxWasmBytes      int64
	MaxOutputBytes    int64
	MaxStderrBytes    int64
	MaxCachedModules  int
	SecretPolicy      SecretPolicy
}

// DefaultControllerPolicy returns hardened defaults for the in-cluster kilnd controller.
func DefaultControllerPolicy() Policy {
	return Policy{
		Enabled:          false,
		RequireDigest:    true,
		Timeout:          5 * time.Second,
		MaxMemoryPages:   1024, // 64 MiB
		MaxWasmBytes:     16 << 20,
		MaxOutputBytes:   16 << 20,
		MaxStderrBytes:   256 << 10,
		MaxCachedModules: 32,
		SecretPolicy:     SecretPolicyRedact,
	}
}

// DefaultCLIPolicy returns developer-friendly defaults for the local kiln CLI.
func DefaultCLIPolicy() Policy {
	return Policy{
		Enabled:           false,
		AllowedRegistries: []string{"*"},
		RequireDigest:     false,
		Timeout:           15 * time.Second,
		MaxMemoryPages:    2048, // 128 MiB
		MaxWasmBytes:      32 << 20,
		MaxOutputBytes:    16 << 20,
		MaxStderrBytes:    256 << 10,
		MaxCachedModules:  32,
		SecretPolicy:      SecretPolicyRedact,
	}
}

// Normalize fills zero-valued resource limits with safe defaults.
func (p Policy) Normalize() Policy {
	if p.Timeout <= 0 {
		p.Timeout = 5 * time.Second
	}
	if p.MaxMemoryPages == 0 {
		p.MaxMemoryPages = 1024
	}
	if p.MaxWasmBytes <= 0 {
		p.MaxWasmBytes = 16 << 20
	}
	if p.MaxOutputBytes <= 0 {
		p.MaxOutputBytes = 16 << 20
	}
	if p.MaxStderrBytes <= 0 {
		p.MaxStderrBytes = 256 << 10
	}
	if p.MaxCachedModules <= 0 {
		p.MaxCachedModules = 32
	}
	if p.SecretPolicy == "" {
		p.SecretPolicy = SecretPolicyRedact
	}
	return p
}

var pinnedDigestRe = regexp.MustCompile(`@sha256:[0-9a-fA-F]{64}$`)

// HasPinnedDigest reports whether image ends with an immutable @sha256:<64-hex> digest.
func HasPinnedDigest(image string) bool {
	return pinnedDigestRe.MatchString(strings.TrimPrefix(strings.TrimSpace(image), "oci://"))
}

// MatchImageGlob reports whether image matches a registry/repository glob pattern
// (such as "ghcr.io/acme/kiln-fn/*" or "*").
func MatchImageGlob(pattern, image string) bool {
	return matchImageGlob(strings.TrimSpace(pattern), strings.TrimPrefix(strings.TrimSpace(image), "oci://"))
}

// CheckImage verifies whether a remote WASM OCI image reference satisfies trust policy.
func (p Policy) CheckImage(image string) error {
	if !p.Enabled {
		return fmt.Errorf("%w: WASM functions are disabled (pass --wasm-enable to opt in)", ErrPolicyDenied)
	}
	trimmed := strings.TrimPrefix(strings.TrimSpace(image), "oci://")
	if trimmed == "" {
		return fmt.Errorf("%w: empty image reference", ErrPolicyDenied)
	}
	if p.RequireDigest && !pinnedDigestRe.MatchString(trimmed) {
		return fmt.Errorf("%w: image %q must be pinned by @sha256:<digest>", ErrPolicyDenied, image)
	}
	if len(p.AllowedRegistries) == 0 {
		return fmt.Errorf("%w: no allowed registries configured for %q", ErrPolicyDenied, image)
	}
	for _, pattern := range p.AllowedRegistries {
		if matchImageGlob(strings.TrimSpace(pattern), trimmed) {
			return nil
		}
	}
	return fmt.Errorf("%w: image %q does not match allowed registries %v", ErrPolicyDenied, image, p.AllowedRegistries)
}

func matchImageGlob(pattern, image string) bool {
	if pattern == "" {
		return false
	}
	if pattern == "*" || pattern == "**" {
		return true
	}
	// Strip @digest and :tag from image when matching repository prefix globs.
	base := image
	if idx := strings.IndexByte(base, '@'); idx >= 0 {
		base = base[:idx]
	}
	if lastSlash := strings.LastIndexByte(base, '/'); lastSlash >= 0 {
		if colon := strings.LastIndexByte(base, ':'); colon > lastSlash {
			base = base[:colon]
		}
	}

	if strings.HasSuffix(pattern, "/*") {
		prefix := strings.TrimSuffix(pattern, "*")
		if strings.HasPrefix(base, prefix) {
			return true
		}
	}
	if strings.HasSuffix(pattern, "/**") {
		prefix := strings.TrimSuffix(pattern, "**")
		if strings.HasPrefix(base, prefix) {
			return true
		}
	}
	if matched, err := path.Match(pattern, base); err == nil && matched {
		return true
	}
	if matched, err := path.Match(pattern, image); err == nil && matched {
		return true
	}
	return pattern == base || pattern == image
}
