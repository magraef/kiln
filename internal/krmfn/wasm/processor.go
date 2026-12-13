package wasm

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/sys"
	"sigs.k8s.io/kustomize/kyaml/fn/framework"
	"sigs.k8s.io/kustomize/kyaml/yaml"
)

// Processor executes a compiled WASI KRM function against a framework.ResourceList.
var (
	_ io.Writer    = (*boundedBuffer)(nil)
	_ fmt.Stringer = (*boundedBuffer)(nil)
)

type Processor struct {
	image        string
	digest       string
	wasmBytes    []byte
	runtime      *Runtime
	secretPolicy SecretPolicy
}

// NewProcessor constructs a ContextProcessor backed by runtime for the given WASM bytes.
func NewProcessor(rt *Runtime, image, digest string, wasmBytes []byte) *Processor {
	return &Processor{
		image:     image,
		digest:    digest,
		wasmBytes: wasmBytes,
		runtime:   rt,
	}
}

// WithSecretPolicy overrides the runtime's default SecretPolicy for this Processor.
func (p *Processor) WithSecretPolicy(sp SecretPolicy) *Processor {
	if sp != "" {
		p.secretPolicy = sp
	}
	return p
}

// ProcessContext implements registry.ContextProcessor.
func (p *Processor) ProcessContext(ctx context.Context, rl *framework.ResourceList) error {
	if rl == nil {
		return fmt.Errorf("wasm: nil resource list")
	}
	start := time.Now()
	policy := p.runtime.Policy()
	effectiveSecretPolicy := policy.SecretPolicy
	if p.secretPolicy != "" {
		effectiveSecretPolicy = p.secretPolicy
	}

	// Enforce SOPS / Kubernetes Secret boundary protection before serializing ResourceList.
	filteredItems, redactedSecrets, err := applySecretPolicy(rl.Items, effectiveSecretPolicy)
	if err != nil {
		observeExecution(p.image, "policy_denied", time.Since(start))
		return err
	}

	inputYAML, err := marshalResourceList(filteredItems, rl.FunctionConfig)
	if err != nil {
		observeExecution(p.image, "error", time.Since(start))
		return fmt.Errorf("wasm: marshaling ResourceList: %w", err)
	}

	compiled, release, err := p.runtime.Acquire(ctx, p.digest, p.wasmBytes)
	if err != nil {
		observeExecution(p.image, "error", time.Since(start))
		return err
	}
	defer release()

	execCtx, cancel := context.WithTimeout(ctx, policy.Timeout)
	defer cancel()

	stdout := newBoundedBuffer(policy.MaxOutputBytes, true)
	stderr := newBoundedBuffer(policy.MaxStderrBytes, false)

	modCfg := wazero.NewModuleConfig().
		WithName("").
		WithArgs(p.image).
		WithStdin(bytes.NewReader(inputYAML)).
		WithStdout(stdout).
		WithStderr(stderr).
		WithRandSource(rand.Reader).
		WithStartFunctions("_start")

	mod, instErr := p.runtime.rt.InstantiateModule(execCtx, compiled, modCfg)
	if mod != nil {
		_ = mod.Close(context.WithoutCancel(ctx))
	}

	if stdout.overflowed {
		observeExecution(p.image, "error", time.Since(start))
		return fmt.Errorf("%w (limit %d bytes)", ErrOutputLimitExceeded, policy.MaxOutputBytes)
	}

	if errors.Is(execCtx.Err(), context.DeadlineExceeded) {
		observeExecution(p.image, "timeout", time.Since(start))
		return fmt.Errorf("%w after %s", ErrTimeout, policy.Timeout)
	}

	var exitCode uint32
	if instErr != nil {
		if exitErr, ok := errors.AsType[*sys.ExitError](instErr); ok {
			exitCode = exitErr.ExitCode()
		} else {
			outcome := "error"
			if strings.Contains(strings.ToLower(instErr.Error()), "out of bounds") ||
				strings.Contains(strings.ToLower(instErr.Error()), "memory") {
				outcome = "oom"
			}
			observeExecution(p.image, outcome, time.Since(start))
			return fmt.Errorf("wasm: executing %q: %w", p.image, instErr)
		}
	}

	outBytes := bytes.TrimSpace(stdout.Bytes())
	if len(outBytes) == 0 {
		if exitCode != 0 {
			observeExecution(p.image, "error", time.Since(start))
			return fmt.Errorf("wasm: function %q exited with code %d: %s", p.image, exitCode, truncateStderr(stderr.String()))
		}
		observeExecution(p.image, "success", time.Since(start))
		return nil
	}

	outItems, outResults, parseErr := unmarshalResourceList(outBytes)
	if parseErr != nil {
		observeExecution(p.image, "error", time.Since(start))
		if exitCode != 0 {
			return fmt.Errorf("wasm: function %q exited with code %d (%w): %s", p.image, exitCode, parseErr, truncateStderr(stderr.String()))
		}
		return fmt.Errorf("wasm: parsing output ResourceList from %q: %w", p.image, parseErr)
	}

	rl.Items = restoreRedactedSecrets(outItems, redactedSecrets)
	rl.Results = append(rl.Results, outResults...)

	hasErrorResult := false
	for _, r := range outResults {
		if r != nil && r.Severity == framework.Error {
			hasErrorResult = true
			break
		}
	}

	if exitCode != 0 {
		if hasErrorResult {
			// Per KRM Functions Spec, structured error Results are returned on rl.Results
			// so pipeline.Runner reports a clean *ValidationError.
			observeExecution(p.image, "validation_error", time.Since(start))
			return nil
		}
		observeExecution(p.image, "error", time.Since(start))
		return fmt.Errorf("wasm: function %q exited with code %d: %s", p.image, exitCode, truncateStderr(stderr.String()))
	}

	if hasErrorResult {
		observeExecution(p.image, "validation_error", time.Since(start))
	} else {
		observeExecution(p.image, "success", time.Since(start))
	}
	return nil
}

