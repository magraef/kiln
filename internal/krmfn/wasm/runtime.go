package wasm

import (
	"container/list"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
)

// Runtime owns a shared wazero.Runtime and a bounded, reference-counted LRU cache
// of compiled WASM modules keyed by immutable SHA-256 digest.
type Runtime struct {
	policy    Policy
	rt        wazero.Runtime
	compCache wazero.CompilationCache

	mu       sync.Mutex
	closed   bool
	entries  map[string]*list.Element
	lru      *list.List
	inflight map[string]*compileCall
}

type cachedModule struct {
	digest  string
	mod     wazero.CompiledModule
	refs    int
	evicted bool
}

type compileCall struct {
	done chan struct{}
	cm   *cachedModule
	err  error
}

// NewRuntime creates a hardened wazero Runtime with memory limits, context-cancellation
// termination, minimal WASI preview1 host functions, and an optional disk compilation cache.
func NewRuntime(ctx context.Context, policy Policy, cacheDir string) (*Runtime, error) {
	policy = policy.Normalize()

	rtCfg := wazero.NewRuntimeConfig().
		WithCloseOnContextDone(true).
		WithMemoryLimitPages(policy.MaxMemoryPages)

	var compCache wazero.CompilationCache
	if cacheDir != "" {
		compiledDir := filepath.Join(cacheDir, "wasm-compiled")
		if err := os.MkdirAll(compiledDir, 0o700); err != nil {
			return nil, fmt.Errorf("wasm: creating compilation cache dir: %w", err)
		}
		cc, err := wazero.NewCompilationCacheWithDir(compiledDir)
		if err != nil {
			return nil, fmt.Errorf("wasm: initializing compilation cache: %w", err)
		}
		compCache = cc
		rtCfg = rtCfg.WithCompilationCache(cc)
	}

	rt := wazero.NewRuntimeWithConfig(ctx, rtCfg)
	if _, err := wasi_snapshot_preview1.Instantiate(ctx, rt); err != nil {
		_ = rt.Close(ctx)
		if compCache != nil {
			_ = compCache.Close(ctx)
		}
		return nil, fmt.Errorf("wasm: instantiating wasi_snapshot_preview1: %w", err)
	}

	return &Runtime{
		policy:    policy,
		rt:        rt,
		compCache: compCache,
		entries:   map[string]*list.Element{},
		lru:       list.New(),
		inflight:  map[string]*compileCall{},
	}, nil
}

// Policy returns the normalized policy active on this Runtime.
func (r *Runtime) Policy() Policy {
	return r.policy
}

// Acquire returns a compiled module for digest (compiling once via singleflight on cache miss)
// along with a release function that must be called when instantiation/execution completes.
func (r *Runtime) Acquire(ctx context.Context, digest string, wasmBytes []byte) (wazero.CompiledModule, func(), error) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil, nil, fmt.Errorf("wasm: runtime is closed")
	}
	if elem, ok := r.entries[digest]; ok {
		r.lru.MoveToFront(elem)
		cm := elem.Value.(*cachedModule)
		cm.refs++
		r.mu.Unlock()
		observeCache("memory", "hit")
		return cm.mod, func() { r.release(cm) }, nil
	}
	if call, ok := r.inflight[digest]; ok {
		r.mu.Unlock()
		select {
		case <-call.done:
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
		if call.err != nil {
			return nil, nil, call.err
		}
		r.mu.Lock()
		call.cm.refs++
		r.mu.Unlock()
		observeCache("memory", "hit")
		return call.cm.mod, func() { r.release(call.cm) }, nil
	}

	call := &compileCall{done: make(chan struct{})}
	r.inflight[digest] = call
	r.mu.Unlock()
	observeCache("memory", "miss")

	compiled, err := r.rt.CompileModule(ctx, wasmBytes)

	r.mu.Lock()
	delete(r.inflight, digest)
	if err != nil {
		call.err = fmt.Errorf("wasm: compiling module %s: %w", digest, err)
		close(call.done)
		r.mu.Unlock()
		return nil, nil, call.err
	}
	if r.closed {
		call.err = fmt.Errorf("wasm: runtime closed during compilation")
		close(call.done)
		r.mu.Unlock()
		_ = compiled.Close(context.WithoutCancel(ctx))
		return nil, nil, call.err
	}

	cm := &cachedModule{
		digest: digest,
		mod:    compiled,
		refs:   1,
	}
	elem := r.lru.PushFront(cm)
	r.entries[digest] = elem
	call.cm = cm
	close(call.done)

	var toClose []wazero.CompiledModule
	for r.lru.Len() > r.policy.MaxCachedModules {
		back := r.lru.Back()
		if back == nil {
			break
		}
		victim := back.Value.(*cachedModule)
		r.lru.Remove(back)
		delete(r.entries, victim.digest)
		victim.evicted = true
		if victim.refs == 0 {
			toClose = append(toClose, victim.mod)
		}
	}
	r.mu.Unlock()

	for _, m := range toClose {
		_ = m.Close(context.WithoutCancel(ctx))
	}
	return cm.mod, func() { r.release(cm) }, nil
}

func (r *Runtime) release(cm *cachedModule) {
	r.mu.Lock()
	cm.refs--
	shouldClose := cm.evicted && cm.refs == 0
	r.mu.Unlock()
	if shouldClose {
		_ = cm.mod.Close(context.Background())
	}
}

// Close shuts down the wazero Runtime and its compilation cache.
func (r *Runtime) Close(ctx context.Context) error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	r.entries = map[string]*list.Element{}
	r.lru.Init()
	r.mu.Unlock()

	err := r.rt.Close(ctx)
	if r.compCache != nil {
		if cErr := r.compCache.Close(ctx); cErr != nil && err == nil {
			err = cErr
		}
	}
	return err
}
