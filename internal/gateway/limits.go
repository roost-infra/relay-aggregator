package gateway

import "sync"

// subjectLimiter caps in-flight requests per subject_ref without keeping an
// unbounded map of subjects.
type subjectLimiter struct {
	mu    sync.Mutex
	max   int
	count map[string]int
}

func newSubjectLimiter(max int) *subjectLimiter {
	if max < 1 {
		max = 1
	}
	return &subjectLimiter{max: max, count: make(map[string]int)}
}

// acquire reports whether one more in-flight request is allowed for subject.
func (l *subjectLimiter) acquire(subject string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.count[subject] >= l.max {
		return false
	}
	l.count[subject]++
	return true
}

// release frees one in-flight slot for subject.
func (l *subjectLimiter) release(subject string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.count[subject] <= 1 {
		delete(l.count, subject)
		return
	}
	l.count[subject]--
}
