package session

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
)

// Defaults of the in-memory store. They mirror the plan's hot-state policy
// (Redis TTL 1h, sliding renewal) and keep a lock from being held forever if a
// request goroutine panics before unlocking.
const (
	DefaultMemoryTTL         = time.Hour
	DefaultMemoryLockTTL     = time.Minute
	DefaultMemoryLockTimeout = 5 * time.Second
	DefaultMemoryLockPoll    = 10 * time.Millisecond
)

// MemoryOption customises a MemoryStore.
type MemoryOption func(*memoryOptions)

type memoryOptions struct {
	now         func() time.Time
	defaultTTL  time.Duration
	lockTTL     time.Duration
	lockTimeout time.Duration
	lockPoll    time.Duration
}

// WithMemoryClock overrides the clock used for TTL and lock-expiry decisions.
// It exists for tests; the default is time.Now.
func WithMemoryClock(now func() time.Time) MemoryOption {
	return func(o *memoryOptions) {
		if now != nil {
			o.now = now
		}
	}
}

// WithMemoryTTL sets the TTL applied when Save or AppendMessages is called and a
// non-positive TTL is passed (default 1h).
func WithMemoryTTL(ttl time.Duration) MemoryOption {
	return func(o *memoryOptions) {
		if ttl > 0 {
			o.defaultTTL = ttl
		}
	}
}

// WithMemoryLockTTL sets the default lock lease used when Lock is called with a
// non-positive ttl.
func WithMemoryLockTTL(ttl time.Duration) MemoryOption {
	return func(o *memoryOptions) {
		if ttl > 0 {
			o.lockTTL = ttl
		}
	}
}

// WithMemoryLockTimeout bounds how long Lock waits for a key held by another
// caller, independently of the caller's context (default 5s).
func WithMemoryLockTimeout(d time.Duration) MemoryOption {
	return func(o *memoryOptions) {
		if d > 0 {
			o.lockTimeout = d
		}
	}
}

// WithMemoryLockPoll sets the wait/poll interval of Lock (default 10ms).
func WithMemoryLockPoll(d time.Duration) MemoryOption {
	return func(o *memoryOptions) {
		if d > 0 {
			o.lockPoll = d
		}
	}
}

// MemoryStore is a thread-safe in-process Store. State is kept as an encoded
// JSON blob, so every Load is an independent deep copy and a caller mutating a
// returned core.State can never corrupt the stored one.
//
// Locks are per key. A lock whose lease expired (the holder crashed or overran
// its ttl) can be stolen; the original holder's unlock is then a no-op because
// unlock is bound to the generation it acquired.
type MemoryStore struct {
	mu      sync.Mutex
	entries map[Key]*memoryEntry

	now         func() time.Time
	defaultTTL  time.Duration
	lockTTL     time.Duration
	lockTimeout time.Duration
	lockPoll    time.Duration

	// lockSeq issues lock-holder generations. It is store-wide (not per entry)
	// so an unlock closure captured before an entry was expired and recreated
	// can never alias a later holder's generation.
	lockSeq uint64

	// Anonymous-affinity chains (ChainStore). chainIndex is the hash index:
	// scope + progressive hash -> chain key -> depth, so a lookup costs one
	// map probe per incoming item instead of a scan over every chain.
	chains       map[string]*memoryChain
	chainIndex   map[string]map[string]int
	chainPruneAt time.Time
}

type memoryEntry struct {
	state    []byte
	hasState bool

	messages     []core.Message
	compressions []CompressionRecord

	// ttl is the session TTL most recently requested by Save. AppendMessages
	// slides expiresAt by this amount.
	ttl       time.Duration
	expiresAt time.Time

	locked    bool
	lockUntil time.Time
	// lockGen is the generation of the current holder. Generations are issued by
	// MemoryStore.lockSeq, so they are unique across entry lifetimes.
	lockGen uint64
	wait    chan struct{}
}

var _ Store = (*MemoryStore)(nil)

