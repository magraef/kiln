package helm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Masterminds/semver/v3"
	"helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/cli"
	"helm.sh/helm/v3/pkg/downloader"
	"helm.sh/helm/v3/pkg/getter"
	"helm.sh/helm/v3/pkg/registry"
	"helm.sh/helm/v3/pkg/repo"
	"sigs.k8s.io/yaml"
)

const (
	defaultHTTPTimeout      = 60 * time.Second
	chartutilValuesFileName = "values.yaml"
)

// LoadedChart contains an in-memory Helm chart alongside its verified upstream provenance.
type LoadedChart struct {
	Chart           *chart.Chart
	RawValuesYAML   string
	SourceType      SourceType
	RepoURL         string
	ChartRef        string
	ResolvedVersion string
	Digest          string
	OCIRef          string
}

// FetcherOption customizes a ChartFetcher instance.
type FetcherOption func(*ChartFetcher)

// WithHTTPClient overrides the HTTP client used when fetching HTTP(S) chart repositories and archives.
func WithHTTPClient(client *http.Client) FetcherOption {
	return func(f *ChartFetcher) {
		if client != nil {
			f.httpClient = client
		}
	}
}

// ChartFetcher resolves and loads Helm charts from HTTP repositories, OCI registries, archives, or directories.
type ChartFetcher struct {
	httpClient *http.Client
}

// NewFetcher constructs a ChartFetcher with sensible defaults and optional overrides.
func NewFetcher(opts ...FetcherOption) *ChartFetcher {
	f := &ChartFetcher{
		httpClient: &http.Client{
			Timeout: defaultHTTPTimeout,
		},
	}
	for _, opt := range opts {
		opt(f)
	}
	return f
}

// Fetch loads the Helm chart specified by src and computes its cryptographic SHA-256 digest.
func (f *ChartFetcher) Fetch(ctx context.Context, src ChartSource) (*LoadedChart, error) {
	if f.httpClient == nil {
		f.httpClient = &http.Client{Timeout: defaultHTTPTimeout}
	}

	chartRef := strings.TrimSpace(src.Chart)
	repoRef := strings.TrimSpace(src.Repo)
	if chartRef == "" && !registry.IsOCI(repoRef) {
		return nil, fmt.Errorf("helm: chart reference is required")
	}

	switch {
	case registry.IsOCI(chartRef) || registry.IsOCI(repoRef):
		return f.fetchOCI(ctx, src)
	case repoRef != "":
		return f.fetchHTTPChartRepo(ctx, src)
	default:
		return f.fetchLocal(src)
	}
}

func (f *ChartFetcher) fetchLocal(src ChartSource) (*LoadedChart, error) {
	info, err := os.Stat(src.Chart)
	if err != nil {
		return nil, fmt.Errorf("stat local chart %q: %w", src.Chart, err)
	}

	if !info.IsDir() {
		archiveBytes, err := os.ReadFile(src.Chart)
		if err != nil {
			return nil, fmt.Errorf("reading chart archive %q: %w", src.Chart, err)
		}
		return loadFromArchiveBytes(archiveBytes, SourceArchive, "", src.Chart, "")
	}

	if err := ensureDirDependencies(src.Chart, src.BuildDependencies, f.httpClient); err != nil {
		return nil, err
	}

	chrt, err := loader.LoadDir(src.Chart)
	if err != nil {
		return nil, fmt.Errorf("loading chart directory %q: %w", src.Chart, err)
	}
	if err := checkMissingDependencies(chrt); err != nil {
		return nil, err
	}

	digest, err := hashDirectory(src.Chart)
	if err != nil {
		return nil, fmt.Errorf("hashing chart directory %q: %w", src.Chart, err)
	}

	return &LoadedChart{
		Chart:           chrt,
		RawValuesYAML:   extractRawValuesYAML(chrt),
		SourceType:      SourceDir,
		ChartRef:        src.Chart,
		ResolvedVersion: chrt.Metadata.Version,
		Digest:          "sha256:" + digest,
	}, nil
}

