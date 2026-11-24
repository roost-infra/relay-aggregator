// Package platformmock implements the proposed Kamer platform contract as an
// in-process HTTP service. It is a simulation double: it exists so that the
// gateway and billing adapter can be exercised end to end without any real
// platform. It does not model production behaviour, production error codes or
// production security.
package platformmock

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"
)

// Credentials is one API key accepted by the mock platform. UserID mirrors the
// console's optional introspect user_id: empty means a legacy org-scoped token.
type Credentials struct {
	SubjectRef   string
	UserID       string
	BalanceMinor int64
	Currency     string
	Revoked      bool
}

// Options configures a mock platform.
type Options struct {
	Keys         map[string]Credentials
	Now          func() time.Time
	TimeoutDelay time.Duration
}

// Fault kinds accepted by Fail.
const (
	FaultInternal = "500"
	FaultTimeout  = "timeout"
)

// Operation names used by Fail and CallCount.
const (
	OpIntrospect = "introspect"
	OpReserve    = "reserve"
	OpSettle     = "settle"
	OpRelease    = "release"
	OpOperation  = "operation"
)

// Platform is an in-memory mock platform.
type Platform struct {
	mu sync.Mutex

	keys     map[string]Credentials
	accounts map[string]*account
	resByKey map[string]*reservation
	resByID  map[string]*reservation
	ops      map[string]operation
	ledger   map[string]int64
	calls    map[string]int
	faults   map[string][]fault
	callLog  []Call
	now      func() time.Time
	timeout  time.Duration
	resSeq   int64
	callSeq  int64
}

type account struct {
	balance int64
	held    int64
}

type reservation struct {
	id           string
	key          string
	requestID    string
	subjectRef   string
	amountMinor  int64
	currency     string
	expiresAt    time.Time
	status       string // held, settled, released, expired
	settledMinor int64
}

type operation struct {
	Found         bool
	Operation     string
	Status        string
	ReservationID string
	AmountMinor   int64
	ErrorCode     string
}

type fault struct {
	kind  string
	delay time.Duration
}

// Call is one recorded platform call.
type Call struct {
	Seq       int64
	Operation string
	Path      string
	Body      string
	At        time.Time
}

// New returns a mock platform.
func New(opts Options) *Platform {
	p := &Platform{
		keys:     make(map[string]Credentials),
		accounts: make(map[string]*account),
		resByKey: make(map[string]*reservation),
		resByID:  make(map[string]*reservation),
		ops:      make(map[string]operation),
		ledger:   make(map[string]int64),
		calls:    make(map[string]int),
		faults:   make(map[string][]fault),
		now:      opts.Now,
		timeout:  opts.TimeoutDelay,
	}
	if p.now == nil {
		p.now = time.Now
	}
	if p.timeout == 0 {
		p.timeout = 2 * time.Second
	}
	for key, credentials := range opts.Keys {
		p.keys[key] = credentials
		subject := credentials.SubjectRef
		if _, ok := p.accounts[subject]; !ok {
			p.accounts[subject] = &account{balance: credentials.BalanceMinor}
		}
	}
	return p
}

// Handler returns the HTTP handler of the mock platform.
func (p *Platform) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/relay/api-keys/introspect", p.handleIntrospect)
	mux.HandleFunc("POST /v1/relay/reservations", p.handleReserve)
	mux.HandleFunc("POST /v1/relay/reservations/{reservation_id}/settle", p.handleSettle)
	mux.HandleFunc("POST /v1/relay/reservations/{reservation_id}/release", p.handleRelease)
	mux.HandleFunc("GET /v1/relay/operations/{idempotency_key}", p.handleOperation)
	return mux
}

// AddKey registers another API key on a live mock. An existing subject keeps
// its balance.
func (p *Platform) AddKey(apiKey string, credentials Credentials) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.keys[apiKey] = credentials
	if _, ok := p.accounts[credentials.SubjectRef]; !ok {
		p.accounts[credentials.SubjectRef] = &account{balance: credentials.BalanceMinor}
	}
}

// SetBalance overwrites the balance of a subject.
func (p *Platform) SetBalance(subjectRef string, balanceMinor int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	acc := p.accounts[subjectRef]
	if acc == nil {
		acc = &account{}
		p.accounts[subjectRef] = acc
	}
	acc.balance = balanceMinor
}

