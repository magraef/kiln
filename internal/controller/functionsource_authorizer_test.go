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

func TestResolveSecretNamespace(t *testing.T) {
	t.Parallel()

	// Own namespace (empty or matching) is allowed.
	if ns, err := controller.ResolveSecretNamespace("team-a", "", "kiln-system"); err != nil || ns != "team-a" {
		t.Fatalf("empty refNS: got (%q, %v), want (team-a, nil)", ns, err)
	}
	if ns, err := controller.ResolveSecretNamespace("team-a", "team-a", "kiln-system"); err != nil || ns != "team-a" {
		t.Fatalf("same refNS: got (%q, %v), want (team-a, nil)", ns, err)
	}

	// Global kiln-system namespace is allowed from any user namespace.
	if ns, err := controller.ResolveSecretNamespace("team-a", "kiln-system", "kiln-system"); err != nil || ns != "kiln-system" {
		t.Fatalf("global refNS: got (%q, %v), want (kiln-system, nil)", ns, err)
	}

	// Referencing another user's namespace MUST be denied.
	if _, err := controller.ResolveSecretNamespace("team-a", "team-b", "kiln-system"); !errors.Is(err, controller.ErrCrossNamespaceSecretDenied) {
		t.Fatalf("expected ErrCrossNamespaceSecretDenied for team-a -> team-b, got: %v", err)
	}
}

