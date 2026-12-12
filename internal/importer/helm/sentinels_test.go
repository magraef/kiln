package helm_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	"github.com/magraef/kiln/internal/importer/helm"
)

func TestDualProbeSentinelDisambiguation(t *testing.T) {
	t.Parallel()

	fSpec := kilnv1alpha1.FeatureSpec{
		Params: map[string]kilnv1alpha1.ParamSpec{
			"replicas": {
				HelmPath: "replicas",
				Type:     "integer",
				Default:  1,
			},
			"host": {
				HelmPath: "ingress.hosts[0].host",
				Type:     "string",
				Format:   "hostname",
			},
		},
	}

	bindings := helm.BuildSentinelBindings("ingress", fSpec)
	if len(bindings) != 2 {
		t.Fatalf("expected 2 bindings, got %d", len(bindings))
	}

	valsA, err := helm.InjectSentinels(map[string]any{}, fSpec, bindings, false, nil)
	if err != nil {
		t.Fatalf("InjectSentinels probe A failed: %v", err)
	}
	valsB, err := helm.InjectSentinels(map[string]any{}, fSpec, bindings, true, nil)
	if err != nil {
		t.Fatalf("InjectSentinels probe B failed: %v", err)
	}

	repA, _ := helm.GetHelmPath(valsA, "replicas")
	repB, _ := helm.GetHelmPath(valsB, "replicas")
	hostA, _ := helm.GetHelmPath(valsA, "ingress.hosts[0].host")
	hostB, _ := helm.GetHelmPath(valsB, "ingress.hosts[0].host")

	docA := map[string]any{
		"replicas":             repA,
		"revisionHistoryLimit": 31811, // Coincidental match with Probe A only; Probe B stays 31811!
		"callbackURL":          "https://" + hostA.(string) + "/oauth/callback",
	}
	docB := map[string]any{
		"replicas":             repB,
		"revisionHistoryLimit": 31811, // Unchanged in Probe B -> must NOT become ${params.replicas}!
		"callbackURL":          "https://" + hostB.(string) + "/oauth/callback",
	}

	parameterized := helm.ParameterizeValue(docA, docB, bindings).(map[string]any)
	if parameterized["replicas"] != "${params.replicas}" {
		t.Errorf("expected replicas=${params.replicas}, got %v", parameterized["replicas"])
	}
	if parameterized["revisionHistoryLimit"] != 31811 {
		t.Errorf("expected coincidental constant 31811 to remain untouched, got %v", parameterized["revisionHistoryLimit"])
	}
	if parameterized["callbackURL"] != "https://${params.host}/oauth/callback" {
		t.Errorf("expected URL interpolation https://${params.host}/oauth/callback, got %v", parameterized["callbackURL"])
	}
}

func TestFetcherRejectsArchiveDigestMismatch(t *testing.T) {
	t.Parallel()

	tgzBytes, _ := buildGrafanaFixtureArchive(t, "1.0.0", false)
	bogusDigest := strings.Repeat("a", 64)
	srv := newChartRepoServer(t, map[string][]byte{
		"grafana-1.0.0.tgz": tgzBytes,
	}, `apiVersion: v1
entries:
  grafana:
    - name: grafana
      version: 1.0.0
      digest: sha256:`+bogusDigest+`
      urls:
        - charts/grafana-1.0.0.tgz
`)

	fetcher := helm.NewFetcher(helm.WithHTTPClient(&http.Client{Transport: srv.Client().Transport}))
	_, err := fetcher.Fetch(context.Background(), helm.ChartSource{
		Repo:    srv.URL,
		Chart:   "grafana",
		Version: "1.0.0",
	})
	if err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Fatalf("expected sha256 mismatch error, got: %v", err)
	}
}

func TestInjectSentinelsPreservesNullableBooleanDefaults(t *testing.T) {
	t.Parallel()

	fSpec := kilnv1alpha1.FeatureSpec{
		Params: map[string]kilnv1alpha1.ParamSpec{
			"hostUsers": {
				HelmPath: "deployment.hostUsers",
				Type:     "boolean",
				Default:  false,
			},
			"omittedFlag": {
				HelmPath: "deployment.omittedFlag",
				Type:     "boolean",
				Default:  false,
			},
			"explicitFalse": {
				HelmPath: "deployment.explicitFalse",
				Type:     "boolean",
				Default:  false,
			},
			"explicitTrue": {
				HelmPath: "deployment.explicitTrue",
				Type:     "boolean",
				Default:  true,
			},
		},
	}

	baseValues := map[string]any{
		"deployment": map[string]any{
			"hostUsers":     nil,
			"explicitFalse": false,
			"explicitTrue":  true,
		},
	}

	// Default (false) render must preserve nil/omitted booleans instead of coercing them to false.
	defaultVals, err := helm.InjectSentinels(baseValues, fSpec, nil, false, map[string]bool{
		"hostUsers":     false,
		"omittedFlag":   false,
		"explicitFalse": false,
		"explicitTrue":  true,
	})
	if err != nil {
		t.Fatalf("InjectSentinels default failed: %v", err)
	}
	if got, exists := helm.GetHelmPath(defaultVals, "deployment.hostUsers"); !exists || got != nil {
		t.Errorf("expected deployment.hostUsers to remain nil, got exists=%v val=%#v", exists, got)
	}
	if got, exists := helm.GetHelmPath(defaultVals, "deployment.omittedFlag"); exists {
		t.Errorf("expected deployment.omittedFlag to remain absent, got %#v", got)
	}
	if got, exists := helm.GetHelmPath(defaultVals, "deployment.explicitFalse"); !exists || got != false {
		t.Errorf("expected deployment.explicitFalse to remain false, got exists=%v val=%#v", exists, got)
	}

	// Flipping a nullable boolean to true (or explicit true to false) must still inject the override.
	flippedVals, err := helm.InjectSentinels(baseValues, fSpec, nil, false, map[string]bool{
		"hostUsers":    true,
		"omittedFlag":  true,
		"explicitTrue": false,
	})
	if err != nil {
		t.Fatalf("InjectSentinels flipped failed: %v", err)
	}
	if got, _ := helm.GetHelmPath(flippedVals, "deployment.hostUsers"); got != true {
		t.Errorf("expected deployment.hostUsers=true when overridden, got %#v", got)
	}
	if got, _ := helm.GetHelmPath(flippedVals, "deployment.omittedFlag"); got != true {
		t.Errorf("expected deployment.omittedFlag=true when overridden, got %#v", got)
	}
	if got, _ := helm.GetHelmPath(flippedVals, "deployment.explicitTrue"); got != false {
		t.Errorf("expected deployment.explicitTrue=false when overridden, got %#v", got)
	}
}
