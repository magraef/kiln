// Package sops implements pure-Go ephemeral in-memory SOPS v3 YAML decryption
// backed by filippo.io/age and AES-256-GCM.
package sops

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"filippo.io/age"
	"filippo.io/age/armor"
	"github.com/magraef/kiln/internal/secrets"
	sigsyaml "sigs.k8s.io/yaml"
)

var (
	_ secrets.Decrypter = (*AgeDecrypter)(nil)

	// ErrNoAgeIdentities indicates no age private identities were found in environment or key material.
	ErrNoAgeIdentities = errors.New("sops: no age private identities configured")

	// ErrDecryptDataKey indicates none of the configured age identities could unwrap the SOPS data key.
	ErrDecryptDataKey = errors.New("sops: failed to unwrap data key with configured age identities")

	encValueRegex = regexp.MustCompile(`^ENC\[AES256_GCM,data:([^,]+),iv:([^,]+),tag:([^,]+),type:([^\]]+)\]$`)
)

// AgeDecrypter decrypts SOPS v3 YAML documents in memory using pure-Go age identities.
type AgeDecrypter struct {
	identities []age.Identity
}

// NewAgeDecrypter creates an AgeDecrypter from explicit age.Identity instances.
func NewAgeDecrypter(identities ...age.Identity) (*AgeDecrypter, error) {
	if len(identities) == 0 {
		return nil, ErrNoAgeIdentities
	}
	cp := make([]age.Identity, len(identities))
	copy(cp, identities)
	return &AgeDecrypter{identities: cp}, nil
}

// NewAgeDecrypterFromKeyBytes parses one or more age identities from raw key material
// (for example SOPS_AGE_KEY, a keys.txt file, or a Kubernetes Secret data entry).
func NewAgeDecrypterFromKeyBytes(raw []byte) (*AgeDecrypter, error) {
	ids, err := age.ParseIdentities(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("sops: parsing age identities: %w", err)
	}
	return NewAgeDecrypter(ids...)
}

// NewAgeDecrypterFromFile loads age identities from a specific key file path.
func NewAgeDecrypterFromFile(keyFile string) (*AgeDecrypter, error) {
	trimmed := strings.TrimSpace(keyFile)
	if trimmed == "" {
		return nil, ErrNoAgeIdentities
	}
	raw, err := os.ReadFile(trimmed)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("sops: age key file %q not found: %w", trimmed, ErrNoAgeIdentities)
		}
		return nil, fmt.Errorf("sops: reading age key file %q: %w", trimmed, err)
	}
	defer secrets.ZeroBytes(raw)
	return NewAgeDecrypterFromKeyBytes(raw)
}

// NewAgeDecrypterFromEnv loads age identities from SOPS_AGE_KEY, SOPS_AGE_KEY_FILE,
// or the default XDG sops age keys path ($XDG_CONFIG_HOME/sops/age/keys.txt).
func NewAgeDecrypterFromEnv() (*AgeDecrypter, error) {
	if rawKey := strings.TrimSpace(os.Getenv("SOPS_AGE_KEY")); rawKey != "" {
		rawBytes := []byte(rawKey)
		defer secrets.ZeroBytes(rawBytes)
		return NewAgeDecrypterFromKeyBytes(rawBytes)
	}

	keyFile := strings.TrimSpace(os.Getenv("SOPS_AGE_KEY_FILE"))
	if keyFile == "" {
		if xdg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); xdg != "" {
			keyFile = filepath.Join(xdg, "sops", "age", "keys.txt")
		} else if home, err := os.UserHomeDir(); err == nil && home != "" {
			keyFile = filepath.Join(home, ".config", "sops", "age", "keys.txt")
		}
	}
	if keyFile == "" {
		return nil, ErrNoAgeIdentities
	}

	raw, err := os.ReadFile(keyFile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNoAgeIdentities
		}
		return nil, fmt.Errorf("sops: reading age key file %q: %w", keyFile, err)
	}
	defer secrets.ZeroBytes(raw)
	return NewAgeDecrypterFromKeyBytes(raw)
}

