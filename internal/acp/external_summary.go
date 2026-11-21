package acp

// Ports src/external-summary.ts: the independent-summary executor (work items,
// candidates, budgets, the shared concurrency pool, batch/attempt results,
// abort provenance) plus summaryLengthBudgetClause / describeExternalSummaryFailure.
// The async pool is a Go mutex+queued-channel semaphore; observable outcomes
// (status enums, attempt lists, dense-prefix results, abort-source text) match
// upstream.

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
)

// SummaryWork mirrors SummaryWork.
type SummaryWork struct {
	Content         string  `json:"content"`
	Instructions    string  `json:"instructions"`
	Reference       *string `json:"reference,omitempty"`
	MinSummaryChars *int    `json:"minSummaryChars,omitempty"`
	MaxSummaryChars *int    `json:"maxSummaryChars,omitempty"`
}

// SummaryCandidate mirrors SummaryCandidate.
type SummaryCandidate interface {
	Summarize(ctx context.Context, work SummaryWork) (string, error)
}

// SummaryCandidateFunc adapts a function to SummaryCandidate.
type SummaryCandidateFunc func(ctx context.Context, work SummaryWork) (string, error)

// Summarize implements SummaryCandidate.
func (f SummaryCandidateFunc) Summarize(ctx context.Context, work SummaryWork) (string, error) {
	return f(ctx, work)
}

// SummaryBudget mirrors SummaryBudget.
type SummaryBudget struct {
	TotalTimeoutMS  int `json:"totalTimeoutMs"`
	TargetTimeoutMS int `json:"targetTimeoutMs"`
	MaxSummaryBytes int `json:"maxSummaryBytes"`
}

// SummaryAbortSource mirrors SummaryAbortSource.
type SummaryAbortSource string

const (
	SummaryAbortTargetTimeout SummaryAbortSource = "target-timeout"
	SummaryAbortBatchDeadline SummaryAbortSource = "batch-deadline"
	SummaryAbortCancelled     SummaryAbortSource = "cancelled"
)

// SummaryAbortError mirrors SummaryAbortError.
type SummaryAbortError struct {
	Source SummaryAbortSource
}

// Error mirrors the upstream message.
func (e *SummaryAbortError) Error() string {
	return fmt.Sprintf("external summary aborted (%s)", e.Source)
}

// SummaryAbortSourceOf mirrors summaryAbortSource: read the executor's abort
// provenance off a context (Go's context.Cause). ok=false for foreign
// cancellations.
func SummaryAbortSourceOf(ctx context.Context) (SummaryAbortSource, bool) {
	if ctx == nil {
		return "", false
	}
	cause := context.Cause(ctx)
	if cause == nil {
		return "", false
	}
	if abort, ok := cause.(*SummaryAbortError); ok {
		return abort.Source, true
	}
	return "", false
}

// SummaryPoolOptions mirrors SummaryPoolOptions.
type SummaryPoolOptions struct {
	Concurrency *int
}

// SummaryAttempt mirrors SummaryAttempt.
type SummaryAttempt struct {
	TargetIndex int     `json:"targetIndex"`
	Outcome     string  `json:"outcome"`
	Detail      *string `json:"detail,omitempty"`
}

// ExternalSummaryResult mirrors the ExternalSummaryResult union as a struct.
type ExternalSummaryResult struct {
	Status      string           `json:"status"`           // "success" | "failed" | "cancelled" | "deadline"
	Reason      string           `json:"reason,omitempty"` // "invalid_plan" | "exhausted" (failed only)
	Summary     string           `json:"summary,omitempty"`
	TargetIndex *int             `json:"targetIndex,omitempty"`
	Attempts    []SummaryAttempt `json:"attempts"`
}

// ExternalSummaryBatchResult mirrors ExternalSummaryBatchResult.
type ExternalSummaryBatchResult struct {
	Status  string                  `json:"status"`           // "finished" | "cancelled" | "deadline" | "failed"
	Reason  string                  `json:"reason,omitempty"` // "invalid_plan" (failed only)
	Results []ExternalSummaryResult `json:"results"`
}

// SummaryLengthBudgetClause mirrors summaryLengthBudgetClause.
func SummaryLengthBudgetClause(budget *int, minChars int) string {
	if budget == nil || *budget <= 0 || *budget < minChars {
		return ""
	}
	return fmt.Sprintf("\n\nLENGTH BUDGET: Your ENTIRE response must be AT MOST %d characters total — longer output is rejected by the pipeline. Be dense: compact bullets, no filler or repetition.", *budget)
}

