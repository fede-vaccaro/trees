package session

import (
	"sync"
	"time"

	"trees/internal/store"
)

// runState tracks one submitted prompt's observed state in-process.
type runStateStore struct {
	mu   sync.Mutex
	runs map[string]runRecord
}

type runRecord struct {
	State     RunState
	FinalText string
	Err       string
}

func newRunStateStore() *runStateStore {
	return &runStateStore{runs: map[string]runRecord{}}
}

func (s *runStateStore) setRunning(id string) {
	s.mu.Lock()
	s.runs[id] = runRecord{State: RunRunning}
	s.mu.Unlock()
}

func (s *runStateStore) setCompleted(id, text string) {
	s.mu.Lock()
	s.runs[id] = runRecord{State: RunCompleted, FinalText: text}
	s.mu.Unlock()
}

func (s *runStateStore) setFailed(id, errMsg string) {
	s.mu.Lock()
	s.runs[id] = runRecord{State: RunFailed, Err: errMsg}
	s.mu.Unlock()
}

func (s *runStateStore) setInterrupted(id string) {
	s.mu.Lock()
	s.runs[id] = runRecord{State: RunInterrupted, Err: "interrupted"}
	s.mu.Unlock()
}

func (s *runStateStore) drop(id string) {
	s.mu.Lock()
	delete(s.runs, id)
	s.mu.Unlock()
}

func (s *runStateStore) get(id string) (RunStatus, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.runs[id]
	if !ok {
		return RunStatus{}, false
	}
	return RunStatus{State: r.State, FinalText: r.FinalText, Error: r.Err}, true
}

func (s *runStateStore) clearAll(errMsg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, r := range s.runs {
		if r.State == RunRunning {
			s.runs[id] = runRecord{State: RunFailed, Err: errMsg}
		}
	}
}

// emitEvent writes to a lossy session event channel without blocking.
func emitEvent(ch chan Event, typ, sessionID string) {
	if ch == nil {
		return
	}
	select {
	case ch <- Event{Type: typ, SessionID: sessionID}:
	default:
	}
}

// activeIDsAfterCutoff returns the agent message ids of completed queue items
// whose run finished after cutoff.
func activeIDsAfterCutoff(st *store.Store, sessionID string, cutoff time.Time) (map[string]bool, error) {
	items, err := st.ListQueueItems(sessionID)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, qi := range items {
		if qi.AgentMessageID == "" || qi.State != "done" {
			continue
		}
		if qi.CompletedAt.After(cutoff) {
			out[qi.AgentMessageID] = true
		}
	}
	return out, nil
}
