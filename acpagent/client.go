package acpagent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ChristopherDavenport/agenttool"
	acp "github.com/coder/acp-go-sdk"
)

// client answers the agent's requests on one process's connection.
type client struct {
	agent *Agent
	proc  *process
}

var _ acp.Client = (*client)(nil)

// session is the live session id names on this process, or nil.
func (c *client) session(id acp.SessionId) *session {
	s := c.agent.lookup(id)
	if s == nil || s.proc != c.proc {
		return nil
	}
	return s
}

func (c *client) SessionUpdate(_ context.Context, n acp.SessionNotification) error {
	if s := c.session(n.SessionId); s != nil {
		if t := s.cur.Load(); t != nil {
			t.update(n.Update)
		}
	}
	return nil
}

func (c *client) RequestPermission(ctx context.Context, req acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	var t *turn
	if s := c.session(req.SessionId); s != nil {
		t = s.cur.Load()
	}
	d := c.agent.decide(ctx, t, req)
	if t != nil {
		t.permission(d)
	}
	if d.Option == "" {
		return acp.RequestPermissionResponse{Outcome: acp.RequestPermissionOutcome{Cancelled: &acp.RequestPermissionOutcomeCancelled{}}}, nil
	}
	return acp.RequestPermissionResponse{Outcome: acp.RequestPermissionOutcome{
		Selected: &acp.RequestPermissionOutcomeSelected{OptionId: acp.PermissionOptionId(d.Option)},
	}}, nil
}

// decide answers one permission request under the agent's policy.
func (a *Agent) decide(ctx context.Context, t *turn, req acp.RequestPermissionRequest) PermissionDecision {
	d := PermissionDecision{ToolCallID: string(req.ToolCall.ToolCallId), By: agenttool.ByPolicy}
	if v, ok := req.ToolCall.Title.Value(); ok {
		d.Title = v
	} else if t != nil {
		t.mu.Lock()
		if i, ok := t.tools[req.ToolCall.ToolCallId]; ok {
			d.Title = title(t.t.ToolCalls[i])
		}
		t.mu.Unlock()
	}
	pick := func(kinds ...acp.PermissionOptionKind) {
		for _, k := range kinds {
			for _, o := range req.Options {
				if o.Kind == k {
					d.Option, d.Kind = string(o.OptionId), string(o.Kind)
					return
				}
			}
		}
		d.Option, d.Kind = "", "cancelled"
	}
	reject := func() { pick(acp.PermissionOptionKindRejectOnce, acp.PermissionOptionKindRejectAlways) }

	switch a.spec.permission() {
	case PermissionAllow:
		pick(acp.PermissionOptionKindAllowOnce, acp.PermissionOptionKindAllowAlways)
		return d
	case PermissionDeny:
		reject()
		return d
	}

	var el agenttool.Elicitor
	if t != nil {
		el, _ = agenttool.ElicitorFrom(t.ctx)
		ctx = t.ctx
	}
	if el == nil {
		reject()
		d.By, d.Note = "nobody", "no user to ask; rejected"
		return d
	}
	q := permissionQuestion(a.spec.Name, d.Title, req)
	ans, err := el(ctx, q)
	if err != nil {
		d.Option, d.Kind, d.By = "", "cancelled", "nobody"
		d.Note = "asking failed: " + err.Error()
		return d
	}
	d.By, d.Note = ans.By, ans.Note
	if d.By == "" {
		d.By = agenttool.ByHuman
	}
	switch ans.Action {
	case agenttool.ActionAccept:
		var form struct {
			Option string `json:"option"`
		}
		if err := json.Unmarshal(ans.Content, &form); err == nil {
			for _, o := range req.Options {
				if string(o.OptionId) == form.Option {
					d.Option, d.Kind = string(o.OptionId), string(o.Kind)
					return d
				}
			}
		}
		// An accept without a choice is a plain yes.
		by, note := d.By, d.Note
		pick(acp.PermissionOptionKindAllowOnce, acp.PermissionOptionKindAllowAlways)
		d.By, d.Note = by, note
	case agenttool.ActionDecline:
		by, note := d.By, d.Note
		reject()
		d.By, d.Note = by, note
	default:
		d.Option, d.Kind = "", "cancelled"
	}
	return d
}

const maxShownInput = 2000

// permissionQuestion is the form a permission request is put to the
// user as: one choice among the agent's options.
func permissionQuestion(agent, title string, req acp.RequestPermissionRequest) agenttool.Elicitation {
	var b strings.Builder
	fmt.Fprintf(&b, "ACP agent %q asks permission to: %s", agent, cmpOr(title, string(req.ToolCall.ToolCallId)))
	if locs, ok := req.ToolCall.Locations.Value(); ok {
		for _, l := range locs {
			fmt.Fprintf(&b, "\n  %s", l.Path)
		}
	}
	if raw, ok := req.ToolCall.RawInput.Value(); ok && len(raw) > 0 {
		s := string(raw)
		if len(s) > maxShownInput {
			s = s[:maxShownInput] + "…"
		}
		fmt.Fprintf(&b, "\ninput: %s", s)
	}
	type choice struct {
		Const string `json:"const"`
		Title string `json:"title"`
	}
	choices := make([]choice, 0, len(req.Options))
	for _, o := range req.Options {
		choices = append(choices, choice{Const: string(o.OptionId), Title: o.Name})
	}
	schema, err := json.Marshal(map[string]any{
		"type": "object",
		"properties": map[string]any{
			"option": map[string]any{"type": "string", "title": "Decision", "oneOf": choices},
		},
		"required": []string{"option"},
	})
	if err != nil {
		// Strings and slices of strings always marshal.
		panic(err)
	}
	return agenttool.Elicitation{Message: b.String(), Schema: schema}
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// allowedPath checks that the agent may touch path in session id.
func (c *client) allowedPath(id acp.SessionId, path string) (string, error) {
	if !c.agent.spec.FS {
		return "", acp.NewMethodNotFound("fs")
	}
	s := c.session(id)
	if s == nil {
		return "", fmt.Errorf("%w %q", ErrUnknownSession, id)
	}
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("path must be absolute: %q", path)
	}
	path = filepath.Clean(path)
	if !within(path, append([]string{s.cwd}, c.agent.spec.Roots...)) {
		return "", fmt.Errorf("path %q is outside the session's working directory %q", path, s.cwd)
	}
	return path, nil
}

