package apply

import (
	"fmt"
	"sort"
	"strings"

	"github.com/magraef/kiln/internal/inventory"
	"github.com/magraef/kiln/internal/pkgmodel"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/kustomize/kyaml/kio/kioutil"
	"sigs.k8s.io/kustomize/kyaml/yaml"
)

// Wave groups KRM objects that share the same apply wave integer.
type Wave struct {
	Number  int
	Objects []*unstructured.Unstructured
}

// HasCRDs reports whether this wave contains any CustomResourceDefinition.
func (w Wave) HasCRDs() bool {
	for _, obj := range w.Objects {
		if obj != nil && obj.GetKind() == "CustomResourceDefinition" {
			return true
		}
	}
	return false
}

// NodesToUnstructured strips local-config and internal Kpt reader annotations and converts
// kyaml RNodes into Kubernetes Unstructured objects ready for cluster delivery.
func NodesToUnstructured(nodes []*yaml.RNode) ([]*unstructured.Unstructured, error) {
	liveNodes := pkgmodel.StripLocalConfig(nodes)
	objs := make([]*unstructured.Unstructured, 0, len(liveNodes))

	for _, n := range liveNodes {
		if n == nil || n.IsNilOrEmpty() {
			continue
		}
		cp := n.Copy()
		if annos := cp.GetAnnotations(); len(annos) > 0 {
			delete(annos, kioutil.PathAnnotation)
			delete(annos, kioutil.IndexAnnotation)
			delete(annos, kioutil.LegacyPathAnnotation)
			delete(annos, kioutil.LegacyIndexAnnotation)
			if err := cp.SetAnnotations(annos); err != nil {
				return nil, fmt.Errorf("cleaning internal annotations: %w", err)
			}
		}

		m, err := pkgmodel.NodeToMap(cp)
		if err != nil {
			return nil, fmt.Errorf("converting rnode %s/%s to unstructured: %w", n.GetKind(), n.GetName(), err)
		}

		obj := &unstructured.Unstructured{Object: m}
		if strings.TrimSpace(obj.GetAPIVersion()) == "" || strings.TrimSpace(obj.GetKind()) == "" {
			return nil, fmt.Errorf("apply: resource missing apiVersion or kind")
		}
		if strings.TrimSpace(obj.GetName()) == "" {
			return nil, fmt.Errorf("apply: %s resource missing metadata.name", obj.GetKind())
		}
		objs = append(objs, obj)
	}
	return objs, nil
}

// GroupIntoWaves sorts objects deterministically into ascending waves.
// Custom Resources whose API group is defined by a CustomResourceDefinition in the same package
// automatically default to wave 10 (after wave 0 workloads/webhooks and wave 5 post-install hooks)
// unless an explicit `kiln.dev/apply-wave` annotation is set.
// Within each wave, objects tie-break deterministically by (Group, Kind, Namespace, Name).
func GroupIntoWaves(objs []*unstructured.Unstructured) []Wave {
	if len(objs) == 0 {
		return []Wave{}
	}

	crdGroups := collectCRDGroups(objs)

	byWave := map[int][]*unstructured.Unstructured{}
	for _, obj := range objs {
		if obj == nil {
			continue
		}
		w := inventory.WaveForObjectWithCRDGroups(obj, crdGroups)
		byWave[w] = append(byWave[w], obj)
	}

	waveNums := make([]int, 0, len(byWave))
	for w := range byWave {
		waveNums = append(waveNums, w)
	}
	sort.Ints(waveNums)

	waves := make([]Wave, 0, len(waveNums))
	for _, w := range waveNums {
		group := byWave[w]
		sort.Slice(group, func(i, j int) bool {
			return compareObjects(group[i], group[j])
		})
		waves = append(waves, Wave{
			Number:  w,
			Objects: group,
		})
	}
	return waves
}

func collectCRDGroups(objs []*unstructured.Unstructured) map[string]bool {
	groups := map[string]bool{}
	for _, obj := range objs {
		if obj == nil || obj.GetKind() != "CustomResourceDefinition" {
			continue
		}
		if group, found, err := unstructured.NestedString(obj.Object, "spec", "group"); err == nil && found {
			if trimmed := strings.TrimSpace(group); trimmed != "" {
				groups[trimmed] = true
			}
		}
	}
	return groups
}

func compareObjects(a, b *unstructured.Unstructured) bool {
	ga := a.GroupVersionKind().Group
	gb := b.GroupVersionKind().Group
	if ga != gb {
		return ga < gb
	}
	if a.GetKind() != b.GetKind() {
		return a.GetKind() < b.GetKind()
	}
	if a.GetNamespace() != b.GetNamespace() {
		return a.GetNamespace() < b.GetNamespace()
	}
	return a.GetName() < b.GetName()
}