// DescribeExternalSummaryFailure mirrors describeExternalSummaryFailure.
func DescribeExternalSummaryFailure(batch ExternalSummaryBatchResult) string {
	if batch.Status == "failed" {
		return "batch=failed reason=" + batch.Reason
	}
	var result *ExternalSummaryResult
	for index := range batch.Results {
		if batch.Results[index].Status != "success" {
			result = &batch.Results[index]
			break
		}
	}
	if result == nil {
		if len(batch.Results) == 0 {
			return "batch=" + batch.Status + " (no result)"
		}
		result = &batch.Results[0]
	}
	parts := []string{"batch=" + batch.Status, "result=" + result.Status}
	if result.Status == "failed" {
		parts = append(parts, "reason="+result.Reason)
	}
	attempts := make([]string, 0, len(result.Attempts))
	for _, attempt := range result.Attempts {
		text := fmt.Sprintf("t%d:%s", attempt.TargetIndex, attempt.Outcome)
		if attempt.Detail != nil {
			text += " (" + *attempt.Detail + ")"
		}
		attempts = append(attempts, text)
	}
	parts = append(parts, "attempts=["+strings.Join(attempts, ",")+"]")
	return strings.Join(parts, " ")
}

func positiveInteger(value int) bool { return value > 0 }

func validSummaryBudget(budget SummaryBudget) bool {
	return positiveInteger(budget.TotalTimeoutMS) && budget.TotalTimeoutMS <= 2_147_483_647 &&
		positiveInteger(budget.TargetTimeoutMS) && budget.TargetTimeoutMS <= 2_147_483_647 &&
		positiveInteger(budget.MaxSummaryBytes)
}

func invalidSummaryDetail(value string, limits SummaryBudget, request SummaryWork) string {
	if strings.TrimSpace(value) == "" {
		return "empty or non-string response"
	}
	bytes := len(value)
	if bytes > limits.MaxSummaryBytes {
		return fmt.Sprintf("response %d bytes exceeds byte cap %d", bytes, limits.MaxSummaryBytes)
	}
	chars := utf16Units(strings.TrimSpace(value))
	floor := 1
	if request.MinSummaryChars != nil {
		floor = *request.MinSummaryChars
	}
	if chars < floor {
		return fmt.Sprintf("summary %d chars below floor %d", chars, floor)
	}
	cap := 0
	if request.MaxSummaryChars != nil {
		cap = *request.MaxSummaryChars
	}
	return fmt.Sprintf("summary %d chars exceeds cap %d", chars, cap)
}

func timeoutDetail(source SummaryAbortSource, limits SummaryBudget, elapsed time.Duration) string {
	budget := limits.TotalTimeoutMS
	if source == SummaryAbortTargetTimeout {
		budget = limits.TargetTimeoutMS
	}
	return fmt.Sprintf("%s %dms (elapsed %dms)", source, budget, elapsed.Milliseconds())
}

// --- shared pool ----------------------------------------------------------

type summaryWaiter struct {
	ch       chan bool
	canceled bool
}

type summaryPool struct {
	mu     sync.Mutex
	active int
	base   int
	scoped map[int]int
	queue  []*summaryWaiter
}

func newSummaryPool(base int) *summaryPool {
	return &summaryPool{base: base, scoped: map[int]int{}}
}

func (pool *summaryPool) effectiveConcurrency() int {
	limit := pool.base
	for requested := range pool.scoped {
		if requested > limit {
			limit = requested
		}
	}
	return limit
}

func (pool *summaryPool) drainLocked() {
	for len(pool.queue) > 0 && pool.active < pool.effectiveConcurrency() {
		waiter := pool.queue[0]
		pool.queue = pool.queue[1:]
		if waiter.canceled {
			continue
		}
		pool.active++
		waiter.ch <- true
	}
}

