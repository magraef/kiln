package controller

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	"github.com/magraef/kiln/internal/secrets"
	"github.com/magraef/kiln/internal/source"
	"github.com/magraef/kiln/internal/source/git"
	"github.com/magraef/kiln/internal/source/oci"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlpkg "sigs.k8s.io/controller-runtime/pkg/controller"
)

// PackageSourceReconciler polls OCI and Git PackageSources and caches verified tar.gz artifacts by digest.
type PackageSourceReconciler struct {
	Client                  client.Client
	APIReader               client.Reader
	Artifacts               *source.ArtifactStore
	OCIClientFactory        func(opts oci.ClientOptions) *oci.Client
	GitClient               *git.Client
	GitWorkDir              string
	Recorder                record.EventRecorder
	Logger                  *slog.Logger
	MaxConcurrentReconciles int
	GlobalSecretNamespace   string
}

// Reconcile synchronizes a PackageSource with its remote OCI or Git upstream.
func (r *PackageSourceReconciler) Reconcile(ctx context.Context, req ctrl.Request) (res ctrl.Result, retErr error) {
	start := time.Now()
	defer func() {
		resultLabel := "success"
		if retErr != nil {
			resultLabel = "error"
		}
		reconcileDurationSeconds.WithLabelValues("packagesource", resultLabel).Observe(time.Since(start).Seconds())
	}()

	var src kilnv1alpha1.PackageSource
	if err := r.Client.Get(ctx, req.NamespacedName, &src); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	if src.Spec.Suspend {
		return ctrl.Result{}, nil
	}

	requestedAt := ""
	if src.Annotations != nil {
		requestedAt = src.Annotations[kilnv1alpha1.ReconcileRequestedAtAnnotation]
	}

	hasOCI := src.Spec.OCI != nil
	hasGit := src.Spec.Git != nil
	if hasOCI == hasGit {
		err := fmt.Errorf("spec must configure exactly one of oci or git")
		r.setCondition(&src, kilnv1alpha1.ConditionReady, metav1.ConditionFalse, "InvalidSpec", err.Error())
		r.setCondition(&src, kilnv1alpha1.ConditionStalled, metav1.ConditionTrue, "InvalidSpec", err.Error())
		src.Status.ObservedGeneration = src.Generation
		if requestedAt != "" {
			src.Status.LastHandledReconcileAt = requestedAt
		}
		_ = r.Client.Status().Update(ctx, &src)
		r.emitEvent(&src, corev1.EventTypeWarning, "InvalidSpec", err.Error())
		return ctrl.Result{}, nil
	}

	if requestedAt != "" && requestedAt != src.Status.LastHandledReconcileAt {
		r.setCondition(&src, kilnv1alpha1.ConditionReconciling, metav1.ConditionTrue, "Reconciling", "refreshing package source")
		_ = r.Client.Status().Update(ctx, &src)
	}

	var (
		artifact *kilnv1alpha1.Artifact
		changed  bool
		err      error
	)

	if hasOCI {
		artifact, changed, err = r.reconcileOCI(ctx, &src)
	} else {
		artifact, changed, err = r.reconcileGit(ctx, &src)
	}

	if err != nil {
		r.setCondition(&src, kilnv1alpha1.ConditionReady, metav1.ConditionFalse, "FetchFailed", err.Error())
		r.setCondition(&src, kilnv1alpha1.ConditionReconciling, metav1.ConditionFalse, "FetchFailed", err.Error())
		src.Status.ObservedGeneration = src.Generation
		if requestedAt != "" {
			src.Status.LastHandledReconcileAt = requestedAt
		}
		_ = r.Client.Status().Update(ctx, &src)
		r.emitEvent(&src, corev1.EventTypeWarning, "FetchFailed", err.Error())
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}

	src.Status.ObservedGeneration = src.Generation
	if requestedAt != "" {
		src.Status.LastHandledReconcileAt = requestedAt
	}
	if artifact != nil {
		src.Status.Artifact = artifact
	}
	msg := fmt.Sprintf("artifact ready at revision %s (%s)", src.Status.Artifact.Revision, src.Status.Artifact.Digest)
	r.setCondition(&src, kilnv1alpha1.ConditionReady, metav1.ConditionTrue, "ArtifactReady", msg)
	r.setCondition(&src, kilnv1alpha1.ConditionStalled, metav1.ConditionFalse, "ArtifactReady", "")
	r.setCondition(&src, kilnv1alpha1.ConditionReconciling, metav1.ConditionFalse, "ArtifactReady", "")

	if err := r.Client.Status().Update(ctx, &src); err != nil {
		return ctrl.Result{}, err
	}
	if changed {
		r.emitEvent(&src, corev1.EventTypeNormal, "ArtifactUpdated", msg)
		if r.Logger != nil {
			r.Logger.Info("updated package source artifact",
				"source", req.NamespacedName.String(),
				"revision", src.Status.Artifact.Revision,
				"digest", src.Status.Artifact.Digest,
				"size", src.Status.Artifact.Size,
			)
		}
	}

	return ctrl.Result{RequeueAfter: src.Spec.EffectiveInterval()}, nil
}