// Balance returns the balance of a subject.
func (p *Platform) Balance(subjectRef string) int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	if acc := p.accounts[subjectRef]; acc != nil {
		return acc.balance
	}
	return 0
}

// Held returns the held amount of a subject.
func (p *Platform) Held(subjectRef string) int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	if acc := p.accounts[subjectRef]; acc != nil {
		return acc.held
	}
	return 0
}

// Fail injects a fault into the next times calls of op.
func (p *Platform) Fail(op, kind string, times int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := 0; i < times; i++ {
		p.faults[op] = append(p.faults[op], fault{kind: kind, delay: p.timeout})
	}
}

// RevokeKey marks an API key invalid.
func (p *Platform) RevokeKey(apiKey string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	credentials := p.keys[apiKey]
	credentials.Revoked = true
	p.keys[apiKey] = credentials
}

// CallCount returns how many calls of op were received.
func (p *Platform) CallCount(op string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls[op]
}

// Calls returns a copy of the recorded calls.
func (p *Platform) Calls() []Call {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]Call, len(p.callLog))
	copy(out, p.callLog)
	return out
}

// LedgerEffect returns the recorded settlement effect for a settle
// idempotency key, or -1 when no effect was recorded.
func (p *Platform) LedgerEffect(idempotencyKey string) int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	if amount, ok := p.ledger[idempotencyKey]; ok {
		return amount
	}
	return -1
}

// Reservations returns the number of reservations created.
func (p *Platform) Reservations() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.resByID)
}

func (p *Platform) takeFault(op string) *fault {
	p.mu.Lock()
	defer p.mu.Unlock()
	queue := p.faults[op]
	if len(queue) == 0 {
		return nil
	}
	f := queue[0]
	p.faults[op] = queue[1:]
	return &f
}

func (p *Platform) record(op string, r *http.Request, body string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls[op]++
	p.callSeq++
	p.callLog = append(p.callLog, Call{Seq: p.callSeq, Operation: op, Path: r.URL.Path, Body: body, At: p.now()})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]string{"code": code, "message": message},
	})
}

type introspectRequest struct {
	APIKey string `json:"api_key"`
}

type introspectResponse struct {
	SubjectRef   string    `json:"subject_ref"`
	UserID       string    `json:"user_id"`
	BalanceMinor int64     `json:"balance_minor"`
	Currency     string    `json:"currency"`
	AsOf         time.Time `json:"as_of"`
}

func (p *Platform) handleIntrospect(w http.ResponseWriter, r *http.Request) {
	body := readBody(r)
	p.record(OpIntrospect, r, body)
	p.applyFault(w, r, OpIntrospect)
	var req introspectRequest
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	p.mu.Lock()
	credentials, ok := p.keys[req.APIKey]
	acc := p.accounts[credentials.SubjectRef]
	now := p.now()
	p.mu.Unlock()
	if !ok || credentials.Revoked {
		writeError(w, http.StatusUnauthorized, "invalid_api_key", "api key is invalid")
		return
	}
	var balance int64
	currency := credentials.Currency
	if acc != nil {
		balance = acc.balance
	}
	writeJSON(w, http.StatusOK, introspectResponse{
		SubjectRef:   credentials.SubjectRef,
		UserID:       credentials.UserID,
		BalanceMinor: balance,
		Currency:     currency,
		AsOf:         now,
	})
}

type reserveRequest struct {
	RequestID      string `json:"request_id"`
	IdempotencyKey string `json:"idempotency_key"`
	SubjectRef     string `json:"subject_ref"`
	AmountMinor    int64  `json:"amount_minor"`
	Currency       string `json:"currency"`
	TTLSeconds     int64  `json:"ttl_seconds"`
	Reason         string `json:"reason"`
	// PriceVersion is the optional billing V2 lease version. The mock echoes it
	// (or a fixed default) so the relay records versions in simulate mode.
	PriceVersion string `json:"price_version"`
}

type reserveResponse struct {
	ReservationID   string    `json:"reservation_id"`
	ExpiresAt       time.Time `json:"expires_at"`
	AmountMinor     int64     `json:"amount_minor"`
	Currency        string    `json:"currency"`
	PriceVersion    string    `json:"price_version,omitempty"`
	SettingsVersion string    `json:"settings_version,omitempty"`
}

