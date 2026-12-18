package opencode

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// DefaultAgent is the id of the review agent configured in the overlay.
const DefaultAgent = "mdreview"

// Reference is a read-only reference repository exposed to the agent.
type Reference struct {
	Alias       string
	Path        string
	Description string
}

// ServerConfig describes the managed OpenCode server for one review session.
type ServerConfig struct {
	Binary               string
	PrimaryRoot          string
	DocumentPath         string
	References           []Reference
	AgentName            string
	StandingInstructions string
}

// AgentConfig is the agent entry in OpenCode's configuration overlay.
type AgentConfig struct {
	Description string           `json:"description"`
	Mode        string           `json:"mode"`
	System      string           `json:"system"`
	Permissions []PermissionRule `json:"permissions"`
}

// PermissionRule is one OpenCode permission rule.
type PermissionRule struct {
	Action   string `json:"action"`
	Resource string `json:"resource"`
	Effect   string `json:"effect"`
}

// ReferenceConfig is one local reference in the config overlay.
type ReferenceConfig struct {
	Path        string `json:"path"`
	Description string `json:"description,omitempty"`
}

// ConfigOverlay is the app-generated OpenCode configuration overlay.
type ConfigOverlay struct {
	Schema       string                     `json:"$schema,omitempty"`
	DefaultAgent string                     `json:"default_agent"`
	References   map[string]ReferenceConfig `json:"references,omitempty"`
	Agents       map[string]AgentConfig     `json:"agents"`
}

// BuildConfigOverlay creates the per-session overlay. Normal provider and
// model configuration remains loaded from the user's OpenCode setup.
func BuildConfigOverlay(cfg ServerConfig) (*ConfigOverlay, error) {
	if cfg.PrimaryRoot == "" || cfg.DocumentPath == "" {
		return nil, errors.New("opencode: primary root and document path are required")
	}
	primary := filepath.Clean(cfg.PrimaryRoot)
	doc := filepath.Clean(cfg.DocumentPath)
	rel, err := filepath.Rel(primary, doc)
	if err != nil {
		return nil, fmt.Errorf("opencode: document relative to primary root: %w", err)
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return nil, errors.New("opencode: document must live under the primary repository root")
	}
	editResource := filepath.ToSlash(rel)
	agentName := cfg.AgentName
	if agentName == "" {
		agentName = DefaultAgent
	}
	overlay := &ConfigOverlay{
		Schema:       "https://opencode.ai/config.json",
		DefaultAgent: agentName,
		Agents:       map[string]AgentConfig{},
	}
	if len(cfg.References) > 0 {
		overlay.References = map[string]ReferenceConfig{}
		for i, r := range cfg.References {
			alias := r.Alias
			if alias == "" {
				alias = fmt.Sprintf("ref%d", i+1)
			}
			overlay.References[alias] = ReferenceConfig{Path: r.Path, Description: r.Description}
		}
	}
	rules := []PermissionRule{
		{Action: "*", Resource: "*", Effect: "deny"},
		{Action: "read", Resource: "*", Effect: "allow"},
		{Action: "glob", Resource: "*", Effect: "allow"},
		{Action: "grep", Resource: "*", Effect: "allow"},
		{Action: "edit", Resource: editResource, Effect: "allow"},
		{Action: "shell", Resource: "*", Effect: "deny"},
		{Action: "bash", Resource: "*", Effect: "deny"},
	}
	// Allow access to the primary repository and reference repositories only.
	// OpenCode asks for external_directory when a tool reaches outside the
	// server's working directory, including reference repositories.
	addExternal := func(dir string) {
		dir = filepath.ToSlash(filepath.Clean(dir))
		if dir == "" || dir == "." {
			return
		}
		pattern := strings.TrimRight(dir, "/") + "/*"
		rules = append(rules,
			PermissionRule{Action: "external_directory", Resource: pattern, Effect: "allow"},
			PermissionRule{Action: "external_directory", Resource: dir, Effect: "allow"},
		)
	}
	addExternal(primary)
	for _, rc := range overlay.References {
		addExternal(rc.Path)
	}
	sys := cfg.StandingInstructions
	if sys == "" {
		sys = DefaultStandingInstructions(cfg.DocumentPath)
	}
	overlay.Agents[agentName] = AgentConfig{
		Description: "Markdown document reviewer",
		Mode:        "primary",
		System:      sys,
		Permissions: rules,
	}
	return overlay, nil
}

