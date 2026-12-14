package applyfeature_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/magraef/kiln/internal/krmfn/applyfeature"
	"github.com/magraef/kiln/internal/pkgmodel"
	"sigs.k8s.io/kustomize/kyaml/fn/framework"
	"sigs.k8s.io/kustomize/kyaml/yaml"
)

func TestProcessor_EnableDisableIdempotentRoundTrip(t *testing.T) {
	t.Parallel()

	defNode := mustParseNode(t, `apiVersion: fn.kiln.dev/v1alpha1
kind: FeatureDefinition
metadata:
  name: server-ingress
  annotations:
    config.kubernetes.io/local-config: "true"
spec:
  description: Expose Argo server via Ingress
  schema:
    openAPIV3Schema:
      type: object
      required:
        - host
      properties:
        host:
          type: string
          format: hostname
        replicas:
          type: integer
          default: 2
        tls:
          type: object
          properties:
            enabled:
              type: boolean
              default: false
            secretName:
              type: string
              default: ""
      x-kubernetes-validations:
        - rule: "!self.tls.enabled || size(self.tls.secretName) > 0"
          message: "params.tls.secretName is required when params.tls.enabled is true"
  resources:
    - template:
        apiVersion: networking.k8s.io/v1
        kind: Ingress
        metadata:
          name: argo-server
          namespace: argo
          annotations:
            kiln.dev/feature: server-ingress
        spec:
          rules:
            - host: ${params.host}
              http:
                paths:
                  - path: /
                    pathType: Prefix
                    backend:
                      service:
                        name: argo-server
                        port:
                          number: 2746
      patches:
        - when: params.tls.enabled
          op: set
          path: spec.tls
          value:
            - hosts:
                - ${params.host}
              secretName: ${params.tls.secretName}
  mutations:
    - target:
        apiVersion: apps/v1
        kind: Deployment
        namespace: argo
        name: argo-server
      op: set
      path: spec.replicas
      value: ${params.replicas}
      defaultValue: 1
    - target:
        apiVersion: apps/v1
        kind: Deployment
        namespace: argo
        name: argo-server
      op: listAppend
      path: spec.template.spec.containers[name=argo-server].env[name=EXTERNAL_URL]
      value:
        name: EXTERNAL_URL
        value: https://${params.host}
`, "functions/feature-server-ingress.yaml")

	deployNode := mustParseNode(t, `apiVersion: apps/v1
kind: Deployment
metadata:
  name: argo-server
  namespace: argo
spec:
  replicas: 1
  template:
    spec:
      containers:
        - name: argo-server
          image: quay.io/argoproj/argocli:v3.5.0
          env:
            - name: BASE_ENV
              value: ok
`, "resources/deployment-argo-server.yaml")

	enabledCfg := mustParseNode(t, `apiVersion: fn.kiln.dev/v1alpha1
kind: ApplyFeature
metadata:
  name: server-ingress
  annotations:
    config.kubernetes.io/local-config: "true"
spec:
  definitionRef: functions/feature-server-ingress.yaml
  enabled: true
  params:
    host: argo.example.com
    replicas: 3
    tls:
      enabled: true
      secretName: argo-tls
`, "config/server-ingress.yaml")

	disabledCfg := mustParseNode(t, `apiVersion: fn.kiln.dev/v1alpha1
kind: ApplyFeature
metadata:
  name: server-ingress
  annotations:
    config.kubernetes.io/local-config: "true"
spec:
  definitionRef: functions/feature-server-ingress.yaml
  enabled: false
  params:
    host: argo.example.com
    replicas: 3
    tls:
      enabled: true
      secretName: argo-tls
`, "config/server-ingress.yaml")

	proc := applyfeature.New()

	// Step 1: Enable
	rl := &framework.ResourceList{
		Items:          []*yaml.RNode{defNode.Copy(), deployNode.Copy()},
		FunctionConfig: enabledCfg.Copy(),
	}
	if err := proc.Process(rl); err != nil {
		t.Fatalf("Process(enable #1) failed: %v", err)
	}
	if len(rl.Results) != 0 {
		t.Fatalf("expected 0 results on valid enable, got %+v", rl.Results)
	}
	render1, err := pkgmodel.FormatResources(pkgmodel.StripLocalConfig(rl.Items))
	if err != nil {
		t.Fatalf("FormatResources #1: %v", err)
	}
	out1 := string(render1)
	if !strings.Contains(out1, "kind: Ingress") || !strings.Contains(out1, "secretName: argo-tls") {
		t.Errorf("expected synthesized Ingress with TLS, got:\n%s", out1)
	}
	if !strings.Contains(out1, "replicas: 3\n") {
		t.Errorf("expected native integer `replicas: 3`, got:\n%s", out1)
	}
	if !strings.Contains(out1, "value: https://argo.example.com") {
		t.Errorf("expected appended env var with interpolated host, got:\n%s", out1)
	}

	// Step 2: Disable
	rl.FunctionConfig = disabledCfg.Copy()
	if err := proc.Process(rl); err != nil {
		t.Fatalf("Process(disable) failed: %v", err)
	}
	renderDisabled, err := pkgmodel.FormatResources(pkgmodel.StripLocalConfig(rl.Items))
	if err != nil {
		t.Fatalf("FormatResources(disabled): %v", err)
	}
	if strings.Contains(string(renderDisabled), "kind: Ingress") {
		t.Errorf("expected Ingress removed on disable, got:\n%s", string(renderDisabled))
	}
	if !strings.Contains(string(renderDisabled), "replicas: 1\n") {
		t.Errorf("expected replicas reverted to 1 on disable, got:\n%s", string(renderDisabled))
	}
	if strings.Contains(string(renderDisabled), "EXTERNAL_URL") {
		t.Errorf("expected appended EXTERNAL_URL removed on disable, got:\n%s", string(renderDisabled))
	}

	// Step 3: Re-enable -> byte-identical output!
	rl.FunctionConfig = enabledCfg.Copy()
	if err := proc.Process(rl); err != nil {
		t.Fatalf("Process(enable #2) failed: %v", err)
	}
	render2, err := pkgmodel.FormatResources(pkgmodel.StripLocalConfig(rl.Items))
	if err != nil {
		t.Fatalf("FormatResources #2: %v", err)
	}
	if !bytes.Equal(render1, render2) {
		t.Errorf("expected byte-identical output on true -> false -> true\n--- first ---\n%s\n--- second ---\n%s", render1, render2)
	}
}