// mockSettingsVersion is the fixed settings version the simulated console
// reports back on every lease.
const mockSettingsVersion = "mock-settings"

func (p *Platform) handleReserve(w http.ResponseWriter, r *http.Request) {
	body := readBody(r)
	p.record(OpReserve, r, body)
	p.applyFault(w, r, OpReserve)
	var req reserveRequest
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if req.IdempotencyKey == "" || req.SubjectRef == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "missing idempotency_key or subject_ref")
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if existing, ok := p.resByKey[req.IdempotencyKey]; ok {
		if existing.amountMinor != req.AmountMinor || existing.currency != req.Currency {
			writeError(w, http.StatusConflict, "idempotency_conflict", "same key with different amount or currency")
			return
		}
		writeJSON(w, http.StatusOK, reserveResponse{
			ReservationID:   existing.id,
			ExpiresAt:       existing.expiresAt,
			AmountMinor:     existing.amountMinor,
			Currency:        existing.currency,
			PriceVersion:    req.PriceVersion,
			SettingsVersion: mockSettingsVersion,
		})
		return
	}
	acc := p.accounts[req.SubjectRef]
	if acc == nil {
		writeError(w, http.StatusUnauthorized, "unknown_subject", "unknown subject_ref")
		return
	}
	available := acc.balance - acc.held
	if available < req.AmountMinor {
		writeError(w, http.StatusPaymentRequired, "insufficient_balance", "insufficient balance")
		return
	}
	ttl := time.Duration(req.TTLSeconds) * time.Second
	if ttl <= 0 {
		ttl = 15 * time.Minute
	}
	p.resSeq++
	res := &reservation{
		id:          fmt.Sprintf("res-%06d", p.resSeq),
		key:         req.IdempotencyKey,
		requestID:   req.RequestID,
		subjectRef:  req.SubjectRef,
		amountMinor: req.AmountMinor,
		currency:    req.Currency,
		expiresAt:   p.now().Add(ttl),
		status:      "held",
	}
	acc.held += req.AmountMinor
	p.resByKey[req.IdempotencyKey] = res
	p.resByID[res.id] = res
	writeJSON(w, http.StatusOK, reserveResponse{
		ReservationID:   res.id,
		ExpiresAt:       res.expiresAt,
		AmountMinor:     res.amountMinor,
		Currency:        res.currency,
		PriceVersion:    req.PriceVersion,
		SettingsVersion: mockSettingsVersion,
	})
}

type settleRequest struct {
	SettlementID   string `json:"settlement_id"`
	IdempotencyKey string `json:"idempotency_key"`
	AmountMinor    int64  `json:"amount_minor"`
	Currency       string `json:"currency"`
	UsageStatus    string `json:"usage_status"`
}

func (p *Platform) handleSettle(w http.ResponseWriter, r *http.Request) {
	body := readBody(r)
	p.record(OpSettle, r, body)
	p.applyFault(w, r, OpSettle)
	var req settleRequest
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	resID := r.PathValue("reservation_id")
	p.mu.Lock()
	defer p.mu.Unlock()
	if existing, ok := p.ops[req.IdempotencyKey]; ok {
		writeJSON(w, http.StatusOK, map[string]any{
			"status":       existing.Status,
			"amount_minor": existing.AmountMinor,
		})
		return
	}
	res, ok := p.resByID[resID]
	if !ok {
		writeError(w, http.StatusNotFound, "reservation_not_found", "reservation not found")
		return
	}
	if res.status == "released" {
		writeError(w, http.StatusConflict, "reservation_released", "reservation already released")
		return
	}
	if res.status == "expired" || p.now().After(res.expiresAt) {
		res.status = "expired"
		if acc := p.accounts[res.subjectRef]; acc != nil {
			acc.held -= res.amountMinor
			if acc.held < 0 {
				acc.held = 0
			}
		}
		writeError(w, http.StatusGone, "reservation_expired", "reservation expired")
		return
	}
	if req.AmountMinor > res.amountMinor {
		writeError(w, http.StatusConflict, "amount_exceeds_reservation", "amount exceeds reservation")
		return
	}
	acc := p.accounts[res.subjectRef]
	if acc == nil {
		writeError(w, http.StatusUnauthorized, "unknown_subject", "unknown subject_ref")
		return
	}
	acc.balance -= req.AmountMinor
	acc.held -= res.amountMinor
	if acc.held < 0 {
		acc.held = 0
	}
	res.status = "settled"
	res.settledMinor = req.AmountMinor
	p.ledger[req.IdempotencyKey] = req.AmountMinor
	p.ops[req.IdempotencyKey] = operation{
		Found:         true,
		Operation:     OpSettle,
		Status:        "succeeded",
		ReservationID: res.id,
		AmountMinor:   req.AmountMinor,
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":       "settled",
		"amount_minor": req.AmountMinor,
	})
}