// acquire takes one permit. ok=false means the context ended first.
func (pool *summaryPool) acquire(ctx context.Context) (func(), bool) {
	if ctx != nil && ctx.Err() != nil {
		return nil, false
	}
	pool.mu.Lock()
	if pool.active < pool.effectiveConcurrency() {
		pool.active++
		pool.mu.Unlock()
		var once sync.Once
		release := func() {
			once.Do(func() {
				pool.mu.Lock()
				pool.active--
				pool.drainLocked()
				pool.mu.Unlock()
			})
		}
		return release, true
	}
	waiter := &summaryWaiter{ch: make(chan bool, 1)}
	pool.queue = append(pool.queue, waiter)
	pool.mu.Unlock()
	if ctx == nil {
		granted := <-waiter.ch
		if !granted {
			return nil, false
		}
		return pool.releaseClosure(), true
	}
	select {
	case granted := <-waiter.ch:
		if !granted {
			return nil, false
		}
		return pool.releaseClosure(), true
	case <-ctx.Done():
		pool.mu.Lock()
		waiter.canceled = true
		for index, queued := range pool.queue {
			if queued == waiter {
				pool.queue = append(pool.queue[:index], pool.queue[index+1:]...)
				break
			}
		}
		pool.mu.Unlock()
		return nil, false
	}
}

func (pool *summaryPool) releaseClosure() func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			pool.mu.Lock()
			pool.active--
			pool.drainLocked()
			pool.mu.Unlock()
		})
	}
}

func (pool *summaryPool) beginScope(options *SummaryPoolOptions) func() {
	if options == nil || options.Concurrency == nil {
		return func() {}
	}
	requested := *options.Concurrency
	if !positiveInteger(requested) {
		panic("acp: Summary concurrency must be a positive integer")
	}
	pool.mu.Lock()
	pool.scoped[requested]++
	pool.drainLocked()
	pool.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			pool.mu.Lock()
			if pool.scoped[requested] <= 1 {
				delete(pool.scoped, requested)
			} else {
				pool.scoped[requested]--
			}
			pool.drainLocked()
			pool.mu.Unlock()
		})
	}
}

// --- executor -------------------------------------------------------------

// ExternalSummaryExecutor mirrors ExternalSummaryExecutor. The pool is inside
// one executor; a process-wide executor is the runtime's singleton.
type ExternalSummaryExecutor struct {
	pool *summaryPool
}

// NewExternalSummaryExecutor mirrors `new ExternalSummaryExecutor(concurrency)`
// (throws/panics on a non-positive value like the upstream TypeError).
func NewExternalSummaryExecutor(concurrency int) *ExternalSummaryExecutor {
	if !positiveInteger(concurrency) {
		panic("acp: Summary concurrency must be a positive integer")
	}
	return &ExternalSummaryExecutor{pool: newSummaryPool(concurrency)}
}

// Execute mirrors execute: one work item, several candidates.
func (executor *ExternalSummaryExecutor) Execute(ctx context.Context, work SummaryWork, candidates []SummaryCandidate, budget SummaryBudget, options *SummaryPoolOptions) ExternalSummaryResult {
	endScope := executor.pool.beginScope(options)
	defer endScope()
	return executor.executeUntil(ctx, work, candidates, budget, nil)
}

// ExecuteBatch mirrors executeBatch.
func (executor *ExternalSummaryExecutor) ExecuteBatch(ctx context.Context, work []SummaryWork, candidates []SummaryCandidate, budget SummaryBudget, options *SummaryPoolOptions) ExternalSummaryBatchResult {
	endScope := executor.pool.beginScope(options)
	defer endScope()
	return executor.executeBatchInner(ctx, work, candidates, budget)
}

