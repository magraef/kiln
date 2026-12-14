package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/magraef/kiln/internal/importer"
	"github.com/magraef/kiln/internal/importer/helm"
	kptimporter "github.com/magraef/kiln/internal/importer/kpt"
	"github.com/magraef/kiln/internal/importer/kustomize"
	yamlimporter "github.com/magraef/kiln/internal/importer/yaml"
	"github.com/spf13/cobra"
	"helm.sh/helm/v3/pkg/strvals"
	"sigs.k8s.io/yaml"
)

func newImportCommand(
	helmAdapter *helm.Adapter,
	kustomizeAdapter *kustomize.Adapter,
	yamlAdapter *yamlimporter.Adapter,
	kptAdapter *kptimporter.Adapter,
) *cobra.Command {
	importCmd := &cobra.Command{
		Use:   "import",
		Short: "Import external Kubernetes configuration sources into Kpt packages",
	}

	importCmd.AddCommand(
		newImportHelmCommand(helmAdapter),
		newImportKustomizeCommand(kustomizeAdapter),
		newImportYAMLCommand(yamlAdapter),
		newImportKptCommand(kptAdapter),
		newImportInspectCommand(helmAdapter),
		newImportUpdateCommand(helmAdapter, kustomizeAdapter, yamlAdapter, kptAdapter),
	)
	return importCmd
}

type importHelmFlags struct {
	repo              string
	chart             string
	version           string
	outputDir         string
	pkgName           string
	releaseName       string
	namespace         string
	createNamespace   bool
	kubeVersion       string
	apiVersions       []string
	valuesFiles       []string
	setValues         []string
	extractFeatures   []string
	extractParams     []string
	extractName       bool
	autoFeatures      bool
	autoParams        bool
	skipCRDs          bool
	crdsAsFeature     bool
	includeTests      bool
	hookPolicy        string
	nonDetPolicy      string
	buildDependencies bool
	isStrict          bool
	keepOriginAnno    bool
}

func newImportHelmCommand(adapter *helm.Adapter) *cobra.Command {
	flags := &importHelmFlags{}

	cmd := &cobra.Command{
		Use:   "helm",
		Short: "Import a Helm chart into a Kpt package and generate KRM feature functions",
		RunE: func(cmd *cobra.Command, _ []string) error {
			autoFeaturesChanged := cmd.Flags().Changed("auto-features")
			autoParamsChanged := cmd.Flags().Changed("auto-params")
			extractNameChanged := cmd.Flags().Changed("extract-name")
			spec, err := buildHelmImportSpec(flags, autoFeaturesChanged, autoParamsChanged, extractNameChanged)
			if err != nil {
				return err
			}
			res, err := adapter.Import(cmd.Context(), spec)
			if err != nil {
				return err
			}
			printImportResult(cmd.OutOrStdout(), cmd.ErrOrStderr(), "Imported", res)
			return nil
		},
	}

	f := cmd.Flags()
	f.StringVar(&flags.repo, "repo", "", "Helm HTTP(S) or OCI (oci://...) chart repository URL")
	f.StringVar(&flags.chart, "chart", "", "Chart name, OCI URI (oci://...), .tgz archive, or local directory")
	f.StringVar(&flags.version, "version", "", "Chart version or semver constraint")
	f.StringVarP(&flags.outputDir, "output", "o", "", "Output directory for the generated Kpt package")
	f.StringVar(&flags.pkgName, "name", "", "Override Kpt package name (defaults to output directory basename)")
	f.StringVar(&flags.releaseName, "release-name", "", "Helm release name used during rendering")
	f.StringVarP(&flags.namespace, "namespace", "n", "", "Target Kubernetes namespace")
	f.BoolVar(&flags.createNamespace, "create-namespace", true, "Synthesize Namespace resource when --namespace is set")
	f.StringVar(&flags.kubeVersion, "kube-version", helm.DefaultKubeVersion, "Pinned Kubernetes version for .Capabilities.KubeVersion")
	f.StringArrayVarP(&flags.apiVersions, "api-version", "a", nil, "Extra API versions exposed via .Capabilities.APIVersions")
	f.StringArrayVarP(&flags.valuesFiles, "values", "f", nil, "Base Helm values YAML files")
	f.StringArrayVar(&flags.setValues, "set", nil, "Base Helm value overrides (key1=val1,key2=val2)")
	f.StringArrayVar(&flags.extractFeatures, "extract-feature", nil, "Extract specific chart feature into KRM FeatureDefinition (<name> or <name>:<key=val,...>)")
	f.StringArrayVar(&flags.extractParams, "extract-param", nil, "Trace a base Helm value into # kpt-set: setters and config/params.yaml (<paramName>:<helmPath> or <helmPath>)")
	f.BoolVar(&flags.extractName, "extract-name", false, "Trace Helm Release.Name across base and feature resources as a # kpt-set: ${name} setter in config/params.yaml")
	f.BoolVar(&flags.autoFeatures, "auto-features", true, "Automatically discover and extract chart feature toggles into KRM functions")
	f.BoolVar(&flags.autoParams, "auto-params", true, "Automatically discover and trace non-feature base Helm scalar values and Release.Name into # kpt-set: setters and config/params.yaml")
	f.BoolVar(&flags.skipCRDs, "skip-crds", false, "Do not extract CRDs from chart crds/ directories")
	f.BoolVar(&flags.crdsAsFeature, "crds-as-feature", false, "Wrap static chart crds/ directory resources into a toggleable crds feature (config/crds.yaml)")
	f.BoolVar(&flags.includeTests, "include-tests", false, "Retain Helm test hook resources")
	f.StringVar(&flags.hookPolicy, "hook-policy", "translate", "Helm hook policy: translate | strip | fail")
	f.StringVar(&flags.nonDetPolicy, "on-nondeterministic", "warn", "Policy for non-deterministic templates: warn | error | ignore")
	f.BoolVar(&flags.buildDependencies, "build-dependencies", false, "Build missing Chart.yaml dependencies for local directories")
	f.BoolVar(&flags.isStrict, "strict", false, "Fail rendering on missing template map keys")
	f.BoolVar(&flags.keepOriginAnno, "keep-origin-annotations", false, "Add kiln.dev/upstream-chart annotation to resources")

	_ = cmd.MarkFlagRequired("chart")
	_ = cmd.MarkFlagRequired("output")
	return cmd
}

