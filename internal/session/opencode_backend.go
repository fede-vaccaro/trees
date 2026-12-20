package session

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"sync"

	"trees/internal/opencode"
	"trees/internal/store"
)

type serverSlot struct {
	server  *opencode.ManagedServer
	cancel  context.CancelFunc
	cfgHash string
}

type managedSession struct {
	mu     sync.Mutex
	slot   *serverSlot
	events chan Event
	gen    int
	runGen map[string]int
}

// ManagedBackend implements AgentBackend using managed OpenCode servers, one
// per active review session, configured with a per-session overlay.
type ManagedBackend struct {
	store  *store.Store
	binary string

	mu       sync.Mutex
	sessions map[string]*managedSession
}

// NewManagedBackend creates an OpenCode-backed AgentBackend.
func NewManagedBackend(st *store.Store, binary string) *ManagedBackend {
	if binary == "" {
		binary = os.Getenv("TREES_OPENCODE_BIN")
	}
	return &ManagedBackend{store: st, binary: binary, sessions: map[string]*managedSession{}}
}

func (b *ManagedBackend) managedSession(reviewSessionID string) *managedSession {
	b.mu.Lock()
	defer b.mu.Unlock()
	ms, ok := b.sessions[reviewSessionID]
	if !ok {
		ms = &managedSession{events: make(chan Event, 256), runGen: map[string]int{}}
		b.sessions[reviewSessionID] = ms
	}
	return ms
}

func (b *ManagedBackend) configFor(reviewSessionID string) (opencode.ServerConfig, string, error) {
	sess, err := b.store.GetSession(reviewSessionID)
	if err != nil {
		return opencode.ServerConfig{}, "", err
	}
	repos, err := b.store.ListRepos(reviewSessionID)
	if err != nil {
		return opencode.ServerConfig{}, "", err
	}
	refs := make([]opencode.Reference, 0, len(repos))
	for _, r := range repos {
		refs = append(refs, opencode.Reference{Alias: r.Alias, Path: r.Path})
	}
	cfg := opencode.ServerConfig{
		Binary:               b.binary,
		PrimaryRoot:          sess.PrimaryRoot,
		DocumentPath:         sess.DocumentPath,
		References:           refs,
		AgentName:            opencode.DefaultAgent,
		StandingInstructions: opencode.DefaultStandingInstructions(sess.DocumentPath),
	}
	overlay, err := opencode.BuildConfigOverlay(cfg)
	if err != nil {
		return opencode.ServerConfig{}, "", err
	}
	raw, err := opencode.MarshalConfigOverlay(overlay)
	if err != nil {
		return opencode.ServerConfig{}, "", err
	}
	sum := sha256.Sum256(raw)
	return cfg, hex.EncodeToString(sum[:]), nil
}

// ensureServerLocked ensures ms.slot has a running server for the current
// session config. Caller holds ms.mu.
func (b *ManagedBackend) ensureServerLocked(ctx context.Context, reviewSessionID string, ms *managedSession) (*opencode.Client, error) {
	cfg, hash, err := b.configFor(reviewSessionID)
	if err != nil {
		return nil, err
	}
	if ms.slot != nil {
		alive := false
		select {
		case <-ms.slot.server.Done():
		default:
			alive = true
		}
		if alive && ms.slot.cfgHash == hash {
			return ms.slot.server.Client(), nil
		}
		b.stopSlot(ms)
	}
	srv, err := opencode.StartServer(ctx, cfg)
	if err != nil {
		return nil, err
	}
	fctx, cancel := context.WithCancel(context.Background())
	ms.gen++
	ms.slot = &serverSlot{server: srv, cancel: cancel, cfgHash: hash}
	// Forward OpenCode events into the session event channel.
	go func(client *opencode.Client, cctx context.Context, out chan Event) {
		evch := client.Events()
		for {
			select {
			case <-cctx.Done():
				return
			case ev, ok := <-evch:
				if !ok {
					return
				}
				select {
				case out <- Event{Type: ev.Type, SessionID: ev.SessionID}:
				default:
				}
			}
		}
	}(srv.Client(), fctx, ms.events)
	return srv.Client(), nil
}

func (b *ManagedBackend) stopSlot(ms *managedSession) {
	if ms.slot == nil {
		return
	}
	if ms.slot.cancel != nil {
		ms.slot.cancel()
	}
	_ = ms.slot.server.Stop(context.Background())
	ms.slot = nil
}

func (b *ManagedBackend) clientFor(ctx context.Context, reviewSessionID string) (*opencode.Client, error) {
	ms := b.managedSession(reviewSessionID)
	ms.mu.Lock()
	defer ms.mu.Unlock()
	return b.ensureServerLocked(ctx, reviewSessionID, ms)
}

