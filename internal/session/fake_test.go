package session

import (
	"context"
	"sync"
	"time"

	"mdreview/internal/store"
)

type submittedPrompt struct {
	ReviewSessionID string
	OCSessionID     string
	MessageID       string
	Prompt          string
}

type fakeRun struct {
	status RunStatus
}

type fakeBackend struct {
	mu       sync.Mutex
	runs     map[string]*fakeRun // ocSessionID|messageID
	submits  []submittedPrompt
	sessions map[string]string              // reviewSessionID -> ocSessionID
	perms    map[string][]PermissionRequest // ocSessionID -> pending
	events   chan Event
	closed   bool

	OnEnsure func(ctx context.Context, reviewSessionID string) error
	OnSubmit func(ctx context.Context, p submittedPrompt) error
	OnReply  func(ocSessionID, requestID string, allow bool)
}

func newFakeBackend() *fakeBackend {
	return &fakeBackend{
		runs:     map[string]*fakeRun{},
		sessions: map[string]string{},
		perms:    map[string][]PermissionRequest{},
		events:   make(chan Event, 256),
	}
}

func runKey(ocSessionID, msgID string) string { return ocSessionID + "|" + msgID }

func (f *fakeBackend) EnsureSession(ctx context.Context, reviewSessionID, existingOCSessionID, title string) (string, error) {
	if f.OnEnsure != nil {
		if err := f.OnEnsure(ctx, reviewSessionID); err != nil {
			return "", err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if existingOCSessionID != "" {
		f.sessions[reviewSessionID] = existingOCSessionID
		return existingOCSessionID, nil
	}
	if id, ok := f.sessions[reviewSessionID]; ok {
		return id, nil
	}
	id := "ses_fake_" + reviewSessionID
	f.sessions[reviewSessionID] = id
	return id, nil
}

func (f *fakeBackend) Submit(ctx context.Context, reviewSessionID, ocSessionID, messageID, prompt string) error {
	p := submittedPrompt{ReviewSessionID: reviewSessionID, OCSessionID: ocSessionID, MessageID: messageID, Prompt: prompt}
	if f.OnSubmit != nil {
		if err := f.OnSubmit(ctx, p); err != nil {
			return err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.submits = append(f.submits, p)
	key := runKey(ocSessionID, messageID)
	if _, ok := f.runs[key]; !ok {
		f.runs[key] = &fakeRun{status: RunStatus{State: RunRunning}}
	}
	return nil
}

func (f *fakeBackend) Status(ctx context.Context, reviewSessionID, ocSessionID, messageID string) (RunStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.runs[runKey(ocSessionID, messageID)]
	if !ok {
		return RunStatus{State: RunMissing}, nil
	}
	return r.status, nil
}

func (f *fakeBackend) Permissions(ctx context.Context, reviewSessionID, ocSessionID string) ([]PermissionRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]PermissionRequest(nil), f.perms[ocSessionID]...), nil
}

func (f *fakeBackend) ReplyPermission(ctx context.Context, reviewSessionID, ocSessionID, requestID string, allow bool) error {
	if f.OnReply != nil {
		f.OnReply(ocSessionID, requestID, allow)
	}
	f.mu.Lock()
	f.perms[ocSessionID] = nil
	f.mu.Unlock()
	return nil
}

func (f *fakeBackend) Interrupt(ctx context.Context, reviewSessionID, ocSessionID string) error {
	return nil
}

func (f *fakeBackend) Events(reviewSessionID string) <-chan Event { return f.events }

func (f *fakeBackend) Close(ctx context.Context) error {
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
	return nil
}

func (f *fakeBackend) complete(ocSessionID, msgID string, text string, edit func() error) {
	if edit != nil {
		_ = edit()
	}
	f.mu.Lock()
	key := runKey(ocSessionID, msgID)
	r, ok := f.runs[key]
	if !ok {
		r = &fakeRun{}
		f.runs[key] = r
	}
	r.status = RunStatus{State: RunCompleted, FinalText: text}
	f.mu.Unlock()
	f.sendEvent("session.execution.succeeded")
}

func (f *fakeBackend) fail(ocSessionID, msgID, errText string) {
	f.mu.Lock()
	r := f.runs[runKey(ocSessionID, msgID)]
	if r == nil {
		r = &fakeRun{}
		f.runs[runKey(ocSessionID, msgID)] = r
	}
	r.status = RunStatus{State: RunFailed, Error: errText}
	f.mu.Unlock()
	f.sendEvent("session.execution.failed")
}

func (f *fakeBackend) setPerms(ocSessionID string, perms []PermissionRequest) {
	f.mu.Lock()
	f.perms[ocSessionID] = perms
	f.mu.Unlock()
	f.sendEvent("session.permission.updated")
}

func (f *fakeBackend) sendEvent(typ string) {
	select {
	case f.events <- Event{Type: typ, SessionID: "fake"}:
	default:
	}
}

func (f *fakeBackend) submittedCopy() []submittedPrompt {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]submittedPrompt(nil), f.submits...)
}

func (f *fakeBackend) runStatus(ocSessionID, msgID string) RunStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r := f.runs[runKey(ocSessionID, msgID)]; r != nil {
		return r.status
	}
	return RunStatus{State: RunMissing}
}

func (f *fakeBackend) setStatus(ocSessionID, msgID string, st RunStatus) {
	f.mu.Lock()
	r := f.runs[runKey(ocSessionID, msgID)]
	if r == nil {
		r = &fakeRun{}
		f.runs[runKey(ocSessionID, msgID)] = r
	}
	r.status = st
	f.mu.Unlock()
}

func waitFor(t interface{ Fatalf(string, ...any) }, timeout time.Duration, what string, cond func() bool) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

var _ AgentBackend = (*fakeBackend)(nil)
var _ = store.ErrNotFound

func (f *fakeBackend) forget(ocSessionID, msgID string) {
	f.mu.Lock()
	delete(f.runs, runKey(ocSessionID, msgID))
	f.mu.Unlock()
}

func (f *fakeBackend) submitCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.submits)
}
