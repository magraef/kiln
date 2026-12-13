package importer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing/fstest"

	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	"github.com/magraef/kiln/internal/config"
	"github.com/magraef/kiln/internal/krmfn/catalog"
	"github.com/magraef/kiln/internal/pipeline"
	"github.com/magraef/kiln/internal/pkgmodel"
	"github.com/magraef/kiln/internal/source/git"
	"github.com/magraef/kiln/internal/source/oci"
	"sigs.k8s.io/kustomize/kyaml/fn/framework"
	"sigs.k8s.io/kustomize/kyaml/kio"
	"sigs.k8s.io/kustomize/kyaml/yaml"
)

// ResourceKey uniquely identifies a Kubernetes resource within an imported package.
type ResourceKey struct {
	Group     string
	Kind      string
	Namespace string
	Name      string
}

// String returns a human-readable identifier for diagnostics and deterministic sorting.
func (k ResourceKey) String() string {
	var b strings.Builder
	if k.Group != "" {
		b.WriteString(k.Group)
		b.WriteByte('/')
	}
	b.WriteString(k.Kind)
	b.WriteByte('/')
	if k.Namespace != "" {
		b.WriteString(k.Namespace)
		b.WriteByte('/')
	}
	b.WriteString(k.Name)
	return b.String()
}

// SortResourceKeys sorts ResourceKeys deterministically by kind, group, namespace, and name.
func SortResourceKeys(keys []ResourceKey) {
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].Kind != keys[j].Kind {
			return keys[i].Kind < keys[j].Kind
		}
		if keys[i].Group != keys[j].Group {
			return keys[i].Group < keys[j].Group
		}
		if keys[i].Namespace != keys[j].Namespace {
			return keys[i].Namespace < keys[j].Namespace
		}
		return keys[i].Name < keys[j].Name
	})
}

// ExtractResourceKey derives a ResourceKey from a KRM RNode.
func ExtractResourceKey(node *yaml.RNode) (ResourceKey, bool) {
	if node == nil {
		return ResourceKey{}, false
	}
	kind := strings.TrimSpace(node.GetKind())
	apiVersion := strings.TrimSpace(node.GetApiVersion())
	name := strings.TrimSpace(node.GetName())
	if kind == "" || apiVersion == "" || name == "" {
		return ResourceKey{}, false
	}
	group := ""
	if idx := strings.IndexByte(apiVersion, '/'); idx > 0 {
		group = apiVersion[:idx]
	}
	return ResourceKey{
		Group:     group,
		Kind:      kind,
		Namespace: strings.TrimSpace(node.GetNamespace()),
		Name:      name,
	}, true
}

// ParseYAMLNodes parses one or more YAML documents into non-empty KRM RNodes.
func ParseYAMLNodes(content []byte) ([]*yaml.RNode, error) {
	reader := &kio.ByteReader{
		Reader:                bytes.NewReader(content),
		OmitReaderAnnotations: true,
	}
	nodes, err := reader.Read()
	if err != nil {
		return nil, err
	}

	out := make([]*yaml.RNode, 0, len(nodes))
	for _, n := range nodes {
		if n == nil || n.IsNilOrEmpty() {
			continue
		}
		if strings.TrimSpace(n.GetKind()) == "" || strings.TrimSpace(n.GetApiVersion()) == "" {
			continue
		}
		out = append(out, n)
	}
	return out, nil
}

// ApplyNamespace sets targetNamespace on namespaced KRM nodes (skipping cluster-scoped kinds
// and updating RBAC/webhook subject namespaces) using Kiln's compiled-in set-namespace processor.
func ApplyNamespace(nodes []*yaml.RNode, targetNamespace string) error {
	ns := strings.TrimSpace(targetNamespace)
	if ns == "" || len(nodes) == 0 {
		return nil
	}

	cfgNode, err := yaml.Parse(fmt.Sprintf("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: set-namespace\ndata:\n  namespace: %q\n", ns))
	if err != nil {
		return fmt.Errorf("building set-namespace config: %w", err)
	}
	rl := &framework.ResourceList{
		Items:          nodes,
		FunctionConfig: cfgNode,
	}
	if err := catalog.NewSetNamespace().Process(rl); err != nil {
		return fmt.Errorf("applying namespace %q: %w", ns, err)
	}
	if rl.Results.ExitCode() != 0 {
		return fmt.Errorf("applying namespace %q: %s", ns, rl.Results.Error())
	}
	return nil
}