const maxStderrInErrorBytes = 2048

func truncateStderr(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) <= maxStderrInErrorBytes {
		return trimmed
	}
	return trimmed[:maxStderrInErrorBytes] + "... (truncated)"
}

type redactedSecret struct {
	index int
	node  *yaml.RNode
}

func applySecretPolicy(items []*yaml.RNode, policy SecretPolicy) ([]*yaml.RNode, []redactedSecret, error) {
	if policy == SecretPolicyAllow {
		return items, nil, nil
	}
	filtered := make([]*yaml.RNode, 0, len(items))
	var redacted []redactedSecret
	for idx, item := range items {
		if item != nil && item.GetKind() == "Secret" {
			if policy == SecretPolicyDeny {
				return nil, nil, fmt.Errorf("%w: Secret/%s", ErrSecretPolicyDenied, item.GetName())
			}
			redacted = append(redacted, redactedSecret{index: idx, node: item})
			continue
		}
		filtered = append(filtered, item)
	}
	return filtered, redacted, nil
}

func restoreRedactedSecrets(items []*yaml.RNode, redacted []redactedSecret) []*yaml.RNode {
	if len(redacted) == 0 {
		return items
	}
	out := make([]*yaml.RNode, 0, len(items)+len(redacted))
	out = append(out, items...)
	for _, sec := range redacted {
		pos := sec.index
		if pos < 0 || pos > len(out) {
			pos = len(out)
		}
		out = append(out, nil)
		copy(out[pos+1:], out[pos:])
		out[pos] = sec.node
	}
	return out
}

func marshalResourceList(items []*yaml.RNode, fnCfg *yaml.RNode) ([]byte, error) {
	root := yaml.NewMapRNode(nil)
	if err := root.PipeE(yaml.SetField("apiVersion", yaml.NewStringRNode("config.kubernetes.io/v1"))); err != nil {
		return nil, err
	}
	if err := root.PipeE(yaml.SetField("kind", yaml.NewStringRNode("ResourceList"))); err != nil {
		return nil, err
	}

	seq := yaml.NewListRNode()
	for _, item := range items {
		if item == nil {
			continue
		}
		seq.YNode().Content = append(seq.YNode().Content, item.Copy().YNode())
	}
	if err := root.PipeE(yaml.SetField("items", seq)); err != nil {
		return nil, err
	}

	if fnCfg != nil {
		if err := root.PipeE(yaml.SetField("functionConfig", fnCfg.Copy())); err != nil {
			return nil, err
		}
	}

	s, err := root.String()
	if err != nil {
		return nil, err
	}
	return []byte(s), nil
}

func unmarshalResourceList(raw []byte) ([]*yaml.RNode, framework.Results, error) {
	root, err := yaml.Parse(string(raw))
	if err != nil {
		return nil, nil, err
	}

	var items []*yaml.RNode
	if itemsNode := root.Field("items"); itemsNode != nil && itemsNode.Value != nil {
		elems, err := itemsNode.Value.Elements()
		if err != nil {
			return nil, nil, fmt.Errorf("reading items sequence: %w", err)
		}
		items = make([]*yaml.RNode, 0, len(elems))
		for _, elem := range elems {
			items = append(items, elem.Copy())
		}
	}

	var results framework.Results
	if resNode := root.Field("results"); resNode != nil && resNode.Value != nil {
		resYAML, err := resNode.Value.String()
		if err != nil {
			return nil, nil, fmt.Errorf("reading results field: %w", err)
		}
		if err := yaml.Unmarshal([]byte(resYAML), &results); err != nil {
			return nil, nil, fmt.Errorf("unmarshaling results: %w", err)
		}
	}

	return items, results, nil
}

type boundedBuffer struct {
	buf        bytes.Buffer
	limit      int64
	failOnCap  bool
	overflowed bool
}

func newBoundedBuffer(limit int64, failOnCap bool) *boundedBuffer {
	return &boundedBuffer{limit: limit, failOnCap: failOnCap}
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if b.limit <= 0 {
		return b.buf.Write(p)
	}
	remaining := b.limit - int64(b.buf.Len())
	if int64(len(p)) > remaining {
		if remaining > 0 {
			_, _ = b.buf.Write(p[:remaining])
		}
		b.overflowed = true
		if b.failOnCap {
			return 0, ErrOutputLimitExceeded
		}
		return len(p), nil
	}
	return b.buf.Write(p)
}

func (b *boundedBuffer) Bytes() []byte  { return b.buf.Bytes() }
func (b *boundedBuffer) String() string { return b.buf.String() }