func buildHelmImportSpec(
	flags *importHelmFlags,
	autoFeaturesChanged bool,
	autoParamsChanged bool,
	extractNameChanged bool,
) (helm.Spec, error) {
	hookPolicy, err := helm.ParseHookPolicy(flags.hookPolicy)
	if err != nil {
		return helm.Spec{}, err
	}
	nonDetPolicy, err := helm.ParseNonDetPolicy(flags.nonDetPolicy)
	if err != nil {
		return helm.Spec{}, err
	}

	baseValues := map[string]any{}
	for _, expr := range flags.setValues {
		if err := strvals.ParseInto(expr, baseValues); err != nil {
			return helm.Spec{}, fmt.Errorf("parsing --set %q: %w", expr, err)
		}
	}

	features := map[string]helm.FeatureInput{}
	for _, rawFeat := range flags.extractFeatures {
		fi, err := parseExtractFeatureFlag(rawFeat)
		if err != nil {
			return helm.Spec{}, err
		}
		features[fi.Name] = fi
	}

	params := map[string]helm.ParamInput{}
	for _, rawParam := range flags.extractParams {
		pName, pInput, err := parseExtractParamFlag(rawParam)
		if err != nil {
			return helm.Spec{}, err
		}
		params[pName] = pInput
	}

	autoExtract := flags.autoFeatures
	if len(features) > 0 && !autoFeaturesChanged {
		// Explicit --extract-feature flags act as a targeted selection unless --auto-features is also explicitly set.
		autoExtract = false
	}

	autoExtractParams := flags.autoParams
	if len(params) > 0 && !autoParamsChanged {
		autoExtractParams = false
	}
	extractName := flags.extractName
	if autoExtractParams && !extractNameChanged {
		extractName = true
	}

	return helm.Spec{
		Source: helm.ChartSource{
			Repo:              flags.repo,
			Chart:             flags.chart,
			Version:           flags.version,
			BuildDependencies: flags.buildDependencies,
		},
		OutputDir:            flags.outputDir,
		PackageName:          flags.pkgName,
		ReleaseName:          flags.releaseName,
		Namespace:            flags.namespace,
		CreateNamespace:      flags.createNamespace,
		KubeVersion:          flags.kubeVersion,
		APIVersions:          flags.apiVersions,
		SkipCRDs:             flags.skipCRDs,
		CRDsAsFeature:        flags.crdsAsFeature,
		IncludeTests:         flags.includeTests,
		HookPolicy:           hookPolicy,
		NonDetPolicy:         nonDetPolicy,
		BaseValues:           baseValues,
		ValuesFiles:          flags.valuesFiles,
		Features:             features,
		Params:               params,
		ExtractReleaseName:   extractName,
		AutoExtractFeatures:  autoExtract,
		AutoExtractParams:    autoExtractParams,
		IsStrict:             flags.isStrict,
		KeepOriginAnnotation: flags.keepOriginAnno,
	}, nil
}

