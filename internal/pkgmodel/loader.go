package pkgmodel

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	"sigs.k8s.io/kustomize/kyaml/kio"
	"sigs.k8s.io/kustomize/kyaml/kio/kioutil"
	"sigs.k8s.io/kustomize/kyaml/yaml"
	sigsyaml "sigs.k8s.io/yaml"
)

var (
	// ErrMissingKptfile indicates a package directory or filesystem lacks a root Kptfile.
	ErrMissingKptfile = errors.New("pkgmodel: missing Kptfile")

	// ErrOverrideNotMatched indicates a ConfigOverride matched zero resources in the package.
	ErrOverrideNotMatched = errors.New("pkgmodel: config override matched no resource")
)

// Package represents a loaded Kpt package consisting of its Kptfile, KRM resources,
// and any nested Kpt subpackages (subdirectories containing their own Kptfile).
type Package struct {
	Subpath     string
	Kptfile     *Kptfile
	Resources   []*yaml.RNode
	Subpackages []*Package
}

// ConfigOverride patches an ApplyFeature or other local-config KRM resource in memory
// without mutating files on disk.
type ConfigOverride struct {
	APIVersion string         `json:"apiVersion,omitempty"`
	Kind       string         `json:"kind"`
	Name       string         `json:"name"`
	Namespace  string         `json:"namespace,omitempty"`
	Subpath    string         `json:"subpath,omitempty"`
	Patch      map[string]any `json:"patch"`
}

// LoadPackage loads a Kpt package from a local filesystem directory.
func LoadPackage(dir string) (*Package, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return nil, fmt.Errorf("stat package directory %q: %w", dir, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("pkgmodel: %q is not a directory", dir)
	}
	return LoadPackageFromFS(os.DirFS(dir))
}

// LoadPackageFromFS loads a Kpt package (and any nested Kpt subpackages) from any fs.FS.
func LoadPackageFromFS(fsys fs.FS) (*Package, error) {
	return loadPackageFromFS(fsys, "")
}

func loadPackageFromFS(fsys fs.FS, subpath string) (*Package, error) {
	kptRaw, err := fs.ReadFile(fsys, KptfileName)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, ErrMissingKptfile
		}
		return nil, fmt.Errorf("reading %s: %w", KptfileName, err)
	}

	var kf Kptfile
	if err := sigsyaml.Unmarshal(kptRaw, &kf); err != nil {
		return nil, fmt.Errorf("unmarshaling %s: %w", KptfileName, err)
	}

	yamlPaths, subpkgDirs, err := collectPackageEntries(fsys)
	if err != nil {
		return nil, err
	}

	resources := make([]*yaml.RNode, 0, len(yamlPaths))
	for _, relPath := range yamlPaths {
		raw, err := fs.ReadFile(fsys, relPath)
		if err != nil {
			return nil, fmt.Errorf("reading resource %q: %w", relPath, err)
		}

		nodes, err := parseYAMLDocuments(raw, relPath)
		if err != nil {
			return nil, fmt.Errorf("parsing resource %q: %w", relPath, err)
		}
		resources = append(resources, nodes...)
	}

	subpackages := make([]*Package, 0, len(subpkgDirs))
	for _, dir := range subpkgDirs {
		subFS, err := fs.Sub(fsys, dir)
		if err != nil {
			return nil, fmt.Errorf("opening subpackage %q: %w", dir, err)
		}
		childPath := dir
		if subpath != "" {
			childPath = path.Join(subpath, dir)
		}
		subPkg, err := loadPackageFromFS(subFS, childPath)
		if err != nil {
			return nil, fmt.Errorf("loading subpackage %q: %w", childPath, err)
		}
		subpackages = append(subpackages, subPkg)
	}

	return &Package{
		Subpath:     subpath,
		Kptfile:     &kf,
		Resources:   resources,
		Subpackages: subpackages,
	}, nil
}

func collectPackageEntries(fsys fs.FS) (yamlPaths []string, subpkgDirs []string, err error) {
	yamlPaths = []string{}
	subpkgDirs = []string{}
	err = fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if p == "." {
			return nil
		}
		base := path.Base(p)
		if strings.HasPrefix(base, ".") {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			if _, statErr := fs.Stat(fsys, path.Join(p, KptfileName)); statErr == nil {
				subpkgDirs = append(subpkgDirs, p)
				return fs.SkipDir
			}
			return nil
		}
		if p == KptfileName {
			return nil
		}
		ext := strings.ToLower(path.Ext(base))
		if ext != ".yaml" && ext != ".yml" {
			return nil
		}
		yamlPaths = append(yamlPaths, p)
		return nil
	})
	if err != nil {
		return nil, nil, fmt.Errorf("walking package filesystem: %w", err)
	}

	sort.Strings(yamlPaths)
	sort.Strings(subpkgDirs)
	return yamlPaths, subpkgDirs, nil
}

