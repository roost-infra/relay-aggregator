package usage

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"
)

// MemoryStore is the in-memory Store implementation. It exists for simulation,
// tests and small local runs: state is lost when the process exits. The
// Postgres backend provides durability; the semantics implemented here are the
// reference behavior both backends must satisfy.
type MemoryStore struct {
	mu             sync.RWMutex
	requests       map[string]Request
	byClientKey    map[string]string
	attempts       map[string][]Attempt
	settlements    map[string]Settlement
	settlementByID map[string]string
	outbox         map[string]OutboxItem
	reconciled     []ReconciliationItem
	now            func() time.Time
}

// MemoryStoreOption customizes a MemoryStore.
type MemoryStoreOption func(*MemoryStore)

// WithMemoryClock overrides the clock used for store-managed timestamps.
func WithMemoryClock(now func() time.Time) MemoryStoreOption {
	return func(s *MemoryStore) { s.now = now }
}

// NewMemoryStore returns an empty in-memory store.
func NewMemoryStore(opts ...MemoryStoreOption) *MemoryStore {
	s := &MemoryStore{
		requests:       make(map[string]Request),
		byClientKey:    make(map[string]string),
		attempts:       make(map[string][]Attempt),
		settlements:    make(map[string]Settlement),
		settlementByID: make(map[string]string),
		outbox:         make(map[string]OutboxItem),
		now:            time.Now,
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

func clientKeyIndex(subjectRef, clientKey string) string {
	return subjectRef + "\x00" + clientKey
}

func cloneRequest(r Request) Request {
	if r.ReservedAmountMinor != nil {
		v := *r.ReservedAmountMinor
		r.ReservedAmountMinor = &v
	}
	if r.DownstreamRevenueMinor != nil {
		v := *r.DownstreamRevenueMinor
		r.DownstreamRevenueMinor = &v
	}
	if r.UpstreamCostMinor != nil {
		v := *r.UpstreamCostMinor
		r.UpstreamCostMinor = &v
	}
	if r.ReservedAt != nil {
		v := *r.ReservedAt
		r.ReservedAt = &v
	}
	if r.ReservationExpiresAt != nil {
		v := *r.ReservationExpiresAt
		r.ReservationExpiresAt = &v
	}
	return r
}

func cloneOutbox(o OutboxItem) OutboxItem {
	if o.AmountMinor != nil {
		v := *o.AmountMinor
		o.AmountMinor = &v
	}
	o.ToolCharges = cloneToolCharges(o.ToolCharges)
	if o.Compression != nil {
		compression := *o.Compression
		o.Compression = &compression
	}
	if o.Usage != nil {
		stats := *o.Usage
		if o.Usage.UpstreamCostMinor != nil {
			cost := *o.Usage.UpstreamCostMinor
			stats.UpstreamCostMinor = &cost
		}
		o.Usage = &stats
	}
	return o
}

func cloneToolCharges(charges []ToolCharge) []ToolCharge {
	if charges == nil {
		return nil
	}
	return append([]ToolCharge(nil), charges...)
}

// CreateRequest inserts the initial request row. Request ids and a non-empty
// (subject_ref, client_idempotency_key) pair are unique.
func (s *MemoryStore) CreateRequest(_ context.Context, r Request) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, dup := s.requests[r.RequestID]; dup {
		return fmt.Errorf("%w: request %s", ErrAlreadyExists, r.RequestID)
	}
	if r.ClientIdempotencyKey != "" {
		idx := clientKeyIndex(r.SubjectRef, r.ClientIdempotencyKey)
		if existing, dup := s.byClientKey[idx]; dup && existing != r.RequestID {
			return fmt.Errorf("%w: client idempotency key for subject %s", ErrAlreadyExists, r.SubjectRef)
		}
		s.byClientKey[idx] = r.RequestID
	}
	now := s.now()
	if r.CreatedAt.IsZero() {
		r.CreatedAt = now
	}
	if r.UpdatedAt.IsZero() {
		r.UpdatedAt = now
	}
	s.requests[r.RequestID] = cloneRequest(r)
	return nil
}

// GetRequest returns one request row.
func (s *MemoryStore) GetRequest(_ context.Context, requestID string) (Request, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	r, ok := s.requests[requestID]
	return cloneRequest(r), ok, nil
}

// FindRequestByClientKey looks up a request by (subject_ref, client key).
func (s *MemoryStore) FindRequestByClientKey(_ context.Context, subjectRef, clientKey string) (Request, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	requestID, ok := s.byClientKey[clientKeyIndex(subjectRef, clientKey)]
	if !ok {
		return Request{}, false, nil
	}
	r, ok := s.requests[requestID]
	return cloneRequest(r), ok, nil
}

// UpdateRequest applies mutate to a copy of the request and commits it if the
// state transition is allowed.
func (s *MemoryStore) UpdateRequest(_ context.Context, requestID string, mutate func(*Request) error) (Request, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	current, ok := s.requests[requestID]
	if !ok {
		return Request{}, fmt.Errorf("%w: request %s", ErrNotFound, requestID)
	}
	next := cloneRequest(current)
	if err := mutate(&next); err != nil {
		return Request{}, err
	}
	if next.RequestID != current.RequestID {
		return Request{}, fmt.Errorf("%w: request id must not change", ErrConflict)
	}
	if next.State != current.State && !CanTransition(current.State, next.State) {
		return Request{}, fmt.Errorf("%w: %s -> %s", ErrInvalidTransition, current.State, next.State)
	}
	next.UpdatedAt = s.now()
	s.requests[requestID] = cloneRequest(next)
	return cloneRequest(next), nil
}

// AppendAttempt appends one attempt fact.
func (s *MemoryStore) AppendAttempt(_ context.Context, a Attempt) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.requests[a.RequestID]; !ok {
		return fmt.Errorf("%w: request %s", ErrNotFound, a.RequestID)
	}
	s.attempts[a.RequestID] = append(s.attempts[a.RequestID], a)
	return nil
}