func parseExtractParamFlag(raw string) (string, helm.ParamInput, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", helm.ParamInput{}, fmt.Errorf("cli: empty --extract-param value")
	}
	colonIdx := strings.IndexByte(trimmed, ':')
	if colonIdx < 0 {
		return trimmed, helm.ParamInput{HelmPath: trimmed}, nil
	}
	name := strings.TrimSpace(trimmed[:colonIdx])
	helmPath := strings.TrimSpace(trimmed[colonIdx+1:])
	if name == "" || helmPath == "" {
		return "", helm.ParamInput{}, fmt.Errorf(
			"cli: invalid --extract-param %q (expected <paramName>:<helmPath> or <helmPath>)",
			raw,
		)
	}
	return name, helm.ParamInput{HelmPath: helmPath}, nil
}

func parseExtractFeatureFlag(raw string) (helm.FeatureInput, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return helm.FeatureInput{}, fmt.Errorf("cli: empty --extract-feature value")
	}

	colonIdx := strings.IndexByte(trimmed, ':')
	if colonIdx < 0 {
		return helm.FeatureInput{
			Name: trimmed,
		}, nil
	}

	name := strings.TrimSpace(trimmed[:colonIdx])
	assignExpr := strings.TrimSpace(trimmed[colonIdx+1:])
	if name == "" || assignExpr == "" {
		return helm.FeatureInput{}, fmt.Errorf("cli: invalid --extract-feature %q (expected <name>:<key=val,...>)", raw)
	}

	enableVals := map[string]any{}
	if err := strvals.ParseInto(assignExpr, enableVals); err != nil {
		return helm.FeatureInput{}, fmt.Errorf("parsing --extract-feature %q: %w", raw, err)
	}
	return helm.FeatureInput{
		Name:         name,
		EnableValues: enableVals,
	}, nil
}

func newImportInspectCommand(adapter *helm.Adapter) *cobra.Command {
	inspectCmd := &cobra.Command{
		Use:   "inspect",
		Short: "Inspect an upstream configuration source prior to importing",
	}

	var (
		repo              string
		chart             string
		version           string
		kubeVersion       string
		namespace         string
		buildDependencies bool
		outputFormat      string
	)

	helmCmd := &cobra.Command{
		Use:   "helm",
		Short: "Inspect CRDs, hooks, template hazards, and candidate KRM features in a Helm chart",
		RunE: func(cmd *cobra.Command, _ []string) error {
			report, err := adapter.Inspect(cmd.Context(), helm.InspectSpec{
				Source: helm.ChartSource{
					Repo:              repo,
					Chart:             chart,
					Version:           version,
					BuildDependencies: buildDependencies,
				},
				KubeVersion: kubeVersion,
				Namespace:   namespace,
			})
			if err != nil {
				return err
			}
			return renderInspectionReport(cmd.OutOrStdout(), report, outputFormat)
		},
	}

	f := helmCmd.Flags()
	f.StringVar(&repo, "repo", "", "Helm HTTP(S) or OCI (oci://...) chart repository URL")
	f.StringVar(&chart, "chart", "", "Chart name, OCI URI (oci://...), .tgz archive, or local directory")
	f.StringVar(&version, "version", "", "Chart version or semver constraint")
	f.StringVar(&kubeVersion, "kube-version", helm.DefaultKubeVersion, "Target Kubernetes version")
	f.StringVarP(&namespace, "namespace", "n", "default", "Namespace used during inspection render")
	f.BoolVar(&buildDependencies, "build-dependencies", false, "Build missing Chart.yaml dependencies for local directories")
	f.StringVarP(&outputFormat, "output", "o", "text", "Output format: text | yaml | json")
	_ = helmCmd.MarkFlagRequired("chart")

	inspectCmd.AddCommand(helmCmd)
	return inspectCmd
}