// NewMemoryStore returns an empty in-memory store.
func NewMemoryStore(opts ...MemoryOption) *MemoryStore {
	o := memoryOptions{
		now:         time.Now,
		defaultTTL:  DefaultMemoryTTL,
		lockTTL:     DefaultMemoryLockTTL,
		lockTimeout: DefaultMemoryLockTimeout,
		lockPoll:    DefaultMemoryLockPoll,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	return &MemoryStore{
		entries:     make(map[Key]*memoryEntry),
		chains:      make(map[string]*memoryChain),
		chainIndex:  make(map[string]map[string]int),
		now:         o.now,
		defaultTTL:  o.defaultTTL,
		lockTTL:     o.lockTTL,
		lockTimeout: o.lockTimeout,
		lockPoll:    o.lockPoll,
	}
}

// Load returns a deep copy of the state for k, or (State{}, false, nil) when the
// session is absent or expired. An unsupported future schema is returned as an
// error (ErrUnsupportedSchemaVersion) instead of being silently ignored.
func (s *MemoryStore) Load(ctx context.Context, k Key) (core.State, bool, error) {
	if err := ctx.Err(); err != nil {
		return core.State{}, false, err
	}
	s.mu.Lock()
	e := s.liveEntryLocked(k)
	if e == nil || !e.hasState {
		s.mu.Unlock()
		return core.State{}, false, nil
	}
	raw := append([]byte(nil), e.state...)
	s.mu.Unlock()

	st, err := DecodeState(raw)
	if err != nil {
		return core.State{}, false, err
	}
	st.SessionID = k.SessionID
	return st, true, nil
}

// Save stores a deep copy of st and refreshes the session TTL. A non-positive
// ttl uses the store default.
func (s *MemoryStore) Save(ctx context.Context, k Key, st core.State, ttl time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	st.SessionID = k.SessionID
	raw, err := EncodeState(st)
	if err != nil {
		return err
	}
	if ttl <= 0 {
		ttl = s.defaultTTL
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.liveEntryLocked(k)
	if e == nil {
		e = s.newEntryLocked(k)
	}
	e.state = raw
	e.hasState = true
	e.ttl = ttl
	e.expiresAt = now.Add(ttl)
	return nil
}

// LoadMessages returns a deep copy of the stored transcript in append order.
func (s *MemoryStore) LoadMessages(ctx context.Context, k Key) ([]core.Message, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	e := s.liveEntryLocked(k)
	if e == nil || len(e.messages) == 0 {
		s.mu.Unlock()
		return nil, nil
	}
	out := cloneMessages(e.messages)
	s.mu.Unlock()
	return out, nil
}

// AppendMessages appends a deep copy of msgs and slides the session TTL.
func (s *MemoryStore) AppendMessages(ctx context.Context, k Key, msgs []core.Message) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(msgs) == 0 {
		return nil
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.liveEntryLocked(k)
	if e == nil {
		e = s.newEntryLocked(k)
	}
	e.messages = append(e.messages, cloneMessages(msgs)...)
	ttl := e.ttl
	if ttl <= 0 {
		ttl = s.defaultTTL
	}
	e.ttl = ttl
	e.expiresAt = now.Add(ttl)
	return nil
}

// SaveCompression appends a compression audit record. A non-empty RequestID is
// unique: re-saving the same request id is a no-op, matching the durable store.
func (s *MemoryStore) SaveCompression(ctx context.Context, k Key, record CompressionRecord) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	now := s.now()
	record = cloneCompressionRecord(record)
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.liveEntryLocked(k)
	if e == nil {
		e = s.newEntryLocked(k)
	}
	if record.RequestID != "" {
		for _, existing := range e.compressions {
			if existing.RequestID == record.RequestID {
				return nil
			}
		}
	}
	e.compressions = append(e.compressions, record)
	ttl := e.ttl
	if ttl <= 0 {
		ttl = s.defaultTTL
	}
	e.ttl = ttl
	e.expiresAt = now.Add(ttl)
	return nil
}

// Lock acquires the per-key lock. It waits until the lock is released, the
// previous holder's lease expires, ctx is done, or the store's wait budget
// elapses, whichever comes first. The returned unlock is idempotent and safe to
// call after the lease has been stolen.
func (s *MemoryStore) Lock(ctx context.Context, k Key, ttl time.Duration) (func(), error) {
	if ttl <= 0 {
		ttl = s.lockTTL
	}
	started := time.Now()
	for {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrLockTimeout, err)
		}
		s.mu.Lock()
		e := s.entryLocked(k)
		now := s.now()
		if !e.locked || !now.Before(e.lockUntil) {
			s.lockSeq++
			gen := s.lockSeq
			e.lockGen = gen
			e.locked = true
			e.lockUntil = now.Add(ttl)
			s.mu.Unlock()
			var once sync.Once
			return func() {
				once.Do(func() { s.unlock(k, gen) })
			}, nil
		}
		wait := e.wait
		s.mu.Unlock()

		if time.Since(started) >= s.lockTimeout {
			return nil, fmt.Errorf("%w: held for longer than %s", ErrLockTimeout, s.lockTimeout)
		}
		delay := s.lockPoll
		if remaining := s.lockTimeout - time.Since(started); remaining < delay {
			delay = remaining
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, fmt.Errorf("%w: %w", ErrLockTimeout, ctx.Err())
		case <-wait:
			timer.Stop()
		case <-timer.C:
		}
	}
}