func parseYAMLDocuments(raw []byte, relPath string) ([]*yaml.RNode, error) {
	reader := &kio.ByteReader{
		Reader:                bytes.NewReader(raw),
		OmitReaderAnnotations: true,
	}
	parsed, err := reader.Read()
	if err != nil {
		return nil, err
	}

	cleanPath := NormalizePackagePath(relPath)
	nodes := make([]*yaml.RNode, 0, len(parsed))
	docIdx := 0
	for _, n := range parsed {
		if n == nil || n.IsNilOrEmpty() {
			continue
		}
		if strings.TrimSpace(n.GetKind()) == "" || strings.TrimSpace(n.GetApiVersion()) == "" {
			continue
		}
		if err := SetPathAnnotation(n, cleanPath, docIdx); err != nil {
			return nil, err
		}
		nodes = append(nodes, n)
		docIdx++
	}
	return nodes, nil
}

// NormalizePackagePath converts a relative package file path into canonical slash-separated form.
func NormalizePackagePath(p string) string {
	slashed := filepath.ToSlash(strings.TrimSpace(p))
	cleaned := path.Clean(slashed)
	return strings.TrimPrefix(cleaned, "./")
}

// SetPathAnnotation attaches standard Kpt path and index annotations to an RNode.
func SetPathAnnotation(node *yaml.RNode, relPath string, index int) error {
	annos := node.GetAnnotations()
	if annos == nil {
		annos = map[string]string{}
	}
	annos[kioutil.PathAnnotation] = NormalizePackagePath(relPath)
	annos[kioutil.IndexAnnotation] = strconv.Itoa(index)
	if err := node.SetAnnotations(annos); err != nil {
		return fmt.Errorf("setting kpt path annotations on %q: %w", relPath, err)
	}
	return nil
}

// PathAnnotation returns the normalized `config.kubernetes.io/path` annotation of a node.
func PathAnnotation(node *yaml.RNode) string {
	if node == nil {
		return ""
	}
	annos := node.GetAnnotations()
	if len(annos) == 0 {
		return ""
	}
	if p := strings.TrimSpace(annos[kioutil.PathAnnotation]); p != "" {
		return NormalizePackagePath(p)
	}
	if p := strings.TrimSpace(annos[kioutil.LegacyPathAnnotation]); p != "" {
		return NormalizePackagePath(p)
	}
	return ""
}

// IsLocalConfig reports whether a KRM resource carries `config.kubernetes.io/local-config: "true"`.
func IsLocalConfig(node *yaml.RNode) bool {
	if node == nil {
		return false
	}
	annos := node.GetAnnotations()
	return strings.EqualFold(strings.TrimSpace(annos[kilnv1alpha1.AnnotationLocalConfig]), "true")
}

// StripLocalConfig returns a new slice excluding resources annotated with `config.kubernetes.io/local-config: "true"`.
func StripLocalConfig(nodes []*yaml.RNode) []*yaml.RNode {
	out := make([]*yaml.RNode, 0, len(nodes))
	for _, n := range nodes {
		if n == nil || IsLocalConfig(n) {
			continue
		}
		out = append(out, n)
	}
	return out
}

// ApplyConfigOverrides merges in-memory patch maps onto matching KRM resources without touching disk.
func ApplyConfigOverrides(nodes []*yaml.RNode, overrides []ConfigOverride) error {
	for _, ov := range overrides {
		if strings.TrimSpace(ov.Kind) == "" || strings.TrimSpace(ov.Name) == "" {
			return fmt.Errorf("pkgmodel: config override requires non-empty kind and name")
		}
		matched, err := applySingleOverride(nodes, "", ov)
		if err != nil {
			return err
		}
		if matched == 0 {
			return fmt.Errorf("%w: %s/%s", ErrOverrideNotMatched, ov.Kind, ov.Name)
		}
	}
	return nil
}

