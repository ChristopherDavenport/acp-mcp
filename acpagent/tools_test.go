package acpagent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agenttool"
	"github.com/ChristopherDavenport/agenttool/mcpserver"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestToolDirect(t *testing.T) {
	a := newAgent(t, fakeSpec(t))
	set := Tools(a)
	if err := set.Validate(); err != nil {
		t.Fatal(err)
	}
	tool, ok := set.Lookup("fake")
	if !ok {
		t.Fatal("no fake tool")
	}
	var updates []string
	res, err := tool.Execute(t.Context(), agenttool.Call{ID: "1", Args: json.RawMessage(`{"prompt":"tool"}`),
		OnUpdate: func(r agenttool.Result) { updates = append(updates, r.Output.Text) }})
	if err != nil {
		t.Fatal(err)
	}
	out := res.Output.Text
	if !strings.HasPrefix(out, "permission: reject-once") || !strings.Contains(out, `session_id "s1"`) || !strings.Contains(out, "refused: rm -rf build") {
		t.Errorf("output = %q", out)
	}
	if tr, ok := res.Details.(*Transcript); !ok || tr.SessionID != "s1" {
		t.Errorf("details = %#v", res.Details)
	}
	if rec, err := agenttool.RecordOf(res.Details); err != nil || rec.NS != TranscriptNS {
		t.Errorf("RecordOf = %+v, %v", rec, err)
	}
	if len(updates) == 0 || updates[0] != "→ rm -rf build" {
		t.Errorf("progress = %q", updates)
	}
}

func TestToolAsTask(t *testing.T) {
	a := newAgent(t, fakeSpec(t))
	tool := PromptTool(a)
	tasks := &agenttool.LocalTasks{}
	ctx := agenttool.ContextWithTasks(t.Context(), tasks)
	res, err := tool.Execute(ctx, agenttool.Call{ID: "1", Args: json.RawMessage(`{"prompt":"echo later"}`)})
	if err != nil {
		t.Fatal(err)
	}
	if res.Task == nil || !strings.Contains(res.Output.Text, "as task") {
		t.Fatalf("immediate = %+v", res)
	}
	<-res.Task.Done()
	st, err := res.Task.State(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if st.Result == nil || !strings.HasPrefix(st.Result.Output.Text, "you said: later") {
		t.Errorf("task state = %+v", st)
	}
}

// TestMCP drives the tools through mcpserver as an MCP client would,
// answering the agent's permission request with MCP elicitation.
func TestMCP(t *testing.T) {
	a := newAgent(t, fakeSpec(t))
	srv, err := mcpserver.NewServer("acp-mcp", "test", Tools(a)...)
	if err != nil {
		t.Fatal(err)
	}
	st, ct := sdk.NewInMemoryTransports()
	ctx := t.Context()
	go func() { _ = srv.Run(ctx, st) }()

	var asked string
	client := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "1"}, &sdk.ClientOptions{
		ElicitationHandler: func(_ context.Context, req *sdk.ElicitRequest) (*sdk.ElicitResult, error) {
			asked = req.Params.Message
			return &sdk.ElicitResult{Action: "accept", Content: map[string]any{"option": "allow-once"}}, nil
		},
	})
	cs, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	tools, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tl := range tools.Tools {
		names = append(names, tl.Name)
	}
	if strings.Join(names, ",") != "acp_agents,acp_close_session,fake" && strings.Join(names, ",") != "fake,acp_agents,acp_close_session" {
		t.Errorf("tools = %v", names)
	}

	res, err := cs.CallTool(ctx, &sdk.CallToolParams{Name: "fake", Arguments: map[string]any{"prompt": "tool"}})
	if err != nil {
		t.Fatal(err)
	}
	text := res.Content[0].(*sdk.TextContent).Text
	if res.IsError || !strings.HasPrefix(text, "permission: allow-once") {
		t.Errorf("call = %q (error %v)", text, res.IsError)
	}
	if !strings.Contains(asked, "rm -rf build") {
		t.Errorf("elicitation message = %q", asked)
	}

	res, err = cs.CallTool(ctx, &sdk.CallToolParams{Name: "acp_agents", Arguments: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	if text := res.Content[0].(*sdk.TextContent).Text; !strings.Contains(text, `"running":true`) || !strings.Contains(text, `"id":"s1"`) {
		t.Errorf("acp_agents = %s", text)
	}
}
