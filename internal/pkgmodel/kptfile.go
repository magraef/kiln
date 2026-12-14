// Package pkgmodel provides Kpt v1 Kptfile types and lossless pipeline merging helpers.
package pkgmodel

import (
	"fmt"
	"os"
	"strings"

	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	"sigs.k8s.io/yaml"
)

const (
	// KptfileAPIVersion is the upstream Kpt v1 API version.
	KptfileAPIVersion = "kpt.dev/v1"

	// KptfileKind is the upstream Kptfile resource kind.
	KptfileKind = "Kptfile"

	// KptfileName is the canonical filename for a Kpt package manifest.
	KptfileName = "Kptfile"

	managedStepPrefix = "feature-"
	paramsStepName    = "apply-params"
	paramsConfigPath  = "config/params.yaml"
	checksumStepName  = "recompute-pod-checksums"
	validateStepName  = "validate-features"
)

// Kptfile models a standard upstream `kpt.dev/v1` Kptfile manifest.
type Kptfile struct {
	kilnv1alpha1.TypeMeta `json:",inline"`
	Metadata              kilnv1alpha1.ObjectMeta `json:"metadata"`
	Upstream              map[string]any          `json:"upstream,omitempty"`
	UpstreamLock          map[string]any          `json:"upstreamLock,omitempty"`
	Info                  *PackageInfo            `json:"info,omitempty"`
	Pipeline              *Pipeline               `json:"pipeline,omitempty"`
	Inventory             map[string]any          `json:"inventory,omitempty"`
}

// PackageInfo holds human-readable metadata in a Kptfile.
type PackageInfo struct {
	Site        string   `json:"site,omitempty"`
	Description string   `json:"description,omitempty"`
	Keywords    []string `json:"keywords,omitempty"`
}

// Pipeline declares ordered KRM mutators and validators in a Kptfile.
type Pipeline struct {
	Mutators   []Function `json:"mutators,omitempty"`
	Validators []Function `json:"validators,omitempty"`
}

// Function represents a single KRM function invocation in a Kptfile pipeline.
type Function struct {
	Name       string            `json:"name,omitempty"`
	Image      string            `json:"image"`
	ConfigPath string            `json:"configPath,omitempty"`
	ConfigMap  map[string]string `json:"configMap,omitempty"`
	Selectors  []Selector        `json:"selectors,omitempty"`
	Exclude    []Selector        `json:"exclude,omitempty"`
}