// EnsureSession starts/reuses the managed server and creates or resumes the
// OpenCode session id.
func (b *ManagedBackend) EnsureSession(ctx context.Context, reviewSessionID, existingOCSessionID, title string) (string, error) {
	ms := b.managedSession(reviewSessionID)
	ms.mu.Lock()
	defer ms.mu.Unlock()
	client, err := b.ensureServerLocked(ctx, reviewSessionID, ms)
	if err != nil {
		return "", err
	}
	if existingOCSessionID != "" {
		if _, err := client.GetSession(ctx, existingOCSessionID); err == nil {
			return existingOCSessionID, nil
		} else if !opencode.IsNotFound(err) {
			return "", err
		}
		// The server no longer has the session; recreate it idempotently with
		// the same id so the stored session id stays stable.
		s, err := client.CreateSession(ctx, existingOCSessionID, title, opencode.DefaultAgent)
		if err != nil {
			return "", err
		}
		if s.ID != existingOCSessionID {
			_ = b.store.SetOpenCodeSessionID(reviewSessionID, s.ID)
		}
		return s.ID, nil
	}
	sum := sha256.Sum256([]byte(reviewSessionID))
	ocID := "ses_trs" + hex.EncodeToString(sum[:])[:20]
	s, err := client.CreateSession(ctx, ocID, title, opencode.DefaultAgent)
	if err != nil {
		return "", err
	}
	if err := b.store.SetOpenCodeSessionID(reviewSessionID, s.ID); err != nil {
		return "", err
	}
	return s.ID, nil
}

func (b *ManagedBackend) Submit(ctx context.Context, reviewSessionID, ocSessionID, messageID, prompt string) error {
	ms := b.managedSession(reviewSessionID)
	ms.mu.Lock()
	client, err := b.ensureServerLocked(ctx, reviewSessionID, ms)
	if err != nil {
		ms.mu.Unlock()
		return err
	}
	ms.runGen[messageID] = ms.gen
	ms.mu.Unlock()
	return client.Prompt(ctx, ocSessionID, messageID, prompt)
}

func (b *ManagedBackend) Status(ctx context.Context, reviewSessionID, ocSessionID, messageID string) (RunStatus, error) {
	ms := b.managedSession(reviewSessionID)
	ms.mu.Lock()
	client, err := b.ensureServerLocked(ctx, reviewSessionID, ms)
	if err != nil {
		ms.mu.Unlock()
		return RunStatus{}, err
	}
	gen := ms.gen
	submittedGen, hasSubmit := ms.runGen[messageID]
	ms.mu.Unlock()
	st, err := client.RunStatus(ctx, ocSessionID, messageID)
	if err != nil {
		return RunStatus{}, err
	}
	if st.State == opencode.RunRunning {
		if hasSubmit && submittedGen != gen {
			// The server restarted while we were following this run; the
			// in-memory execution is gone and the stored messages never got an
			// idle marker.
			return RunStatus{State: RunMissing, Error: "OpenCode server restarted before the prompt completed"}, nil
		}
		if !hasSubmit {
			// Reconciliation after an application restart: only keep following
			// if OpenCode still reports the session as active.
			if active, err := client.SessionActive(ctx, ocSessionID); err == nil && !active {
				return RunStatus{State: RunMissing, Error: "OpenCode no longer has an active run for this prompt"}, nil
			}
		}
	}
	if st.State == opencode.RunCompleted {
		ms.mu.Lock()
		delete(ms.runGen, messageID)
		ms.mu.Unlock()
	}
	return RunStatus{State: RunState(st.State), FinalText: st.FinalText, Error: st.Error}, nil
}

func toPermissions(in []opencode.PermissionRequest) []PermissionRequest {
	out := make([]PermissionRequest, 0, len(in))
	for _, p := range in {
		out = append(out, PermissionRequest{
			ID:        p.ID,
			SessionID: p.SessionID,
			Action:    p.Action,
			Resources: p.Resources,
			Save:      p.Save,
			Metadata:  p.Metadata,
			Source:    p.Source,
			Message:   p.Message,
		})
	}
	return out
}

func (b *ManagedBackend) Permissions(ctx context.Context, reviewSessionID, ocSessionID string) ([]PermissionRequest, error) {
	client, err := b.clientFor(ctx, reviewSessionID)
	if err != nil {
		return nil, err
	}
	perms, err := client.Permissions(ctx, ocSessionID)
	if err != nil {
		return nil, err
	}
	return toPermissions(perms), nil
}

func (b *ManagedBackend) ReplyPermission(ctx context.Context, reviewSessionID, ocSessionID, requestID string, allow bool) error {
	client, err := b.clientFor(ctx, reviewSessionID)
	if err != nil {
		return err
	}
	decision := "reject"
	if allow {
		decision = "once"
	}
	return client.ReplyPermission(ctx, ocSessionID, requestID, decision)
}

func (b *ManagedBackend) Interrupt(ctx context.Context, reviewSessionID, ocSessionID string) error {
	client, err := b.clientFor(ctx, reviewSessionID)
	if err != nil {
		return err
	}
	return client.Interrupt(ctx, ocSessionID)
}

