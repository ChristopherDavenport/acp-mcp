package acpagent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	acp "github.com/coder/acp-go-sdk"
)

// Version is reported to agents as the client's version.
var Version = "0.1.0"

const (
	// startTimeout bounds starting an agent and initializing it; an
	// agent started through npx may install itself first.
	startTimeout = 3 * time.Minute
	// cancelGrace is how long a cancelled turn waits for the agent to
	// answer its session/cancel before the call gives up on it.
	cancelGrace = 15 * time.Second
	// stopGrace is how long Close waits for a process to exit after its
	// stdin closes, and again after SIGTERM.
	stopGrace  = 3 * time.Second
	stderrKeep = 16 << 10
)

// Errors an [Agent] returns, for errors.Is.
var (
	ErrClosed         = errors.New("agent closed")
	ErrExited         = errors.New("agent process exited")
	ErrUnknownSession = errors.New("unknown session")
	ErrCwd            = errors.New("working directory not allowed")
)

// Agent is one ACP agent. Its process starts on first use and is kept
// for the sessions opened on it; if it exits, the next call starts it
// again, and a session opened on the old process is loaded again when
// the agent supports session/load. The zero value is not usable; use
// [New].
type Agent struct {
	spec   Spec
	logger *slog.Logger
	events agenttool.EventSink
	// epoch and eventSeq make event ids unique across restarts.
	epoch    int64
	eventSeq atomic.Int64

	startMu sync.Mutex // serialises starting the process

	mu       sync.Mutex
	proc     *process
	sessions map[acp.SessionId]*session
	closed   bool
}

// Option configures an [Agent].
type Option func(*Agent)

// WithLogger sets the logger an agent and its connection report to; nil
// is slog.Default.
func WithLogger(l *slog.Logger) Option { return func(a *Agent) { a.logger = l } }

// New returns the agent spec describes, not yet started.
func New(spec Spec, opts ...Option) (*Agent, error) {
	if err := spec.Validate(); err != nil {
		return nil, err
	}
	a := &Agent{spec: spec, sessions: map[acp.SessionId]*session{}, epoch: time.Now().UnixNano()}
	for _, o := range opts {
		o(a)
	}
	if a.logger == nil {
		a.logger = slog.Default()
	}
	a.logger = a.logger.With("agent", spec.Name)
	return a, nil
}

// Spec is the agent's configuration.
func (a *Agent) Spec() Spec { return a.spec }

// Name is the agent's name.
func (a *Agent) Name() string { return a.spec.Name }

type process struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	conn   *acp.ClientSideConnection
	info   acp.InitializeResponse
	stderr *ring
	terms  *terminals
	exited chan struct{}
	err    error // cmd.Wait's, once exited is closed

	// setup is the context of the caller opening or loading a session,
	// whose user answers a question the agent asks meanwhile.
	setup atomic.Pointer[context.Context]
}

func (p *process) alive() bool {
	select {
	case <-p.exited:
		return false
	default:
		return true
	}
}

// dead reports whether p's connection has ended, waiting briefly for the
// process to be reaped so that its exit status is known: a request fails
// when the connection drops, a moment before Wait returns.
func (p *process) dead() bool {
	select {
	case <-p.conn.Done():
	default:
		return false
	}
	select {
	case <-p.exited:
	case <-time.After(stopGrace):
	}
	return true
}

// exitError describes how p ended, with the end of what it printed.
func (p *process) exitError() error {
	msg := ""
	if p.err != nil {
		msg = ": " + p.err.Error()
	}
	if tail := strings.TrimSpace(string(p.stderr.bytes())); tail != "" {
		msg += "\nstderr:\n" + lastLines(tail, 20)
	}
	return fmt.Errorf("%w%s", ErrExited, msg)
}

type session struct {
	id      acp.SessionId
	cwd     string
	proc    *process
	sem     chan struct{} // one prompt at a time
	cur     atomic.Pointer[turn]
	created time.Time
	// loading is set while session/load replays the history, which is
	// not activity.
	loading atomic.Bool
	idle    idle

	// Guarded by Agent.mu.
	turns    int
	lastUsed time.Time

	lastCallID atomic.Pointer[string]
}

