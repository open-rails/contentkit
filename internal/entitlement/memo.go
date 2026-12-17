package entitlement

import (
	"context"
	"sync"

	"github.com/open-rails/contentkit/internal/httpapi"
)

type memoCtxKey struct{}

// Memo holds, per gate and viewer, the Filter and the exact keys one request
// has read. Its internal map is allocated lazily on the first entitlement lookup.
type Memo struct {
	mu      sync.Mutex
	entries map[memoSlot]*memoEntry
}

// NewMemo returns an empty request Memo.
func NewMemo() *Memo { return &Memo{} }

type memoSlot struct {
	gate    *Gate
	subject string
}

type memoEntry struct {
	mu     sync.Mutex
	filter *Filter
	keys   map[string]bool
}

// WithMemo returns ctx with a request memo: within it a viewer's Filter is
// read once and Decide answers from it (or from keys already read), so
// Filter then Decide is one billing read. The engine installs it on every
// request via httpapi.RequestState. A ctx that already has one is returned unchanged.
func WithMemo(ctx context.Context) context.Context {
	if memoFrom(ctx) != nil {
		return ctx
	}
	return context.WithValue(ctx, memoCtxKey{}, &Memo{})
}

func memoFrom(ctx context.Context) *Memo {
	if rs := httpapi.RequestStateFrom(ctx); rs != nil {
		if m, ok := rs.Memo.(*Memo); ok && m != nil {
			return m
		}
	}
	if ctx == nil {
		return nil
	}
	m, _ := ctx.Value(memoCtxKey{}).(*Memo)
	return m
}

// memoFor returns the memo entry of (g, subject), nil without a memo.
func memoFor(ctx context.Context, g *Gate, subject string) *memoEntry {
	m := memoFrom(ctx)
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.entries == nil {
		m.entries = map[memoSlot]*memoEntry{}
	}
	slot := memoSlot{gate: g, subject: subject}
	e := m.entries[slot]
	if e == nil {
		e = &memoEntry{keys: map[string]bool{}}
		m.entries[slot] = e
	}
	return e
}

func (e *memoEntry) loadFilter() *Filter {
	if e == nil {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.filter
}

func (e *memoEntry) storeFilter(f *Filter) {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.filter == nil {
		e.filter = f
	}
}

func (e *memoEntry) key(k string) (held, ok bool) {
	if e == nil {
		return false, false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	held, ok = e.keys[k]
	return held, ok
}

func (e *memoEntry) storeKeys(answers map[string]bool) {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for k, v := range answers {
		e.keys[k] = v
	}
}
