package acpagent

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"
)

// fakeEnv makes the test binary act as an ACP agent on stdio.
const fakeEnv = "ACPMCP_FAKE_AGENT"

func TestMain(m *testing.M) {
	if os.Getenv(fakeEnv) == "1" {
		runFakeAgent()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// fakeSpec is a spec that runs the fake agent.
func fakeSpec(t *testing.T) Spec {
	t.Helper()
	return Spec{Name: "fake", Command: os.Args[0], Env: map[string]string{fakeEnv: "1", "GORACE": "atexit_sleep_ms=0"}, Cwd: t.TempDir()}
}

// fakeAgent answers prompts by their first word:
//
//	echo TEXT        replies "you said: TEXT"
//	count            replies "turn N", N counting this session's prompts
//	tool             asks permission and replies with the option chosen
//	read PATH        reads PATH through the client and replies with it
//	write PATH TEXT  writes TEXT to PATH through the client
//	term CMD ARGS    runs CMD in a client terminal and replies with its output
//	slow             waits for session/cancel
//	crash            exits with status 3
//	ask              asks a form question and replies with the answer
//	askurl           asks a URL question and replies with the action
//	bg TEXT          ends the turn, then says TEXT and ends a tool call
//	bgperm           ends the turn, then asks permission
//	img              replies with an image
//	blocks           replies with the kinds of the prompt's blocks
type fakeAgent struct {
	conn *acp.AgentSideConnection

	mu      sync.Mutex
	next    int
	turns   map[acp.SessionId]int
	cancels map[acp.SessionId]chan struct{}
}

func runFakeAgent() {
	a := &fakeAgent{turns: map[acp.SessionId]int{}, cancels: map[acp.SessionId]chan struct{}{}}
	a.conn = acp.NewAgentSideConnection(a, os.Stdout, os.Stdin)
	<-a.conn.Done()
}

func (a *fakeAgent) Initialize(context.Context, acp.InitializeRequest) (acp.InitializeResponse, error) {
	return acp.InitializeResponse{ProtocolVersion: acp.ProtocolVersionNumber, AuthMethods: []acp.AuthMethod{},
		AgentInfo:         &acp.Implementation{Name: "fake", Version: "1"},
		AgentCapabilities: acp.AgentCapabilities{PromptCapabilities: acp.PromptCapabilities{Image: true, EmbeddedContext: true}}}, nil
}

func (a *fakeAgent) Authenticate(context.Context, acp.AuthenticateRequest) (acp.AuthenticateResponse, error) {
	return acp.AuthenticateResponse{}, nil
}

func (a *fakeAgent) Logout(context.Context, acp.LogoutRequest) (acp.LogoutResponse, error) {
	return acp.LogoutResponse{}, nil
}

func (a *fakeAgent) NewSession(context.Context, acp.NewSessionRequest) (acp.NewSessionResponse, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.next++
	return acp.NewSessionResponse{SessionId: acp.SessionId(fmt.Sprintf("s%d", a.next))}, nil
}

func (a *fakeAgent) Cancel(_ context.Context, n acp.CancelNotification) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if c, ok := a.cancels[n.SessionId]; ok {
		close(c)
		delete(a.cancels, n.SessionId)
	}
	return nil
}

func (a *fakeAgent) say(ctx context.Context, s acp.SessionId, text string) {
	_ = a.conn.SessionUpdate(ctx, acp.SessionNotification{SessionId: s, Update: acp.UpdateAgentMessageText(text)})
}

func (a *fakeAgent) Prompt(ctx context.Context, req acp.PromptRequest) (acp.PromptResponse, error) {
	text := ""
	if len(req.Prompt) > 0 && req.Prompt[0].Text != nil {
		text = req.Prompt[0].Text.Text
	}
	word, rest, _ := strings.Cut(text, " ")
	s := req.SessionId
	end := acp.PromptResponse{StopReason: acp.StopReasonEndTurn}
	switch word {
	case "echo":
		a.say(ctx, s, "you ")
		a.say(ctx, s, "said: "+rest)
	case "count":
		a.mu.Lock()
		a.turns[s]++
		n := a.turns[s]
		a.mu.Unlock()
		a.say(ctx, s, fmt.Sprintf("turn %d", n))
	case "tool":
		a.say(ctx, s, "let me run it")
		_ = a.conn.SessionUpdate(ctx, acp.SessionNotification{SessionId: s, Update: acp.StartToolCall("c1", "rm -rf build", acp.WithStartKind(acp.ToolKindExecute))})
		resp, err := a.conn.RequestPermission(ctx, acp.RequestPermissionRequest{
			SessionId: s,
			ToolCall:  acp.ToolCallUpdate{ToolCallId: "c1"},
			Options: []acp.PermissionOption{
				{OptionId: "allow-once", Name: "Allow", Kind: acp.PermissionOptionKindAllowOnce},
				{OptionId: "allow-always", Name: "Always allow", Kind: acp.PermissionOptionKindAllowAlways},
				{OptionId: "reject-once", Name: "Reject", Kind: acp.PermissionOptionKindRejectOnce},
			},
		})
		if err != nil {
			return acp.PromptResponse{}, err
		}
		chosen := "cancelled"
		if resp.Outcome.Selected != nil {
			chosen = string(resp.Outcome.Selected.OptionId)
		}
		status := acp.ToolCallStatusCompleted
		if !strings.HasPrefix(chosen, "allow") {
			status = acp.ToolCallStatusFailed
		}
		_ = a.conn.SessionUpdate(ctx, acp.SessionNotification{SessionId: s, Update: acp.UpdateToolCall("c1", acp.WithUpdateStatus(status))})
		a.say(ctx, s, "permission: "+chosen)
	case "read":
		r, err := a.conn.ReadTextFile(ctx, acp.ReadTextFileRequest{SessionId: s, Path: rest})
		if err != nil {
			a.say(ctx, s, "read error: "+err.Error())
			break
		}
		a.say(ctx, s, "content: "+r.Content)
	case "write":
		path, content, _ := strings.Cut(rest, " ")
		if _, err := a.conn.WriteTextFile(ctx, acp.WriteTextFileRequest{SessionId: s, Path: path, Content: content}); err != nil {
			a.say(ctx, s, "write error: "+err.Error())
			break
		}
		a.say(ctx, s, "wrote")
	case "term":
		f := strings.Fields(rest)
		t, err := a.conn.CreateTerminal(ctx, acp.CreateTerminalRequest{SessionId: s, Command: f[0], Args: f[1:]})
		if err != nil {
			a.say(ctx, s, "terminal error: "+err.Error())
			break
		}
		w, err := a.conn.WaitForTerminalExit(ctx, acp.WaitForTerminalExitRequest{SessionId: s, TerminalId: t.TerminalId})
		if err != nil {
			return acp.PromptResponse{}, err
		}
		o, err := a.conn.TerminalOutput(ctx, acp.TerminalOutputRequest{SessionId: s, TerminalId: t.TerminalId})
		if err != nil {
			return acp.PromptResponse{}, err
		}
		_, _ = a.conn.ReleaseTerminal(ctx, acp.ReleaseTerminalRequest{SessionId: s, TerminalId: t.TerminalId})
		a.say(ctx, s, fmt.Sprintf("exit %d: %s", *w.ExitCode, strings.TrimSpace(o.Output)))
	case "slow":
		c := make(chan struct{})
		a.mu.Lock()
		a.cancels[s] = c
		a.mu.Unlock()
		a.say(ctx, s, "working")
		select {
		case <-c:
			return acp.PromptResponse{StopReason: acp.StopReasonCancelled}, nil
		case <-time.After(time.Minute):
		}
	case "crash":
		os.Exit(3)
	case "ask":
		resp, err := a.conn.CreateElicitation(ctx, acp.CreateElicitationRequest{Form: &acp.CreateElicitationForm{
			Message: "Which host?",
			Session: &acp.ElicitationSessionScope{SessionId: s},
			RequestedSchema: acp.ElicitationSchema{
				Properties: map[string]acp.ElicitationPropertySchema{"host": {String: &acp.ElicitationPropertySchemaString{}}},
				Required:   []string{"host"},
			},
		}})
		if err != nil {
			return acp.PromptResponse{}, err
		}
		switch {
		case resp.Accept != nil && resp.Accept.Content["host"].String != nil:
			a.say(ctx, s, "host: "+string(*resp.Accept.Content["host"].String))
		case resp.Decline != nil:
			a.say(ctx, s, "declined")
		default:
			a.say(ctx, s, "cancelled")
		}
	case "askurl":
		resp, err := a.conn.CreateElicitation(ctx, acp.CreateElicitationRequest{Url: &acp.CreateElicitationUrl{
			Message: "Sign in", Url: "https://example.com/login", ElicitationId: "e1",
			Session: &acp.ElicitationSessionScope{SessionId: s},
		}})
		if err != nil {
			return acp.PromptResponse{}, err
		}
		if resp.Accept != nil {
			a.say(ctx, s, "url accepted")
		} else {
			a.say(ctx, s, "url not accepted")
		}
	case "bg":
		a.say(ctx, s, "started")
		go func() {
			time.Sleep(100 * time.Millisecond)
			bg := context.Background()
			a.say(bg, s, "background ")
			a.say(bg, s, rest)
			_ = a.conn.SessionUpdate(bg, acp.SessionNotification{SessionId: s, Update: acp.StartToolCall("b1", "npm test", acp.WithStartStatus(acp.ToolCallStatusInProgress))})
			_ = a.conn.SessionUpdate(bg, acp.SessionNotification{SessionId: s, Update: acp.UpdateToolCall("b1", acp.WithUpdateStatus(acp.ToolCallStatusCompleted))})
		}()
	case "bgperm":
		a.say(ctx, s, "started")
		go func() {
			time.Sleep(100 * time.Millisecond)
			_, _ = a.conn.RequestPermission(context.Background(), acp.RequestPermissionRequest{
				SessionId: s,
				ToolCall:  acp.ToolCallUpdate{ToolCallId: "p1", Title: acp.PatchSet("git push")},
				Options:   []acp.PermissionOption{{OptionId: "allow", Name: "Allow", Kind: acp.PermissionOptionKindAllowOnce}, {OptionId: "reject", Name: "Reject", Kind: acp.PermissionOptionKindRejectOnce}},
			})
		}()
	case "img":
		a.say(ctx, s, "here it is")
		_ = a.conn.SessionUpdate(ctx, acp.SessionNotification{SessionId: s, Update: acp.UpdateAgentMessage(acp.ImageBlock("aGk=", "image/png"))})
	case "blocks":
		var kinds []string
		for _, b := range req.Prompt[1:] {
			switch {
			case b.Image != nil:
				kinds = append(kinds, "image:"+b.Image.MimeType)
			case b.Resource != nil && b.Resource.Resource.TextResourceContents != nil:
				kinds = append(kinds, "resource:"+b.Resource.Resource.TextResourceContents.Text)
			case b.ResourceLink != nil:
				kinds = append(kinds, "link:"+b.ResourceLink.Uri)
			}
		}
		a.say(ctx, s, strings.Join(kinds, " "))
	default:
		a.say(ctx, s, "unknown")
	}
	return end, nil
}

func (a *fakeAgent) CloseSession(context.Context, acp.CloseSessionRequest) (acp.CloseSessionResponse, error) {
	return acp.CloseSessionResponse{}, nil
}

func (a *fakeAgent) DeleteSession(context.Context, acp.DeleteSessionRequest) (acp.DeleteSessionResponse, error) {
	return acp.DeleteSessionResponse{}, nil
}

func (a *fakeAgent) ListSessions(context.Context, acp.ListSessionsRequest) (acp.ListSessionsResponse, error) {
	return acp.ListSessionsResponse{}, nil
}

func (a *fakeAgent) ResumeSession(context.Context, acp.ResumeSessionRequest) (acp.ResumeSessionResponse, error) {
	return acp.ResumeSessionResponse{}, nil
}

func (a *fakeAgent) SetSessionConfigOption(context.Context, acp.SetSessionConfigOptionRequest) (acp.SetSessionConfigOptionResponse, error) {
	return acp.SetSessionConfigOptionResponse{}, nil
}

func (a *fakeAgent) SetSessionMode(context.Context, acp.SetSessionModeRequest) (acp.SetSessionModeResponse, error) {
	return acp.SetSessionModeResponse{}, nil
}