// DecryptYAML decrypts a SOPS-encrypted YAML document strictly in memory and removes the `sops` metadata key.
// If the input document has no top-level `sops` block, a copy of raw is returned unchanged.
func (d *AgeDecrypter) DecryptYAML(ctx context.Context, raw []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	doc := map[string]any{}
	if err := sigsyaml.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("sops: unmarshaling yaml: %w", err)
	}

	sopsBlock, ok := doc["sops"].(map[string]any)
	if !ok || sopsBlock == nil {
		cp := make([]byte, len(raw))
		copy(cp, raw)
		return cp, nil
	}

	dataKey, err := d.unwrapDataKey(sopsBlock)
	if err != nil {
		return nil, err
	}
	defer secrets.ZeroBytes(dataKey)

	delete(doc, "sops")

	decrypted, err := decryptNode(doc, "", dataKey)
	if err != nil {
		return nil, err
	}

	out, err := sigsyaml.Marshal(decrypted)
	if err != nil {
		return nil, fmt.Errorf("sops: marshaling decrypted yaml: %w", err)
	}
	return out, nil
}

func (d *AgeDecrypter) unwrapDataKey(sopsBlock map[string]any) ([]byte, error) {
	ageEntries, ok := sopsBlock["age"].([]any)
	if !ok || len(ageEntries) == 0 {
		return nil, fmt.Errorf("%w: missing sops.age entries", ErrDecryptDataKey)
	}

	var errs []error
	for _, rawEntry := range ageEntries {
		entry, okMap := rawEntry.(map[string]any)
		if !okMap {
			continue
		}
		encStr, _ := entry["enc"].(string)
		if strings.TrimSpace(encStr) == "" {
			continue
		}

		reader := io.Reader(strings.NewReader(encStr))
		if strings.Contains(encStr, "-----BEGIN AGE ENCRYPTED FILE-----") {
			reader = armor.NewReader(reader)
		}

		decReader, err := age.Decrypt(reader, d.identities...)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		key, err := io.ReadAll(decReader)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		return key, nil
	}

	if len(errs) > 0 {
		return nil, fmt.Errorf("%w: %w", ErrDecryptDataKey, errors.Join(errs...))
	}
	return nil, ErrDecryptDataKey
}

func decryptNode(val any, aadPrefix string, dataKey []byte) (any, error) {
	switch typed := val.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		for k, v := range typed {
			childAAD := aadPrefix + k + ":"
			dec, err := decryptNode(v, childAAD, dataKey)
			if err != nil {
				return nil, err
			}
			out[k] = dec
		}
		return out, nil
	case []any:
		out := make([]any, len(typed))
		for i, elem := range typed {
			dec, err := decryptNode(elem, aadPrefix, dataKey)
			if err != nil {
				return nil, err
			}
			out[i] = dec
		}
		return out, nil
	case string:
		if !strings.HasPrefix(typed, "ENC[AES256_GCM,") {
			return typed, nil
		}
		return decryptValue(typed, []byte(aadPrefix), dataKey)
	default:
		return typed, nil
	}
}

func decryptValue(enc string, aad, dataKey []byte) (any, error) {
	m := encValueRegex.FindStringSubmatch(enc)
	if len(m) != 5 {
		return nil, fmt.Errorf("sops: malformed ENC token")
	}

	ctData, err := base64.StdEncoding.DecodeString(m[1])
	if err != nil {
		return nil, fmt.Errorf("sops: decoding ciphertext: %w", err)
	}
	iv, err := base64.StdEncoding.DecodeString(m[2])
	if err != nil {
		return nil, fmt.Errorf("sops: decoding iv: %w", err)
	}
	tag, err := base64.StdEncoding.DecodeString(m[3])
	if err != nil {
		return nil, fmt.Errorf("sops: decoding gcm tag: %w", err)
	}
	valType := m[4]

	block, err := aes.NewCipher(dataKey)
	if err != nil {
		return nil, fmt.Errorf("sops: initializing aes cipher: %w", err)
	}
	gcm, err := cipher.NewGCMWithNonceSize(block, len(iv))
	if err != nil {
		return nil, fmt.Errorf("sops: initializing aes-gcm: %w", err)
	}

	combined := make([]byte, 0, len(ctData)+len(tag))
	combined = append(combined, ctData...)
	combined = append(combined, tag...)

	plain, err := gcm.Open(nil, iv, combined, aad)
	if err != nil {
		return nil, fmt.Errorf("sops: aes-gcm authentication failed: %w", err)
	}
	defer secrets.ZeroBytes(plain)

	plainStr := string(plain)
	switch valType {
	case "str", "bytes":
		return plainStr, nil
	case "int":
		v, err := strconv.ParseInt(plainStr, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("sops: parsing int value: %w", err)
		}
		return v, nil
	case "float":
		v, err := strconv.ParseFloat(plainStr, 64)
		if err != nil {
			return nil, fmt.Errorf("sops: parsing float value: %w", err)
		}
		return v, nil
	case "bool":
		v, err := strconv.ParseBool(plainStr)
		if err != nil {
			return nil, fmt.Errorf("sops: parsing bool value: %w", err)
		}
		return v, nil
	default:
		return plainStr, nil
	}
}