// cause is the call whose prompt last ran on s, which caused what the
// agent does after it.
func (s *session) cause() string {
	if id := s.lastCallID.Load(); id != nil {
		return *id
	}
	return ""
}

// ensure returns the running process, starting it if needed.
func (a *Agent) ensure(ctx context.Context) (*process, error) {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return nil, ErrClosed
	}
	if p := a.proc; p != nil && p.alive() {
		a.mu.Unlock()
		return p, nil
	}
	a.mu.Unlock()

	a.startMu.Lock()
	defer a.startMu.Unlock()
	a.mu.Lock()
	if p := a.proc; p != nil && p.alive() {
		a.mu.Unlock()
		return p, nil
	}
	a.mu.Unlock()

	p, err := a.start(ctx)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		go stopProcess(p)
		return nil, ErrClosed
	}
	a.proc = p
	return p, nil
}

func (a *Agent) start(ctx context.Context) (*process, error) {
	ctx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()

	cmd := exec.Command(a.spec.Command, a.spec.Args...)
	cmd.Dir = a.spec.Cwd
	cmd.Env = os.Environ()
	for k, v := range a.spec.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	setProcessGroup(cmd)
	p := &process{cmd: cmd, stderr: newRing(stderrKeep), exited: make(chan struct{})}
	p.terms = newTerminals(a.logger)
	cmd.Stderr = p.stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("start %s: %w", a.spec.Name, err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("start %s: %w", a.spec.Name, err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", a.spec.Name, err)
	}
	p.stdin = stdin
	p.conn = acp.NewClientSideConnection(&client{agent: a, proc: p}, stdin, stdout)
	p.conn.SetLogger(a.logger)
	// Wait only once the connection has read stdout to its end, as
	// exec requires of a StdoutPipe.
	go func() {
		<-p.conn.Done()
		p.err = cmd.Wait()
		p.terms.closeAll()
		close(p.exited)
		a.logger.Debug("agent process exited", "err", p.err)
		a.processExited(p)
	}()

	fail := func(err error) (*process, error) {
		go stopProcess(p)
		select {
		case <-p.exited:
			return nil, fmt.Errorf("initialize %s: %w", a.spec.Name, p.exitError())
		case <-time.After(200 * time.Millisecond):
		}
		return nil, fmt.Errorf("initialize %s: %w", a.spec.Name, err)
	}
	info, err := p.conn.Initialize(ctx, acp.InitializeRequest{
		ProtocolVersion: acp.ProtocolVersionNumber,
		ClientCapabilities: acp.ClientCapabilities{
			Fs:       acp.FileSystemCapabilities{ReadTextFile: a.spec.FS, WriteTextFile: a.spec.FS},
			Terminal: a.spec.Terminal,
			// Questions go to whoever the calling harness asks; with
			// nobody, they are cancelled.
			Elicitation: &acp.ElicitationCapabilities{Form: &acp.ElicitationFormCapabilities{}, Url: &acp.ElicitationUrlCapabilities{}},
		},
		ClientInfo: &acp.Implementation{Name: "acp-mcp", Version: Version},
	})
	if err != nil {
		return fail(err)
	}
	p.info = info
	if a.spec.AuthMethod != "" {
		if _, err := p.conn.Authenticate(ctx, acp.AuthenticateRequest{MethodId: acp.AuthMethodId(a.spec.AuthMethod)}); err != nil {
			return fail(fmt.Errorf("authenticate with %q: %w", a.spec.AuthMethod, err))
		}
	}
	a.logger.Debug("agent started", "pid", cmd.Process.Pid, "protocol", info.ProtocolVersion)
	return p, nil
}

// stopProcess ends p: its stdin closes, then the process group is sent
// SIGTERM and at last SIGKILL.
func stopProcess(p *process) {
	_ = p.stdin.Close() // the process may have exited and closed it already
	select {
	case <-p.exited:
		return
	case <-time.After(stopGrace):
	}
	signalGroup(p.cmd, false)
	select {
	case <-p.exited:
		return
	case <-time.After(stopGrace):
	}
	signalGroup(p.cmd, true)
	<-p.exited
}

// owns reports whether pid is the agent's running process.
func (a *Agent) owns(pid int) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.proc != nil && a.proc.alive() && a.proc.cmd.Process.Pid == pid
}

