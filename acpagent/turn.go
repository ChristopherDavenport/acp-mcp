package acpagent

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	acp "github.com/coder/acp-go-sdk"
)

// TranscriptNS is the record namespace of a [Transcript].
const TranscriptNS = "acp-mcp:turn"

// Transcript is what one prompt turn of an ACP agent produced. It is the
// Details of the prompt tool's result, and a recorder writes it under
// [TranscriptNS].
type Transcript struct {
	Agent      string `json:"agent"`
	SessionID  string `json:"session_id"`
	StopReason string `json:"stop_reason"`
	// Messages are the agent's messages in order; a tool call between
	// two stretches of text separates them, so the last is the answer.
	Messages    []string             `json:"messages,omitempty"`
	ToolCalls   []ToolCall           `json:"tool_calls,omitempty"`
	Permissions []PermissionDecision `json:"permissions,omitempty"`
	Plan        []PlanEntry          `json:"plan,omitempty"`
	// Questions are the agent's own questions to the user
	// (elicitation/create) and how they were answered.
	Questions []QuestionRecord `json:"questions,omitempty"`
	// Images are the images the agent sent in its messages; their data
	// is not recorded.
	Images  []Image   `json:"images,omitempty"`
	Started time.Time `json:"started"`
	Ended   time.Time `json:"ended"`
}

// RecordNS names the namespace a recorder writes a transcript under.
func (Transcript) RecordNS() string { return TranscriptNS }

// Final is the agent's last message, its answer to the prompt.
func (t *Transcript) Final() string {
	for i := len(t.Messages) - 1; i >= 0; i-- {
		if strings.TrimSpace(t.Messages[i]) != "" {
			return t.Messages[i]
		}
	}
	return ""
}

// ToolCall is one tool call the agent reported.
type ToolCall struct {
	ID        string   `json:"id"`
	Title     string   `json:"title"`
	Kind      string   `json:"kind,omitempty"`
	Status    string   `json:"status,omitempty"`
	Locations []string `json:"locations,omitempty"`
}

// PermissionDecision is how one of the agent's permission requests was
// answered.
type PermissionDecision struct {
	ToolCallID string `json:"tool_call_id"`
	Title      string `json:"title,omitempty"`
	// Option is the option id selected; empty when the request was
	// cancelled.
	Option string `json:"option,omitempty"`
	// Kind is the selected option's kind (allow_once, reject_once, ...)
	// or "cancelled".
	Kind string `json:"kind"`
	// By is who decided: "policy", "human", or "agent" as the elicitor
	// named it; "nobody" when there was nobody to ask.
	By   string `json:"by"`
	Note string `json:"note,omitempty"`
}

// QuestionRecord is one question the agent put to the user.
type QuestionRecord struct {
	Message string `json:"message"`
	// Mode is "form" or "url".
	Mode string `json:"mode"`
	// Action is accept, decline or cancel.
	Action string `json:"action"`
	By     string `json:"by"`
	Note   string `json:"note,omitempty"`
}

// Image is an image the agent sent.
type Image struct {
	MimeType string `json:"mime_type"`
	// Data is base64, as the agent sent it.
	Data string `json:"-"`
}

// PlanEntry is one entry of the agent's plan.
type PlanEntry struct {
	Content string `json:"content"`
	Status  string `json:"status"`
}

// Observer receives a turn's progress as it happens. Any func may be
// nil. Status and Text are called from the connection's goroutine, one
// at a time.
type Observer struct {
	// Started is called once the turn's session is known, before the
	// prompt is sent.
	Started func(TurnInfo)
	// Status is a one-line account of a step: a tool call starting or
	// ending, a permission decision, a plan change.
	Status func(line string)
	// Text is a chunk of the agent's message text.
	Text func(chunk string)
}

// TurnInfo says where a turn runs.
type TurnInfo struct {
	Agent     string
	SessionID string
	Cwd       string
	// PID is the agent process's, which leads its process group.
	PID int
}

// turn collects the updates of one prompt turn.
type turn struct {
	// ctx is the calling tool's context. It is kept because the agent's
	// permission requests arrive on the connection's goroutine and must
	// be put to the user through the elicitor on the caller's context.
	ctx context.Context
	obs Observer

	mu      sync.Mutex
	t       Transcript
	cur     strings.Builder
	lastMsg string
	tools   map[acp.ToolCallId]int
}

func newTurn(ctx context.Context, agent string, session acp.SessionId, obs Observer) *turn {
	return &turn{
		ctx:   ctx,
		obs:   obs,
		t:     Transcript{Agent: agent, SessionID: string(session), Started: time.Now()},
		tools: map[acp.ToolCallId]int{},
	}
}

func (t *turn) status(format string, args ...any) {
	if t.obs.Status != nil {
		t.obs.Status(fmt.Sprintf(format, args...))
	}
}