// EncryptYAMLForAge encrypts sensitive top-level sections (`data`, `stringData`) of a YAML document
// into standard SOPS v3 AES-256-GCM + age armored envelope format.
func EncryptYAMLForAge(raw []byte, recipients ...age.Recipient) ([]byte, error) {
	if len(recipients) == 0 {
		return nil, fmt.Errorf("sops: at least one age recipient is required")
	}

	doc := map[string]any{}
	if err := sigsyaml.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("sops: unmarshaling plaintext yaml: %w", err)
	}

	dataKey := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, dataKey); err != nil {
		return nil, fmt.Errorf("sops: generating data key: %w", err)
	}
	defer secrets.ZeroBytes(dataKey)

	encryptedKeys := map[string]bool{
		"data":       true,
		"stringData": true,
	}

	for k, v := range doc {
		if !encryptedKeys[k] {
			continue
		}
		encVal, err := encryptNode(v, k+":", dataKey)
		if err != nil {
			return nil, err
		}
		doc[k] = encVal
	}

	ageEntries := make([]any, 0, len(recipients))
	for _, recip := range recipients {
		var armored bytes.Buffer
		aw := armor.NewWriter(&armored)
		ew, err := age.Encrypt(aw, recip)
		if err != nil {
			return nil, fmt.Errorf("sops: encrypting data key for recipient: %w", err)
		}
		if _, err := ew.Write(dataKey); err != nil {
			return nil, err
		}
		if err := ew.Close(); err != nil {
			return nil, err
		}
		if err := aw.Close(); err != nil {
			return nil, err
		}
		ageEntries = append(ageEntries, map[string]any{
			"recipient": fmt.Sprint(recip),
			"enc":       armored.String(),
		})
	}

	doc["sops"] = map[string]any{
		"age":             ageEntries,
		"encrypted_regex": "^(data|stringData)$",
		"version":         "3.9.0",
	}

	out, err := sigsyaml.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("sops: marshaling encrypted yaml: %w", err)
	}
	return out, nil
}

func encryptNode(val any, aadPrefix string, dataKey []byte) (any, error) {
	switch typed := val.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		for k, v := range typed {
			enc, err := encryptNode(v, aadPrefix+k+":", dataKey)
			if err != nil {
				return nil, err
			}
			out[k] = enc
		}
		return out, nil
	case []any:
		out := make([]any, len(typed))
		for i, elem := range typed {
			enc, err := encryptNode(elem, aadPrefix, dataKey)
			if err != nil {
				return nil, err
			}
			out[i] = enc
		}
		return out, nil
	case string:
		return encryptScalar([]byte(typed), "str", []byte(aadPrefix), dataKey)
	case bool:
		return encryptScalar([]byte(strconv.FormatBool(typed)), "bool", []byte(aadPrefix), dataKey)
	case int:
		return encryptScalar([]byte(strconv.Itoa(typed)), "int", []byte(aadPrefix), dataKey)
	case int64:
		return encryptScalar([]byte(strconv.FormatInt(typed, 10)), "int", []byte(aadPrefix), dataKey)
	case float64:
		return encryptScalar([]byte(strconv.FormatFloat(typed, 'f', -1, 64)), "float", []byte(aadPrefix), dataKey)
	default:
		return encryptScalar([]byte(fmt.Sprint(typed)), "str", []byte(aadPrefix), dataKey)
	}
}

func encryptScalar(plain []byte, valType string, aad, dataKey []byte) (string, error) {
	block, err := aes.NewCipher(dataKey)
	if err != nil {
		return "", err
	}
	// Standard SOPS uses 32-byte nonces with AES-256-GCM.
	iv := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, iv); err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCMWithNonceSize(block, len(iv))
	if err != nil {
		return "", err
	}
	sealed := gcm.Seal(nil, iv, plain, aad)
	tagSize := gcm.Overhead()
	ct := sealed[:len(sealed)-tagSize]
	tag := sealed[len(sealed)-tagSize:]

	return fmt.Sprintf(
		"ENC[AES256_GCM,data:%s,iv:%s,tag:%s,type:%s]",
		base64.StdEncoding.EncodeToString(ct),
		base64.StdEncoding.EncodeToString(iv),
		base64.StdEncoding.EncodeToString(tag),
		valType,
	), nil
}
