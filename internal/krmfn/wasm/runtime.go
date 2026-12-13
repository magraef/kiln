package wasm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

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
	isClosed bool
	entries  map[string]*cachedModule
	lruHead  *cachedModule
	lruTail  *cachedModule
	inflight map[string]*compileCall
}

type cachedModule struct {
	digest    string
	mod       wazero.CompiledModule
	refs      int
	isEvicted bool
	prev      *cachedModule
	next      *cachedModule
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
		entries:   map[string]*cachedModule{},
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
	if r == nil || r.rt == nil {
		return nil, nil, errors.New("wasm: runtime is not initialized")
	}

	r.mu.Lock()
	if r.isClosed {
		r.mu.Unlock()
		return nil, nil, errors.New("wasm: runtime is closed")
	}
	if r.entries == nil {
		r.entries = map[string]*cachedModule{}
	}
	if r.inflight == nil {
		r.inflight = map[string]*compileCall{}
	}

	if cm, ok := r.entries[digest]; ok {
		r.moveToFrontLocked(cm)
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
	if r.isClosed {
		call.err = errors.New("wasm: runtime closed during compilation")
		close(call.done)
		r.mu.Unlock()
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = compiled.Close(closeCtx)
		return nil, nil, call.err
	}

	cm := &cachedModule{
		digest: digest,
		mod:    compiled,
		refs:   1,
	}
	r.pushFrontLocked(cm)
	r.entries[digest] = cm
	call.cm = cm
	close(call.done)

	var toClose []wazero.CompiledModule
	for len(r.entries) > r.policy.MaxCachedModules {
		victim := r.lruTail
		if victim == nil {
			break
		}
		r.unlinkLocked(victim)
		delete(r.entries, victim.digest)
		victim.isEvicted = true
		if victim.refs == 0 {
			toClose = append(toClose, victim.mod)
		}
	}
	r.mu.Unlock()

	if len(toClose) > 0 {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		for _, m := range toClose {
			_ = m.Close(closeCtx)
		}
	}
	return cm.mod, func() { r.release(cm) }, nil
}

func (r *Runtime) pushFrontLocked(cm *cachedModule) {
	cm.prev = nil
	cm.next = r.lruHead
	if r.lruHead != nil {
		r.lruHead.prev = cm
	} else {
		r.lruTail = cm
	}
	r.lruHead = cm
}

func (r *Runtime) unlinkLocked(cm *cachedModule) {
	if cm.prev != nil {
		cm.prev.next = cm.next
	} else if r.lruHead == cm {
		r.lruHead = cm.next
	}
	if cm.next != nil {
		cm.next.prev = cm.prev
	} else if r.lruTail == cm {
		r.lruTail = cm.prev
	}
	cm.prev = nil
	cm.next = nil
}

func (r *Runtime) moveToFrontLocked(cm *cachedModule) {
	if r.lruHead == cm {
		return
	}
	r.unlinkLocked(cm)
	r.pushFrontLocked(cm)
}

func (r *Runtime) release(cm *cachedModule) {
	r.mu.Lock()
	cm.refs--
	shouldClose := cm.isEvicted && cm.refs == 0
	r.mu.Unlock()
	if shouldClose {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = cm.mod.Close(closeCtx)
	}
}

// Close shuts down the wazero Runtime and its compilation cache.
func (r *Runtime) Close(ctx context.Context) error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	if r.isClosed {
		r.mu.Unlock()
		return nil
	}
	r.isClosed = true
	r.entries = map[string]*cachedModule{}
	r.lruHead = nil
	r.lruTail = nil
	r.mu.Unlock()

	var err error
	if r.rt != nil {
		err = r.rt.Close(ctx)
	}
	if r.compCache != nil {
		err = errors.Join(err, r.compCache.Close(ctx))
	}
	return err
}
