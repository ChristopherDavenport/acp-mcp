package acpagent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
)

func newAgent(t *testing.T, spec Spec) *Agent {
	t.Helper()
	a, err := New(spec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	return a
}

func prompt(t *testing.T, ctx context.Context, a *Agent, in PromptInput) Transcript {
	t.Helper()
	tr, err := a.Prompt(ctx, in, Observer{})
	if err != nil {
		t.Fatalf("Prompt(%q): %v", in.Prompt, err)
	}
	return tr
}

func TestPromptEcho(t *testing.T) {
	a := newAgent(t, fakeSpec(t))
	var statuses, text []string
	tr, err := a.Prompt(t.Context(), PromptInput{Prompt: "echo hi"}, Observer{
		Status: func(s string) { statuses = append(statuses, s) },
		Text:   func(s string) { text = append(text, s) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := tr.Final(); got != "you said: hi" {
		t.Errorf("Final = %q", got)
	}
	if tr.StopReason != "end_turn" || tr.SessionID == "" || tr.Agent != "fake" {
		t.Errorf("transcript = %+v", tr)
	}
	if strings.Join(text, "") != "you said: hi" {
		t.Errorf("streamed text = %q", text)
	}
	if st := a.Status(); !st.Running || st.AgentInfo != "fake 1" || len(st.Sessions) != 1 {
		t.Errorf("Status = %+v", st)
	}
}

func TestSessionsContinueAndSeparate(t *testing.T) {
	a := newAgent(t, fakeSpec(t))
	ctx := t.Context()
	first := prompt(t, ctx, a, PromptInput{Prompt: "count"})
	again := prompt(t, ctx, a, PromptInput{Prompt: "count", SessionID: first.SessionID})
	other := prompt(t, ctx, a, PromptInput{Prompt: "count"})
	if again.Final() != "turn 2" || again.SessionID != first.SessionID {
		t.Errorf("continued session: %q in %s", again.Final(), again.SessionID)
	}
	if other.Final() != "turn 1" || other.SessionID == first.SessionID {
		t.Errorf("new session: %q in %s", other.Final(), other.SessionID)
	}
	if err := a.CloseSession(ctx, first.SessionID); err != nil {
		t.Fatal(err)
	}
	_, err := a.Prompt(ctx, PromptInput{Prompt: "count", SessionID: first.SessionID}, Observer{})
	if !errors.Is(err, ErrUnknownSession) {
		t.Errorf("prompt on closed session: %v, want ErrUnknownSession", err)
	}
}

func elicitor(ans agenttool.Answer, asked *agenttool.Elicitation) agenttool.Elicitor {
	return func(_ context.Context, q agenttool.Elicitation) (agenttool.Answer, error) {
		*asked = q
		return ans, nil
	}
}

func TestPermission(t *testing.T) {
	accept := func(option string) agenttool.Answer {
		b, _ := json.Marshal(map[string]string{"option": option})
		return agenttool.Answer{Action: agenttool.ActionAccept, Content: b}
	}
	tests := []struct {
		name   string
		policy Permission
		answer *agenttool.Answer // nil: no elicitor
		want   string
		by     string
	}{
		{"allow", PermissionAllow, nil, "allow-once", "policy"},
		{"deny", PermissionDeny, nil, "reject-once", "policy"},
		{"ask nobody", PermissionAsk, nil, "reject-once", "nobody"},
		{"ask accept", PermissionAsk, ptr(accept("allow-always")), "allow-always", "human"},
		{"ask accept no choice", PermissionAsk, &agenttool.Answer{Action: agenttool.ActionAccept}, "allow-once", "human"},
		{"ask decline", PermissionAsk, &agenttool.Answer{Action: agenttool.ActionDecline, Note: "too risky"}, "reject-once", "human"},
		{"ask cancel", PermissionAsk, &agenttool.Answer{Action: agenttool.ActionCancel}, "cancelled", "human"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := fakeSpec(t)
			spec.Permission = tt.policy
			a := newAgent(t, spec)
			ctx := t.Context()
			var asked agenttool.Elicitation
			if tt.answer != nil {
				ctx = agenttool.ContextWithElicitor(ctx, elicitor(*tt.answer, &asked))
			}
			tr := prompt(t, ctx, a, PromptInput{Prompt: "tool"})
			if got := tr.Final(); got != "permission: "+tt.want {
				t.Errorf("Final = %q, want permission: %s", got, tt.want)
			}
			if len(tr.Permissions) != 1 || tr.Permissions[0].By != tt.by || tr.Permissions[0].Title != "rm -rf build" {
				t.Errorf("Permissions = %+v", tr.Permissions)
			}
			if len(tr.Messages) != 2 || tr.Messages[0] != "let me run it" {
				t.Errorf("Messages = %q, want two split by the tool call", tr.Messages)
			}
			if tt.answer != nil && !strings.Contains(asked.Message, "rm -rf build") {
				t.Errorf("question = %q", asked.Message)
			}
			if tt.answer != nil {
				if err := asked.Check(*tt.answer); err != nil && tt.answer.Action == agenttool.ActionAccept && tt.answer.Content != nil {
					t.Errorf("answer does not fit the question's schema: %v", err)
				}
			}
		})
	}
}

func ptr[T any](v T) *T { return &v }

func TestFS(t *testing.T) {
	spec := fakeSpec(t)
	spec.FS = true
	a := newAgent(t, spec)
	ctx := t.Context()
	inside := filepath.Join(spec.Cwd, "sub", "note.txt")

	if tr := prompt(t, ctx, a, PromptInput{Prompt: "write " + inside + " hello"}); tr.Final() != "wrote" {
		t.Fatalf("write: %q", tr.Final())
	}
	if b, err := os.ReadFile(inside); err != nil || string(b) != "hello" {
		t.Fatalf("file = %q, %v", b, err)
	}
	if tr := prompt(t, ctx, a, PromptInput{Prompt: "read " + inside}); tr.Final() != "content: hello" {
		t.Errorf("read: %q", tr.Final())
	}
	outside := filepath.Join(t.TempDir(), "x")
	if tr := prompt(t, ctx, a, PromptInput{Prompt: "read " + outside}); !strings.Contains(tr.Final(), "outside the session's working directory") {
		t.Errorf("read outside: %q", tr.Final())
	}

	off := newAgent(t, fakeSpec(t))
	if tr := prompt(t, ctx, off, PromptInput{Prompt: "read " + inside}); !strings.Contains(tr.Final(), "read error") {
		t.Errorf("read with fs off: %q", tr.Final())
	}
}

func TestTerminal(t *testing.T) {
	spec := fakeSpec(t)
	spec.Terminal = true
	a := newAgent(t, spec)
	tr := prompt(t, t.Context(), a, PromptInput{Prompt: "term echo hello"})
	if got := tr.Final(); got != "exit 0: hello" {
		t.Errorf("Final = %q", got)
	}
	// The command runs in the session's cwd.
	tr = prompt(t, t.Context(), a, PromptInput{Prompt: "term pwd", SessionID: tr.SessionID})
	if got := tr.Final(); got != "exit 0: "+spec.Cwd {
		t.Errorf("pwd = %q, want exit 0: %s", got, spec.Cwd)
	}
	tr = prompt(t, t.Context(), a, PromptInput{Prompt: "term sh -c exit", SessionID: tr.SessionID})
	if got := tr.Final(); got != "exit 0: " {
		t.Errorf("sh -c exit = %q", got)
	}
}

func TestCwdRoots(t *testing.T) {
	spec := fakeSpec(t)
	spec.Roots = []string{spec.Cwd}
	a := newAgent(t, spec)
	if _, err := a.Prompt(t.Context(), PromptInput{Prompt: "echo x", Cwd: t.TempDir()}, Observer{}); !errors.Is(err, ErrCwd) {
		t.Errorf("cwd outside roots: %v, want ErrCwd", err)
	}
	sub := filepath.Join(spec.Cwd, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	prompt(t, t.Context(), a, PromptInput{Prompt: "echo x", Cwd: sub})
}

func TestCancel(t *testing.T) {
	a := newAgent(t, fakeSpec(t))
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	start := time.Now()
	tr, err := a.Prompt(ctx, PromptInput{Prompt: "slow"}, Observer{})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want deadline exceeded", err)
	}
	if tr.StopReason != "cancelled" || tr.Final() != "working" {
		t.Errorf("transcript = %+v", tr)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("cancel took %s", d)
	}
	// The session is free again.
	if tr := prompt(t, t.Context(), a, PromptInput{Prompt: "count", SessionID: tr.SessionID}); tr.Final() != "turn 1" {
		t.Errorf("after cancel: %q", tr.Final())
	}
}

func TestCrashRestarts(t *testing.T) {
	a := newAgent(t, fakeSpec(t))
	ctx := t.Context()
	_, err := a.Prompt(ctx, PromptInput{Prompt: "crash"}, Observer{})
	if !errors.Is(err, ErrExited) {
		t.Fatalf("err = %v, want ErrExited", err)
	}
	if tr := prompt(t, ctx, a, PromptInput{Prompt: "echo back"}); tr.Final() != "you said: back" {
		t.Errorf("after restart: %q", tr.Final())
	}
}

func TestStartFailure(t *testing.T) {
	spec := fakeSpec(t)
	spec.Command = "sh"
	spec.Args = []string{"-c", "echo boom >&2; exit 2"}
	a := newAgent(t, spec)
	_, err := a.Prompt(t.Context(), PromptInput{Prompt: "echo x"}, Observer{})
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Errorf("err = %v, want the agent's stderr in it", err)
	}
}

func TestParseConfig(t *testing.T) {
	t.Setenv("ACPMCP_TEST_DIR", "/tmp")
	c, err := ParseConfig([]byte(`{"agents":[{"name":"claude","command":"npx","args":["-y","x"],"cwd":"$ACPMCP_TEST_DIR","timeout":"10m",
		"mcp_servers":[{"name":"fs","command":"mcp-fs","args":[],"env":[]}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	s := c.Agents[0]
	if s.Cwd != "/tmp" || time.Duration(s.Timeout) != 10*time.Minute || len(s.MCPServers) != 1 || s.MCPServers[0].Stdio == nil {
		t.Errorf("spec = %+v", s)
	}
	for _, bad := range []string{
		`{"agents":[{"name":"a b","command":"x"}]}`,
		`{"agents":[{"name":"a"}]}`,
		`{"agents":[{"name":"a","command":"x","permission":"maybe"}]}`,
		`{"agents":[{"name":"a","command":"x"},{"name":"a","command":"y"}]}`,
		`{"agents":[{"name":"a","command":"x","cwd":"rel"}]}`,
		`{"agents":[{"name":"a","command":"x","bogus":1}]}`,
	} {
		if _, err := ParseConfig([]byte(bad)); err == nil {
			t.Errorf("ParseConfig(%s) = nil error", bad)
		}
	}
}
