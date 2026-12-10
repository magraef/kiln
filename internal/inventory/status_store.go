package inventory

import "context"

var _ Store = (*StatusStore)(nil)

// StatusStore adapts an in-memory or CRD status inventory slice (such as PackageDeployment.status.inventory)
// to the Store interface without creating extra cluster objects.
type StatusStore struct {
	entries []Entry
	onSave  func(ctx context.Context, entries []Entry) error
}

// NewStatusStore constructs a StatusStore seeded with existing entries and an optional persistence callback.
func NewStatusStore(initial []Entry, onSave func(ctx context.Context, entries []Entry) error) *StatusStore {
	cp := make([]Entry, len(initial))
	copy(cp, initial)
	return &StatusStore{
		entries: cp,
		onSave:  onSave,
	}
}

// Load returns a copy of the stored inventory entries.
func (s *StatusStore) Load(_ context.Context) ([]Entry, error) {
	out := make([]Entry, len(s.entries))
	copy(out, s.entries)
	return out, nil
}

// Save updates the stored inventory entries and invokes the persistence callback if set.
func (s *StatusStore) Save(ctx context.Context, entries []Entry) error {
	cp := make([]Entry, len(entries))
	copy(cp, entries)
	s.entries = cp
	if s.onSave != nil {
		return s.onSave(ctx, cp)
	}
	return nil
}