func (r *PackageSourceReconciler) reconcileOCI(
	ctx context.Context,
	src *kilnv1alpha1.PackageSource,
) (*kilnv1alpha1.Artifact, bool, error) {
	spec := src.Spec.OCI

	targetRegistry := ""
	if parsedRef, err := oci.ParseReference(spec.URL); err == nil {
		targetRegistry = parsedRef.Registry
	}

	creds, cleanup, err := r.loadCredentials(ctx, src.Namespace, spec.SecretRef, targetRegistry)
	if err != nil {
		return nil, false, err
	}
	defer cleanup()

	factory := r.OCIClientFactory
	if factory == nil {
		factory = oci.NewClient
	}
	ociClient := factory(oci.ClientOptions{
		PlainHTTP: spec.Insecure,
		Username:  creds.username,
		Password:  creds.password,
		Token:     creds.token,
	})

	fullRef, resolvedTag, err := resolveOCIReference(ctx, ociClient, spec)
	if err != nil {
		return nil, false, err
	}

	// Cheap manifest HEAD check before downloading blobs.
	resolvedDigest, err := ociClient.ResolveDigest(ctx, fullRef)
	if err != nil {
		return nil, false, err
	}

	if src.Status.Artifact != nil &&
		src.Status.Artifact.Digest == resolvedDigest &&
		r.Artifacts != nil &&
		r.Artifacts.Has(resolvedDigest) {
		return src.Status.Artifact, false, nil
	}

	pulled, err := ociClient.Pull(ctx, fullRef)
	if err != nil {
		return nil, false, err
	}
	if r.Artifacts != nil {
		if err := r.Artifacts.Put(pulled.Digest, pulled.TarGz); err != nil {
			return nil, false, err
		}
	}

	revision := pulled.Revision
	if resolvedTag != "" && (revision == "" || revision == pulled.Digest) {
		revision = resolvedTag + "@" + pulled.Digest
	}

	return &kilnv1alpha1.Artifact{
		Revision:       revision,
		Digest:         pulled.Digest,
		Message:        truncateSummary(firstNonEmptyString(pulled.Annotations["org.opencontainers.image.description"], pulled.Annotations["org.opencontainers.image.title"]), 120),
		Author:         truncateSummary(pulled.Annotations["org.opencontainers.image.authors"], 80),
		LastUpdateTime: metav1.Now(),
		Size:           pulled.Size,
	}, true, nil
}