func newImportKustomizeCommand(adapter *kustomize.Adapter) *cobra.Command {
	var (
		source          string
		subpath         string
		ref             string
		outputDir       string
		pkgName         string
		namespace       string
		createNamespace bool
		loadRestrictor  string
		enableHelm      bool
	)

	cmd := &cobra.Command{
		Use:   "kustomize [dir-or-git-url]",
		Short: "Import a Kustomize directory or Git overlay into a Kpt package",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			resolvedSource := strings.TrimSpace(source)
			if len(args) == 1 {
				if resolvedSource != "" {
					return fmt.Errorf("cli: specify either a positional source argument or --source, not both")
				}
				resolvedSource = strings.TrimSpace(args[0])
			}
			if resolvedSource == "" {
				return fmt.Errorf("cli: kustomize source directory or git url is required")
			}

			res, err := adapter.Import(cmd.Context(), kustomize.Spec{
				Source:          resolvedSource,
				Subpath:         subpath,
				Ref:             ref,
				OutputDir:       outputDir,
				PackageName:     pkgName,
				Namespace:       namespace,
				CreateNamespace: createNamespace,
				LoadRestrictor:  loadRestrictor,
				EnableHelm:      enableHelm,
			})
			if err != nil {
				return err
			}
			printImportResult(cmd.OutOrStdout(), cmd.ErrOrStderr(), "Imported", res)
			return nil
		},
	}

	f := cmd.Flags()
	f.StringVarP(&source, "source", "s", "", "Local Kustomize directory or Git repository URL")
	f.StringVar(&subpath, "subpath", "", "Subpath inside the source directory or Git repository")
	f.StringVar(&ref, "ref", "", "Git branch, tag, or commit SHA when importing from a Git repository")
	f.StringVarP(&outputDir, "output", "o", "", "Output directory for the generated Kpt package")
	f.StringVar(&pkgName, "name", "", "Override Kpt package name (defaults to output directory basename)")
	f.StringVarP(&namespace, "namespace", "n", "", "Optional target Kubernetes namespace")
	f.BoolVar(&createNamespace, "create-namespace", true, "Synthesize Namespace resource when --namespace is set")
	f.StringVar(&loadRestrictor, "load-restrictor", kustomize.LoadRestrictorRootOnly, "Kustomize file load restrictor: rootOnly | none")
	f.BoolVar(&enableHelm, "enable-helm", false, "Allow Kustomize helmCharts inflation during import")
	_ = cmd.MarkFlagRequired("output")
	return cmd
}

func newImportYAMLCommand(adapter *yamlimporter.Adapter) *cobra.Command {
	var (
		sources         []string
		repo            string
		ref             string
		subpath         string
		outputDir       string
		pkgName         string
		namespace       string
		createNamespace bool
		recursive       bool
	)

	cmd := &cobra.Command{
		Use:   "yaml [path-or-url...]",
		Short: "Import plain Kubernetes YAML files, directories, URLs, or Git paths into a Kpt package",
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			allSources := make([]string, 0, len(sources)+len(args))
			allSources = append(allSources, sources...)
			allSources = append(allSources, args...)

			res, err := adapter.Import(cmd.Context(), yamlimporter.Spec{
				Sources:         allSources,
				Repo:            repo,
				Ref:             ref,
				Subpath:         subpath,
				OutputDir:       outputDir,
				PackageName:     pkgName,
				Namespace:       namespace,
				CreateNamespace: createNamespace,
				Recursive:       recursive,
			})
			if err != nil {
				return err
			}
			printImportResult(cmd.OutOrStdout(), cmd.ErrOrStderr(), "Imported", res)
			return nil
		},
	}

	f := cmd.Flags()
	f.StringArrayVarP(&sources, "source", "f", nil, "Local YAML file, directory, or HTTP(S) manifest URL (repeatable)")
	f.StringVar(&repo, "repo", "", "Git repository URL containing plain YAML manifests")
	f.StringVar(&ref, "ref", "", "Git branch, tag, or commit SHA when using --repo")
	f.StringVar(&subpath, "subpath", "", "Subpath inside the Git repository when using --repo")
	f.StringVarP(&outputDir, "output", "o", "", "Output directory for the generated Kpt package")
	f.StringVar(&pkgName, "name", "", "Override Kpt package name (defaults to output directory basename)")
	f.StringVarP(&namespace, "namespace", "n", "", "Optional target Kubernetes namespace")
	f.BoolVar(&createNamespace, "create-namespace", true, "Synthesize Namespace resource when --namespace is set")
	f.BoolVarP(&recursive, "recursive", "R", true, "Recursively traverse subdirectories when importing YAML directories")
	_ = cmd.MarkFlagRequired("output")
	return cmd
}