// DefaultStandingInstructions is the agent's standing configuration text.
func DefaultStandingInstructions(documentPath string) string {
	return strings.Join([]string{
		"You are reviewing the Markdown document at " + documentPath + ".",
		"You may read the primary repository and all listed reference repositories.",
		"You always reply in this OpenCode session. The application appends your reply to the thread that sent the message.",
		"You may edit only the document named in Document, and only when the comment calls for a change. Preserve the document's Markdown style and change only what the comment requires.",
		"You do not need to repeat the whole document in your answer. The file is available at Document and the session contains earlier exchanges.",
	}, "\n")
}

// MarshalConfigOverlay returns the overlay JSON.
func MarshalConfigOverlay(o *ConfigOverlay) ([]byte, error) { return json.Marshal(o) }

// ManagedServer is one running OpenCode server process with its client.
type ManagedServer struct {
	url        string
	password   string
	client     *Client
	cmd        *exec.Cmd
	cancel     context.CancelFunc
	overlay    []byte
	overlaySum string
	stderrMu   sync.Mutex
	stderrBuf  bytes.Buffer
	done       chan struct{}
	waitErr    error
	stopOnce   sync.Once
	agentName  string
}

// Client returns the HTTP client for this server.
func (s *ManagedServer) Client() *Client { return s.client }

// URL returns the loopback server URL.
func (s *ManagedServer) URL() string { return s.url }

// ConfigHash returns the SHA-256 of the overlay used to start the server.
func (s *ManagedServer) ConfigHash() string { return s.overlaySum }

// Done closes when the server process exits.
func (s *ManagedServer) Done() <-chan struct{} { return s.done }

// Stderr returns captured server stderr (for diagnostics).
func (s *ManagedServer) Stderr() string {
	s.stderrMu.Lock()
	defer s.stderrMu.Unlock()
	return s.stderrBuf.String()
}

func randomPassword() (string, error) {
	var b [24]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func binaryName(cfg ServerConfig) string {
	if cfg.Binary != "" {
		return cfg.Binary
	}
	if b := os.Getenv("MDREVIEW_OPENCODE_BIN"); b != "" {
		return b
	}
	return "opencode"
}

var listenRE = regexp.MustCompile(`server listening on (http://[^\s]+)`)

// StartServer starts an OpenCode server with the session's configuration
// overlay, waits for it to listen and for the review agent to be loaded, and
// starts the event subscription.
func StartServer(ctx context.Context, cfg ServerConfig) (*ManagedServer, error) {
	overlay, err := BuildConfigOverlay(cfg)
	if err != nil {
		return nil, err
	}
	overlayJSON, err := MarshalConfigOverlay(overlay)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(overlayJSON)
	password, err := randomPassword()
	if err != nil {
		return nil, err
	}
	binary := binaryName(cfg)
	cmd := exec.Command(binary, "serve", "--hostname", "127.0.0.1", "--port", "0")
	cmd.Dir = cfg.PrimaryRoot
	env := filteredEnv(os.Environ(), "OPENCODE_PASSWORD", "OPENCODE_SERVER_PASSWORD", "OPENCODE_CONFIG_CONTENT")
	env = append(env,
		"OPENCODE_PASSWORD="+password,
		"OPENCODE_CONFIG_CONTENT="+string(overlayJSON),
	)
	cmd.Env = env
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	s := &ManagedServer{
		password:   password,
		overlay:    overlayJSON,
		overlaySum: hex.EncodeToString(sum[:]),
		done:       make(chan struct{}),
		agentName:  cfg.AgentName,
	}
	if s.agentName == "" {
		s.agentName = DefaultAgent
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start opencode: %w", err)
	}
	s.cmd = cmd
	go func() {
		_, _ = ioCopy(&s.stderrBuf, &s.stderrMu, stderr)
	}()
	go func() {
		err := cmd.Wait()
		s.waitErr = err
		close(s.done)
	}()

	urlCh := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for sc.Scan() {
			line := sc.Text()
			if m := listenRE.FindStringSubmatch(line); len(m) == 2 {
				select {
				case urlCh <- strings.TrimRight(m[1], "\r\n"):
				default:
				}
				break
			}
		}
		// Drain remaining stdout so the child never blocks.
		for sc.Scan() {
		}
	}()

	startTimer := time.NewTimer(25 * time.Second)
	defer startTimer.Stop()
	select {
	case u := <-urlCh:
		s.url = u
	case <-s.done:
		s.kill()
		return nil, fmt.Errorf("opencode exited during startup: %v: %s", s.waitErr, s.Stderr())
	case <-startTimer.C:
		s.kill()
		return nil, fmt.Errorf("timed out waiting for opencode to listen: %s", s.Stderr())
	case <-ctx.Done():
		s.kill()
		return nil, ctx.Err()
	}
	s.client = NewClient(s.url, password)
	evCtx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	s.client.StartEvents(evCtx)

	if err := s.waitAgentReady(ctx, 15*time.Second, expectedRefs(overlay)); err != nil {
		s.Stop(context.Background())
		return nil, err
	}
	return s, nil
}