func (r *PackageSourceReconciler) reconcileGit(
	ctx context.Context,
	src *kilnv1alpha1.PackageSource,
) (*kilnv1alpha1.Artifact, bool, error) {
	spec := src.Spec.Git
	creds, cleanup, err := r.loadCredentials(ctx, src.Namespace, spec.SecretRef, "")
	if err != nil {
		return nil, false, err
	}
	defer cleanup()

	gitClient := r.GitClient
	if gitClient == nil {
		gitClient = git.NewClient()
	}

	opts := git.FetchOptions{
		URL:            spec.URL,
		Branch:         spec.Ref.Branch,
		Tag:            spec.Ref.Tag,
		Commit:         spec.Ref.Commit,
		SparsePath:     spec.SparsePath,
		Username:       creds.username,
		Password:       creds.password,
		Token:          creds.token,
		SSHPrivateKey:  creds.sshPrivateKey,
		SSHKeyPassword: creds.sshKeyPassword,
		SSHUser:        creds.sshUser,
		KnownHosts:     creds.knownHosts,
		WorkDir:        r.GitWorkDir,
	}

	commit, err := gitClient.ResolveCommit(ctx, opts)
	if err != nil {
		return nil, false, err
	}

	if src.Status.Artifact != nil &&
		src.Status.Artifact.Revision == commit &&
		r.Artifacts != nil &&
		r.Artifacts.Has(src.Status.Artifact.Digest) {
		return src.Status.Artifact, false, nil
	}

	fetched, err := gitClient.Fetch(ctx, opts)
	if err != nil {
		return nil, false, err
	}
	if r.Artifacts != nil {
		if err := r.Artifacts.Put(fetched.Digest, fetched.TarGz); err != nil {
			return nil, false, err
		}
	}

	return &kilnv1alpha1.Artifact{
		Revision:       fetched.Revision,
		Digest:         fetched.Digest,
		Message:        fetched.Message,
		Author:         fetched.Author,
		LastUpdateTime: metav1.Now(),
		Size:           fetched.Size,
	}, true, nil
}

type sourceCredentials struct {
	username       string
	password       string
	token          string
	sshPrivateKey  []byte
	sshKeyPassword string
	sshUser        string
	knownHosts     []byte
}

func (r *PackageSourceReconciler) loadCredentials(
	ctx context.Context,
	namespace string,
	ref *kilnv1alpha1.LocalObjectReference,
	targetRegistry string,
) (sourceCredentials, func(), error) {
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	return loadSourceCredentials(ctx, reader, namespace, ref, targetRegistry, r.GlobalSecretNamespace)
}

func loadSourceCredentials(
	ctx context.Context,
	reader client.Reader,
	namespace string,
	ref *kilnv1alpha1.LocalObjectReference,
	targetRegistry string,
	globalSecretNS string,
) (sourceCredentials, func(), error) {
	if ref == nil || strings.TrimSpace(ref.Name) == "" {
		return sourceCredentials{}, func() {}, nil
	}

	secretNS, err := ResolveSecretNamespace(namespace, ref.Namespace, globalSecretNS)
	if err != nil {
		return sourceCredentials{}, func() {}, err
	}

	var sec corev1.Secret
	if err := reader.Get(ctx, types.NamespacedName{Namespace: secretNS, Name: ref.Name}, &sec); err != nil {
		return sourceCredentials{}, func() {}, fmt.Errorf("reading source credentials secret %s/%s: %w", secretNS, ref.Name, err)
	}

	creds := sourceCredentials{
		username:       strings.TrimSpace(string(sec.Data["username"])),
		password:       strings.TrimSpace(string(sec.Data["password"])),
		token:          strings.TrimSpace(string(sec.Data["token"])),
		sshKeyPassword: strings.TrimSpace(string(firstNonEmpty(sec.Data["identityPassword"], sec.Data["passphrase"]))),
		sshUser:        strings.TrimSpace(string(sec.Data["sshUser"])),
	}

	if rawKey := firstNonEmpty(sec.Data["identity"], sec.Data["sshPrivateKey"]); len(rawKey) > 0 {
		creds.sshPrivateKey = append([]byte(nil), rawKey...)
	}
	if rawKH := sec.Data["known_hosts"]; len(rawKH) > 0 {
		creds.knownHosts = append([]byte(nil), rawKH...)
	}

	// Support standard Kubernetes dockerconfigjson Secrets for OCI registries.
	if creds.username == "" && creds.password == "" && creds.token == "" {
		if rawDockerCfg, ok := sec.Data[corev1.DockerConfigJsonKey]; ok && len(rawDockerCfg) > 0 {
			creds.username, creds.password = parseDockerConfigAuth(rawDockerCfg, targetRegistry)
		}
	}

	cleanup := func() {
		for _, v := range sec.Data {
			secrets.ZeroBytes(v)
		}
		secrets.ZeroBytes(creds.sshPrivateKey)
		secrets.ZeroBytes(creds.knownHosts)
	}

	return creds, cleanup, nil
}

