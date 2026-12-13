package ui

import (
	"context"
	"fmt"
	"strings"
	"sync"

	kilnv1alpha1 "github.com/magraef/kiln/api/v1alpha1"
	k8scache "k8s.io/client-go/tools/cache"
	ctrl "sigs.k8s.io/controller-runtime"
)

const (
	eventDeploymentsChanged = "deployments-changed"
	eventSourcesChanged     = "sources-changed"
	defaultSubscriberBuffer = 16
)

// Event represents a lightweight SSE notification sent to connected browsers.
type Event struct {
	Name string
	Data string
}

// Broker fans out bounded, non-blocking SSE notifications without persistent storage.
type Broker struct {
	mu          sync.RWMutex
	isClosed    bool
	subscribers map[chan Event]struct{}
}

// NewBroker creates an in-memory SSE event broker.
func NewBroker() *Broker {
	return &Broker{
		subscribers: map[chan Event]struct{}{},
	}
}

// Subscribe registers a new SSE listener and returns its event channel plus an unsubscribe func.
func (b *Broker) Subscribe() (<-chan Event, func()) {
	ch := make(chan Event, defaultSubscriberBuffer)
	b.mu.Lock()
	if b.isClosed {
		b.mu.Unlock()
		close(ch)
		return ch, func() {}
	}
	if b.subscribers == nil {
		b.subscribers = make(map[chan Event]struct{})
	}
	b.subscribers[ch] = struct{}{}
	uiSSESubscribers.Set(float64(len(b.subscribers)))
	b.mu.Unlock()

	var once sync.Once
	unsubscribe := func() {
		once.Do(func() {
			b.mu.Lock()
			if _, exists := b.subscribers[ch]; exists {
				delete(b.subscribers, ch)
				close(ch)
				uiSSESubscribers.Set(float64(len(b.subscribers)))
			}
			b.mu.Unlock()
		})
	}
	return ch, unsubscribe
}

// Close closes all active subscriber channels so SSE handlers exit cleanly on server shutdown.
func (b *Broker) Close() {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.isClosed {
		return
	}
	b.isClosed = true
	for ch := range b.subscribers {
		delete(b.subscribers, ch)
		close(ch)
	}
	uiSSESubscribers.Set(0)
}

// Publish broadcasts an event to all subscribers without blocking slow clients.
func (b *Broker) Publish(ev Event) {
	if b == nil || ev.Name == "" {
		return
	}
	b.mu.RLock()
	defer b.mu.RUnlock()

	for ch := range b.subscribers {
		select {
		case ch <- ev:
		default:
			// Drop if subscriber buffer is full so slow browsers cannot grow memory.
			uiSSEDroppedEventsTotal.Inc()
		}
	}
}

// AttachToManager hooks lightweight ResourceEventHandlers onto the manager's existing
// PackageDeployment and PackageSource informers so UI clients receive instant SSE updates.
func (b *Broker) AttachToManager(ctx context.Context, mgr ctrl.Manager) error {
	if b == nil || mgr == nil {
		return nil
	}

	depInformer, err := mgr.GetCache().GetInformer(ctx, &kilnv1alpha1.PackageDeployment{})
	if err != nil {
		return fmt.Errorf("attaching deployment informer for ui sse: %w", err)
	}
	if _, err := depInformer.AddEventHandler(k8scache.ResourceEventHandlerFuncs{
		AddFunc:    func(obj any) { b.publishDeploymentObj(obj) },
		UpdateFunc: func(_, newObj any) { b.publishDeploymentObj(newObj) },
		DeleteFunc: func(obj any) { b.publishDeploymentObj(obj) },
	}); err != nil {
		return fmt.Errorf("registering deployment sse handler: %w", err)
	}

	srcInformer, err := mgr.GetCache().GetInformer(ctx, &kilnv1alpha1.PackageSource{})
	if err != nil {
		return fmt.Errorf("attaching source informer for ui sse: %w", err)
	}
	publishSource := func(_ any) {
		b.Publish(Event{Name: eventSourcesChanged, Data: "updated"})
		b.Publish(Event{Name: eventDeploymentsChanged, Data: "source-updated"})
	}
	if _, err := srcInformer.AddEventHandler(k8scache.ResourceEventHandlerFuncs{
		AddFunc:    publishSource,
		UpdateFunc: func(_, newObj any) { publishSource(newObj) },
		DeleteFunc: publishSource,
	}); err != nil {
		return fmt.Errorf("registering source sse handler: %w", err)
	}

	return nil
}

func (b *Broker) publishDeploymentObj(obj any) {
	b.Publish(Event{Name: eventDeploymentsChanged, Data: "updated"})

	if tombstone, ok := obj.(k8scache.DeletedFinalStateUnknown); ok {
		obj = tombstone.Obj
	}
	pd, ok := obj.(*kilnv1alpha1.PackageDeployment)
	if !ok || pd == nil {
		return
	}
	b.Publish(Event{
		Name: deploymentSSEEvent(pd.Namespace, pd.Name),
		Data: "updated",
	})
}

func deploymentSSEEvent(namespace, name string) string {
	return "deployment-" + sanitizeSSEToken(namespace) + "-" + sanitizeSSEToken(name)
}

func sanitizeSSEToken(raw string) string {
	var sb strings.Builder
	sb.Grow(len(raw))
	for _, r := range raw {
		isLower := r >= 'a' && r <= 'z'
		isUpper := r >= 'A' && r <= 'Z'
		isDigit := r >= '0' && r <= '9'
		if isLower || isUpper || isDigit || r == '-' || r == '_' {
			sb.WriteRune(r)
			continue
		}
		sb.WriteByte('_')
	}
	return sb.String()
}