func TestProcessor_ValidationErrors(t *testing.T) {
	t.Parallel()

	defNode := mustParseNode(t, `apiVersion: fn.kiln.dev/v1alpha1
kind: FeatureDefinition
metadata:
  name: server-ingress
  annotations:
    config.kubernetes.io/local-config: "true"
spec:
  schema:
    openAPIV3Schema:
      type: object
      required:
        - host
      properties:
        host:
          type: string
        tls:
          type: object
          properties:
            enabled:
              type: boolean
              default: false
            secretName:
              type: string
              default: ""
      x-kubernetes-validations:
        - rule: "!self.tls.enabled || size(self.tls.secretName) > 0"
          message: "params.tls.secretName is required when params.tls.enabled is true"
`, "functions/feature-server-ingress.yaml")

	t.Run("missing required host", func(t *testing.T) {
		t.Parallel()
		cfg := mustParseNode(t, `apiVersion: fn.kiln.dev/v1alpha1
kind: ApplyFeature
metadata:
  name: server-ingress
spec:
  definitionRef: functions/feature-server-ingress.yaml
  enabled: true
  params:
    host: ""
`, "config/server-ingress.yaml")

		rl := &framework.ResourceList{
			Items:          []*yaml.RNode{defNode.Copy()},
			FunctionConfig: cfg,
		}
		if err := applyfeature.New().Process(rl); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(rl.Results) != 1 || rl.Results[0].Severity != framework.Error {
			t.Fatalf("expected 1 error result, got %+v", rl.Results)
		}
		if rl.Results[0].Field == nil || rl.Results[0].Field.Path != "spec.params.host" {
			t.Errorf("expected field path spec.params.host, got %+v", rl.Results[0].Field)
		}
	})

	t.Run("cel rule violation", func(t *testing.T) {
		t.Parallel()
		cfg := mustParseNode(t, `apiVersion: fn.kiln.dev/v1alpha1
kind: ApplyFeature
metadata:
  name: server-ingress
spec:
  definitionRef: functions/feature-server-ingress.yaml
  enabled: true
  params:
    host: argo.example.com
    tls:
      enabled: true
      secretName: ""
`, "config/server-ingress.yaml")

		rl := &framework.ResourceList{
			Items:          []*yaml.RNode{defNode.Copy()},
			FunctionConfig: cfg,
		}
		if err := applyfeature.New().Process(rl); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(rl.Results) != 1 || !strings.Contains(rl.Results[0].Message, "params.tls.secretName is required when params.tls.enabled is true") {
			t.Fatalf("expected exact CEL message, got %+v", rl.Results)
		}
	})
}

