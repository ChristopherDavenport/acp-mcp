package acpagent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	acp "github.com/coder/acp-go-sdk"
)

// ActivityEvent is the name of the events an [Agent] emits for what its
// agent does while no prompt turn is waiting on it: a message or a tool
// call that ends after the turn did (an agent's background work), a
// permission request nobody could be asked, the process exiting with
// sessions open. A turn's own updates are its call's, never events.
const ActivityEvent = "acp_session_activity"

// Kinds of [Activity].
const (
	ActivityMessage           = "message"
	ActivityToolCall          = "tool_call"
	ActivityPermissionRefused = "permission_refused"
	ActivityExited            = "exited"
)

// Activity is the payload of an [ActivityEvent].
type Activity struct {
	Agent     string `json:"agent"`
	SessionID string `json:"session_id,omitempty"`
	Kind      string `json:"kind"`
	Text      string `json:"text,omitempty"`
	Title     string `json:"title,omitempty"`
	Status    string `json:"status,omitempty"`
}

// ActivitySchema is the JSON Schema of [Activity].
var ActivitySchema = mustSchema[Activity]()

// WithEvents has the agent emit [ActivityEvent]s to sink. The sink must
// not block; agenttool.LocalEvents, which a harness then watches as an
// agenttool.EventSource, does not. Without it activity outside a turn
// is dropped.
func WithEvents(sink agenttool.EventSink) Option { return func(a *Agent) { a.events = sink } }

// idleQuiet is how long a session's text outside a turn waits for more
// before it is emitted as one message.
const idleQuiet = 1500 * time.Millisecond

// idle gathers one session's activity outside a turn.
type idle struct {
	mu    sync.Mutex
	text  strings.Builder
	timer *time.Timer
	tools map[acp.ToolCallId]string // titles of calls seen outside a turn
}

func (a *Agent) emit(act Activity, cause string) {
	if a.events == nil {
		return
	}
	data, err := json.Marshal(act)
	if err != nil {
		a.logger.Warn("activity event", "err", err)
		return
	}
	n := a.eventSeq.Add(1)
	ev := agenttool.EventOccurrence{
		ID:    fmt.Sprintf("%s/%s/%d/%d", a.spec.Name, act.SessionID, a.epoch, n),
		Name:  ActivityEvent,
		Time:  time.Now().UTC(),
		Data:  data,
		Cause: cause,
	}
	if err := a.events.Emit(context.Background(), ev); err != nil {
		a.logger.Warn("activity event", "err", err)
	}
}

// idleUpdate takes an update for session s that arrived with no turn.
func (a *Agent) idleUpdate(s *session, u acp.SessionUpdate) {
	if a.events == nil || s.loading.Load() {
		return
	}
	var ended *Activity
	in := &s.idle
	in.mu.Lock()
	switch {
	case u.AgentMessageChunk != nil:
		in.text.WriteString(renderBlock(u.AgentMessageChunk.Content))
		if in.timer == nil {
			in.timer = time.AfterFunc(idleQuiet, func() { a.flushIdle(s) })
		} else {
			in.timer.Reset(idleQuiet)
		}
	case u.ToolCall != nil:
		c := u.ToolCall
		if c.Status == acp.ToolCallStatusCompleted || c.Status == acp.ToolCallStatusFailed {
			ended = &Activity{Title: c.Title, Status: string(c.Status)}
			break
		}
		if in.tools == nil {
			in.tools = map[acp.ToolCallId]string{}
		}
		in.tools[c.ToolCallId] = c.Title
	case u.ToolCallUpdate != nil:
		c := u.ToolCallUpdate
		title := in.tools[c.ToolCallId]
		if v, ok := c.Title.Value(); ok {
			title = v
		}
		if st, ok := c.Status.Value(); ok && (st == acp.ToolCallStatusCompleted || st == acp.ToolCallStatusFailed) {
			delete(in.tools, c.ToolCallId)
			ended = &Activity{Title: cmpOr(title, string(c.ToolCallId)), Status: string(st)}
		}
	}
	in.mu.Unlock()
	if ended != nil {
		// What the agent said before the call ended comes first.
		a.flushIdle(s)
		ended.Agent, ended.SessionID, ended.Kind = a.spec.Name, string(s.id), ActivityToolCall
		a.emit(*ended, s.cause())
	}
}

// flushIdle emits the text gathered for s, if any.
func (a *Agent) flushIdle(s *session) {
	in := &s.idle
	in.mu.Lock()
	text := in.text.String()
	in.text.Reset()
	if in.timer != nil {
		in.timer.Stop()
		in.timer = nil
	}
	in.mu.Unlock()
	if strings.TrimSpace(text) != "" {
		a.emit(Activity{Agent: a.spec.Name, SessionID: string(s.id), Kind: ActivityMessage, Text: text}, s.cause())
	}
}

// processExited emits an [ActivityExited] for each session the process
// leaves behind with no turn in flight, whose call reports the exit
// itself, unless the agent was closed.
func (a *Agent) processExited(p *process) {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return
	}
	var left []*session
	for _, s := range a.sessions {
		if s.proc == p && s.cur.Load() == nil {
			left = append(left, s)
		}
	}
	a.mu.Unlock()
	for _, s := range left {
		a.flushIdle(s)
		a.emit(Activity{Agent: a.spec.Name, SessionID: string(s.id), Kind: ActivityExited, Text: p.exitError().Error()}, s.cause())
	}
}