// ListAttempts returns the attempts of one request in insertion order.
func (s *MemoryStore) ListAttempts(_ context.Context, requestID string) ([]Attempt, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	src := s.attempts[requestID]
	out := make([]Attempt, len(src))
	copy(out, src)
	return out, nil
}

// AddReconciliation appends one reconciliation item.
func (s *MemoryStore) AddReconciliation(_ context.Context, item ReconciliationItem) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if item.CreatedAt.IsZero() {
		item.CreatedAt = s.now()
	}
	s.reconciled = append(s.reconciled, item)
	return nil
}

// PendingOutbox returns up to limit pending outbox rows due at now, oldest
// first.
func (s *MemoryStore) PendingOutbox(_ context.Context, now time.Time, limit int) ([]OutboxItem, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]OutboxItem, 0, limit)
	for _, item := range s.outbox {
		if item.State != OutboxStatePending {
			continue
		}
		if item.NextAttemptAt.After(now) {
			continue
		}
		out = append(out, cloneOutbox(item))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].IdempotencyKey < out[j].IdempotencyKey
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// Counts returns the outbox and reconciliation backlog.
func (s *MemoryStore) Counts(_ context.Context) (Counts, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var counts Counts
	for _, item := range s.outbox {
		if item.State == OutboxStatePending {
			counts.OutboxPending++
		}
	}
	counts.ReconciliationPending = int64(len(s.reconciled))
	return counts, nil
}