// ShouldSynthesizeNamespace reports whether a Namespace manifest should be synthesized for targetNS.
func ShouldSynthesizeNamespace(targetNS string, resources map[ResourceKey]*yaml.RNode) bool {
	ns := strings.TrimSpace(targetNS)
	if ns == "" || ns == "default" || ns == "kube-system" || ns == "kube-public" || ns == "kube-node-lease" {
		return false
	}
	for k := range resources {
		if k.Kind == "Namespace" && k.Name == ns {
			return false
		}
	}
	return true
}

// BuildNamespaceNode creates a minimal canonical Namespace RNode.
func BuildNamespaceNode(name string) (*yaml.RNode, ResourceKey, error) {
	node, err := yaml.Parse(fmt.Sprintf("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: %s\n", name))
	if err != nil {
		return nil, ResourceKey{}, fmt.Errorf("building Namespace %q: %w", name, err)
	}
	return node, ResourceKey{Kind: "Namespace", Name: name}, nil
}

// CanonicalizeTopLevelOrder orders top-level YAML mapping keys deterministically.
func CanonicalizeTopLevelOrder(node *yaml.RNode) {
	if node == nil || node.YNode() == nil {
		return
	}
	doc := node.YNode()
	if doc.Kind == yaml.DocumentNode && len(doc.Content) > 0 {
		doc = doc.Content[0]
	}
	if doc.Kind != yaml.MappingNode || len(doc.Content) < 4 {
		return
	}

	rank := map[string]int{
		"apiVersion": 0,
		"kind":       1,
		"metadata":   2,
		"type":       3,
		"spec":       4,
		"data":       5,
		"binaryData": 6,
		"stringData": 7,
		"rules":      8,
		"subjects":   9,
		"roleRef":    10,
	}

	type kvPair struct {
		key *yaml.Node
		val *yaml.Node
	}
	pairs := make([]kvPair, 0, len(doc.Content)/2)
	for i := 0; i+1 < len(doc.Content); i += 2 {
		pairs = append(pairs, kvPair{key: doc.Content[i], val: doc.Content[i+1]})
	}
	sort.SliceStable(pairs, func(i, j int) bool {
		ri, okI := rank[pairs[i].key.Value]
		rj, okJ := rank[pairs[j].key.Value]
		if okI && okJ {
			return ri < rj
		}
		if okI {
			return true
		}
		if okJ {
			return false
		}
		return pairs[i].key.Value < pairs[j].key.Value
	})

	rebuilt := make([]*yaml.Node, 0, len(doc.Content))
	for _, p := range pairs {
		rebuilt = append(rebuilt, p.key, p.val)
	}
	doc.Content = rebuilt
}

// FormatNode serializes an RNode into canonical 2-space indented YAML bytes with a trailing newline.
func FormatNode(node *yaml.RNode) ([]byte, error) {
	CanonicalizeTopLevelOrder(node)
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(node.YNode()); err != nil {
		return nil, fmt.Errorf("encoding yaml node: %w", err)
	}
	if err := enc.Close(); err != nil {
		return nil, fmt.Errorf("closing yaml encoder: %w", err)
	}
	out := buf.Bytes()
	if len(out) > 0 && out[len(out)-1] != '\n' {
		out = append(out, '\n')
	}
	return out, nil
}

// AssignResourcePaths assigns deterministic relative package paths under `resources/` for each key.
func AssignResourcePaths(resources map[ResourceKey]*yaml.RNode, primaryNamespace string) map[ResourceKey]string {
	keys := make([]ResourceKey, 0, len(resources))
	for k := range resources {
		keys = append(keys, k)
	}
	SortResourceKeys(keys)

	candidatePaths := make(map[ResourceKey]string, len(keys))
	pathCounts := map[string]int{}

	for _, k := range keys {
		p := canonicalResourceRelPath(k, primaryNamespace, false)
		candidatePaths[k] = p
		pathCounts[p]++
	}

	finalPaths := make(map[ResourceKey]string, len(keys))
	for _, k := range keys {
		p := candidatePaths[k]
		if pathCounts[p] > 1 {
			p = canonicalResourceRelPath(k, primaryNamespace, true)
		}
		finalPaths[k] = p
	}
	return finalPaths
}