// Close stops the agent's process; the agent cannot be used after.
func (a *Agent) Close() error {
	a.mu.Lock()
	a.closed = true
	p := a.proc
	a.proc = nil
	a.sessions = map[acp.SessionId]*session{}
	a.mu.Unlock()
	if p != nil {
		stopProcess(p)
	}
	return nil
}

// resolveCwd is the working directory a session is opened in.
func (a *Agent) resolveCwd(cwd string) (string, error) {
	if cwd == "" {
		cwd = a.spec.Cwd
	}
	if cwd == "" {
		wd, err := os.Getwd()
		if err != nil {
			return "", fmt.Errorf("working directory: %w", err)
		}
		cwd = wd
	}
	if !filepath.IsAbs(cwd) {
		return "", fmt.Errorf("%w: %q is not absolute", ErrCwd, cwd)
	}
	cwd = filepath.Clean(cwd)
	if len(a.spec.Roots) > 0 && !within(cwd, a.spec.Roots) {
		return "", fmt.Errorf("%w: %q is outside the agent's roots %v", ErrCwd, cwd, a.spec.Roots)
	}
	st, err := os.Stat(cwd)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrCwd, err)
	}
	if !st.IsDir() {
		return "", fmt.Errorf("%w: %q is not a directory", ErrCwd, cwd)
	}
	return cwd, nil
}

func (a *Agent) mcpServers() []acp.McpServer {
	if a.spec.MCPServers == nil {
		return []acp.McpServer{}
	}
	return a.spec.MCPServers
}

func (a *Agent) register(s *session) {
	a.mu.Lock()
	defer a.mu.Unlock()
	s.lastUsed = time.Now()
	a.sessions[s.id] = s
}

func (a *Agent) lookup(id acp.SessionId) *session {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.sessions[id]
}

// newSession opens a session in cwd.
func (a *Agent) newSession(ctx context.Context, cwd string) (*session, error) {
	cwd, err := a.resolveCwd(cwd)
	if err != nil {
		return nil, err
	}
	p, err := a.ensure(ctx)
	if err != nil {
		return nil, err
	}
	p.setup.Store(&ctx)
	defer p.setup.CompareAndSwap(&ctx, nil)
	resp, err := p.conn.NewSession(ctx, acp.NewSessionRequest{Cwd: cwd, McpServers: a.mcpServers()})
	if err != nil {
		if p.dead() {
			return nil, fmt.Errorf("new session: %w", p.exitError())
		}
		return nil, fmt.Errorf("new session: %w", err)
	}
	s := &session{id: resp.SessionId, cwd: cwd, proc: p, sem: make(chan struct{}, 1), created: time.Now()}
	a.register(s)
	if a.spec.Mode != "" {
		if _, err := p.conn.SetSessionMode(ctx, acp.SetSessionModeRequest{SessionId: s.id, ModeId: acp.SessionModeId(a.spec.Mode)}); err != nil {
			return nil, fmt.Errorf("set mode %q: %w", a.spec.Mode, err)
		}
	}
	return s, nil
}

// existing returns the session named id, loading it again on a new
// process when its own has exited and the agent can load sessions.
func (a *Agent) existing(ctx context.Context, id acp.SessionId, cwd string) (*session, error) {
	s := a.lookup(id)
	if s != nil && s.proc.alive() {
		return s, nil
	}
	if s != nil && cwd == "" {
		cwd = s.cwd
	}
	p, err := a.ensure(ctx)
	if err != nil {
		return nil, err
	}
	if !p.info.AgentCapabilities.LoadSession {
		return nil, fmt.Errorf("%w %q: the agent cannot load sessions; start a new one by leaving session_id empty", ErrUnknownSession, id)
	}
	cwd, err = a.resolveCwd(cwd)
	if err != nil {
		return nil, err
	}
	ns := &session{id: id, cwd: cwd, proc: p, sem: make(chan struct{}, 1), created: time.Now()}
	// Registered before loading, marked loading, so the history the
	// agent replays as updates is dropped.
	ns.loading.Store(true)
	defer ns.loading.Store(false)
	a.register(ns)
	p.setup.Store(&ctx)
	defer p.setup.CompareAndSwap(&ctx, nil)
	if _, err := p.conn.LoadSession(ctx, acp.LoadSessionRequest{SessionId: id, Cwd: cwd, McpServers: a.mcpServers()}); err != nil {
		a.mu.Lock()
		delete(a.sessions, id)
		a.mu.Unlock()
		return nil, fmt.Errorf("%w %q: load: %w", ErrUnknownSession, id, err)
	}
	return ns, nil
}