func (s *MemoryStore) unlock(k Key, gen uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entries[k]
	if e == nil || !e.locked || e.lockGen != gen {
		return
	}
	e.locked = false
	e.lockUntil = time.Time{}
	close(e.wait)
	e.wait = make(chan struct{})
	if !e.hasState && len(e.messages) == 0 && len(e.compressions) == 0 {
		delete(s.entries, k)
	}
}

// entryLocked returns the entry for k, creating it if needed. It does not expire
// data; use liveEntryLocked for that.
func (s *MemoryStore) entryLocked(k Key) *memoryEntry {
	if e := s.entries[k]; e != nil {
		return e
	}
	return s.newEntryLocked(k)
}

func (s *MemoryStore) newEntryLocked(k Key) *memoryEntry {
	e := &memoryEntry{wait: make(chan struct{})}
	s.entries[k] = e
	return e
}

// liveEntryLocked returns the live entry for k. Expired session data is dropped
// (but a still-held lock is preserved so another caller cannot barge in before
// the unlock).
func (s *MemoryStore) liveEntryLocked(k Key) *memoryEntry {
	e := s.entries[k]
	if e == nil {
		return nil
	}
	if !e.expiresAt.IsZero() && !s.now().Before(e.expiresAt) {
		e.state = nil
		e.hasState = false
		e.messages = nil
		e.compressions = nil
		e.ttl = 0
		e.expiresAt = time.Time{}
		if !e.locked {
			delete(s.entries, k)
			return nil
		}
	}
	if !e.hasState && len(e.messages) == 0 && len(e.compressions) == 0 && !e.locked {
		delete(s.entries, k)
		return nil
	}
	return e
}

// cloneMessages deep-copies a transcript. Strings are immutable; the Meta map is
// not, so it is copied explicitly.
func cloneMessages(in []core.Message) []core.Message {
	if len(in) == 0 {
		return nil
	}
	out := make([]core.Message, len(in))
	for i, m := range in {
		out[i] = m
		if m.Meta != nil {
			out[i].Meta = make(map[string]string, len(m.Meta))
			for k, v := range m.Meta {
				out[i].Meta[k] = v
			}
		}
	}
	return out
}

func cloneCompressionRecord(in CompressionRecord) CompressionRecord {
	if len(in.Ranges) > 0 {
		in.Ranges = append([]core.Range(nil), in.Ranges...)
	}
	return in
}