func (executor *ExternalSummaryExecutor) executeBatchInner(ctx context.Context, work []SummaryWork, candidates []SummaryCandidate, budget SummaryBudget) ExternalSummaryBatchResult {
	results := make([]ExternalSummaryResult, 0)
	if ctx != nil && ctx.Err() != nil {
		return ExternalSummaryBatchResult{Status: "cancelled", Results: results}
	}
	limits := budget
	if !validSummaryBudget(limits) || len(work) == 0 || len(candidates) == 0 || !candidatesValid(candidates) {
		return ExternalSummaryBatchResult{Status: "failed", Reason: "invalid_plan", Results: []ExternalSummaryResult{}}
	}
	deadline := time.Now().Add(time.Duration(limits.TotalTimeoutMS) * time.Millisecond)
	requests := append([]SummaryWork(nil), work...)
	targets := append([]SummaryCandidate(nil), candidates...)

	var mu sync.Mutex
	completed := map[int]ExternalSummaryResult{}
	itemDeadline := false
	stopCtx, stop := context.WithCancel(ctx)
	defer stop()

	nextIndex := 0
	var nextMu sync.Mutex
	workers := executor.pool.effectiveConcurrency()
	if workers > len(requests) {
		workers = len(requests)
	}
	if workers < 1 {
		workers = 1
	}
	var waitGroup sync.WaitGroup
	for workerIndex := 0; workerIndex < workers; workerIndex++ {
		waitGroup.Add(1)
		go func() {
			defer waitGroup.Done()
			for {
				if stopCtx.Err() != nil {
					return
				}
				nextMu.Lock()
				index := nextIndex
				nextIndex++
				nextMu.Unlock()
				if index >= len(requests) {
					return
				}
				result := executor.executeUntil(stopCtx, requests[index], targets, limits, &deadline)
				mu.Lock()
				completed[index] = result
				if result.Status == "deadline" {
					itemDeadline = true
				}
				mu.Unlock()
				if result.Status == "cancelled" || result.Status == "deadline" {
					stop()
					return
				}
			}
		}()
	}
	waitGroup.Wait()

	prefix := 0
	for prefix < len(requests) {
		if _, ok := completed[prefix]; !ok {
			break
		}
		prefix++
	}
	settled := make([]ExternalSummaryResult, 0, prefix)
	for index := 0; index < prefix; index++ {
		if value, ok := completed[index]; ok {
			settled = append(settled, value)
		}
	}
	if ctx != nil && ctx.Err() != nil {
		return ExternalSummaryBatchResult{Status: "cancelled", Results: settled}
	}
	if itemDeadline || !time.Now().Before(deadline) {
		return ExternalSummaryBatchResult{Status: "deadline", Results: settled}
	}
	return ExternalSummaryBatchResult{Status: "finished", Results: settled}
}

func candidatesValid(candidates []SummaryCandidate) bool {
	for _, candidate := range candidates {
		if candidate == nil {
			return false
		}
	}
	return true
}