// flush ends the message being collected. Callers hold mu.
func (t *turn) flush() {
	if t.cur.Len() > 0 {
		t.t.Messages = append(t.t.Messages, t.cur.String())
		t.cur.Reset()
	}
}

func (t *turn) update(u acp.SessionUpdate) {
	t.mu.Lock()
	defer t.mu.Unlock()
	switch {
	case u.AgentMessageChunk != nil:
		c := u.AgentMessageChunk
		if c.MessageId != nil && string(*c.MessageId) != t.lastMsg {
			t.flush()
			t.lastMsg = string(*c.MessageId)
		}
		if img := c.Content.Image; img != nil {
			t.t.Images = append(t.t.Images, Image{MimeType: img.MimeType, Data: img.Data})
		}
		s := renderBlock(c.Content)
		t.cur.WriteString(s)
		if t.obs.Text != nil && s != "" {
			t.obs.Text(s)
		}
	case u.ToolCall != nil:
		c := u.ToolCall
		t.flush()
		tc := ToolCall{ID: string(c.ToolCallId), Title: c.Title, Kind: string(c.Kind), Status: string(c.Status)}
		for _, l := range c.Locations {
			tc.Locations = append(tc.Locations, l.Path)
		}
		if i, ok := t.tools[c.ToolCallId]; ok {
			t.t.ToolCalls[i] = tc
		} else {
			t.tools[c.ToolCallId] = len(t.t.ToolCalls)
			t.t.ToolCalls = append(t.t.ToolCalls, tc)
		}
		t.status("→ %s", title(tc))
	case u.ToolCallUpdate != nil:
		c := u.ToolCallUpdate
		i, ok := t.tools[c.ToolCallId]
		if !ok {
			i = len(t.t.ToolCalls)
			t.tools[c.ToolCallId] = i
			t.t.ToolCalls = append(t.t.ToolCalls, ToolCall{ID: string(c.ToolCallId)})
		}
		tc := &t.t.ToolCalls[i]
		if v, ok := c.Title.Value(); ok {
			tc.Title = v
		}
		if v, ok := c.Kind.Value(); ok {
			tc.Kind = string(v)
		}
		if v, ok := c.Locations.Value(); ok {
			tc.Locations = tc.Locations[:0]
			for _, l := range v {
				tc.Locations = append(tc.Locations, l.Path)
			}
		}
		if v, ok := c.Status.Value(); ok && string(v) != tc.Status {
			tc.Status = string(v)
			switch v {
			case acp.ToolCallStatusCompleted:
				t.status("✓ %s", title(*tc))
			case acp.ToolCallStatusFailed:
				t.status("✗ %s", title(*tc))
			}
		}
	case u.Plan != nil:
		t.t.Plan = t.t.Plan[:0]
		done := 0
		for _, e := range u.Plan.Entries {
			t.t.Plan = append(t.t.Plan, PlanEntry{Content: e.Content, Status: string(e.Status)})
			if e.Status == acp.PlanEntryStatusCompleted {
				done++
			}
		}
		t.status("plan: %d/%d done", done, len(u.Plan.Entries))
	}
}

func (t *turn) permission(d PermissionDecision) {
	t.mu.Lock()
	t.t.Permissions = append(t.t.Permissions, d)
	t.mu.Unlock()
	t.status("permission %s: %s (%s)", d.Kind, d.Title, d.By)
}

func (t *turn) question(q QuestionRecord) {
	t.mu.Lock()
	t.t.Questions = append(t.t.Questions, q)
	t.mu.Unlock()
	t.status("question (%s): %s → %s (%s)", q.Mode, firstLine(q.Message), q.Action, q.By)
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	return s
}

// finish ends the turn and returns its transcript.
func (t *turn) finish(stop acp.StopReason) Transcript {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.flush()
	t.t.StopReason = string(stop)
	t.t.Ended = time.Now()
	out := t.t
	out.Messages = append([]string(nil), t.t.Messages...)
	out.ToolCalls = append([]ToolCall(nil), t.t.ToolCalls...)
	out.Permissions = append([]PermissionDecision(nil), t.t.Permissions...)
	out.Plan = append([]PlanEntry(nil), t.t.Plan...)
	out.Questions = append([]QuestionRecord(nil), t.t.Questions...)
	out.Images = append([]Image(nil), t.t.Images...)
	return out
}

func title(tc ToolCall) string {
	if tc.Title != "" {
		return tc.Title
	}
	if tc.Kind != "" {
		return tc.Kind
	}
	return tc.ID
}

// renderBlock is the text a content block reads as.
func renderBlock(c acp.ContentBlock) string {
	switch {
	case c.Text != nil:
		return c.Text.Text
	case c.ResourceLink != nil:
		return fmt.Sprintf("[%s](%s)", c.ResourceLink.Name, c.ResourceLink.Uri)
	case c.Image != nil:
		return "[image]"
	case c.Audio != nil:
		return "[audio]"
	case c.Resource != nil:
		return "[resource]"
	}
	return ""
}