func canonicalResourceRelPath(k ResourceKey, primaryNamespace string, includeGroup bool) string {
	safeName := sanitizeFileSegment(k.Name)
	if k.Kind == "CustomResourceDefinition" {
		return "resources/crds/" + safeName + ".yaml"
	}

	kindSlug := sanitizeFileSegment(strings.ToLower(k.Kind))
	prefix := kindSlug
	if includeGroup && k.Group != "" {
		prefix = sanitizeFileSegment(strings.ToLower(k.Group)) + "-" + kindSlug
	}
	baseFile := prefix + "-" + safeName + ".yaml"

	if k.Namespace != "" && primaryNamespace != "" && k.Namespace != primaryNamespace {
		return "resources/" + sanitizeFileSegment(k.Namespace) + "/" + baseFile
	}
	return "resources/" + baseFile
}

func sanitizeFileSegment(raw string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	res := strings.Trim(b.String(), "-")
	if res == "" {
		return "resource"
	}
	return res
}

// SimplePackagePlan holds prepared files for a Kustomize or plain YAML package import/update.
type SimplePackagePlan struct {
	ManagedFiles    map[string][]byte
	KptfileBytes    []byte
	ImportLock      kilnv1alpha1.ImportLock
	ImportLockBytes []byte
}

// WriteSimplePackagePlan writes managedFiles, Kptfile, and import-lock.yaml to outputDir,
// cleaning previously tracked managed files while preserving user-owned directories (extra/, config/, secrets/).
func WriteSimplePackagePlan(
	outputDir string,
	plan *SimplePackagePlan,
	prevIntegrity kilnv1alpha1.LockIntegrity,
) error {
	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		return fmt.Errorf("creating package directory %q: %w", outputDir, err)
	}

	if len(prevIntegrity.ManagedFiles) > 0 {
		for _, rel := range prevIntegrity.ManagedFiles {
			cleanRel := strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(rel)), "./")
			if cleanRel == "" {
				continue
			}
			absPath := filepath.Join(outputDir, filepath.FromSlash(cleanRel))
			if err := os.Remove(absPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("cleaning previous managed file %q: %w", absPath, err)
			}
		}
		pruneEmptySubdirs(filepath.Join(outputDir, "resources"))
	} else if len(prevIntegrity.ManagedPaths) > 0 {
		for _, rel := range prevIntegrity.ManagedPaths {
			cleanRel := strings.TrimSuffix(filepath.ToSlash(strings.TrimSpace(rel)), "/")
			if cleanRel == "" {
				continue
			}
			absPath := filepath.Join(outputDir, filepath.FromSlash(cleanRel))
			if err := os.RemoveAll(absPath); err != nil {
				return fmt.Errorf("cleaning previous managed path %q: %w", absPath, err)
			}
		}
	}

	if err := os.MkdirAll(filepath.Join(outputDir, "resources"), 0o755); err != nil {
		return fmt.Errorf("creating resources directory: %w", err)
	}

	keys := SortedKeys(plan.ManagedFiles)
	for _, relPath := range keys {
		if err := writeFileWithDirs(filepath.Join(outputDir, filepath.FromSlash(relPath)), plan.ManagedFiles[relPath]); err != nil {
			return err
		}
	}
	if err := writeFileWithDirs(filepath.Join(outputDir, pkgmodel.KptfileName), plan.KptfileBytes); err != nil {
		return err
	}
	if err := writeFileWithDirs(filepath.Join(outputDir, LockFileName), plan.ImportLockBytes); err != nil {
		return err
	}
	return nil
}

