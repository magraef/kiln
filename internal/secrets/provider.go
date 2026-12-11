// Package secrets defines ephemeral in-memory secret decryption interfaces and KRM node helpers.
package secrets

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/magraef/kiln/internal/pkgmodel"
	"sigs.k8s.io/kustomize/kyaml/kio/kioutil"
	"sigs.k8s.io/kustomize/kyaml/yaml"
)

// ErrDecrypterRequired is returned when SOPS-encrypted resources are encountered without a configured Decrypter.
var ErrDecrypterRequired = errors.New("secrets: encrypted resource found but no decrypter configured")

// Decrypter decrypts an encrypted YAML document strictly in memory.
type Decrypter interface {
	DecryptYAML(ctx context.Context, raw []byte) ([]byte, error)
}

// IsSOPSEncrypted reports whether a KRM RNode contains a top-level `sops:` metadata block.
func IsSOPSEncrypted(node *yaml.RNode) bool {
	if node == nil || node.YNode() == nil {
		return false
	}
	return node.Field("sops") != nil
}

// HasEncryptedNodes reports whether any non-local-config node in the slice is SOPS-encrypted.
func HasEncryptedNodes(nodes []*yaml.RNode) bool {
	for _, n := range nodes {
		if n == nil || pkgmodel.IsLocalConfig(n) {
			continue
		}
		if IsSOPSEncrypted(n) {
			return true
		}
	}
	return false
}

// HasEncryptedLocalConfigNodes reports whether any local-config node in the slice is SOPS-encrypted.
func HasEncryptedLocalConfigNodes(nodes []*yaml.RNode) bool {
	for _, n := range nodes {
		if n == nil || !pkgmodel.IsLocalConfig(n) {
			continue
		}
		if IsSOPSEncrypted(n) {
			return true
		}
	}
	return false
}

// ZeroBytes overwrites a byte slice in place with zeroes to minimize secret lifetime in heap memory.
func ZeroBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

// DecryptNodes decrypts any SOPS-encrypted RNodes strictly in memory, returning a new slice
// alongside a cleanup function that zeroes all intermediate decrypted byte buffers.
func DecryptNodes(
	ctx context.Context,
	dec Decrypter,
	nodes []*yaml.RNode,
) ([]*yaml.RNode, func(), error) {
	return decryptFilteredNodes(ctx, dec, nodes, false)
}

// DecryptLocalConfigNodes decrypts only SOPS-encrypted local-config RNodes strictly in memory,
// leaving non-local-config resources untouched until apply/render --decrypt.
func DecryptLocalConfigNodes(
	ctx context.Context,
	dec Decrypter,
	nodes []*yaml.RNode,
) ([]*yaml.RNode, func(), error) {
	return decryptFilteredNodes(ctx, dec, nodes, true)
}

func decryptFilteredNodes(
	ctx context.Context,
	dec Decrypter,
	nodes []*yaml.RNode,
	onlyLocalConfig bool,
) ([]*yaml.RNode, func(), error) {
	var sensitiveBufs [][]byte
	cleanup := func() {
		for _, buf := range sensitiveBufs {
			ZeroBytes(buf)
		}
		sensitiveBufs = nil
	}

	out := make([]*yaml.RNode, 0, len(nodes))
	for _, n := range nodes {
		if n == nil {
			continue
		}
		if !IsSOPSEncrypted(n) || (onlyLocalConfig && !pkgmodel.IsLocalConfig(n)) {
			out = append(out, n.Copy())
			continue
		}
		if dec == nil {
			cleanup()
			return nil, func() {}, fmt.Errorf("%w: %s/%s", ErrDecrypterRequired, n.GetKind(), n.GetName())
		}

		origPath := pkgmodel.PathAnnotation(n)
		origIdx := n.GetAnnotations()[kioutil.IndexAnnotation]

		rawStr, err := n.String()
		if err != nil {
			cleanup()
			return nil, func() {}, fmt.Errorf("serializing encrypted node %s/%s: %w", n.GetKind(), n.GetName(), err)
		}
		rawBytes := []byte(rawStr)
		plainBytes, err := dec.DecryptYAML(ctx, rawBytes)
		ZeroBytes(rawBytes)
		if err != nil {
			cleanup()
			return nil, func() {}, fmt.Errorf("decrypting %s/%s: %w", n.GetKind(), n.GetName(), err)
		}
		sensitiveBufs = append(sensitiveBufs, plainBytes)

		decNode, err := yaml.Parse(string(plainBytes))
		if err != nil {
			cleanup()
			return nil, func() {}, fmt.Errorf("parsing decrypted yaml for %s/%s: %w", n.GetKind(), n.GetName(), err)
		}
		if origPath != "" {
			idx, _ := strconv.Atoi(origIdx)
			if err := pkgmodel.SetPathAnnotation(decNode, origPath, idx); err != nil {
				cleanup()
				return nil, func() {}, err
			}
		}
		out = append(out, decNode)
	}

	return out, cleanup, nil
}