// Commit runs fn against a staging transaction and applies every write only if
// fn returns nil. State transitions are validated before anything is written.
func (s *MemoryStore) Commit(_ context.Context, fn func(Tx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx := &memoryTx{store: s}
	if err := fn(tx); err != nil {
		return err
	}
	return tx.applyLocked(s.now())
}

type memoryTx struct {
	store       *MemoryStore
	requests    map[string]Request
	attempts    []Attempt
	settlements []Settlement
	outbox      map[string]OutboxItem
	reconciled  []ReconciliationItem
	acks        map[string]bool
	fails       map[string]outboxFailure
}

type outboxFailure struct {
	terminal bool
	detail   string
	next     time.Time
}

func (t *memoryTx) lazy() {
	if t.requests == nil {
		t.requests = make(map[string]Request)
		t.outbox = make(map[string]OutboxItem)
		t.acks = make(map[string]bool)
		t.fails = make(map[string]outboxFailure)
	}
}

// GetRequest implements Tx.
func (t *memoryTx) GetRequest(requestID string) (Request, bool, error) {
	t.lazy()
	if r, ok := t.requests[requestID]; ok {
		return cloneRequest(r), true, nil
	}
	r, ok := t.store.requests[requestID]
	return cloneRequest(r), ok, nil
}

// PutRequest implements Tx.
func (t *memoryTx) PutRequest(r Request) error {
	t.lazy()
	if _, ok := t.store.requests[r.RequestID]; !ok {
		if _, staged := t.requests[r.RequestID]; !staged {
			return fmt.Errorf("%w: request %s", ErrNotFound, r.RequestID)
		}
	}
	t.requests[r.RequestID] = cloneRequest(r)
	return nil
}

// AppendAttempt implements Tx.
func (t *memoryTx) AppendAttempt(a Attempt) error {
	t.lazy()
	t.attempts = append(t.attempts, a)
	return nil
}

// PutSettlement implements Tx. One settlement row per request.
func (t *memoryTx) PutSettlement(s Settlement) error {
	t.lazy()
	s.ToolCharges = cloneToolCharges(s.ToolCharges)
	t.settlements = append(t.settlements, s)
	return nil
}

// PutOutbox implements Tx. Idempotency keys are unique.
func (t *memoryTx) PutOutbox(item OutboxItem) error {
	t.lazy()
	if _, ok := t.outbox[item.IdempotencyKey]; ok {
		return fmt.Errorf("%w: outbox %s", ErrAlreadyExists, item.IdempotencyKey)
	}
	if item.State == "" {
		item.State = OutboxStatePending
	}
	if item.CreatedAt.IsZero() {
		item.CreatedAt = t.store.now()
	}
	item.UpdatedAt = t.store.now()
	t.outbox[item.IdempotencyKey] = cloneOutbox(item)
	return nil
}

// PutReconciliation implements Tx.
func (t *memoryTx) PutReconciliation(item ReconciliationItem) error {
	t.lazy()
	if item.CreatedAt.IsZero() {
		item.CreatedAt = t.store.now()
	}
	t.reconciled = append(t.reconciled, item)
	return nil
}

// AckOutbox implements Tx.
func (t *memoryTx) AckOutbox(idempotencyKey string) error {
	t.lazy()
	if _, ok := t.outbox[idempotencyKey]; !ok {
		if _, ok := t.store.outbox[idempotencyKey]; !ok {
			return fmt.Errorf("%w: outbox %s", ErrNotFound, idempotencyKey)
		}
	}
	t.acks[idempotencyKey] = true
	return nil
}

// FailOutbox implements Tx.
func (t *memoryTx) FailOutbox(idempotencyKey string, terminal bool, detail string, nextAttemptAt time.Time) error {
	t.lazy()
	if _, ok := t.outbox[idempotencyKey]; !ok {
		if _, ok := t.store.outbox[idempotencyKey]; !ok {
			return fmt.Errorf("%w: outbox %s", ErrNotFound, idempotencyKey)
		}
	}
	t.fails[idempotencyKey] = outboxFailure{terminal: terminal, detail: detail, next: nextAttemptAt}
	return nil
}

func (t *memoryTx) applyLocked(now time.Time) error {
	// Validate state transitions first so a failed apply leaves no partial
	// writes behind.
	for id, next := range t.requests {
		current, ok := t.store.requests[id]
		if !ok {
			return fmt.Errorf("%w: request %s", ErrNotFound, id)
		}
		if next.RequestID != current.RequestID {
			return fmt.Errorf("%w: request id must not change", ErrConflict)
		}
		if next.State != current.State && !CanTransition(current.State, next.State) {
			return fmt.Errorf("%w: %s -> %s", ErrInvalidTransition, current.State, next.State)
		}
	}
	for _, s := range t.settlements {
		if existingID, ok := t.store.settlementByID[s.SettlementID]; ok && existingID != s.RequestID {
			return fmt.Errorf("%w: settlement %s", ErrAlreadyExists, s.SettlementID)
		}
		if existing, ok := t.store.settlements[s.RequestID]; ok && existing.SettlementID != s.SettlementID {
			return fmt.Errorf("%w: settlement for request %s already exists", ErrAlreadyExists, s.RequestID)
		}
	}
	settlementsSeen := make(map[string]struct{}, len(t.settlements))
	for _, s := range t.settlements {
		if _, dup := settlementsSeen[s.RequestID]; dup {
			return fmt.Errorf("%w: duplicate settlement for request %s", ErrAlreadyExists, s.RequestID)
		}
		settlementsSeen[s.RequestID] = struct{}{}
	}

	for id, r := range t.requests {
		if r.UpdatedAt.IsZero() || r.UpdatedAt.Before(t.store.requests[id].UpdatedAt) {
			r.UpdatedAt = now
		}
		t.store.requests[id] = cloneRequest(r)
	}
	for _, a := range t.attempts {
		t.store.attempts[a.RequestID] = append(t.store.attempts[a.RequestID], a)
	}
	for _, s := range t.settlements {
		if s.CreatedAt.IsZero() {
			s.CreatedAt = now
		}
		t.store.settlements[s.RequestID] = s
		t.store.settlementByID[s.SettlementID] = s.RequestID
	}
	for key, item := range t.outbox {
		if _, ok := t.store.outbox[key]; ok {
			return fmt.Errorf("%w: outbox %s", ErrAlreadyExists, key)
		}
		item.UpdatedAt = now
		t.store.outbox[key] = cloneOutbox(item)
	}
	for _, item := range t.reconciled {
		t.store.reconciled = append(t.store.reconciled, item)
	}
	for key := range t.acks {
		item := t.store.outbox[key]
		item.State = OutboxStateAcked
		item.UpdatedAt = now
		t.store.outbox[key] = item
	}
	for key, failure := range t.fails {
		item := t.store.outbox[key]
		item.Attempts++
		item.LastError = failure.detail
		item.NextAttemptAt = failure.next
		item.UpdatedAt = now
		if failure.terminal {
			item.State = OutboxStateTerminal
		}
		t.store.outbox[key] = item
	}
	return nil
}

// OutboxItem returns one outbox row by idempotency key (test helper).
func (s *MemoryStore) OutboxItem(idempotencyKey string) (OutboxItem, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	item, ok := s.outbox[idempotencyKey]
	return cloneOutbox(item), ok
}

// Settlements returns the committed settlement rows (test helper).
func (s *MemoryStore) Settlements() map[string]Settlement {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]Settlement, len(s.settlements))
	for k, v := range s.settlements {
		out[k] = v
	}
	return out
}

// Reconciled returns the accumulated reconciliation items (test helper).
func (s *MemoryStore) Reconciled() []ReconciliationItem {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]ReconciliationItem, len(s.reconciled))
	copy(out, s.reconciled)
	return out
}