func toModelOption(m opencode.ModelInfo) ModelOption {
	id := m.ID
	if id == "" {
		id = m.ModelID
	}
	name := m.Name
	if name == "" {
		name = id
	}
	opt := ModelOption{
		ProviderID:   m.ProviderID,
		ModelID:      id,
		Name:         name,
		ContextLimit: m.Limit.Context,
		OutputLimit:  m.Limit.Output,
		Variants:     make([]string, 0, len(m.Variants)),
	}
	for _, v := range m.Variants {
		if v.ID != "" {
			opt.Variants = append(opt.Variants, v.ID)
		}
	}
	return opt
}

func (b *ManagedBackend) Models(ctx context.Context, reviewSessionID string) ([]ModelOption, error) {
	client, err := b.clientFor(ctx, reviewSessionID)
	if err != nil {
		return nil, err
	}
	sess, err := b.store.GetSession(reviewSessionID)
	if err != nil {
		return nil, err
	}
	list, err := client.Models(ctx, sess.PrimaryRoot)
	if err != nil {
		return nil, err
	}
	out := make([]ModelOption, 0, len(list))
	for _, m := range list {
		out = append(out, toModelOption(m))
	}
	return out, nil
}

func (b *ManagedBackend) DefaultModel(ctx context.Context, reviewSessionID string) (*ModelOption, error) {
	client, err := b.clientFor(ctx, reviewSessionID)
	if err != nil {
		return nil, err
	}
	sess, err := b.store.GetSession(reviewSessionID)
	if err != nil {
		return nil, err
	}
	m, err := client.DefaultModel(ctx, sess.PrimaryRoot)
	if err != nil || m == nil {
		return nil, err
	}
	opt := toModelOption(*m)
	return &opt, nil
}

func (b *ManagedBackend) SwitchModel(ctx context.Context, reviewSessionID, ocSessionID string, sel ModelSelection) error {
	client, err := b.clientFor(ctx, reviewSessionID)
	if err != nil {
		return err
	}
	return client.SwitchModel(ctx, ocSessionID, opencode.ModelRef{
		ID:         sel.ModelID,
		ProviderID: sel.ProviderID,
		Variant:    sel.Variant,
	})
}

func (b *ManagedBackend) Compact(ctx context.Context, reviewSessionID, ocSessionID string) error {
	client, err := b.clientFor(ctx, reviewSessionID)
	if err != nil {
		return err
	}
	return client.Compact(ctx, ocSessionID)
}

func (b *ManagedBackend) ContextUsage(ctx context.Context, reviewSessionID, ocSessionID string) (*AgentContextUsage, error) {
	client, err := b.clientFor(ctx, reviewSessionID)
	if err != nil {
		return nil, err
	}
	u, err := client.ContextUsage(ctx, ocSessionID)
	if err != nil {
		return nil, err
	}
	return &AgentContextUsage{
		Available:         true,
		Used:              u.EstimatedTotal,
		Max:               u.Window.Limit,
		CompactionTrigger: u.Window.CompactionTrigger,
		Reserved:          u.Window.Reserve,
		Measured:          u.Window.Measured,
		Compacted:         u.Compacted,
		CompactionCount:   u.CompactionCount,
	}, nil
}

func (b *ManagedBackend) ActiveContextIDs(ctx context.Context, reviewSessionID, ocSessionID string) (map[string]bool, error) {
	client, err := b.clientFor(ctx, reviewSessionID)
	if err != nil {
		return nil, err
	}
	return client.ActiveContextIDs(ctx, ocSessionID)
}

func (b *ManagedBackend) Events(reviewSessionID string) <-chan Event {
	return b.managedSession(reviewSessionID).events
}

// StopServer stops the managed OpenCode server for a review session; the
// stored OpenCode session id is resumed when work starts again.
func (b *ManagedBackend) StopServer(reviewSessionID string) error {
	b.mu.Lock()
	ms, ok := b.sessions[reviewSessionID]
	b.mu.Unlock()
	if !ok {
		return nil
	}
	ms.mu.Lock()
	defer ms.mu.Unlock()
	b.stopSlot(ms)
	return nil
}

// Close stops all managed servers.
func (b *ManagedBackend) Close(ctx context.Context) error {
	b.mu.Lock()
	sessions := make([]*managedSession, 0, len(b.sessions))
	for _, ms := range b.sessions {
		sessions = append(sessions, ms)
	}
	b.mu.Unlock()
	var firstErr error
	for _, ms := range sessions {
		ms.mu.Lock()
		if ms.slot != nil {
			if err := ms.slot.server.Stop(ctx); err != nil && firstErr == nil {
				firstErr = err
			}
			if ms.slot.cancel != nil {
				ms.slot.cancel()
			}
			ms.slot = nil
		}
		ms.mu.Unlock()
	}
	return firstErr
}

var _ AgentBackend = (*ManagedBackend)(nil)
