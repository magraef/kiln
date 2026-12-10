package controller

import (
	"context"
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

	hasOCI := src.Spec.OCI != nil
	hasGit := src.Spec.Git != nil
	if hasOCI == hasGit {
		err := fmt.Errorf("spec must configure exactly one of oci or git")
		r.setCondition(&src, kilnv1alpha1.ConditionReady, metav1.ConditionFalse, "InvalidSpec", err.Error())
		r.setCondition(&src, kilnv1alpha1.ConditionStalled, metav1.ConditionTrue, "InvalidSpec", err.Error())
		src.Status.ObservedGeneration = src.Generation
		_ = r.Client.Status().Update(ctx, &src)
		r.emitEvent(&src, corev1.EventTypeWarning, "InvalidSpec", err.Error())
		return ctrl.Result{}, nil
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
		_ = r.Client.Status().Update(ctx, &src)
		r.emitEvent(&src, corev1.EventTypeWarning, "FetchFailed", err.Error())
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}

	src.Status.ObservedGeneration = src.Generation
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
	fullRef := buildOCIReference(spec)

	creds, cleanup, err := r.loadCredentials(ctx, src.Namespace, spec.SecretRef)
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

	return &kilnv1alpha1.Artifact{
		Revision:       pulled.Revision,
		Digest:         pulled.Digest,
		LastUpdateTime: metav1.Now(),
		Size:           pulled.Size,
	}, true, nil
}

func (r *PackageSourceReconciler) reconcileGit(
	ctx context.Context,
	src *kilnv1alpha1.PackageSource,
) (*kilnv1alpha1.Artifact, bool, error) {
	spec := src.Spec.Git
	creds, cleanup, err := r.loadCredentials(ctx, src.Namespace, spec.SecretRef)
	if err != nil {
		return nil, false, err
	}
	defer cleanup()

	gitClient := r.GitClient
	if gitClient == nil {
		gitClient = git.NewClient()
	}

	opts := git.FetchOptions{
		URL:        spec.URL,
		Branch:     spec.Ref.Branch,
		Tag:        spec.Ref.Tag,
		Commit:     spec.Ref.Commit,
		SparsePath: spec.SparsePath,
		Username:   creds.username,
		Password:   creds.password,
		Token:      creds.token,
		WorkDir:    r.GitWorkDir,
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
		LastUpdateTime: metav1.Now(),
		Size:           fetched.Size,
	}, true, nil
}

type sourceCredentials struct {
	username string
	password string
	token    string
}

func (r *PackageSourceReconciler) loadCredentials(
	ctx context.Context,
	namespace string,
	ref *kilnv1alpha1.LocalObjectReference,
) (sourceCredentials, func(), error) {
	if ref == nil || strings.TrimSpace(ref.Name) == "" {
		return sourceCredentials{}, func() {}, nil
	}
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}

	var sec corev1.Secret
	if err := reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: ref.Name}, &sec); err != nil {
		return sourceCredentials{}, func() {}, fmt.Errorf("reading source credentials secret %s/%s: %w", namespace, ref.Name, err)
	}

	cleanup := func() {
		for _, v := range sec.Data {
			secrets.ZeroBytes(v)
		}
	}

	creds := sourceCredentials{
		username: strings.TrimSpace(string(sec.Data["username"])),
		password: strings.TrimSpace(string(sec.Data["password"])),
		token:    strings.TrimSpace(string(sec.Data["token"])),
	}

	// Support standard Kubernetes dockerconfigjson Secrets for OCI registries.
	if creds.username == "" && creds.password == "" && creds.token == "" {
		if rawDockerCfg, ok := sec.Data[corev1.DockerConfigJsonKey]; ok && len(rawDockerCfg) > 0 {
			var parsed struct {
				Auths map[string]struct {
					Username string `json:"username"`
					Password string `json:"password"`
				} `json:"auths"`
			}
			if err := json.Unmarshal(rawDockerCfg, &parsed); err == nil {
				for _, entry := range parsed.Auths {
					if entry.Username != "" || entry.Password != "" {
						creds.username = entry.Username
						creds.password = entry.Password
						break
					}
				}
			}
		}
	}

	return creds, cleanup, nil
}

func buildOCIReference(spec *kilnv1alpha1.OCISource) string {
	base := strings.TrimSpace(spec.URL)
	if spec.Ref.Digest != "" {
		return base + "@" + strings.TrimSpace(spec.Ref.Digest)
	}
	if spec.Ref.Tag != "" {
		return base + ":" + strings.TrimSpace(spec.Ref.Tag)
	}
	return base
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