func TestApplyMutation_QuotedKeysAndIndexedSelectors(t *testing.T) {
	t.Parallel()

	doc := map[string]any{
		"metadata": map[string]any{
			"annotations": map[string]any{},
		},
		"spec": map[string]any{
			"rules": []any{
				map[string]any{"host": "old.example.com"},
			},
		},
	}

	if err := applyfeature.ApplyMutation(doc, "set", `metadata.annotations["nginx.ingress.kubernetes.io/ssl-redirect"]`, "true"); err != nil {
		t.Fatalf("set quoted key: %v", err)
	}
	if err := applyfeature.ApplyMutation(doc, "set", "spec.rules[0].host", "new.example.com"); err != nil {
		t.Fatalf("set indexed path: %v", err)
	}

	annos := doc["metadata"].(map[string]any)["annotations"].(map[string]any)
	if annos["nginx.ingress.kubernetes.io/ssl-redirect"] != "true" {
		t.Errorf("unexpected annotation value: %+v", annos)
	}
	rules := doc["spec"].(map[string]any)["rules"].([]any)
	if rules[0].(map[string]any)["host"] != "new.example.com" {
		t.Errorf("unexpected rule host: %+v", rules[0])
	}
}

func TestApplyFeature_PreservesYAMLCommentsAcrossMutations(t *testing.T) {
	t.Parallel()

	dep := mustParseNode(t, `apiVersion: apps/v1
kind: Deployment
metadata:
  name: cm-cert-manager # kpt-set: ${name}-cert-manager
  namespace: cert-manager
spec:
  replicas: 1 # kpt-set: ${replicas}
  template:
    metadata:
      annotations: {}
    spec:
      containers:
        - name: controller
          args:
            - --v=2
            - --leader-election-namespace=kube-system # kpt-set: --leader-election-namespace=${leaderElectionNamespace}
`, "resources/deployment.yaml")

	def := mustParseNode(t, `apiVersion: fn.kiln.dev/v1alpha1
kind: FeatureDefinition
metadata:
  name: prometheus
  annotations:
    config.kubernetes.io/local-config: "true"
spec:
  mutations:
    - target:
        apiVersion: apps/v1
        kind: Deployment
        name: cm-cert-manager
        namespace: cert-manager
      op: set
      path: spec.template.metadata.annotations
      value:
        prometheus.io/scrape: "true"
`, "functions/feature-prometheus.yaml")

	cfg := mustParseNode(t, `apiVersion: fn.kiln.dev/v1alpha1
kind: ApplyFeature
metadata:
  name: prometheus
  annotations:
    config.kubernetes.io/local-config: "true"
spec:
  definitionRef: functions/feature-prometheus.yaml
  enabled: true
`, "config/prometheus.yaml")

	rl := &framework.ResourceList{
		Items:          []*yaml.RNode{dep, def, cfg},
		FunctionConfig: cfg,
	}
	if err := applyfeature.New().Process(rl); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if len(rl.Results) != 0 {
		t.Fatalf("unexpected results: %+v", rl.Results)
	}

	rendered, err := rl.Items[0].String()
	if err != nil {
		t.Fatalf("String: %v", err)
	}
	for _, want := range []string{
		"# kpt-set: ${name}-cert-manager",
		"# kpt-set: ${replicas}",
		"# kpt-set: --leader-election-namespace=${leaderElectionNamespace}",
		`prometheus.io/scrape: "true"`,
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("expected %q to be preserved after mutation, got:\n%s", want, rendered)
		}
	}
}