// Selector filters target KRM resources passed to a Kpt pipeline function.
type Selector struct {
	APIVersion  string            `json:"apiVersion,omitempty"`
	Kind        string            `json:"kind,omitempty"`
	Name        string            `json:"name,omitempty"`
	Namespace   string            `json:"namespace,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

// LoadKptfile reads and unmarshals a Kptfile from disk.
func LoadKptfile(path string) (*Kptfile, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading kptfile %q: %w", path, err)
	}

	var kf Kptfile
	if err := yaml.Unmarshal(raw, &kf); err != nil {
		return nil, fmt.Errorf("unmarshaling kptfile %q: %w", path, err)
	}
	return &kf, nil
}

// MarshalKptfile serializes a Kptfile to canonical YAML bytes.
func MarshalKptfile(kf *Kptfile) ([]byte, error) {
	out, err := yaml.Marshal(kf)
	if err != nil {
		return nil, fmt.Errorf("marshaling kptfile: %w", err)
	}
	return out, nil
}

// MergePipelineInput configures lossless Kptfile pipeline merging for importer updates.
type MergePipelineInput struct {
	Existing                *Kptfile
	PackageName             string
	Description             string
	ManagedMutators         []Function
	PreviousManagedMutators []string
	IncludePodChecksum      bool
	PodChecksumImage        string
	IncludeValidateFeatures bool
	ValidateFeaturesImage   string
}

// MergeManagedPipeline updates importer-managed feature mutators, checksum mutator, and validator
// on an existing or newly created Kptfile while preserving user-authored mutators and validators.
func MergeManagedPipeline(
	existing *Kptfile,
	pkgName string,
	description string,
	featureMutators []Function,
	includePodChecksum bool,
	podChecksumImage string,
	validateFeaturesImage string,
) *Kptfile {
	return MergeManagedPipelineWithOptions(MergePipelineInput{
		Existing:                existing,
		PackageName:             pkgName,
		Description:             description,
		ManagedMutators:         featureMutators,
		IncludePodChecksum:      includePodChecksum,
		PodChecksumImage:        podChecksumImage,
		IncludeValidateFeatures: len(featureMutators) > 0,
		ValidateFeaturesImage:   validateFeaturesImage,
	})
}

// MergeManagedPipelineWithOptions updates importer-managed mutators and validators while
// preserving user-authored mutators (including user ApplyFeature mutators) in their exact
// relative position before or after the managed mutator block.
func MergeManagedPipelineWithOptions(in MergePipelineInput) *Kptfile {
	kf := in.Existing
	if kf == nil {
		kf = &Kptfile{
			TypeMeta: kilnv1alpha1.TypeMeta{
				APIVersion: KptfileAPIVersion,
				Kind:       KptfileKind,
			},
			Metadata: kilnv1alpha1.ObjectMeta{
				Name: in.PackageName,
			},
		}
	}

	if kf.APIVersion == "" {
		kf.APIVersion = KptfileAPIVersion
	}
	if kf.Kind == "" {
		kf.Kind = KptfileKind
	}
	if kf.Metadata.Name == "" {
		kf.Metadata.Name = in.PackageName
	}
	if in.Description != "" {
		if kf.Info == nil {
			kf.Info = &PackageInfo{}
		}
		kf.Info.Description = in.Description
	}

	prevManagedSet := make(map[string]bool, len(in.PreviousManagedMutators))
	for _, name := range in.PreviousManagedMutators {
		if trimmed := strings.TrimSpace(name); trimmed != "" {
			prevManagedSet[trimmed] = true
		}
	}
	currentManagedSet := make(map[string]bool, len(in.ManagedMutators))
	for _, fn := range in.ManagedMutators {
		if trimmed := strings.TrimSpace(fn.Name); trimmed != "" {
			currentManagedSet[trimmed] = true
		}
	}

	var beforeManaged []Function
	var afterManaged []Function
	var userValidators []Function
	seenManaged := false

	if kf.Pipeline != nil {
		for _, fn := range kf.Pipeline.Mutators {
			if isManagedMutator(fn, prevManagedSet, currentManagedSet) {
				if fn.Name != checksumStepName {
					seenManaged = true
				}
				continue
			}
			if seenManaged {
				afterManaged = append(afterManaged, fn)
			} else {
				beforeManaged = append(beforeManaged, fn)
			}
		}
		for _, fn := range kf.Pipeline.Validators {
			if fn.Name == validateStepName {
				continue
			}
			userValidators = append(userValidators, fn)
		}
	}

	// If the existing Kptfile had no managed mutators (e.g., fresh import or user-only Kptfile),
	// run importer-managed mutators before user mutators so user mutators can customize rendered output.
	if !seenManaged {
		afterManaged = append(beforeManaged, afterManaged...)
		beforeManaged = nil
	}

	mutators := make([]Function, 0, len(beforeManaged)+len(in.ManagedMutators)+len(afterManaged)+1)
	mutators = append(mutators, beforeManaged...)
	mutators = append(mutators, in.ManagedMutators...)
	mutators = append(mutators, afterManaged...)
	if in.IncludePodChecksum {
		mutators = append(mutators, Function{
			Name:  checksumStepName,
			Image: in.PodChecksumImage,
		})
	}

	validators := make([]Function, 0, len(userValidators)+1)
	if in.IncludeValidateFeatures {
		validators = append(validators, Function{
			Name:  validateStepName,
			Image: in.ValidateFeaturesImage,
		})
	}
	validators = append(validators, userValidators...)

	if len(mutators) > 0 || len(validators) > 0 {
		kf.Pipeline = &Pipeline{
			Mutators:   mutators,
			Validators: validators,
		}
	} else {
		kf.Pipeline = nil
	}

	return kf
}

func isManagedMutator(fn Function, prevManagedSet, currentManagedSet map[string]bool) bool {
	if fn.Name == checksumStepName {
		return true
	}
	if currentManagedSet[fn.Name] {
		return true
	}
	if len(prevManagedSet) > 0 {
		return prevManagedSet[fn.Name]
	}
	if fn.Name == paramsStepName && fn.ConfigPath == paramsConfigPath {
		return true
	}
	return strings.HasPrefix(fn.Name, managedStepPrefix) && strings.HasPrefix(fn.ConfigPath, "config/")
}