// ValidatePackageInMemory overlays managedFiles, Kptfile, and import-lock.yaml onto any existing
// user-owned files in outputDir inside an in-memory FS and runs Kiln's Kptfile pipeline to verify validity.
func ValidatePackageInMemory(
	ctx context.Context,
	outputDir string,
	plan *SimplePackagePlan,
	prevIntegrity kilnv1alpha1.LockIntegrity,
) ([]Diagnostic, error) {
	memFS := fstest.MapFS{}

	prevManagedFiles := make(map[string]bool, len(prevIntegrity.ManagedFiles))
	for _, mf := range prevIntegrity.ManagedFiles {
		prevManagedFiles[strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(mf)), "./")] = true
	}

	if info, err := os.Stat(outputDir); err == nil && info.IsDir() {
		walkErr := filepath.WalkDir(outputDir, func(p string, d fs.DirEntry, wErr error) error {
			if wErr != nil {
				return wErr
			}
			if d.IsDir() {
				if p != outputDir && strings.HasPrefix(d.Name(), ".") {
					return fs.SkipDir
				}
				return nil
			}
			rel, relErr := filepath.Rel(outputDir, p)
			if relErr != nil {
				return relErr
			}
			relSlash := filepath.ToSlash(rel)
			if len(prevManagedFiles) > 0 {
				if prevManagedFiles[relSlash] {
					return nil
				}
			} else if BelongsToManagedPaths(relSlash, prevIntegrity.ManagedPaths) {
				return nil
			}
			data, readErr := os.ReadFile(p)
			if readErr != nil {
				return readErr
			}
			memFS[relSlash] = &fstest.MapFile{Data: data, Mode: 0o644}
			return nil
		})
		if walkErr != nil {
			return nil, fmt.Errorf("staging existing package files for validation: %w", walkErr)
		}
	}

	for rel, data := range plan.ManagedFiles {
		memFS[rel] = &fstest.MapFile{Data: data, Mode: 0o644}
	}
	memFS[pkgmodel.KptfileName] = &fstest.MapFile{Data: plan.KptfileBytes, Mode: 0o644}
	memFS[LockFileName] = &fstest.MapFile{Data: plan.ImportLockBytes, Mode: 0o644}

	pkg, err := pkgmodel.LoadPackageFromFS(memFS)
	if err != nil {
		return nil, fmt.Errorf("loading staged kpt package: %w", err)
	}
	runRes, err := pipeline.New().Run(ctx, pkg, pipeline.RunOptions{})
	if err != nil {
		return nil, fmt.Errorf("validating staged kpt package pipeline: %w", err)
	}

	diags := make([]Diagnostic, 0, len(runRes.Results))
	for _, r := range runRes.Results {
		sev := SeverityInfo
		switch r.Severity {
		case framework.Warning:
			sev = SeverityWarning
		case framework.Error:
			sev = SeverityError
		}
		resLoc := ""
		if r.ResourceRef != nil {
			resLoc = r.ResourceRef.Kind + "/" + r.ResourceRef.Name
		}
		fieldPath := ""
		if r.Field != nil {
			fieldPath = r.Field.Path
		}
		diags = append(diags, Diagnostic{
			Severity:  sev,
			Resource:  resLoc,
			FieldPath: fieldPath,
			Message:   r.Message,
		})
	}
	return diags, nil
}

