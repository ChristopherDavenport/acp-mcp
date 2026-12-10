package main

import (
	"bufio"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	"github.com/ChristopherDavenport/agenttool/mcpclient"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/acp-mcp/acpagent"
)

// TestActivityOverMCP polls the activity event type as an MCP client
// does, filtered by agent.
func TestActivityOverMCP(t *testing.T) {
	ctx := t.Context()
	activity := &agenttool.LocalEvents{}
	srv, events, err := newServer(ctx, agenttool.Set{acpagent.ListTool()}, activity, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	defer events.Close()
	st, ct := sdk.NewInMemoryTransports()
	go func() { _ = srv.Run(ctx, st) }()
	remote, err := mcpclient.Connect(ctx, ct, mcpclient.WithEvents())
	if err != nil {
		t.Fatal(err)
	}
	defer remote.Close()

	descs, err := remote.ListEvents(ctx)
	if err != nil || len(descs) != 1 || descs[0].Name != acpagent.ActivityEvent {
		t.Fatalf("ListEvents = %+v, %v", descs, err)
	}
	args := json.RawMessage(`{"agent":"claude_code"}`)
	first, err := remote.PollEvents(ctx, mcpclient.PollParams{Name: acpagent.ActivityEvent, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	for _, act := range []acpagent.Activity{
		{Agent: "codex", SessionID: "x", Kind: acpagent.ActivityMessage, Text: "not for us"},
		{Agent: "claude_code", SessionID: "s1", Kind: acpagent.ActivityMessage, Text: "tests pass"},
	} {
		data, _ := json.Marshal(act)
		if err := activity.Emit(ctx, agenttool.EventOccurrence{ID: act.Agent + act.SessionID, Name: acpagent.ActivityEvent, Time: time.Now(), Data: data}); err != nil {
			t.Fatal(err)
		}
	}
	var got []mcpclient.EventOccurrence
	deadline := time.Now().Add(5 * time.Second)
	for len(got) == 0 && time.Now().Before(deadline) {
		res, err := remote.PollEvents(ctx, mcpclient.PollParams{Name: acpagent.ActivityEvent, Arguments: args, Cursor: first.Cursor})
		if err != nil {
			t.Fatal(err)
		}
		got = res.Events
		time.Sleep(20 * time.Millisecond)
	}
	if len(got) != 1 || !strings.Contains(string(got[0].Data), "tests pass") || got[0].EventID != "claude_codes1" {
		t.Errorf("events = %+v", got)
	}
}

func TestAskTTY(t *testing.T) {
	tests := []struct {
		name  string
		q     agenttool.Elicitation
		input string
		want  agenttool.Action
		body  string
	}{
		{"choice", agenttool.Elicitation{Message: "m", Schema: json.RawMessage(`{"type":"object","properties":{"option":{"type":"string","oneOf":[{"const":"a","title":"Allow"},{"const":"r","title":"Reject"}]}},"required":["option"]}`)},
			"2\n", agenttool.ActionAccept, `{"option":"r"}`},
		{"refuse", agenttool.Elicitation{Message: "m", Schema: json.RawMessage(`{"type":"object","properties":{"option":{"type":"string","oneOf":[{"const":"a","title":"Allow"}]}},"required":["option"]}`)},
			"\n", agenttool.ActionDecline, ""},
		{"fields", agenttool.Elicitation{Message: "m", Schema: json.RawMessage(`{"type":"object","properties":{"host":{"type":"string"},"port":{"type":"integer"},"tls":{"type":"boolean"}},"required":["host"]}`)},
			"example.com\n443\ny\n", agenttool.ActionAccept, `{"host":"example.com","port":443,"tls":true}`},
		{"url", agenttool.Elicitation{Message: "m", URL: "https://example.com"}, "\n", agenttool.ActionAccept, ""},
		{"url no", agenttool.Elicitation{Message: "m", URL: "https://example.com"}, "n\n", agenttool.ActionDecline, ""},
		{"eof", agenttool.Elicitation{Message: "m", URL: "https://example.com"}, "", agenttool.ActionCancel, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out strings.Builder
			ans, err := askTTY(&out, bufio.NewReader(strings.NewReader(tt.input)), tt.q)
			if err != nil {
				t.Fatal(err)
			}
			if ans.Action != tt.want || string(ans.Content) != tt.body {
				t.Errorf("answer = %s %s, want %s %s", ans.Action, ans.Content, tt.want, tt.body)
			}
			if ans.Action == agenttool.ActionAccept {
				if err := tt.q.Check(ans); err != nil {
					t.Errorf("answer does not fit: %v", err)
				}
			}
		})
	}
}

func TestCheckListen(t *testing.T) {
	tests := []struct {
		addr, token string
		ok          bool
	}{
		{"127.0.0.1:8765", "", true},
		{"[::1]:8765", "", true},
		{"localhost:8765", "", true},
		{":8765", "", false},
		{"0.0.0.0:8765", "", false},
		{"192.168.1.5:8765", "", false},
		{"example.com:8765", "", false},
		{"0.0.0.0:8765", "s3cret", true},
		{"no-port", "", false},
	}
	for _, tt := range tests {
		if err := checkListen(tt.addr, tt.token); (err == nil) != tt.ok {
			t.Errorf("checkListen(%q, %q) = %v, want ok %v", tt.addr, tt.token, err, tt.ok)
		}
	}
}

// TestHTTPToken connects over streamable HTTP with and without the token.
func TestHTTPToken(t *testing.T) {
	ctx := t.Context()
	srv, events, err := newServer(ctx, agenttool.Set{acpagent.ListTool()}, &agenttool.LocalEvents{}, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	defer events.Close()
	ts := httptest.NewServer(httpHandler(srv, events, "s3cret"))
	defer ts.Close()

	connect := func(token string) error {
		hc := &http.Client{Transport: bearer{token}}
		remote, err := mcpclient.Connect(ctx, &sdk.StreamableClientTransport{Endpoint: ts.URL, HTTPClient: hc})
		if err == nil {
			remote.Close()
		}
		return err
	}
	if err := connect("s3cret"); err != nil {
		t.Errorf("with the token: %v", err)
	}
	if err := connect("wrong"); err == nil {
		t.Error("with a wrong token: connected")
	}
	if err := connect(""); err == nil {
		t.Error("without a token: connected")
	}
}

type bearer struct{ token string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	if b.token != "" {
		r = r.Clone(r.Context())
		r.Header.Set("Authorization", "Bearer "+b.token)
	}
	return http.DefaultTransport.RoundTrip(r)
}
