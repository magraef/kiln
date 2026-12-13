package controller_test

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	"github.com/magraef/kiln/internal/controller"
	"github.com/magraef/kiln/internal/krmfn/wasm"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestFunctionSourceAuthorizer(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = kilnv1alpha1.AddToScheme(scheme)

	dockerCfg := `{"auths":{"zot.homelab.lan":{"auth":"` + base64.StdEncoding.EncodeToString([]byte("kilnd:zot-secret")) + `"}}}`
	pullSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "zot-creds", Namespace: "kiln-system"},
		Type:       corev1.SecretTypeDockerConfigJson,
		Data:       map[string][]byte{corev1.DockerConfigJsonKey: []byte(dockerCfg)},
	}

	fsAllowed := &kilnv1alpha1.FunctionSource{
		ObjectMeta: metav1.ObjectMeta{Name: "homelab-zot", Namespace: "kiln-system"},
		Spec: kilnv1alpha1.FunctionSourceSpec{
			Registry:     "zot.homelab.lan/kiln-fn/*",
			Insecure:     true,
			SecretPolicy: "allow",
			SecretRef:    &kilnv1alpha1.LocalObjectReference{Name: "zot-creds"},
		},
	}
	fsSuspended := &kilnv1alpha1.FunctionSource{
		ObjectMeta: metav1.ObjectMeta{Name: "suspended-src", Namespace: "kiln-system"},
		Spec: kilnv1alpha1.FunctionSourceSpec{
			Registry: "evil.example.com/*",
			Suspend:  true,
		},
	}

	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pullSecret, fsAllowed, fsSuspended).Build()

	policy := wasm.DefaultControllerPolicy()
	policy.Enabled = true
	authz := controller.NewFunctionSourceAuthorizer(cl, "kiln-system", policy)

	pinned := "zot.homelab.lan/kiln-fn/add-label@sha256:" + strings.Repeat("a", 64)
	resolved, err := authz(context.Background(), pinned)
	if err != nil {
		t.Fatalf("expected pinned FunctionSource image allowed, got: %v", err)
	}
	if resolved.Client == nil {
		t.Fatalf("expected non-nil OCI client")
	}
	if resolved.SecretPolicy != wasm.SecretPolicyAllow {
		t.Errorf("SecretPolicy = %q, want allow", resolved.SecretPolicy)
	}

	// Unpinned tag must be rejected when requireDigest defaults to true.
	if _, err := authz(context.Background(), "zot.homelab.lan/kiln-fn/add-label:v1.0.0"); !errors.Is(err, wasm.ErrPolicyDenied) {
		t.Fatalf("expected ErrPolicyDenied for unpinned image, got: %v", err)
	}

	// Suspended FunctionSource must not authorize images.
	if _, err := authz(context.Background(), "evil.example.com/fn@sha256:"+strings.Repeat("b", 64)); !errors.Is(err, wasm.ErrPolicyDenied) {
		t.Fatalf("expected ErrPolicyDenied for suspended FunctionSource, got: %v", err)
	}
}