func (executor *ExternalSummaryExecutor) executeUntil(ctx context.Context, work SummaryWork, candidates []SummaryCandidate, budget SummaryBudget, sharedDeadline *time.Time) ExternalSummaryResult {
	attempts := make([]SummaryAttempt, 0, len(candidates))
	if ctx != nil && ctx.Err() != nil {
		return ExternalSummaryResult{Status: "cancelled", Attempts: attempts}
	}
	limits := budget
	if !validSummaryBudget(limits) || strings.TrimSpace(work.Content) == "" || strings.TrimSpace(work.Instructions) == "" ||
		len(candidates) == 0 || !candidatesValid(candidates) {
		return ExternalSummaryResult{Status: "failed", Reason: "invalid_plan", Attempts: attempts}
	}
	targets := append([]SummaryCandidate(nil), candidates...)
	request := work
	startedAt := time.Now()
	overallCtx, cancelOverall := context.WithCancelCause(context.Background())
	defer cancelOverall(nil)
	if ctx != nil {
		go func() {
			select {
			case <-ctx.Done():
				cancelOverall(&SummaryAbortError{Source: SummaryAbortCancelled})
			case <-overallCtx.Done():
			}
		}()
		if ctx.Err() != nil {
			cancelOverall(&SummaryAbortError{Source: SummaryAbortCancelled})
		}
	}
	deadline := time.Now().Add(time.Duration(limits.TotalTimeoutMS) * time.Millisecond)
	if sharedDeadline != nil && sharedDeadline.Before(deadline) {
		deadline = *sharedDeadline
	}
	totalTimer := time.AfterFunc(time.Until(deadline), func() {
		cancelOverall(&SummaryAbortError{Source: SummaryAbortBatchDeadline})
	})
	defer totalTimer.Stop()
	stopped := func() ExternalSummaryResult {
		status := "deadline"
		if ctx != nil && ctx.Err() != nil {
			status = "cancelled"
		}
		return ExternalSummaryResult{Status: status, Attempts: attempts}
	}
	for targetIndex, target := range targets {
		release, ok := executor.pool.acquire(overallCtx)
		if !time.Now().Before(deadline) {
			cancelOverall(&SummaryAbortError{Source: SummaryAbortBatchDeadline})
		}
		if !ok || overallCtx.Err() != nil {
			if release != nil {
				release()
			}
			return stopped()
		}
		attemptCtx, expireAttempt := context.WithCancelCause(overallCtx)
		propagate := make(chan struct{})
		go func() {
			select {
			case <-overallCtx.Done():
				expireAttempt(context.Cause(overallCtx))
			case <-propagate:
			}
		}()
		targetDeadline := time.Now().Add(time.Duration(limits.TargetTimeoutMS) * time.Millisecond)
		timer := time.AfterFunc(time.Duration(limits.TargetTimeoutMS)*time.Millisecond, func() {
			expireAttempt(&SummaryAbortError{Source: SummaryAbortTargetTimeout})
		})

		type attemptResult struct {
			value string
			err   error
		}
		resultCh := make(chan attemptResult, 1)
		go func() {
			defer release()
			if overallCtx.Err() != nil || !time.Now().Before(deadline) {
				if !time.Now().Before(deadline) {
					cancelOverall(&SummaryAbortError{Source: SummaryAbortBatchDeadline})
				}
				resultCh <- attemptResult{err: fmt.Errorf("Summary attempt cancelled before dispatch")}
				return
			}
			if !time.Now().Before(targetDeadline) {
				expireAttempt(&SummaryAbortError{Source: SummaryAbortTargetTimeout})
			}
			if attemptCtx.Err() != nil {
				resultCh <- attemptResult{err: fmt.Errorf("Summary attempt cancelled before dispatch")}
				return
			}
			value, err := target.Summarize(attemptCtx, request)
			resultCh <- attemptResult{value: value, err: err}
		}()
		var result attemptResult
		aborted := false
		select {
		case result = <-resultCh:
		case <-attemptCtx.Done():
			aborted = true
		}
		timer.Stop()
		close(propagate)
		if !time.Now().Before(deadline) {
			cancelOverall(&SummaryAbortError{Source: SummaryAbortBatchDeadline})
		}
		if overallCtx.Err() != nil {
			if ctx != nil && ctx.Err() != nil {
				attempts = append(attempts, SummaryAttempt{TargetIndex: targetIndex, Outcome: "cancelled", Detail: stringPtr("caller abort")})
			} else {
				source, ok := SummaryAbortSourceOf(overallCtx)
				if !ok {
					source = SummaryAbortBatchDeadline
				}
				attempts = append(attempts, SummaryAttempt{TargetIndex: targetIndex, Outcome: "timeout", Detail: stringPtr(timeoutDetail(source, limits, time.Since(startedAt)))})
			}
			return stopped()
		}
		if !time.Now().Before(targetDeadline) {
			expireAttempt(&SummaryAbortError{Source: SummaryAbortTargetTimeout})
		}
		if aborted || attemptCtx.Err() != nil {
			source, ok := SummaryAbortSourceOf(attemptCtx)
			if !ok {
				source = SummaryAbortTargetTimeout
			}
			attempts = append(attempts, SummaryAttempt{TargetIndex: targetIndex, Outcome: "timeout", Detail: stringPtr(timeoutDetail(source, limits, time.Since(startedAt)))})
		} else if result.err != nil {
			attempts = append(attempts, SummaryAttempt{TargetIndex: targetIndex, Outcome: "error"})
		} else {
			value := result.value
			trimmed := strings.TrimSpace(value)
			cap := 0
			if request.MaxSummaryChars != nil {
				cap = *request.MaxSummaryChars
			}
			floor := 1
			if request.MinSummaryChars != nil {
				floor = *request.MinSummaryChars
			}
			if trimmed == "" || len(value) > limits.MaxSummaryBytes || utf16Units(trimmed) < floor || (cap > 0 && utf16Units(trimmed) > cap) {
				attempts = append(attempts, SummaryAttempt{TargetIndex: targetIndex, Outcome: "invalid_summary", Detail: stringPtr(invalidSummaryDetail(value, limits, request))})
			} else {
				attempts = append(attempts, SummaryAttempt{TargetIndex: targetIndex, Outcome: "success"})
				index := targetIndex
				return ExternalSummaryResult{Status: "success", Summary: value, TargetIndex: &index, Attempts: attempts}
			}
		}
	}
	return ExternalSummaryResult{Status: "failed", Reason: "exhausted", Attempts: attempts}
}