func (f *ChartFetcher) fetchHTTPChartRepo(ctx context.Context, src ChartSource) (*LoadedChart, error) {
	repoURL := strings.TrimRight(strings.TrimSpace(src.Repo), "/")
	indexURL := repoURL + "/index.yaml"

	indexBytes, err := f.httpGet(ctx, indexURL)
	if err != nil {
		return nil, fmt.Errorf("fetching chart repository index %q: %w", indexURL, err)
	}

	var idx repo.IndexFile
	if err := yaml.Unmarshal(indexBytes, &idx); err != nil {
		return nil, fmt.Errorf("parsing repository index %q: %w", indexURL, err)
	}
	idx.SortEntries()

	cv, err := idx.Get(src.Chart, src.Version)
	if err != nil {
		return nil, fmt.Errorf("resolving chart %q version %q in %q: %w", src.Chart, src.Version, repoURL, err)
	}
	if len(cv.URLs) == 0 {
		return nil, fmt.Errorf("helm: chart %q version %q has no download urls in index", src.Chart, cv.Version)
	}

	archiveURL, err := resolveArchiveURL(repoURL+"/", cv.URLs[0])
	if err != nil {
		return nil, fmt.Errorf("resolving chart url %q: %w", cv.URLs[0], err)
	}

	archiveBytes, err := f.httpGet(ctx, archiveURL)
	if err != nil {
		return nil, fmt.Errorf("downloading chart archive %q: %w", archiveURL, err)
	}

	sum := sha256.Sum256(archiveBytes)
	actualHex := hex.EncodeToString(sum[:])
	expectedHex := strings.TrimPrefix(strings.TrimSpace(cv.Digest), "sha256:")
	if len(expectedHex) == 64 && !strings.EqualFold(expectedHex, actualHex) {
		return nil, fmt.Errorf(
			"helm: archive sha256 mismatch for %q: index expected %s, got %s",
			archiveURL,
			expectedHex,
			actualHex,
		)
	}

	return loadFromArchiveBytes(archiveBytes, SourceRepo, repoURL, src.Chart, "")
}

func (f *ChartFetcher) fetchOCI(ctx context.Context, src ChartSource) (*LoadedChart, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("checking context before oci pull: %w", err)
	}

	regClient, err := registry.NewClient(registry.ClientOptHTTPClient(f.httpClient))
	if err != nil {
		return nil, fmt.Errorf("creating helm oci registry client: %w", err)
	}

	rawRef, err := resolveOCIRepositoryRef(src.Repo, src.Chart)
	if err != nil {
		return nil, err
	}

	baseRepo := stripOCITagOrDigest(rawRef)
	version := strings.TrimSpace(src.Version)

	var (
		resolvedRef string
		pullRes     *registry.PullResult
	)

	switch {
	case hasOCITagOrDigest(rawRef) && version == "":
		resolvedRef = rawRef
		pullRes, err = regClient.Pull(resolvedRef, registry.PullOptWithChart(true))
	case version == "" || isSemverRangeConstraint(version):
		tags, tagErr := regClient.Tags(baseRepo)
		if tagErr != nil {
			return nil, fmt.Errorf("listing tags for oci chart %q: %w", baseRepo, tagErr)
		}
		tag, selErr := selectOCITag(tags, version)
		if selErr != nil {
			return nil, fmt.Errorf("resolving version %q for oci chart %q: %w", version, baseRepo, selErr)
		}
		resolvedRef = baseRepo + ":" + tag
		pullRes, err = regClient.Pull(resolvedRef, registry.PullOptWithChart(true))
	default:
		resolvedRef = baseRepo + ":" + version
		pullRes, err = regClient.Pull(resolvedRef, registry.PullOptWithChart(true))
		if err != nil {
			// Fall back to tag lookup so e.g. --version 1.16.2 matches tag v1.16.2.
			if tags, tagErr := regClient.Tags(baseRepo); tagErr == nil {
				if tag, selErr := selectOCITag(tags, "="+version); selErr == nil && tag != version {
					resolvedRef = baseRepo + ":" + tag
					pullRes, err = regClient.Pull(resolvedRef, registry.PullOptWithChart(true))
				}
			}
		}
	}
	if err != nil {
		return nil, fmt.Errorf("pulling oci chart %q: %w", resolvedRef, err)
	}
	if pullRes.Chart == nil || len(pullRes.Chart.Data) == 0 {
		return nil, fmt.Errorf("helm: oci pull for %q returned empty chart payload", resolvedRef)
	}

	chartURI := fmt.Sprintf("%s://%s", registry.OCIScheme, baseRepo)
	ociRef := fmt.Sprintf("%s://%s", registry.OCIScheme, resolvedRef)
	return loadFromArchiveBytes(pullRes.Chart.Data, SourceOCI, "", chartURI, ociRef)
}