// PromptInput is one prompt to an agent.
type PromptInput struct {
	// Prompt is the text sent as the user's message.
	Prompt string
	// SessionID continues a session; empty opens a new one.
	SessionID string
	// Cwd is the working directory of a new session; empty is the
	// spec's.
	Cwd string
	// Mode, when set, switches the session to this mode first.
	Mode string
	// Attachments are files (absolute paths) and URIs sent with the
	// prompt; see [Agent.Prompt].
	Attachments []string
	// CallID names the tool call that sent the prompt, the cause of
	// what the agent does after the turn ends.
	CallID string
}

// Prompt sends one prompt and waits for the agent's turn to end. The
// agent's permission requests, under [PermissionAsk], and its questions
// are put to the user through the agenttool.Elicitor on ctx.
//
// An attachment that is an image file goes as an image when the agent
// takes images, a text file as embedded context when it takes that, and
// anything else, or any URI, as a resource link. Cancelling ctx
// cancels the turn (session/cancel) and waits briefly for the agent to
// stop. The transcript is returned with an error too, holding what the
// turn got to.
func (a *Agent) Prompt(ctx context.Context, in PromptInput, obs Observer) (Transcript, error) {
	if strings.TrimSpace(in.Prompt) == "" {
		return Transcript{Agent: a.spec.Name}, errors.New("prompt is empty")
	}
	if a.spec.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(a.spec.Timeout))
		defer cancel()
	}
	var (
		s   *session
		err error
	)
	if in.SessionID == "" {
		s, err = a.newSession(ctx, in.Cwd)
	} else {
		s, err = a.existing(ctx, acp.SessionId(in.SessionID), in.Cwd)
	}
	if err != nil {
		return Transcript{Agent: a.spec.Name, SessionID: in.SessionID}, err
	}
	select {
	case s.sem <- struct{}{}:
	case <-ctx.Done():
		return Transcript{Agent: a.spec.Name, SessionID: string(s.id)}, fmt.Errorf("waiting for session %s, busy with another prompt: %w", s.id, context.Cause(ctx))
	}
	defer func() { <-s.sem }()

	p := s.proc
	blocks, err := a.promptBlocks(p, in)
	if err != nil {
		return Transcript{Agent: a.spec.Name, SessionID: string(s.id)}, err
	}
	if in.Mode != "" {
		if _, err := p.conn.SetSessionMode(ctx, acp.SetSessionModeRequest{SessionId: s.id, ModeId: acp.SessionModeId(in.Mode)}); err != nil {
			return Transcript{Agent: a.spec.Name, SessionID: string(s.id)}, fmt.Errorf("set mode %q: %w", in.Mode, err)
		}
	}

	// What the agent said since the last turn is emitted before this
	// turn takes the session's updates.
	a.flushIdle(s)
	if in.CallID != "" {
		id := in.CallID
		s.lastCallID.Store(&id)
	}
	if obs.Started != nil {
		obs.Started(TurnInfo{Agent: a.spec.Name, SessionID: string(s.id), Cwd: s.cwd, PID: p.cmd.Process.Pid})
	}
	t := newTurn(ctx, a.spec.Name, s.id, obs)
	s.cur.Store(t)
	defer s.cur.Store(nil)
	a.mu.Lock()
	s.turns++
	s.lastUsed = time.Now()
	a.mu.Unlock()

	type result struct {
		resp acp.PromptResponse
		err  error
	}
	done := make(chan result, 1)
	go func() {
		// Detached: cancellation is sent as session/cancel below, so the
		// turn ends with the agent's own answer.
		resp, err := p.conn.Prompt(context.WithoutCancel(ctx), acp.PromptRequest{
			SessionId: s.id,
			Prompt:    blocks,
		})
		done <- result{resp, err}
	}()

	select {
	case r := <-done:
		if r.err != nil {
			if p.dead() {
				return t.finish(""), p.exitError()
			}
			return t.finish(""), fmt.Errorf("prompt: %w", r.err)
		}
		return t.finish(r.resp.StopReason), nil
	case <-p.exited:
		return t.finish(""), p.exitError()
	case <-ctx.Done():
	}

	cause := context.Cause(ctx)
	t.status("cancelling: %v", cause)
	if err := p.conn.Cancel(context.Background(), acp.CancelNotification{SessionId: s.id}); err != nil {
		a.logger.Warn("session/cancel", "session", s.id, "err", err)
	}
	select {
	case r := <-done:
		stop := r.resp.StopReason
		if r.err != nil {
			stop = acp.StopReasonCancelled
		}
		return t.finish(stop), fmt.Errorf("turn cancelled: %w", cause)
	case <-p.exited:
		return t.finish(acp.StopReasonCancelled), fmt.Errorf("turn cancelled: %w", cause)
	case <-time.After(cancelGrace):
		return t.finish(acp.StopReasonCancelled), fmt.Errorf("turn cancelled, agent did not stop within %s: %w", cancelGrace, cause)
	}
}

