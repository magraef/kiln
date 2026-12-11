package helm

import (
	"fmt"
	"sort"
	"strings"

	"github.com/magraef/kiln/internal/importer"
	"helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/engine"
)

// RenderRequest configures a single deterministic client-only Helm render invocation.
type RenderRequest struct {
	ReleaseName string
	Namespace   string
	KubeVersion string
	APIVersions []string
	Values      map[string]any
	IncludeCRDs bool
	IsStrict    bool
}

// RawRenderOutput holds raw rendered manifest files and CRD manifests from a single render pass.
type RawRenderOutput struct {
	Manifests map[string]string
	CRDs      map[string]string
}

// RenderChart executes Helm's template engine in strict client-only mode (no Kubernetes REST config)
// on an isolated clone of chrt so dependency filtering never mutates the caller's chart instance.
func RenderChart(chrt *chart.Chart, req RenderRequest) (*RawRenderOutput, error) {
	cloned := cloneChart(chrt)

	vals := CloneMap(req.Values)
	if err := chartutil.ProcessDependenciesWithMerge(cloned, vals); err != nil {
		return nil, fmt.Errorf("processing chart dependencies: %w", err)
	}

	caps, err := buildCapabilities(req.KubeVersion, req.APIVersions)
	if err != nil {
		return nil, err
	}

	relOpts := chartutil.ReleaseOptions{
		Name:      req.ReleaseName,
		Namespace: req.Namespace,
		Revision:  1,
		IsInstall: true,
		IsUpgrade: false,
	}

	renderVals, err := chartutil.ToRenderValuesWithSchemaValidation(cloned, vals, relOpts, caps, true)
	if err != nil {
		return nil, fmt.Errorf("coalescing render values: %w", err)
	}

	eng := engine.Engine{
		Strict:   req.IsStrict,
		LintMode: false,
	}
	rendered, err := eng.Render(cloned, renderVals)
	if err != nil {
		return nil, fmt.Errorf("rendering helm templates: %w", err)
	}

	cleaned := make(map[string]string, len(rendered))
	for name, content := range rendered {
		base := strings.ToLower(name)
		if strings.HasSuffix(base, "notes.txt") || strings.HasPrefix(filepathBase(name), "_") {
			continue
		}
		if strings.TrimSpace(content) == "" {
			continue
		}
		cleaned[name] = content
	}

	crds := map[string]string{}
	if req.IncludeCRDs {
		collectCRDsRecursive(cloned, crds)
	}

	return &RawRenderOutput{
		Manifests: cleaned,
		CRDs:      crds,
	}, nil
}

// CheckDeterminism performs two consecutive client-only renders and compares every output template,
// catching functions such as `randAlphaNum`, `uuidv4`, `now`, and `genSelfSignedCert`.
func CheckDeterminism(
	chrt *chart.Chart,
	req RenderRequest,
	policy NonDetPolicy,
) (*RawRenderOutput, []importer.Diagnostic, error) {
	first, err := RenderChart(chrt, req)
	if err != nil {
		return nil, nil, err
	}
	if policy == NonDetPolicyIgnore {
		return first, []importer.Diagnostic{}, nil
	}

	second, err := RenderChart(chrt, req)
	if err != nil {
		return nil, nil, err
	}

	diffs := diffRenderedTemplates(first.Manifests, second.Manifests)
	if len(diffs) == 0 {
		return first, []importer.Diagnostic{}, nil
	}

	if policy == NonDetPolicyError {
		return nil, nil, fmt.Errorf("%w: templates [%s]", ErrNonDeterministicChart, strings.Join(diffs, ", "))
	}

	diags := make([]importer.Diagnostic, 0, len(diffs))
	for _, tmplName := range diffs {
		diags = append(diags, importer.Diagnostic{
			Severity: importer.SeverityWarning,
			Resource: tmplName,
			Message: fmt.Sprintf(
				"template %q produced different output across consecutive renders (likely randAlphaNum/now/genSelfSignedCert); replace dynamic secrets with sops or cert-manager",
				tmplName,
			),
		})
	}
	return first, diags, nil
}

func diffRenderedTemplates(a, b map[string]string) []string {
	seen := map[string]bool{}
	var changed []string
	for k, va := range a {
		seen[k] = true
		if vb, ok := b[k]; !ok || va != vb {
			changed = append(changed, k)
		}
	}
	for k := range b {
		if !seen[k] {
			changed = append(changed, k)
		}
	}
	sort.Strings(changed)
	return changed
}

func buildCapabilities(kubeVersion string, extraAPIVersions []string) (*chartutil.Capabilities, error) {
	ver := strings.TrimSpace(kubeVersion)
	if ver == "" {
		ver = DefaultKubeVersion
	}
	parsedVer, err := chartutil.ParseKubeVersion(ver)
	if err != nil {
		return nil, fmt.Errorf("parsing kube version %q: %w", ver, err)
	}

	apiSet := make(chartutil.VersionSet, 0, len(chartutil.DefaultVersionSet)+len(extraAPIVersions))
	apiSet = append(apiSet, chartutil.DefaultVersionSet...)
	for _, av := range extraAPIVersions {
		trimmed := strings.TrimSpace(av)
		if trimmed != "" {
			apiSet = append(apiSet, trimmed)
		}
	}

	return &chartutil.Capabilities{
		KubeVersion: *parsedVer,
		APIVersions: apiSet,
		HelmVersion: chartutil.DefaultCapabilities.HelmVersion,
	}, nil
}

func collectCRDsRecursive(chrt *chart.Chart, dst map[string]string) {
	for _, crdObj := range chrt.CRDObjects() {
		key := chrt.ChartFullPath() + "/" + crdObj.Filename
		if crdObj.File != nil && len(crdObj.File.Data) > 0 {
			dst[key] = string(crdObj.File.Data)
		}
	}
	for _, sub := range chrt.Dependencies() {
		collectCRDsRecursive(sub, dst)
	}
}

func cloneChart(src *chart.Chart) *chart.Chart {
	if src == nil {
		return nil
	}
	cp := *src
	if src.Metadata != nil {
		metaCopy := *src.Metadata
		if src.Metadata.Dependencies != nil {
			deps := make([]*chart.Dependency, len(src.Metadata.Dependencies))
			for i, d := range src.Metadata.Dependencies {
				if d != nil {
					dCopy := *d
					deps[i] = &dCopy
				}
			}
			metaCopy.Dependencies = deps
		}
		cp.Metadata = &metaCopy
	}
	cp.Values = CloneMap(src.Values)

	if subs := src.Dependencies(); len(subs) > 0 {
		clonedSubs := make([]*chart.Chart, 0, len(subs))
		for _, sub := range subs {
			clonedSub := cloneChart(sub)
			clonedSubs = append(clonedSubs, clonedSub)
		}
		cp.SetDependencies(clonedSubs...)
	}
	return &cp
}

func filepathBase(slashPath string) string {
	idx := strings.LastIndexByte(slashPath, '/')
	if idx < 0 {
		return slashPath
	}
	return slashPath[idx+1:]
}
