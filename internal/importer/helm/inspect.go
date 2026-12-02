package helm

import (
	"context"
	"fmt"
	"sort"
	"strings"
)

// Inspect analyzes an upstream Helm chart without writing files, reporting CRDs, hooks,
// template hazards (`lookup`, non-determinism, `sha256sum`), and candidate extractable features.
func (a *Adapter) Inspect(ctx context.Context, spec InspectSpec) (*InspectionReport, error) {
	loaded, err := a.chartFetcher().Fetch(ctx, spec.Source)
	if err != nil {
		return nil, fmt.Errorf("fetching chart for inspection: %w", err)
	}

	chrt := loaded.Chart
	hazards := ScanTemplates(chrt)

	kubeVer := strings.TrimSpace(spec.KubeVersion)
	if kubeVer == "" {
		kubeVer = a.defaultKubeVer()
	}
	ns := strings.TrimSpace(spec.Namespace)
	if ns == "" {
		ns = "default"
	}

	req := RenderRequest{
		ReleaseName: chrt.Name(),
		Namespace:   ns,
		KubeVersion: kubeVer,
		Values:      map[string]any{},
		IncludeCRDs: true,
		IsStrict:    false,
	}

	rawOut, nonDetDiags, err := CheckDeterminism(chrt, req, NonDetPolicyWarn)
	if err != nil {
		return nil, fmt.Errorf("rendering chart during inspection: %w", err)
	}

	nonDetTemplates := make([]string, 0, len(nonDetDiags))
	for _, d := range nonDetDiags {
		if d.Resource != "" {
			nonDetTemplates = append(nonDetTemplates, d.Resource)
		}
	}
	sort.Strings(nonDetTemplates)

	crds, err := catalogCRDs(rawOut)
	if err != nil {
		return nil, err
	}

	normSet, err := NormalizeRender(rawOut, NormalizeOptions{
		Namespace:       ns,
		CreateNamespace: false,
		IncludeTests:    true,
		HookPolicy:      HookPolicyStrip,
	})
	if err != nil {
		return nil, fmt.Errorf("normalizing chart during inspection: %w", err)
	}

	hooks := append([]HookInfo{}, normSet.HooksFound...)
	sort.Slice(hooks, func(i, j int) bool {
		if hooks[i].Kind != hooks[j].Kind {
			return hooks[i].Kind < hooks[j].Kind
		}
		return hooks[i].Name < hooks[j].Name
	})

	candidates := DiscoverCandidateFeatures(chrt, loaded.RawValuesYAML)

	var appVer, desc string
	if chrt.Metadata != nil {
		appVer = chrt.Metadata.AppVersion
		desc = chrt.Metadata.Description
	}

	return &InspectionReport{
		ChartName:         chrt.Name(),
		ChartVersion:      loaded.ResolvedVersion,
		AppVersion:        appVer,
		Description:       desc,
		Digest:            loaded.Digest,
		CRDs:              crds,
		Hooks:             hooks,
		LookupTemplates:   hazards.LookupTemplates,
		HasChecksumIdiom:  hazards.HasChecksumIdiom || normSet.HasChecksumTargets,
		NonDeterministic:  nonDetTemplates,
		CandidateFeatures: candidates,
	}, nil
}

func catalogCRDs(raw *RawRenderOutput) ([]CRDInfo, error) {
	seen := map[string]CRDInfo{}

	for _, content := range raw.CRDs {
		nodes, err := parseYAMLNodes(content)
		if err != nil {
			return nil, fmt.Errorf("parsing crds/ manifest: %w", err)
		}
		for _, n := range nodes {
			if n.GetKind() == "CustomResourceDefinition" && n.GetName() != "" {
				seen[n.GetName()] = CRDInfo{
					Name:   n.GetName(),
					Origin: "crds/",
				}
			}
		}
	}

	for _, content := range raw.Manifests {
		nodes, err := parseYAMLNodes(content)
		if err != nil {
			return nil, fmt.Errorf("parsing templates/ manifest: %w", err)
		}
		for _, n := range nodes {
			if n.GetKind() == "CustomResourceDefinition" && n.GetName() != "" {
				if _, already := seen[n.GetName()]; !already {
					seen[n.GetName()] = CRDInfo{
						Name:   n.GetName(),
						Origin: "templates/",
					}
				}
			}
		}
	}

	out := make([]CRDInfo, 0, len(seen))
	for _, info := range seen {
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Name < out[j].Name
	})
	return out, nil
}
