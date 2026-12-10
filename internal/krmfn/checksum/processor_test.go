package checksum_test

import (
	"testing"

	"github.com/magraef/kiln/internal/krmfn/checksum"
	"sigs.k8s.io/kustomize/kyaml/fn/framework"
	"sigs.k8s.io/kustomize/kyaml/yaml"
)

func TestPodChecksumRecomputesOnConfigMapChange(t *testing.T) {
	t.Parallel()

	cm1, err := yaml.Parse(`apiVersion: v1
kind: ConfigMap
metadata:
  name: grafana-config
  namespace: monitoring
data:
  grafana.ini: |
    [server]
    root_url = http://localhost:3000
`)
	if err != nil {
		t.Fatalf("parse cm1: %v", err)
	}

	deploy, err := yaml.Parse(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: grafana
  namespace: monitoring
  annotations:
    kiln.dev/checksum-targets: config
spec:
  template:
    metadata:
      annotations:
        checksum/config: "0000000000000000000000000000000000000000000000000000000000000000"
    spec:
      containers:
        - name: grafana
          image: grafana/grafana:11.0.0
`)
	if err != nil {
		t.Fatalf("parse deploy: %v", err)
	}

	proc := checksum.New()

	rl1 := &framework.ResourceList{Items: []*yaml.RNode{cm1.Copy(), deploy.Copy()}}
	if err := proc.Process(rl1); err != nil {
		t.Fatalf("Process #1: %v", err)
	}
	hash1 := readPodAnnotation(t, rl1.Items[1], "checksum/config")
	if len(hash1) != 64 || hash1 == "0000000000000000000000000000000000000000000000000000000000000000" {
		t.Fatalf("expected recomputed 64-char sha256, got %q", hash1)
	}

	cm2, _ := yaml.Parse(`apiVersion: v1
kind: ConfigMap
metadata:
  name: grafana-config
  namespace: monitoring
data:
  grafana.ini: |
    [server]
    root_url = https://grafana.example.com
`)
	rl2 := &framework.ResourceList{Items: []*yaml.RNode{cm2, deploy.Copy()}}
	if err := proc.Process(rl2); err != nil {
		t.Fatalf("Process #2: %v", err)
	}
	hash2 := readPodAnnotation(t, rl2.Items[1], "checksum/config")
	if hash2 == hash1 {
		t.Errorf("expected checksum/config to change when ConfigMap data changed, stayed %q", hash1)
	}
}

func readPodAnnotation(t *testing.T, node *yaml.RNode, key string) string {
	t.Helper()
	annos, err := node.Pipe(yaml.Lookup("spec", "template", "metadata", "annotations", key))
	if err != nil || annos == nil {
		t.Fatalf("missing pod annotation %q: %v", key, err)
	}
	return yaml.GetValue(annos)
}