// ApplyConfigOverridesToTree applies overrides across a root package and all nested subpackages,
// returning ErrOverrideNotMatched if any override matches zero resources across the entire tree.
func ApplyConfigOverridesToTree(pkg *Package, overrides []ConfigOverride) error {
	if pkg == nil || len(overrides) == 0 {
		return nil
	}
	for _, ov := range overrides {
		if strings.TrimSpace(ov.Kind) == "" || strings.TrimSpace(ov.Name) == "" {
			return fmt.Errorf("pkgmodel: config override requires non-empty kind and name")
		}
		matched, err := applyOverrideRecursive(pkg, ov)
		if err != nil {
			return err
		}
		if matched == 0 {
			return fmt.Errorf("%w: %s/%s", ErrOverrideNotMatched, ov.Kind, ov.Name)
		}
	}
	return nil
}

func applyOverrideRecursive(pkg *Package, ov ConfigOverride) (int, error) {
	if pkg == nil {
		return 0, nil
	}
	total := 0
	if ov.Subpath == "" || NormalizePackagePath(ov.Subpath) == NormalizePackagePath(pkg.Subpath) {
		n, err := applySingleOverride(pkg.Resources, pkg.Subpath, ov)
		if err != nil {
			return 0, err
		}
		total += n
	}
	for _, sub := range pkg.Subpackages {
		n, err := applyOverrideRecursive(sub, ov)
		if err != nil {
			return 0, err
		}
		total += n
	}
	return total, nil
}

func applySingleOverride(nodes []*yaml.RNode, subpath string, ov ConfigOverride) (int, error) {
	if ov.Subpath != "" && NormalizePackagePath(ov.Subpath) != NormalizePackagePath(subpath) {
		return 0, nil
	}
	matched := 0
	for i, node := range nodes {
		if !matchesOverride(node, ov) {
			continue
		}
		matched++
		origPath := PathAnnotation(node)
		origIdx := node.GetAnnotations()[kioutil.IndexAnnotation]

		baseMap, err := NodeToMap(node)
		if err != nil {
			return 0, fmt.Errorf("decoding override target %s/%s: %w", ov.Kind, ov.Name, err)
		}
		merged := deepMergeMaps(baseMap, ov.Patch)
		rebuilt, err := MapToNode(merged)
		if err != nil {
			return 0, fmt.Errorf("encoding override target %s/%s: %w", ov.Kind, ov.Name, err)
		}
		if origPath != "" {
			idx, _ := strconv.Atoi(origIdx)
			if err := SetPathAnnotation(rebuilt, origPath, idx); err != nil {
				return 0, err
			}
		}
		nodes[i] = rebuilt
	}
	return matched, nil
}

// ClonePackage returns a deep copy of a Package tree (including all RNodes and Subpackages).
func ClonePackage(pkg *Package) *Package {
	if pkg == nil {
		return nil
	}
	resCopy := make([]*yaml.RNode, 0, len(pkg.Resources))
	for _, n := range pkg.Resources {
		if n != nil {
			resCopy = append(resCopy, n.Copy())
		}
	}
	subCopy := make([]*Package, 0, len(pkg.Subpackages))
	for _, sub := range pkg.Subpackages {
		subCopy = append(subCopy, ClonePackage(sub))
	}
	return &Package{
		Subpath:     pkg.Subpath,
		Kptfile:     pkg.Kptfile,
		Resources:   resCopy,
		Subpackages: subCopy,
	}
}

func matchesOverride(node *yaml.RNode, ov ConfigOverride) bool {
	if node == nil {
		return false
	}
	if node.GetKind() != ov.Kind || node.GetName() != ov.Name {
		return false
	}
	if ov.APIVersion != "" && node.GetApiVersion() != ov.APIVersion {
		return false
	}
	if ov.Namespace != "" && node.GetNamespace() != ov.Namespace {
		return false
	}
	return true
}

func deepMergeMaps(dst, src map[string]any) map[string]any {
	out := make(map[string]any, len(dst)+len(src))
	for k, v := range dst {
		out[k] = DeepCopyValue(v)
	}
	for k, sv := range src {
		if srcSub, okSrc := sv.(map[string]any); okSrc {
			if dstSub, okDst := out[k].(map[string]any); okDst {
				out[k] = deepMergeMaps(dstSub, srcSub)
				continue
			}
		}
		out[k] = DeepCopyValue(sv)
	}
	return out
}

