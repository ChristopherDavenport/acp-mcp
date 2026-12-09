package acpagent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"unicode/utf8"

	acp "github.com/coder/acp-go-sdk"
)

// defaultOutputLimit is the output a terminal keeps when the agent sets
// no outputByteLimit.
const defaultOutputLimit = 1 << 20

var errUnknownTerminal = errors.New("unknown terminal")

// terminals are the commands an agent runs through the client's
// terminal methods on one process.
type terminals struct {
	logger *slog.Logger
	mu     sync.Mutex
	next   int
	m      map[acp.TerminalId]*term
}

type term struct {
	session string
	cmd     *exec.Cmd
	out     *ring
	done    chan struct{}
	exit    acp.TerminalExitStatus // set before done closes
}

func newTerminals(logger *slog.Logger) *terminals {
	return &terminals{logger: logger, m: map[acp.TerminalId]*term{}}
}

func (ts *terminals) create(session string, req acp.CreateTerminalRequest, cwd string) (acp.TerminalId, error) {
	limit := defaultOutputLimit
	if req.OutputByteLimit != nil && *req.OutputByteLimit >= 0 {
		limit = int(*req.OutputByteLimit)
	}
	cmd := exec.Command(req.Command, req.Args...)
	cmd.Dir = cwd
	cmd.Env = os.Environ()
	for _, e := range req.Env {
		cmd.Env = append(cmd.Env, e.Name+"="+e.Value)
	}
	setProcessGroup(cmd)
	t := &term{session: session, cmd: cmd, out: newRing(limit), done: make(chan struct{})}
	cmd.Stdout = t.out
	cmd.Stderr = t.out
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("terminal: %w", err)
	}
	ts.mu.Lock()
	ts.next++
	id := acp.TerminalId("term-" + strconv.Itoa(ts.next))
	ts.m[id] = t
	ts.mu.Unlock()
	go func() {
		err := cmd.Wait()
		t.exit = exitStatus(cmd, err)
		close(t.done)
	}()
	return id, nil
}

func (ts *terminals) get(session string, id acp.TerminalId) (*term, error) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	t, ok := ts.m[id]
	if !ok || t.session != session {
		return nil, fmt.Errorf("%w %q", errUnknownTerminal, id)
	}
	return t, nil
}

func (ts *terminals) output(session string, id acp.TerminalId) (acp.TerminalOutputResponse, error) {
	t, err := ts.get(session, id)
	if err != nil {
		return acp.TerminalOutputResponse{}, err
	}
	resp := acp.TerminalOutputResponse{Output: string(t.out.bytes()), Truncated: t.out.truncated()}
	select {
	case <-t.done:
		st := t.exit
		resp.ExitStatus = &st
	default:
	}
	return resp, nil
}

func (ts *terminals) wait(ctx context.Context, session string, id acp.TerminalId) (acp.TerminalExitStatus, error) {
	t, err := ts.get(session, id)
	if err != nil {
		return acp.TerminalExitStatus{}, err
	}
	select {
	case <-t.done:
		return t.exit, nil
	case <-ctx.Done():
		return acp.TerminalExitStatus{}, ctx.Err()
	}
}

func (ts *terminals) kill(session string, id acp.TerminalId) error {
	t, err := ts.get(session, id)
	if err != nil {
		return err
	}
	t.stop()
	return nil
}

func (ts *terminals) release(session string, id acp.TerminalId) error {
	t, err := ts.get(session, id)
	if err != nil {
		return err
	}
	ts.mu.Lock()
	delete(ts.m, id)
	ts.mu.Unlock()
	t.stop()
	return nil
}

// closeAll kills every terminal; the process they ran for has ended.
func (ts *terminals) closeAll() {
	ts.mu.Lock()
	all := ts.m
	ts.m = map[acp.TerminalId]*term{}
	ts.mu.Unlock()
	for _, t := range all {
		t.stop()
	}
}

func (t *term) stop() {
	select {
	case <-t.done:
	default:
		signalGroup(t.cmd, true)
	}
}

func exitStatus(cmd *exec.Cmd, err error) acp.TerminalExitStatus {
	var st acp.TerminalExitStatus
	if cmd.ProcessState == nil {
		code := int64(-1)
		st.ExitCode = &code
		return st
	}
	if sig, ok := signalOf(cmd.ProcessState); ok {
		st.Signal = &sig
		return st
	}
	code := int64(cmd.ProcessState.ExitCode())
	st.ExitCode = &code
	_ = err // the exit code says what the error would
	return st
}

// ring keeps the last limit bytes written to it, cut at a character
// boundary.
type ring struct {
	mu    sync.Mutex
	limit int
	buf   []byte
	cut   bool
}

func newRing(limit int) *ring { return &ring{limit: limit} }

func (r *ring) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.buf = append(r.buf, p...)
	if over := len(r.buf) - r.limit; over > 0 {
		r.cut = true
		for over < len(r.buf) && !utf8.RuneStart(r.buf[over]) {
			over++
		}
		r.buf = append(r.buf[:0:0], r.buf[over:]...)
	}
	return len(p), nil
}

func (r *ring) bytes() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]byte(nil), r.buf...)
}

func (r *ring) truncated() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cut
}