func TestApplyFeature_DisableSubstitutesParamPathAndPreservesRestoredDefault(t *testing.T) {
	t.Parallel()

	dep := mustParseNode(t, `apiVersion: apps/v1
kind: Deployment
metadata:
  name: app
  namespace: default
spec:
  template:
    spec:
      containers:
        - name: main
          image: app:v1
        - name: snapshot-controller
          image: snapshot:v1
      volumes:
        - name: data
          emptyDir: {}
        - name: tmp
          emptyDir: {}
`, "resources/deployment.yaml")

	def := mustParseNode(t, `apiVersion: fn.kiln.dev/v1alpha1
kind: FeatureDefinition
metadata:
  name: combined
  annotations:
    config.kubernetes.io/local-config: "true"
spec:
  schema:
    openAPIV3Schema:
      type: object
      properties:
        sidecarName:
          type: string
          default: snapshot-controller
        volumeName:
          type: string
          default: data
  mutations:
    - target:
        apiVersion: apps/v1
        kind: Deployment
        name: app
        namespace: default
      op: listAppend
      path: spec.template.spec.containers[name=${params.sidecarName}]
      value:
        name: ${params.sidecarName}
        image: snapshot:v1
    - target:
        apiVersion: apps/v1
        kind: Deployment
        name: app
        namespace: default
      op: listAppend
      path: spec.template.spec.volumes[name=${params.volumeName}]
      value:
        name: ${params.volumeName}
        persistentVolumeClaim:
          claimName: app
    - target:
        apiVersion: apps/v1
        kind: Deployment
        name: app
        namespace: default
      op: remove
      path: spec.template.spec.volumes[name=data]
      defaultValue:
        name: data
        emptyDir: {}
`, "functions/feature-combined.yaml")

	cfg := mustParseNode(t, `apiVersion: fn.kiln.dev/v1alpha1
kind: ApplyFeature
metadata:
  name: combined
  annotations:
    config.kubernetes.io/local-config: "true"
spec:
  definitionRef: functions/feature-combined.yaml
  enabled: false
`, "config/combined.yaml")

	rl := &framework.ResourceList{
		Items:          []*yaml.RNode{dep, def, cfg},
		FunctionConfig: cfg,
	}
	if err := applyfeature.New().Process(rl); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if len(rl.Results) != 0 {
		t.Fatalf("unexpected results: %+v", rl.Results)
	}

	rendered, err := rl.Items[0].String()
	if err != nil {
		t.Fatalf("String: %v", err)
	}
	if strings.Contains(rendered, "snapshot-controller") {
		t.Errorf("expected parameterized sidecar container to be removed on disable, got:\n%s", rendered)
	}
	if !strings.Contains(rendered, "name: data") || !strings.Contains(rendered, "emptyDir: {}") {
		t.Errorf("expected baseline emptyDir data volume to be preserved on disable, got:\n%s", rendered)
	}
}

