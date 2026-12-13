// Package pipeline executes Kptfile KRM mutator and validator pipelines in memory.
package pipeline

import (
	"context"
	"fmt"
	"path"
	"strconv"
	"strings"

	"github.com/magraef/kiln/internal/krmfn/registry"
	"github.com/magraef/kiln/internal/pkgmodel"
	"github.com/magraef/kiln/internal/secrets"
	"sigs.k8s.io/kustomize/kyaml/fn/framework"
	"sigs.k8s.io/kustomize/kyaml/kio/kioutil"
	"sigs.k8s.io/kustomize/kyaml/yaml"
)

// ValidationError is returned when one or more KRM pipeline functions report error-severity results.
type ValidationError struct {
	Results framework.Results
}

// Error implements the error interface with a concise summary of all error results.
func (e *ValidationError) Error() string {
	var msgs []string
	for _, r := range e.Results {
		if r == nil || r.Severity != framework.Error {
			continue
		}
		msgs = append(msgs, formatResultLine(r))
	}
	if len(msgs) == 0 {
		return "pipeline: validation failed"
	}
	return fmt.Sprintf("pipeline validation failed (%d error(s)):\n  - %s", len(msgs), strings.Join(msgs, "\n  - "))
}

// RunOptions configures a single Kptfile pipeline execution.
type RunOptions struct {
	Overrides []pkgmodel.ConfigOverride
	Decrypter secrets.Decrypter
	// Resolver optionally overrides the Runner's default KRM function resolver for this run.
	Resolver registry.Resolver
}

// RunResult contains the rendered KRM resources and all diagnostic results emitted by the pipeline.
type RunResult struct {
	Items   []*yaml.RNode
	Results framework.Results
}

// HasErrors reports whether any result in RunResult has error severity.
func (r *RunResult) HasErrors() bool {
	for _, res := range r.Results {
		if res != nil && res.Severity == framework.Error {
			return true
		}
	}
	return false
}

// Runner executes Kptfile mutators and validators against loaded packages using an in-process resolver.
type Runner struct {
	resolver registry.Resolver
}

// Option customizes a Runner.
type Option func(*Runner)

// WithRegistry overrides the default in-process KRM function registry.
func WithRegistry(reg *registry.Registry) Option {
	return func(r *Runner) {
		if reg != nil {
			r.resolver = reg
		}
	}
}

// WithResolver overrides the KRM function resolver (for example chaining built-ins with WASM).
func WithResolver(res registry.Resolver) Option {
	return func(r *Runner) {
		if res != nil {
			r.resolver = res
		}
	}
}

// New creates a Runner backed by the default in-process KRM function registry.
func New(opts ...Option) *Runner {
	r := &Runner{
		resolver: registry.Default(),
	}
	for _, opt := range opts {
		opt(r)
	}
	return r
}

// Run executes all mutators and validators declared in pkg.Kptfile (and any nested Kpt subpackages
// depth-first / bottom-up) on an in-memory copy of pkg.Resources.
// It fails closed with *ValidationError whenever any function produces an error-severity Result.
func (r *Runner) Run(ctx context.Context, pkg *pkgmodel.Package, opts RunOptions) (*RunResult, error) {
	if pkg == nil {
		return nil, fmt.Errorf("pipeline: nil package")
	}

	cloned := pkgmodel.ClonePackage(pkg)
	if len(opts.Overrides) > 0 {
		if err := pkgmodel.ApplyConfigOverridesToTree(cloned, opts.Overrides); err != nil {
			return nil, fmt.Errorf("applying config overrides: %w", err)
		}
	}

	res := r.resolver
	if opts.Resolver != nil {
		res = opts.Resolver
	}

	out, err := r.runPackageTree(ctx, cloned, opts.Decrypter, res)
	if err != nil {
		return out, err
	}
	if out.HasErrors() {
		return out, &ValidationError{Results: out.Results}
	}
	return out, nil
}