func resolveOCIRepositoryRef(repoRef, chartRef string) (string, error) {
	prefix := registry.OCIScheme + "://"
	trimmedChart := strings.TrimSpace(chartRef)
	trimmedRepo := strings.TrimSpace(repoRef)

	if registry.IsOCI(trimmedChart) {
		ref := strings.TrimRight(strings.TrimPrefix(trimmedChart, prefix), "/")
		if ref == "" {
			return "", fmt.Errorf("helm: empty oci chart reference")
		}
		return ref, nil
	}

	if registry.IsOCI(trimmedRepo) {
		base := strings.TrimRight(strings.TrimPrefix(trimmedRepo, prefix), "/")
		if base == "" {
			return "", fmt.Errorf("helm: empty oci repository reference")
		}
		chart := strings.Trim(trimmedChart, "/")
		if chart == "" {
			return base, nil
		}
		baseNoTag := stripOCITagOrDigest(base)
		if baseNoTag == chart || strings.HasSuffix(baseNoTag, "/"+chart) {
			return base, nil
		}
		return base + "/" + chart, nil
	}

	return "", fmt.Errorf("helm: expected oci:// reference in chart or repo")
}

func hasOCITagOrDigest(ref string) bool {
	if strings.Contains(ref, "@") {
		return true
	}
	lastSlash := strings.LastIndexByte(ref, '/')
	lastColon := strings.LastIndexByte(ref, ':')
	return lastColon > lastSlash
}

func stripOCITagOrDigest(ref string) string {
	s := ref
	if atIdx := strings.IndexByte(s, '@'); atIdx >= 0 {
		s = s[:atIdx]
	}
	lastSlash := strings.LastIndexByte(s, '/')
	if colonIdx := strings.LastIndexByte(s, ':'); colonIdx > lastSlash {
		s = s[:colonIdx]
	}
	return s
}

func isSemverRangeConstraint(version string) bool {
	return strings.ContainsAny(version, "^~><*xX,| ")
}

func selectOCITag(tags []string, constraint string) (string, error) {
	if len(tags) == 0 {
		return "", fmt.Errorf("no tags published in repository (specify an explicit --version)")
	}

	trimmedConstraint := strings.TrimSpace(constraint)
	if trimmedConstraint != "" {
		c, err := semver.NewConstraint(trimmedConstraint)
		if err != nil {
			return "", fmt.Errorf("invalid semver constraint %q: %w", trimmedConstraint, err)
		}
		var (
			bestVer *semver.Version
			bestTag string
		)
		for _, tag := range tags {
			v, err := semver.NewVersion(tag)
			if err != nil || !c.Check(v) {
				continue
			}
			if bestVer == nil || v.GreaterThan(bestVer) {
				bestVer = v
				bestTag = tag
			}
		}
		if bestTag == "" {
			return "", fmt.Errorf("no tag matches constraint %q", trimmedConstraint)
		}
		return bestTag, nil
	}

	// No version requested: prefer the highest stable semver tag, falling back to prereleases.
	var (
		bestStableVer *semver.Version
		bestStableTag string
		bestAnyVer    *semver.Version
		bestAnyTag    string
	)
	for _, tag := range tags {
		v, err := semver.NewVersion(tag)
		if err != nil {
			continue
		}
		if bestAnyVer == nil || v.GreaterThan(bestAnyVer) {
			bestAnyVer = v
			bestAnyTag = tag
		}
		if v.Prerelease() == "" && (bestStableVer == nil || v.GreaterThan(bestStableVer)) {
			bestStableVer = v
			bestStableTag = tag
		}
	}
	if bestStableTag != "" {
		return bestStableTag, nil
	}
	if bestAnyTag != "" {
		return bestAnyTag, nil
	}
	return "", fmt.Errorf("no valid semver tags found (specify an explicit --version)")
}