func newImportKptCommand(adapter *kptimporter.Adapter) *cobra.Command {
	var (
		source    string
		subpath   string
		ref       string
		semver    string
		insecure  bool
		outputDir string
		pkgName   string
	)

	cmd := &cobra.Command{
		Use:   "kpt [oci-or-git-or-dir]",
		Short: "Import an upstream Kpt package (OCI, Git, or local directory) with ImportLock tracking",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			src := strings.TrimSpace(source)
			if len(args) == 1 && strings.TrimSpace(args[0]) != "" {
				src = strings.TrimSpace(args[0])
			}
			if src == "" {
				return fmt.Errorf("a source (oci://..., Git URL, or local directory) is required")
			}
			res, err := adapter.Import(cmd.Context(), kptimporter.Spec{
				Source:      src,
				Subpath:     subpath,
				Ref:         ref,
				Semver:      semver,
				Insecure:    insecure,
				OutputDir:   outputDir,
				PackageName: pkgName,
			})
			if err != nil {
				return err
			}
			printImportResult(cmd.OutOrStdout(), cmd.ErrOrStderr(), "Imported", res)
			return nil
		},
	}

	f := cmd.Flags()
	f.StringVarP(&source, "source", "s", "", "Upstream Kpt package source (oci://..., Git URL, or local directory)")
	f.StringVar(&subpath, "subpath", "", "Subpath inside the upstream Git repository, OCI artifact, or local directory")
	f.StringVar(&ref, "ref", "", "Git branch, tag, or commit SHA when importing from a Git repository")
	f.StringVar(&semver, "semver", "", "Optional OCI semver range constraint (e.g. ^0.1.0)")
	f.BoolVar(&insecure, "insecure", false, "Allow plain HTTP connections for OCI sources")
	f.StringVarP(&outputDir, "output", "o", "", "Output directory for the imported Kpt package")
	f.StringVar(&pkgName, "name", "", "Override Kpt package name (defaults to output directory basename)")
	_ = cmd.MarkFlagRequired("output")
	return cmd
}

func newImportUpdateCommand(
	helmAdapter *helm.Adapter,
	kustomizeAdapter *kustomize.Adapter,
	yamlAdapter *yamlimporter.Adapter,
	kptAdapter *kptimporter.Adapter,
) *cobra.Command {
	var (
		version      string
		ref          string
		nonDetPolicy string
		isDryRun     bool
		isForce      bool
	)

	cmd := &cobra.Command{
		Use:   "update <package-dir>",
		Short: "Deterministically regenerate importer-managed resources from import-lock.yaml",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			pkgDir := args[0]
			lock, err := importer.LoadImportLock(pkgDir)
			if err != nil {
				return err
			}

			var res *importer.Result
			switch strings.ToLower(strings.TrimSpace(lock.Upstream.Type)) {
			case importer.UpstreamTypeKustomize:
				res, err = kustomizeAdapter.Update(cmd.Context(), kustomize.UpdateSpec{
					PackageDir: pkgDir,
					Ref:        ref,
					IsDryRun:   isDryRun,
					IsForce:    isForce,
				})
			case importer.UpstreamTypeYAML:
				res, err = yamlAdapter.Update(cmd.Context(), yamlimporter.UpdateSpec{
					PackageDir: pkgDir,
					Ref:        ref,
					IsDryRun:   isDryRun,
					IsForce:    isForce,
				})
			case "kpt":
				res, err = kptAdapter.Update(cmd.Context(), kptimporter.UpdateSpec{
					PackageDir: pkgDir,
					Version:    version,
					Ref:        ref,
					IsDryRun:   isDryRun,
					IsForce:    isForce,
				})
			default:
				ndPolicy, parseErr := helm.ParseNonDetPolicy(nonDetPolicy)
				if parseErr != nil {
					return parseErr
				}
				res, err = helmAdapter.Update(cmd.Context(), helm.UpdateSpec{
					PackageDir:   pkgDir,
					Version:      version,
					NonDetPolicy: ndPolicy,
					IsDryRun:     isDryRun,
					IsForce:      isForce,
				})
			}
			if err != nil {
				return err
			}

			verb := "Updated"
			if isDryRun {
				verb = "Dry-run validated update for"
			}
			printImportResult(cmd.OutOrStdout(), cmd.ErrOrStderr(), verb, res)
			return nil
		},
	}

	f := cmd.Flags()
	f.StringVar(&version, "version", "", "Target upstream Helm chart version (defaults to locked version)")
	f.StringVar(&ref, "ref", "", "Target upstream Git branch, tag, or commit SHA for Kustomize/YAML imports")
	f.StringVar(&nonDetPolicy, "on-nondeterministic", "warn", "Policy for non-deterministic Helm templates: warn | error | ignore")
	f.BoolVar(&isDryRun, "dry-run", false, "Preview and validate upstream update without writing files")
	f.BoolVar(&isForce, "force", false, "Overwrite importer-managed files even if modified manually")
	return cmd
}