// CloseSession forgets a session, closing it on the agent when the agent
// supports session/close.
func (a *Agent) CloseSession(ctx context.Context, id string) error {
	a.mu.Lock()
	s := a.sessions[acp.SessionId(id)]
	delete(a.sessions, acp.SessionId(id))
	a.mu.Unlock()
	if s == nil {
		return fmt.Errorf("%w %q", ErrUnknownSession, id)
	}
	if s.proc.alive() && s.proc.info.AgentCapabilities.SessionCapabilities.Close != nil {
		if _, err := s.proc.conn.CloseSession(ctx, acp.CloseSessionRequest{SessionId: s.id}); err != nil {
			return fmt.Errorf("close session %s: %w", id, err)
		}
	}
	return nil
}

// Status is a snapshot of an agent.
type Status struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Running     bool            `json:"running"`
	AgentInfo   string          `json:"agent_info,omitempty"`
	LoadSession bool            `json:"load_session,omitempty"`
	Permission  Permission      `json:"permission"`
	Sessions    []SessionStatus `json:"sessions,omitempty"`
}

// SessionStatus is a snapshot of one session.
type SessionStatus struct {
	ID       string    `json:"id"`
	Cwd      string    `json:"cwd"`
	Busy     bool      `json:"busy"`
	Live     bool      `json:"live"`
	Turns    int       `json:"turns"`
	LastUsed time.Time `json:"last_used"`
}

// Status reports the agent's process and sessions.
func (a *Agent) Status() Status {
	a.mu.Lock()
	defer a.mu.Unlock()
	st := Status{Name: a.spec.Name, Description: a.spec.Description, Permission: a.spec.permission()}
	if p := a.proc; p != nil && p.alive() {
		st.Running = true
		st.LoadSession = p.info.AgentCapabilities.LoadSession
		if i := p.info.AgentInfo; i != nil {
			st.AgentInfo = i.Name + " " + i.Version
		}
	}
	for _, s := range a.sessions {
		st.Sessions = append(st.Sessions, SessionStatus{
			ID: string(s.id), Cwd: s.cwd, Busy: len(s.sem) > 0, Live: s.proc.alive(),
			Turns: s.turns, LastUsed: s.lastUsed,
		})
	}
	sort.Slice(st.Sessions, func(i, j int) bool { return st.Sessions[i].LastUsed.After(st.Sessions[j].LastUsed) })
	return st
}

// within reports whether path is one of dirs or below one.
func within(path string, dirs []string) bool {
	for _, d := range dirs {
		rel, err := filepath.Rel(filepath.Clean(d), path)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func lastLines(s string, n int) string {
	lines := strings.Split(s, "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