func (f *ChartFetcher) httpGet(ctx context.Context, targetURL string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, fmt.Errorf("building request for %q: %w", targetURL, err)
	}

	resp, err := f.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("performing get %q: %w", targetURL, err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("unexpected http status %d from %q", resp.StatusCode, targetURL)
	}

	const maxChartHTTPBytes = 100 * 1024 * 1024
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxChartHTTPBytes+1))
	if err != nil {
		return nil, fmt.Errorf("reading response body from %q: %w", targetURL, err)
	}
	if int64(len(body)) > maxChartHTTPBytes {
		return nil, fmt.Errorf("response body from %q exceeds %d bytes limit", targetURL, maxChartHTTPBytes)
	}
	return body, nil
}

func loadFromArchiveBytes(
	archiveBytes []byte,
	sourceType SourceType,
	repoURL string,
	chartRef string,
	ociRef string,
) (*LoadedChart, error) {
	sum := sha256.Sum256(archiveBytes)
	digest := "sha256:" + hex.EncodeToString(sum[:])

	chrt, err := loader.LoadArchive(bytes.NewReader(archiveBytes))
	if err != nil {
		return nil, fmt.Errorf("loading chart archive %q: %w", chartRef, err)
	}

	return &LoadedChart{
		Chart:           chrt,
		RawValuesYAML:   extractRawValuesYAML(chrt),
		SourceType:      sourceType,
		RepoURL:         repoURL,
		ChartRef:        chartRef,
		ResolvedVersion: chrt.Metadata.Version,
		Digest:          digest,
		OCIRef:          ociRef,
	}, nil
}

func extractRawValuesYAML(chrt *chart.Chart) string {
	for _, f := range chrt.Raw {
		if f.Name == chartutilValuesFileName {
			return string(f.Data)
		}
	}
	return ""
}

func resolveArchiveURL(baseRepoURL, chartEntryURL string) (string, error) {
	parsedEntry, err := url.Parse(chartEntryURL)
	if err != nil {
		return "", err
	}
	if parsedEntry.IsAbs() {
		return parsedEntry.String(), nil
	}
	base, err := url.Parse(baseRepoURL)
	if err != nil {
		return "", err
	}
	return base.ResolveReference(parsedEntry).String(), nil
}

func ensureDirDependencies(chartDir string, canBuild bool, httpClient *http.Client) error {
	chrt, err := loader.LoadDir(chartDir)
	if err != nil {
		return fmt.Errorf("loading chart directory %q: %w", chartDir, err)
	}
	missingErr := checkMissingDependencies(chrt)
	if missingErr == nil {
		return nil
	}
	if !canBuild {
		return missingErr
	}

	settings := cli.New()
	regClient, err := registry.NewClient(registry.ClientOptHTTPClient(httpClient))
	if err != nil {
		return fmt.Errorf("initializing registry client for dependency build: %w", err)
	}
	man := &downloader.Manager{
		Out:              io.Discard,
		ChartPath:        chartDir,
		Getters:          getter.All(settings),
		RegistryClient:   regClient,
		RepositoryConfig: settings.RepositoryConfig,
		RepositoryCache:  settings.RepositoryCache,
	}
	if err := man.Build(); err != nil {
		return fmt.Errorf("building chart dependencies in %q: %w", chartDir, err)
	}
	return nil
}

func checkMissingDependencies(chrt *chart.Chart) error {
	if chrt.Metadata == nil || len(chrt.Metadata.Dependencies) == 0 {
		return nil
	}
	present := make(map[string]bool, len(chrt.Dependencies()))
	for _, sub := range chrt.Dependencies() {
		present[sub.Name()] = true
	}
	var missing []string
	for _, dep := range chrt.Metadata.Dependencies {
		name := dep.Name
		if dep.Alias != "" {
			name = dep.Alias
		}
		if !present[name] && !present[dep.Name] {
			missing = append(missing, dep.Name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("%w: %s (pass --build-dependencies to download)", ErrMissingDependencies, strings.Join(missing, ", "))
	}
	return nil
}

func hashDirectory(dir string) (string, error) {
	var relPaths []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		relPaths = append(relPaths, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return "", err
	}
	sort.Strings(relPaths)

	h := sha256.New()
	for _, rel := range relPaths {
		data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
		if err != nil {
			return "", err
		}
		_, _ = io.WriteString(h, rel)
		_, _ = h.Write([]byte{0})
		_, _ = h.Write(data)
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
