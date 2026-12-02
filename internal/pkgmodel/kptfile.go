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
	kf := existing
	if kf == nil {
		kf = &Kptfile{
			TypeMeta: kilnv1alpha1.TypeMeta{
				APIVersion: KptfileAPIVersion,
				Kind:       KptfileKind,
			},
			Metadata: kilnv1alpha1.ObjectMeta{
				Name: pkgName,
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
		kf.Metadata.Name = pkgName
	}
	if description != "" {
		if kf.Info == nil {
			kf.Info = &PackageInfo{}
		}
		kf.Info.Description = description
	}

	var userMutators []Function
	var userValidators []Function
	if kf.Pipeline != nil {
		for _, fn := range kf.Pipeline.Mutators {
			if isImporterManagedMutator(fn) {
				continue
			}
			userMutators = append(userMutators, fn)
		}
		for _, fn := range kf.Pipeline.Validators {
			if fn.Name == validateStepName {
				continue
			}
			userValidators = append(userValidators, fn)
		}
	}

	mutators := make([]Function, 0, len(featureMutators)+len(userMutators)+1)
	mutators = append(mutators, featureMutators...)
	mutators = append(mutators, userMutators...)
	if includePodChecksum {
		mutators = append(mutators, Function{
			Name:  checksumStepName,
			Image: podChecksumImage,
		})
	}

	validators := make([]Function, 0, len(userValidators)+1)
	if len(featureMutators) > 0 {
		validators = append(validators, Function{
			Name:  validateStepName,
			Image: validateFeaturesImage,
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

func isImporterManagedMutator(fn Function) bool {
	if fn.Name == checksumStepName {
		return true
	}
	return strings.HasPrefix(fn.Name, managedStepPrefix) && strings.HasPrefix(fn.ConfigPath, "config/")
}