func (r *Runner) runPackageTree(
	ctx context.Context,
	pkg *pkgmodel.Package,
	dec secrets.Decrypter,
	resolver registry.Resolver,
) (*RunResult, error) {
	out := &RunResult{
		Items:   cloneNodes(pkg.Resources),
		Results: framework.Results{},
	}

	seenResults := map[string]bool{}
	appendResults := func(res framework.Results) {
		for _, item := range res {
			if item == nil {
				continue
			}
			sig := resultSignature(item)
			if seenResults[sig] {
				continue
			}
			seenResults[sig] = true
			out.Results = append(out.Results, item)
		}
	}

	// Execute nested Kpt subpackages depth-first (bottom-up) and bubble their live resources
	// into the parent package with subpath-prefixed `config.kubernetes.io/path` annotations.
	for _, sub := range pkg.Subpackages {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		subRes, err := r.runPackageTree(ctx, sub, dec, resolver)
		if err != nil {
			return nil, fmt.Errorf("subpackage %q: %w", sub.Subpath, err)
		}
		appendResults(subRes.Results)

		relPrefix := sub.Subpath
		if pkg.Subpath != "" {
			relPrefix = strings.TrimPrefix(sub.Subpath, pkg.Subpath+"/")
		}
		for _, item := range pkgmodel.StripLocalConfig(subRes.Items) {
			bubbled := item.Copy()
			if origPath := pkgmodel.PathAnnotation(bubbled); origPath != "" && relPrefix != "" {
				idx, _ := strconv.Atoi(bubbled.GetAnnotations()[kioutil.IndexAnnotation])
				_ = pkgmodel.SetPathAnnotation(bubbled, path.Join(relPrefix, origPath), idx)
			}
			out.Items = append(out.Items, bubbled)
		}
	}

	// Decrypt SOPS-encrypted local-config inputs strictly in memory before executing mutators
	// when a Decrypter is explicitly supplied (e.g. controller reconcile, apply, diff, render --decrypt).
	if dec != nil && secrets.HasEncryptedLocalConfigNodes(out.Items) {
		decrypted, cleanup, err := secrets.DecryptLocalConfigNodes(ctx, dec, out.Items)
		if err != nil {
			return nil, fmt.Errorf("decrypting local-config inputs: %w", err)
		}
		defer cleanup()
		out.Items = decrypted
	}

	if pkg.Kptfile == nil || pkg.Kptfile.Pipeline == nil {
		return out, nil
	}

	// 1. Execute mutators sequentially.
	for _, fn := range pkg.Kptfile.Pipeline.Mutators {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		res, updatedItems, err := r.executeFunction(ctx, resolver, fn, out.Items, false)
		if err != nil {
			return nil, fmt.Errorf("mutator %q (%s): %w", fnDisplayName(fn), fn.Image, err)
		}
		out.Items = updatedItems
		appendResults(res)
	}

	// 2. Execute validators sequentially against a read-only snapshot of mutated items.
	for _, fn := range pkg.Kptfile.Pipeline.Validators {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		res, _, err := r.executeFunction(ctx, resolver, fn, cloneNodes(out.Items), true)
		if err != nil {
			return nil, fmt.Errorf("validator %q (%s): %w", fnDisplayName(fn), fn.Image, err)
		}
		appendResults(res)
	}

	return out, nil
}

func (r *Runner) executeFunction(
	ctx context.Context,
	resolver registry.Resolver,
	fn pkgmodel.Function,
	items []*yaml.RNode,
	isValidator bool,
) (framework.Results, []*yaml.RNode, error) {
	proc, err := resolver.ResolveContext(ctx, fn.Image)
	if err != nil {
		return nil, items, err
	}

	fnCfg, cfgErrResult, err := resolveFunctionConfig(fn, items)
	if err != nil {
		return nil, items, err
	}
	if cfgErrResult != nil {
		return framework.Results{cfgErrResult}, items, nil
	}

	hasFilters := len(fn.Selectors) > 0 || len(fn.Exclude) > 0
	if !hasFilters || isValidator {
		inputItems := items
		if hasFilters {
			inputItems, _ = partitionBySelectors(items, fn.Selectors, fn.Exclude)
		}
		rl := &framework.ResourceList{
			Items:          inputItems,
			FunctionConfig: fnCfg,
		}
		if err := proc.ProcessContext(ctx, rl); err != nil {
			return rl.Results, items, err
		}
		if isValidator {
			return rl.Results, items, nil
		}
		return rl.Results, rl.Items, nil
	}

	selected, unselected := partitionBySelectors(items, fn.Selectors, fn.Exclude)
	rl := &framework.ResourceList{
		Items:          selected,
		FunctionConfig: fnCfg,
	}
	if err := proc.ProcessContext(ctx, rl); err != nil {
		return rl.Results, items, err
	}
	combined := make([]*yaml.RNode, 0, len(unselected)+len(rl.Items))
	combined = append(combined, unselected...)
	combined = append(combined, rl.Items...)
	return rl.Results, combined, nil
}