type releaseRequest struct {
	RequestID      string `json:"request_id"`
	IdempotencyKey string `json:"idempotency_key"`
}

func (p *Platform) handleRelease(w http.ResponseWriter, r *http.Request) {
	body := readBody(r)
	p.record(OpRelease, r, body)
	p.applyFault(w, r, OpRelease)
	var req releaseRequest
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	resID := r.PathValue("reservation_id")
	p.mu.Lock()
	defer p.mu.Unlock()
	if existing, ok := p.ops[req.IdempotencyKey]; ok {
		writeJSON(w, http.StatusOK, map[string]any{"status": existing.Status})
		return
	}
	res, ok := p.resByID[resID]
	if !ok {
		writeError(w, http.StatusNotFound, "reservation_not_found", "reservation not found")
		return
	}
	if res.status == "held" {
		if acc := p.accounts[res.subjectRef]; acc != nil {
			acc.held -= res.amountMinor
			if acc.held < 0 {
				acc.held = 0
			}
		}
		res.status = "released"
	}
	p.ops[req.IdempotencyKey] = operation{
		Found:         true,
		Operation:     OpRelease,
		Status:        "succeeded",
		ReservationID: res.id,
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "released"})
}

type operationResponse struct {
	Found         bool   `json:"found"`
	Operation     string `json:"operation,omitempty"`
	Status        string `json:"status,omitempty"`
	ReservationID string `json:"reservation_id,omitempty"`
	AmountMinor   int64  `json:"amount_minor,omitempty"`
	ErrorCode     string `json:"error_code,omitempty"`
}

func (p *Platform) handleOperation(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("idempotency_key")
	p.record(OpOperation, r, key)
	p.applyFault(w, r, OpOperation)
	p.mu.Lock()
	defer p.mu.Unlock()
	if op, ok := p.ops[key]; ok {
		writeJSON(w, http.StatusOK, operationResponse{
			Found:         true,
			Operation:     op.Operation,
			Status:        op.Status,
			ReservationID: op.ReservationID,
			AmountMinor:   op.AmountMinor,
			ErrorCode:     op.ErrorCode,
		})
		return
	}
	if res, ok := p.resByKey[key]; ok {
		writeJSON(w, http.StatusOK, operationResponse{
			Found:         true,
			Operation:     OpReserve,
			Status:        "succeeded",
			ReservationID: res.id,
			AmountMinor:   res.amountMinor,
		})
		return
	}
	writeJSON(w, http.StatusOK, operationResponse{Found: false})
}

func (p *Platform) applyFault(w http.ResponseWriter, r *http.Request, op string) {
	f := p.takeFault(op)
	if f == nil {
		return
	}
	switch f.kind {
	case FaultTimeout:
		select {
		case <-time.After(f.delay):
		case <-r.Context().Done():
		}
	case FaultInternal:
		writeError(w, http.StatusInternalServerError, "internal_error", "injected fault")
	default:
		writeError(w, http.StatusInternalServerError, "internal_error", "injected fault")
	}
}

func readBody(r *http.Request) string {
	defer r.Body.Close()
	buf := make([]byte, 0, 1024)
	tmp := make([]byte, 1024)
	for {
		n, err := r.Body.Read(tmp)
		buf = append(buf, tmp[:n]...)
		if err != nil {
			break
		}
		if len(buf) > 1<<20 {
			break
		}
	}
	return string(buf)
}