func (c *client) ReadTextFile(_ context.Context, req acp.ReadTextFileRequest) (acp.ReadTextFileResponse, error) {
	path, err := c.allowedPath(req.SessionId, req.Path)
	if err != nil {
		return acp.ReadTextFileResponse{}, err
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return acp.ReadTextFileResponse{}, err
	}
	content := string(b)
	if req.Line != nil || req.Limit != nil {
		lines := strings.SplitAfter(content, "\n")
		start := 0
		if req.Line != nil && *req.Line > 1 {
			start = int(min(*req.Line-1, int64(len(lines))))
		}
		end := len(lines)
		if req.Limit != nil && *req.Limit >= 0 {
			end = start + int(min(*req.Limit, int64(end-start)))
		}
		content = strings.Join(lines[start:end], "")
	}
	return acp.ReadTextFileResponse{Content: content}, nil
}

func (c *client) WriteTextFile(_ context.Context, req acp.WriteTextFileRequest) (acp.WriteTextFileResponse, error) {
	path, err := c.allowedPath(req.SessionId, req.Path)
	if err != nil {
		return acp.WriteTextFileResponse{}, err
	}
	mode := os.FileMode(0o644)
	if st, err := os.Stat(path); err == nil {
		mode = st.Mode().Perm()
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return acp.WriteTextFileResponse{}, err
	}
	return acp.WriteTextFileResponse{}, os.WriteFile(path, []byte(req.Content), mode)
}

func (c *client) terminal(id acp.SessionId) (*session, error) {
	if !c.agent.spec.Terminal {
		return nil, acp.NewMethodNotFound("terminal")
	}
	s := c.session(id)
	if s == nil {
		return nil, fmt.Errorf("%w %q", ErrUnknownSession, id)
	}
	return s, nil
}

func (c *client) CreateTerminal(_ context.Context, req acp.CreateTerminalRequest) (acp.CreateTerminalResponse, error) {
	s, err := c.terminal(req.SessionId)
	if err != nil {
		return acp.CreateTerminalResponse{}, err
	}
	cwd := s.cwd
	if req.Cwd != nil && *req.Cwd != "" {
		if !filepath.IsAbs(*req.Cwd) || !within(filepath.Clean(*req.Cwd), append([]string{s.cwd}, c.agent.spec.Roots...)) {
			return acp.CreateTerminalResponse{}, fmt.Errorf("terminal cwd %q is outside the session's working directory %q", *req.Cwd, s.cwd)
		}
		cwd = *req.Cwd
	}
	id, err := c.proc.terms.create(string(req.SessionId), req, cwd)
	if err != nil {
		return acp.CreateTerminalResponse{}, err
	}
	return acp.CreateTerminalResponse{TerminalId: id}, nil
}

func (c *client) TerminalOutput(_ context.Context, req acp.TerminalOutputRequest) (acp.TerminalOutputResponse, error) {
	if _, err := c.terminal(req.SessionId); err != nil {
		return acp.TerminalOutputResponse{}, err
	}
	return c.proc.terms.output(string(req.SessionId), req.TerminalId)
}

func (c *client) WaitForTerminalExit(ctx context.Context, req acp.WaitForTerminalExitRequest) (acp.WaitForTerminalExitResponse, error) {
	if _, err := c.terminal(req.SessionId); err != nil {
		return acp.WaitForTerminalExitResponse{}, err
	}
	st, err := c.proc.terms.wait(ctx, string(req.SessionId), req.TerminalId)
	if err != nil {
		return acp.WaitForTerminalExitResponse{}, err
	}
	return acp.WaitForTerminalExitResponse{ExitCode: st.ExitCode, Signal: st.Signal}, nil
}

func (c *client) KillTerminal(_ context.Context, req acp.KillTerminalRequest) (acp.KillTerminalResponse, error) {
	if _, err := c.terminal(req.SessionId); err != nil {
		return acp.KillTerminalResponse{}, err
	}
	return acp.KillTerminalResponse{}, c.proc.terms.kill(string(req.SessionId), req.TerminalId)
}

func (c *client) ReleaseTerminal(_ context.Context, req acp.ReleaseTerminalRequest) (acp.ReleaseTerminalResponse, error) {
	if _, err := c.terminal(req.SessionId); err != nil {
		return acp.ReleaseTerminalResponse{}, err
	}
	return acp.ReleaseTerminalResponse{}, c.proc.terms.release(string(req.SessionId), req.TerminalId)
}

// CreateElicitation is refused: the client does not advertise
// elicitation, so a conforming agent does not ask.
func (c *client) CreateElicitation(context.Context, acp.CreateElicitationRequest) (acp.CreateElicitationResponse, error) {
	return acp.CreateElicitationResponse{}, acp.NewMethodNotFound(acp.ClientMethodElicitationCreate)
}

func (c *client) CompleteElicitation(context.Context, acp.CompleteElicitationNotification) error {
	return nil
}