func TestApplyFeature_FlatForEachListAndMap(t *testing.T) {
	t.Parallel()

	dep := mustParseNode(t, `apiVersion: apps/v1
kind: Deployment
metadata:
  name: traefik
  namespace: traefik
spec:
  template:
    spec:
      containers:
        - name: traefik
          args:
            - --log.level=INFO
          ports:
            - name: web
              containerPort: 8000
              protocol: TCP
`, "resources/deployment.yaml")

	def := mustParseNode(t, `apiVersion: fn.kiln.dev/v1alpha1
kind: FeatureDefinition
metadata:
  name: extra-ports-and-plugins
  annotations:
    config.kubernetes.io/local-config: "true"
spec:
  schema:
    openAPIV3Schema:
      type: object
      properties:
        ports:
          type: array
          default: []
          items:
            type: object
            properties:
              name:
                type: string
              port:
                type: integer
              hostPort:
                type: integer
                default: 0
              protocol:
                type: string
                default: TCP
        plugins:
          type: object
          default: {}
          additionalProperties:
            type: object
            properties:
              moduleName:
                type: string
              version:
                type: string
  mutations:
    - target:
        apiVersion: apps/v1
        kind: Deployment
        name: traefik
        namespace: traefik
      forEach: params.ports
      op: listAppend
      path: spec.template.spec.containers[name=traefik].ports[name=${item.name}]
      value:
        name: ${item.name}
        containerPort: ${item.port}
        hostPort: ${item.hostPort}
        protocol: ${item.protocol}
    - target:
        apiVersion: apps/v1
        kind: Deployment
        name: traefik
        namespace: traefik
      forEach: params.plugins
      op: listAppend
      path: spec.template.spec.containers[name=traefik].args
      value: --experimental.plugins.${key}.moduleName=${item.moduleName}
    - target:
        apiVersion: apps/v1
        kind: Deployment
        name: traefik
        namespace: traefik
      forEach: params.plugins
      op: listAppend
      path: spec.template.spec.containers[name=traefik].args
      value: --experimental.plugins.${key}.version=${item.version}
`, "extra/feature-extra-ports-and-plugins.yaml")

	cfg := mustParseNode(t, `apiVersion: fn.kiln.dev/v1alpha1
kind: ApplyFeature
metadata:
  name: extra-ports-and-plugins
  annotations:
    config.kubernetes.io/local-config: "true"
spec:
  definitionRef: extra/feature-extra-ports-and-plugins.yaml
  enabled: true
  params:
    ports:
      - name: dns-tcp
        port: 5300
        hostPort: 53
        protocol: TCP
      - name: dns-udp
        port: 5301
        hostPort: 53
        protocol: UDP
    plugins:
      traefik-oidc-auth:
        moduleName: github.com/sevensolutions/traefik-oidc-auth
        version: v0.15.0
`, "config/extra-ports-and-plugins.yaml")

	rl := &framework.ResourceList{
		Items:          []*yaml.RNode{dep, def, cfg},
		FunctionConfig: cfg,
	}
	if err := applyfeature.New().Process(rl); err != nil {
		t.Fatalf("Process enable: %v", err)
	}
	if len(rl.Results) != 0 {
		t.Fatalf("unexpected enable results: %+v", rl.Results)
	}

	rendered, err := rl.Items[0].String()
	if err != nil {
		t.Fatalf("String: %v", err)
	}
	for _, want := range []string{
		"name: dns-tcp",
		"containerPort: 5300",
		"hostPort: 53",
		"name: dns-udp",
		"containerPort: 5301",
		"--experimental.plugins.traefik-oidc-auth.moduleName=github.com/sevensolutions/traefik-oidc-auth",
		"--experimental.plugins.traefik-oidc-auth.version=v0.15.0",
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("expected %q in rendered deployment, got:\n%s", want, rendered)
		}
	}

	// Verify disabling reverts all forEach mutations cleanly.
	cfgOff := mustParseNode(t, `apiVersion: fn.kiln.dev/v1alpha1
kind: ApplyFeature
metadata:
  name: extra-ports-and-plugins
  annotations:
    config.kubernetes.io/local-config: "true"
spec:
  definitionRef: extra/feature-extra-ports-and-plugins.yaml
  enabled: false
  params:
    ports:
      - name: dns-tcp
        port: 5300
        hostPort: 53
        protocol: TCP
      - name: dns-udp
        port: 5301
        hostPort: 53
        protocol: UDP
    plugins:
      traefik-oidc-auth:
        moduleName: github.com/sevensolutions/traefik-oidc-auth
        version: v0.15.0
`, "config/extra-ports-and-plugins.yaml")
	rl.FunctionConfig = cfgOff
	if err := applyfeature.New().Process(rl); err != nil {
		t.Fatalf("Process disable: %v", err)
	}
	reverted, err := rl.Items[0].String()
	if err != nil {
		t.Fatalf("String reverted: %v", err)
	}
	for _, unwanted := range []string{"dns-tcp", "dns-udp", "traefik-oidc-auth"} {
		if strings.Contains(reverted, unwanted) {
			t.Errorf("expected %q to be reverted on disable, got:\n%s", unwanted, reverted)
		}
	}
}

func mustParseNode(t *testing.T, raw, relPath string) *yaml.RNode {
	t.Helper()
	n, err := yaml.Parse(raw)
	if err != nil {
		t.Fatalf("yaml.Parse: %v", err)
	}
	if relPath != "" {
		if err := pkgmodel.SetPathAnnotation(n, relPath, 0); err != nil {
			t.Fatalf("SetPathAnnotation: %v", err)
		}
	}
	return n
}