func firstNonEmpty(candidates ...[]byte) []byte {
	for _, c := range candidates {
		if len(c) > 0 {
			return c
		}
	}
	return nil
}

func firstNonEmptyString(candidates ...string) string {
	for _, c := range candidates {
		if trimmed := strings.TrimSpace(c); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func truncateSummary(raw string, maxRunes int) string {
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		runes := []rune(trimmed)
		if maxRunes > 3 && len(runes) > maxRunes {
			return string(runes[:maxRunes-3]) + "..."
		}
		return trimmed
	}
	return ""
}

func parseDockerConfigAuth(raw []byte, targetRegistry string) (string, string) {
	var parsed struct {
		Auths map[string]struct {
			Username string `json:"username"`
			Password string `json:"password"`
			Auth     string `json:"auth"`
		} `json:"auths"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", ""
	}

	extract := func(entry struct {
		Username string `json:"username"`
		Password string `json:"password"`
		Auth     string `json:"auth"`
	}) (string, string) {
		if entry.Username != "" || entry.Password != "" {
			return entry.Username, entry.Password
		}
		if entry.Auth != "" {
			decoded, err := base64.StdEncoding.DecodeString(entry.Auth)
			if err == nil {
				defer secrets.ZeroBytes(decoded)
				if u, p, ok := strings.Cut(string(decoded), ":"); ok {
					return u, p
				}
			}
		}
		return "", ""
	}

	// Prefer exact or host-matching registry entry first.
	if targetRegistry != "" {
		for host, entry := range parsed.Auths {
			normHost := strings.TrimPrefix(strings.TrimPrefix(host, "https://"), "http://")
			normHost = strings.TrimSuffix(strings.SplitN(normHost, "/", 2)[0], "/")
			if strings.EqualFold(normHost, targetRegistry) {
				if u, p := extract(entry); u != "" || p != "" {
					return u, p
				}
			}
		}
	}

	for _, entry := range parsed.Auths {
		if u, p := extract(entry); u != "" || p != "" {
			return u, p
		}
	}
	return "", ""
}

func resolveOCIReference(
	ctx context.Context,
	ociClient *oci.Client,
	spec *kilnv1alpha1.OCISource,
) (string, string, error) {
	base := strings.TrimSpace(spec.URL)
	if digestRef := strings.TrimSpace(spec.Ref.Digest); digestRef != "" {
		return base + "@" + digestRef, "", nil
	}
	if semverExpr := strings.TrimSpace(spec.Ref.Semver); semverExpr != "" {
		tag, err := ociClient.ResolveSemverTag(ctx, base, semverExpr)
		if err != nil {
			return "", "", err
		}
		return base + ":" + tag, tag, nil
	}
	if tag := strings.TrimSpace(spec.Ref.Tag); tag != "" {
		return base + ":" + tag, tag, nil
	}
	return base, "", nil
}

func (r *PackageSourceReconciler) setCondition(
	src *kilnv1alpha1.PackageSource,
	condType string,
	status metav1.ConditionStatus,
	reason, message string,
) {
	apimeta.SetStatusCondition(&src.Status.Conditions, metav1.Condition{
		Type:               condType,
		Status:             status,
		ObservedGeneration: src.Generation,
		Reason:             reason,
		Message:            message,
	})
}

func (r *PackageSourceReconciler) emitEvent(src *kilnv1alpha1.PackageSource, eventType, reason, message string) {
	if r.Recorder != nil {
		r.Recorder.Event(src, eventType, reason, message)
	}
}

// SetupWithManager registers PackageSourceReconciler watching only PackageSource CRDs.
func (r *PackageSourceReconciler) SetupWithManager(mgr ctrl.Manager) error {
	concurrency := r.MaxConcurrentReconciles
	if concurrency <= 0 {
		concurrency = 2
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&kilnv1alpha1.PackageSource{}).
		WithOptions(ctrlpkg.Options{
			MaxConcurrentReconciles: concurrency,
		}).
		Complete(r)
}