// DeepCopyMap returns an independent deep copy of a map[string]any without requiring type assertions.
func DeepCopyMap(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	cp := make(map[string]any, len(m))
	for k, val := range m {
		cp[k] = DeepCopyValue(val)
	}
	return cp
}

// DeepCopyValue returns an independent deep copy of a JSON/YAML-compatible value tree.
func DeepCopyValue(v any) any {
	switch typed := v.(type) {
	case map[string]any:
		return DeepCopyMap(typed)
	case []any:
		cp := make([]any, len(typed))
		for i, val := range typed {
			cp[i] = DeepCopyValue(val)
		}
		return cp
	default:
		return typed
	}
}

// NodeToMap decodes an RNode into a plain map[string]any.
func NodeToMap(node *yaml.RNode) (map[string]any, error) {
	s, err := node.String()
	if err != nil {
		return nil, fmt.Errorf("serializing rnode: %w", err)
	}
	out := map[string]any{}
	if err := sigsyaml.Unmarshal([]byte(s), &out); err != nil {
		return nil, fmt.Errorf("decoding rnode yaml: %w", err)
	}
	return out, nil
}

// MapToNode encodes a plain map[string]any into a canonicalized RNode.
func MapToNode(m map[string]any) (*yaml.RNode, error) {
	raw, err := sigsyaml.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("marshaling map to yaml: %w", err)
	}
	node, err := yaml.Parse(string(raw))
	if err != nil {
		return nil, fmt.Errorf("parsing yaml into rnode: %w", err)
	}
	CanonicalizeTopLevelOrder(node)
	return node, nil
}

// FormatResources renders a slice of RNodes into clean multi-document YAML bytes,
// stripping internal Kpt path/index annotations and canonicalizing top-level keys.
func FormatResources(nodes []*yaml.RNode) ([]byte, error) {
	if len(nodes) == 0 {
		return nil, nil
	}

	cleaned := make([]*yaml.RNode, 0, len(nodes))
	for _, n := range nodes {
		if n == nil || n.IsNilOrEmpty() {
			continue
		}
		cp := n.Copy()
		annos := cp.GetAnnotations()
		if len(annos) > 0 {
			delete(annos, kioutil.PathAnnotation)
			delete(annos, kioutil.IndexAnnotation)
			delete(annos, kioutil.LegacyPathAnnotation)
			delete(annos, kioutil.LegacyIndexAnnotation)
			if err := cp.SetAnnotations(annos); err != nil {
				return nil, fmt.Errorf("cleaning internal annotations: %w", err)
			}
		}
		CanonicalizeTopLevelOrder(cp)
		cleaned = append(cleaned, cp)
	}

	var buf bytes.Buffer
	writer := kio.ByteWriter{
		Writer: &buf,
	}
	if err := writer.Write(cleaned); err != nil {
		return nil, fmt.Errorf("formatting krm resources: %w", err)
	}
	return buf.Bytes(), nil
}

// CanonicalizeTopLevelOrder orders standard top-level KRM fields deterministically.
func CanonicalizeTopLevelOrder(node *yaml.RNode) {
	if node == nil || node.YNode() == nil || node.YNode().Kind != yaml.MappingNode {
		return
	}

	priority := map[string]int{
		"apiVersion": 1,
		"kind":       2,
		"metadata":   3,
		"type":       4,
		"spec":       5,
		"data":       6,
		"stringData": 7,
		"binaryData": 8,
		"rules":      9,
		"roleRef":    10,
		"subjects":   11,
	}

	content := node.YNode().Content
	type kvPair struct {
		kNode *yaml.Node
		vNode *yaml.Node
		key   string
		rank  int
	}
	pairs := make([]kvPair, 0, len(content)/2)
	for i := 0; i+1 < len(content); i += 2 {
		k := content[i].Value
		r, ok := priority[k]
		if !ok {
			r = 100
		}
		pairs = append(pairs, kvPair{
			kNode: content[i],
			vNode: content[i+1],
			key:   k,
			rank:  r,
		})
	}

	sort.SliceStable(pairs, func(i, j int) bool {
		if pairs[i].rank != pairs[j].rank {
			return pairs[i].rank < pairs[j].rank
		}
		return pairs[i].key < pairs[j].key
	})

	rebuilt := make([]*yaml.Node, 0, len(content))
	for _, p := range pairs {
		rebuilt = append(rebuilt, p.kNode, p.vNode)
	}
	node.YNode().Content = rebuilt
}