func printImportResult(out, errOut io.Writer, verb string, res *importer.Result) {
	if res.ChartName != "" {
		_, _ = fmt.Fprintf(
			out,
			"%s Kpt package %q (%s@%s, %d base resources, %d features)\n",
			verb,
			res.PackageName,
			res.ChartName,
			res.ChartVersion,
			res.ResourceCount,
			len(res.FeatureNames),
		)
	} else {
		sourceDesc := strings.TrimSpace(res.SourceType)
		if res.SourceRef != "" {
			if sourceDesc != "" {
				sourceDesc = sourceDesc + ": " + res.SourceRef
			} else {
				sourceDesc = res.SourceRef
			}
		}
		_, _ = fmt.Fprintf(
			out,
			"%s Kpt package %q (%s, %d base resources)\n",
			verb,
			res.PackageName,
			sourceDesc,
			res.ResourceCount,
		)
	}
	if len(res.FeatureNames) > 0 {
		_, _ = fmt.Fprintf(out, "  Features: %s\n", strings.Join(res.FeatureNames, ", "))
	}
	_, _ = fmt.Fprintf(out, "  Digest:   %s\n", res.Digest)
	_, _ = fmt.Fprintf(out, "  TreeHash: %s\n", res.ManagedTreeHash)

	for _, d := range res.Diagnostics {
		loc := d.Resource
		if d.FieldPath != "" {
			loc = loc + " (" + d.FieldPath + ")"
		}
		if loc != "" {
			_, _ = fmt.Fprintf(errOut, "[%s] %s: %s\n", d.Severity.String(), loc, d.Message)
			continue
		}
		_, _ = fmt.Fprintf(errOut, "[%s] %s\n", d.Severity.String(), d.Message)
	}
}

func renderInspectionReport(out io.Writer, report *helm.InspectionReport, format string) error {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "json":
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(report)
	case "yaml":
		raw, err := yaml.Marshal(report)
		if err != nil {
			return fmt.Errorf("marshaling inspection report: %w", err)
		}
		_, err = out.Write(raw)
		return err
	case "", "text":
		_, _ = fmt.Fprintf(out, "Chart:       %s@%s (appVersion: %s)\n", report.ChartName, report.ChartVersion, report.AppVersion)
		_, _ = fmt.Fprintf(out, "Digest:      %s\n", report.Digest)
		if report.Description != "" {
			_, _ = fmt.Fprintf(out, "Description: %s\n", report.Description)
		}
		_, _ = fmt.Fprintf(out, "CRDs:        %d\n", len(report.CRDs))
		for _, crd := range report.CRDs {
			_, _ = fmt.Fprintf(out, "  - %s (%s)\n", crd.Name, crd.Origin)
		}
		_, _ = fmt.Fprintf(out, "Hooks:       %d\n", len(report.Hooks))
		for _, h := range report.Hooks {
			_, _ = fmt.Fprintf(out, "  - %s/%s [%s]\n", h.Kind, h.Name, strings.Join(h.Events, ","))
		}
		if len(report.LookupTemplates) > 0 {
			_, _ = fmt.Fprintf(out, "Lookups:     %s\n", strings.Join(report.LookupTemplates, ", "))
		}
		if len(report.NonDeterministic) > 0 {
			_, _ = fmt.Fprintf(out, "Non-Det:     %s\n", strings.Join(report.NonDeterministic, ", "))
		}
		_, _ = fmt.Fprintf(out, "Candidate Features (%d):\n", len(report.CandidateFeatures))
		for _, cf := range report.CandidateFeatures {
			_, _ = fmt.Fprintf(
				out,
				"  - %s (%s, default=%v, %d params)\n",
				cf.Name,
				cf.ToggleHelmPath,
				cf.DefaultEnabled,
				len(cf.Params),
			)
		}
		return nil
	default:
		return fmt.Errorf("cli: unsupported output format %q (expected text, yaml, or json)", format)
	}
}