func resolveFunctionConfig(fn pkgmodel.Function, items []*yaml.RNode) (*yaml.RNode, *framework.Result, error) {
	if strings.TrimSpace(fn.ConfigPath) != "" {
		wantPath := pkgmodel.NormalizePackagePath(fn.ConfigPath)
		for _, item := range items {
			if pkgmodel.PathAnnotation(item) == wantPath {
				return item.Copy(), nil, nil
			}
		}
		return nil, &framework.Result{
			Message:  fmt.Sprintf("functionConfig path %q not found in package", fn.ConfigPath),
			Severity: framework.Error,
			File:     &framework.File{Path: wantPath},
		}, nil
	}

	if len(fn.ConfigMap) > 0 {
		cm := map[string]any{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]any{
				"name": fnDisplayName(fn),
			},
			"data": fn.ConfigMap,
		}
		node, err := pkgmodel.MapToNode(cm)
		if err != nil {
			return nil, nil, fmt.Errorf("building configMap functionConfig: %w", err)
		}
		return node, nil, nil
	}

	return nil, nil, nil
}

func partitionBySelectors(
	items []*yaml.RNode,
	selectors []pkgmodel.Selector,
	excludes []pkgmodel.Selector,
) (selected []*yaml.RNode, unselected []*yaml.RNode) {
	for _, item := range items {
		if item == nil {
			continue
		}
		isSelected := len(selectors) == 0 || matchesAnySelector(item, selectors)
		if isSelected && len(excludes) > 0 && matchesAnySelector(item, excludes) {
			isSelected = false
		}
		if isSelected {
			selected = append(selected, item)
		} else {
			unselected = append(unselected, item)
		}
	}
	return selected, unselected
}

func matchesAnySelector(node *yaml.RNode, selectors []pkgmodel.Selector) bool {
	for _, sel := range selectors {
		if matchesSelector(node, sel) {
			return true
		}
	}
	return false
}

func matchesSelector(node *yaml.RNode, sel pkgmodel.Selector) bool {
	if sel.APIVersion != "" && node.GetApiVersion() != sel.APIVersion {
		return false
	}
	if sel.Kind != "" && node.GetKind() != sel.Kind {
		return false
	}
	if sel.Name != "" && node.GetName() != sel.Name {
		return false
	}
	if sel.Namespace != "" && node.GetNamespace() != sel.Namespace {
		return false
	}
	if len(sel.Labels) > 0 {
		labels := node.GetLabels()
		for k, v := range sel.Labels {
			if labels[k] != v {
				return false
			}
		}
	}
	if len(sel.Annotations) > 0 {
		annos := node.GetAnnotations()
		for k, v := range sel.Annotations {
			if annos[k] != v {
				return false
			}
		}
	}
	return true
}

func cloneNodes(nodes []*yaml.RNode) []*yaml.RNode {
	out := make([]*yaml.RNode, 0, len(nodes))
	for _, n := range nodes {
		if n == nil {
			continue
		}
		out = append(out, n.Copy())
	}
	return out
}

func fnDisplayName(fn pkgmodel.Function) string {
	if fn.Name != "" {
		return fn.Name
	}
	return registry.NormalizeImageBase(fn.Image)
}

func formatResultLine(r *framework.Result) string {
	var parts []string
	if r.File != nil && r.File.Path != "" {
		parts = append(parts, r.File.Path)
	}
	if r.ResourceRef != nil && r.ResourceRef.Kind != "" {
		parts = append(parts, r.ResourceRef.Kind+"/"+r.ResourceRef.Name)
	}
	if r.Field != nil && r.Field.Path != "" {
		parts = append(parts, r.Field.Path)
	}
	if len(parts) == 0 {
		return r.Message
	}
	return fmt.Sprintf("[%s] %s", strings.Join(parts, " "), r.Message)
}

func resultSignature(r *framework.Result) string {
	var b strings.Builder
	b.WriteString(string(r.Severity))
	b.WriteByte('|')
	if r.ResourceRef != nil {
		b.WriteString(r.ResourceRef.Kind)
		b.WriteByte('/')
		b.WriteString(r.ResourceRef.Namespace)
		b.WriteByte('/')
		b.WriteString(r.ResourceRef.Name)
	}
	b.WriteByte('|')
	if r.Field != nil {
		b.WriteString(r.Field.Path)
	}
	b.WriteByte('|')
	b.WriteString(r.Message)
	return b.String()
}