func expectedRefs(o *ConfigOverlay) []string {
	if o == nil {
		return nil
	}
	out := make([]string, 0, len(o.References))
	for name := range o.References {
		out = append(out, name)
	}
	return out
}

func (s *ManagedServer) waitAgentReady(ctx context.Context, timeout time.Duration, refs []string) error {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		agentOK := false
		ids, err := s.client.AgentIDs(ctx)
		if err == nil {
			for _, id := range ids {
				if id == s.agentName {
					agentOK = true
				}
			}
		}
		refsOK := true
		if agentOK && len(refs) > 0 {
			names, err := s.client.ReferenceNames(ctx)
			if err != nil {
				refsOK = false
			} else {
				have := map[string]bool{}
				for _, n := range names {
					have[n] = true
				}
				for _, want := range refs {
					if !have[want] {
						refsOK = false
					}
				}
			}
		}
		if agentOK && refsOK {
			return nil
		}
		select {
		case <-s.done:
			return fmt.Errorf("opencode exited while loading config: %v: %s", s.waitErr, s.Stderr())
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return fmt.Errorf("timed out waiting for agent %q to load: %s", s.agentName, s.Stderr())
		case <-ticker.C:
		}
	}
}

func filteredEnv(env []string, drop ...string) []string {
	dropSet := map[string]bool{}
	for _, d := range drop {
		dropSet[d] = true
	}
	var out []string
	for _, kv := range env {
		name := kv
		if i := strings.IndexByte(kv, '='); i >= 0 {
			name = kv[:i]
		}
		if dropSet[name] {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func ioCopy(buf *bytes.Buffer, mu *sync.Mutex, r interface{ Read([]byte) (int, error) }) (int64, error) {
	var total int64
	tmp := make([]byte, 4096)
	for {
		n, err := r.Read(tmp)
		if n > 0 {
			mu.Lock()
			if buf.Len() < 256*1024 {
				buf.Write(tmp[:n])
			}
			mu.Unlock()
			total += int64(n)
		}
		if err != nil {
			return total, nil
		}
	}
}

func (s *ManagedServer) kill() {
	if s.cmd != nil && s.cmd.Process != nil {
		_ = s.cmd.Process.Kill()
	}
}

// Stop terminates the managed server and its event subscription.
func (s *ManagedServer) Stop(ctx context.Context) error {
	var err error
	s.stopOnce.Do(func() {
		if s.cancel != nil {
			s.cancel()
		}
		if s.client != nil {
			s.client.StopEvents()
		}
		if s.cmd != nil && s.cmd.Process != nil {
			_ = s.cmd.Process.Signal(os.Interrupt)
		}
		select {
		case <-s.done:
		case <-time.After(3 * time.Second):
			s.kill()
			select {
			case <-s.done:
			case <-ctx.Done():
				err = ctx.Err()
			}
		}
	})
	return err
}