// ComputeDigestSHA256 computes a canonical `sha256:<hex>` digest over ordered byte chunks.
func ComputeDigestSHA256(chunks ...[]byte) string {
	h := sha256.New()
	for _, c := range chunks {
		_, _ = h.Write(c)
		_, _ = h.Write([]byte{0})
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// SortedKeys returns the sorted string keys of a map.
func SortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// GitFetchSpec configures fetching a Git repository snapshot for Kustomize or YAML import.
type GitFetchSpec struct {
	URL string
	Ref string
}

// GitSnapshot represents a fetched and unpacked temporary Git repository working tree.
type GitSnapshot struct {
	Dir      string
	Revision string
	Digest   string
	Cleanup  func()
}

// FetchGitToTempDir fetches a Git repository using Kiln's pure-Go Git client and unpacks
// the full tree into a temporary directory so relative references (e.g. Kustomize `../base`) resolve.
func FetchGitToTempDir(ctx context.Context, client *git.Client, spec GitFetchSpec) (*GitSnapshot, error) {
	if client == nil {
		client = git.NewClient()
	}

	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	applyLocalGitConfig := func(opts *git.FetchOptions) {
		opts.UseLocalAuth = cfg.UseLocalGitAuth()
		opts.SSHKeyFile = cfg.ResolveGitSSHKeyFile()
		opts.KnownHostsFile = cfg.ResolveGitKnownHostsFile()
	}

	fetchOpts := BuildGitFetchOptions(spec.URL, spec.Ref)
	applyLocalGitConfig(&fetchOpts)
	res, err := client.Fetch(ctx, fetchOpts)
	if err != nil {
		// If ref was specified and branch fetch failed, retry as tag (and finally commit SHA).
		ref := strings.TrimSpace(spec.Ref)
		if ref != "" && !strings.HasPrefix(ref, "refs/") {
			tagOpts := git.FetchOptions{URL: spec.URL, Tag: ref}
			applyLocalGitConfig(&tagOpts)
			if tagRes, tagErr := client.Fetch(ctx, tagOpts); tagErr == nil {
				res, err = tagRes, nil
			} else if isHexCommit(ref) {
				commitOpts := git.FetchOptions{URL: spec.URL, Commit: ref}
				applyLocalGitConfig(&commitOpts)
				if cRes, cErr := client.Fetch(ctx, commitOpts); cErr == nil {
					res, err = cRes, nil
				}
			}
		}
	}
	if err != nil {
		return nil, fmt.Errorf("fetching git source %q: %w", spec.URL, err)
	}

	tmpDir, err := os.MkdirTemp("", "kiln-import-git-*")
	if err != nil {
		return nil, fmt.Errorf("creating temp dir for git import: %w", err)
	}
	if err := oci.UnpackToDir(res.TarGz, tmpDir, 0); err != nil {
		_ = os.RemoveAll(tmpDir)
		return nil, fmt.Errorf("unpacking git snapshot: %w", err)
	}

	return &GitSnapshot{
		Dir:      tmpDir,
		Revision: res.Revision,
		Digest:   res.Digest,
		Cleanup: func() {
			_ = os.RemoveAll(tmpDir)
		},
	}, nil
}

// BuildGitFetchOptions maps a generic `--ref` string (branch, `refs/tags/...`, `refs/heads/...`, or commit SHA)
// to git.FetchOptions.
func BuildGitFetchOptions(repoURL, ref string) git.FetchOptions {
	trimmed := strings.TrimSpace(ref)
	opts := git.FetchOptions{URL: strings.TrimSpace(repoURL)}
	switch {
	case trimmed == "":
		return opts
	case strings.HasPrefix(trimmed, "refs/tags/"):
		opts.Tag = strings.TrimPrefix(trimmed, "refs/tags/")
	case strings.HasPrefix(trimmed, "refs/heads/"):
		opts.Branch = strings.TrimPrefix(trimmed, "refs/heads/")
	case isHexCommit(trimmed):
		opts.Commit = trimmed
	default:
		opts.Branch = trimmed
	}
	return opts
}

// IsGitURL heuristically checks whether a source string points to a Git repository URL.
func IsGitURL(raw string) bool {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "git@") || strings.HasPrefix(s, "ssh://") || strings.HasPrefix(s, "git://") {
		return true
	}
	if strings.HasPrefix(s, "file://") {
		return true
	}
	return (strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "http://")) && strings.HasSuffix(s, ".git")
}

// IsHTTPURL reports whether raw starts with http:// or https://.
func IsHTTPURL(raw string) bool {
	s := strings.TrimSpace(raw)
	return strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://")
}

func isHexCommit(s string) bool {
	if len(s) != 40 {
		return false
	}
	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') && (r < 'A' || r > 'F') {
			return false
		}
	}
	return true
}

func pruneEmptySubdirs(root string) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		sub := filepath.Join(root, entry.Name())
		pruneEmptySubdirs(sub)
		if subEntries, readErr := os.ReadDir(sub); readErr == nil && len(subEntries) == 0 {
			_ = os.Remove(sub)
		}
	}
}

func writeFileWithDirs(absPath string, data []byte) error {
	parent := filepath.Dir(absPath)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return fmt.Errorf("creating parent directory %q: %w", parent, err)
	}
	if err := os.WriteFile(absPath, data, 0o644); err != nil {
		return fmt.Errorf("writing file %q: %w", absPath, err)
	}
	return nil
}