func TestFunctionSourceAuthorizer_GlobalAndUserNamespaces(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = kilnv1alpha1.AddToScheme(scheme)

	globalSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "global-oci-creds", Namespace: "kiln-system"},
		Type:       corev1.SecretTypeDockerConfigJson,
		Data: map[string][]byte{
			corev1.DockerConfigJsonKey: []byte(`{"auths":{"zot.homelab.lan":{"auth":"` + base64.StdEncoding.EncodeToString([]byte("kilnd:global")) + `"}}}`),
		},
	}
	teamASecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "team-a-creds", Namespace: "team-a"},
		Data:       map[string][]byte{"token": []byte("team-a-tok")},
	}
	teamBSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "team-b-creds", Namespace: "team-b"},
		Data:       map[string][]byte{"token": []byte("team-b-tok")},
	}

	fsGlobal := &kilnv1alpha1.FunctionSource{
		ObjectMeta: metav1.ObjectMeta{Name: "homelab-zot", Namespace: "kiln-system"},
		Spec: kilnv1alpha1.FunctionSourceSpec{
			Registry:     "zot.homelab.lan/global/*",
			Insecure:     true,
			SecretPolicy: "allow",
			SecretRef:    &kilnv1alpha1.LocalObjectReference{Name: "global-oci-creds"},
		},
	}
	fsSuspended := &kilnv1alpha1.FunctionSource{
		ObjectMeta: metav1.ObjectMeta{Name: "suspended-src", Namespace: "kiln-system"},
		Spec: kilnv1alpha1.FunctionSourceSpec{
			Registry: "evil.example.com/*",
			Suspend:  true,
		},
	}
	fsTeamAUsingGlobalSecret := &kilnv1alpha1.FunctionSource{
		ObjectMeta: metav1.ObjectMeta{Name: "team-a-global-sec", Namespace: "team-a"},
		Spec: kilnv1alpha1.FunctionSourceSpec{
			Registry:  "zot.homelab.lan/team-a/*",
			SecretRef: &kilnv1alpha1.LocalObjectReference{Name: "global-oci-creds", Namespace: "kiln-system"},
		},
	}
	fsTeamAUsingOwnSecret := &kilnv1alpha1.FunctionSource{
		ObjectMeta: metav1.ObjectMeta{Name: "team-a-own-sec", Namespace: "team-a"},
		Spec: kilnv1alpha1.FunctionSourceSpec{
			Registry:  "ghcr.io/team-a/*",
			SecretRef: &kilnv1alpha1.LocalObjectReference{Name: "team-a-creds"},
		},
	}
	fsTeamACrossNSAttack := &kilnv1alpha1.FunctionSource{
		ObjectMeta: metav1.ObjectMeta{Name: "team-a-cross-ns", Namespace: "team-a"},
		Spec: kilnv1alpha1.FunctionSourceSpec{
			Registry:  "ghcr.io/stolen/*",
			SecretRef: &kilnv1alpha1.LocalObjectReference{Name: "team-b-creds", Namespace: "team-b"},
		},
	}

	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		globalSecret, teamASecret, teamBSecret,
		fsGlobal, fsSuspended, fsTeamAUsingGlobalSecret, fsTeamAUsingOwnSecret, fsTeamACrossNSAttack,
	).Build()

	policy := wasm.DefaultControllerPolicy()
	policy.Enabled = true

	digestA := "@sha256:" + strings.Repeat("a", 64)
	teamACtx := controller.WithDeploymentNamespace(context.Background(), "team-a")
	teamBCtx := controller.WithDeploymentNamespace(context.Background(), "team-b")

	// 1. Default mode (AllowUserNamespaces=false): global FunctionSource works, user-namespace FunctionSource is ignored.
	authzStrict := controller.NewFunctionSourceAuthorizer(cl, controller.FunctionSourceAuthorizerOptions{
		GlobalNamespace:     "kiln-system",
		AllowUserNamespaces: false,
		DefaultPolicy:       policy,
	})
	resolved, err := authzStrict(teamACtx, "zot.homelab.lan/global/fn"+digestA)
	if err != nil || resolved.Client == nil || resolved.SecretPolicy != wasm.SecretPolicyAllow {
		t.Fatalf("global FunctionSource failed: resolved=%+v err=%v", resolved, err)
	}
	if _, err := authzStrict(teamACtx, "ghcr.io/team-a/fn"+digestA); !errors.Is(err, wasm.ErrPolicyDenied) {
		t.Fatalf("expected user-namespace FunctionSource denied when AllowUserNamespaces=false, got: %v", err)
	}
	if _, err := authzStrict(teamACtx, "zot.homelab.lan/global/fn:v1.0.0"); !errors.Is(err, wasm.ErrPolicyDenied) {
		t.Fatalf("expected unpinned tag denied, got: %v", err)
	}
	if _, err := authzStrict(teamACtx, "evil.example.com/fn"+digestA); !errors.Is(err, wasm.ErrPolicyDenied) {
		t.Fatalf("expected suspended FunctionSource denied, got: %v", err)
	}

	// 2. Opt-in mode (AllowUserNamespaces=true):
	authzUser := controller.NewFunctionSourceAuthorizer(cl, controller.FunctionSourceAuthorizerOptions{
		GlobalNamespace:     "kiln-system",
		AllowUserNamespaces: true,
		DefaultPolicy:       policy,
	})
	// team-a can use its own FunctionSource with own Secret.
	if _, err := authzUser(teamACtx, "ghcr.io/team-a/fn"+digestA); err != nil {
		t.Fatalf("expected team-a FunctionSource with own Secret allowed, got: %v", err)
	}
	// team-a can use its own FunctionSource referencing a global kiln-system Secret.
	if _, err := authzUser(teamACtx, "zot.homelab.lan/team-a/fn"+digestA); err != nil {
		t.Fatalf("expected team-a FunctionSource with kiln-system Secret allowed, got: %v", err)
	}
	// team-a CANNOT reference team-b's Secret!
	if _, err := authzUser(teamACtx, "ghcr.io/stolen/fn"+digestA); !errors.Is(err, controller.ErrCrossNamespaceSecretDenied) {
		t.Fatalf("expected ErrCrossNamespaceSecretDenied for team-a -> team-b Secret, got: %v", err)
	}
	// team-b CANNOT use team-a's FunctionSource!
	if _, err := authzUser(teamBCtx, "ghcr.io/team-a/fn"+digestA); !errors.Is(err, wasm.ErrPolicyDenied) {
		t.Fatalf("expected team-b denied from using team-a FunctionSource, got: %v", err)
	}
}
