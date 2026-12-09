package acpagent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/ChristopherDavenport/agenttool"
	"github.com/ChristopherDavenport/openresponses"
)

// PromptArgs are the arguments of an agent's prompt tool.
type PromptArgs struct {
	Prompt      string   `json:"prompt" desc:"The task or question for the agent. A new session knows nothing of this conversation, so say everything it needs: the goal, the files, the constraints, what to report back."`
	SessionID   string   `json:"session_id,omitempty" desc:"Continue the session a previous answer named; leave empty to start a new one."`
	Cwd         string   `json:"cwd,omitempty" desc:"Absolute working directory for a new session; empty uses the agent's default. Ignored when continuing a session."`
	Mode        string   `json:"mode,omitempty" desc:"Session mode to switch to before the prompt, if the agent has modes (for example plan); empty keeps the current one."`
	Attachments []string `json:"attachments,omitempty" desc:"Absolute file paths or URIs to send with the prompt: images go as images and small text files inline when the agent takes them, anything else as a link."`
}

// CloseArgs are the arguments of the close-session tool.
type CloseArgs struct {
	Agent     string `json:"agent" desc:"The agent the session belongs to."`
	SessionID string `json:"session_id" desc:"The session to close."`
}

// Names of the tools that are not one agent's.
const (
	ListToolName  = "acp_agents"
	CloseToolName = "acp_close_session"
)

// Tools returns the tools that drive agents: each agent's prompt tool,
// named after the agent, then [ListToolName] and [CloseToolName].
// Closing the set (agenttool.Set.Close) stops the agents.
func Tools(agents ...*Agent) agenttool.Set {
	set := make(agenttool.Set, 0, len(agents)+2)
	for _, a := range agents {
		set = append(set, PromptTool(a))
	}
	return append(set, ListTool(agents...), CloseSessionTool(agents...))
}

var promptSchema = mustSchema[PromptArgs]()

func mustSchema[T any]() json.RawMessage {
	s, err := agenttool.SchemaFor[T]()
	if err != nil {
		panic(err)
	}
	return s
}

// PromptTool is the tool that sends a prompt to a and answers with its
// reply. Under a harness that takes tasks (agenttool.Tasks on the
// context, as mcpserver gives a client that declared MCP Tasks) the turn
// runs as a task; otherwise it runs in the call, reporting each step as
// progress. Closing the tool stops the agent.
func PromptTool(a *Agent) agenttool.Tool {
	name := a.Name()
	return agenttool.NewFunc(name, promptDescription(a.Spec()), promptSchema,
		func(ctx context.Context, call agenttool.Call) (agenttool.Result, error) {
			var args PromptArgs
			if err := json.Unmarshal(call.Args, &args); err != nil {
				return agenttool.Result{}, fmt.Errorf("arguments: %w", err)
			}
			work := func(ctx context.Context) (agenttool.Result, error) {
				return runPrompt(ctx, a, call, args)
			}
			return agenttool.RunAsTaskFunc(ctx, work, func(t agenttool.Task) agenttool.Result {
				return agenttool.Text(fmt.Sprintf("%s is working on this as task %s; its answer arrives when the task ends.", name, t.ID()))
			})
		},
		agenttool.WithAnnotations(agenttool.Annotations{Title: "ACP agent " + name, OpenWorld: true, Destructive: true}),
		// The prompt and attachments go to the agent's model provider,
		// and what comes back was written by another model reading the
		// workspace.
		agenttool.WithFlow(agenttool.Flow{Reads: []agenttool.Label{agenttool.LabelUntrusted}, Sends: true, Carries: []string{"prompt", "attachments"}}),
		agenttool.WithTaskResumer(func(ctx context.Context, started agenttool.Background) (agenttool.Task, error) {
			return nil, resumeTask(a, started)
		}),
		agenttool.WithCloser(a.Close),
	)
}

// TaskRef is the ref of a prompt run as a task: what a resumed session
// needs to tell the model where to pick up, and to end an agent process
// a killed harness left behind.
type TaskRef struct {
	Agent     string `json:"agent"`
	SessionID string `json:"session_id"`
	Cwd       string `json:"cwd"`
	PID       int    `json:"pid,omitempty"`
	// PIDStart tells the process from a later one with the same pid;
	// empty where the platform cannot say.
	PIDStart string `json:"pid_start,omitempty"`
}

// resumeTask answers a task found open on resuming a session. A turn
// cannot be found again: it ran over the stdio of a process that ended
// with the harness that read it. The process is ended if it is still
// there, and the task is lost, naming the session to continue.
func resumeTask(a *Agent, started agenttool.Background) error {
	var ref TaskRef
	if len(started.Ref) == 0 || json.Unmarshal(started.Ref, &ref) != nil || ref.SessionID == "" {
		return fmt.Errorf("%w: the %s turn ended with the process that ran it", agenttool.ErrTaskLost, a.Name())
	}
	done := "nothing was left running"
	if ref.PID > 0 && ref.PIDStart != "" && !a.owns(ref.PID) && processStart(ref.PID) == ref.PIDStart {
		killGroup(ref.PID)
		done = fmt.Sprintf("its agent process %d was ended", ref.PID)
	}
	return fmt.Errorf("%w: the %s turn in session %s ended with the process that ran it, and %s; call %s with session_id %q to continue that session, if the agent can load it",
		agenttool.ErrTaskLost, a.Name(), ref.SessionID, done, a.Name(), ref.SessionID)
}

func runPrompt(ctx context.Context, a *Agent, call agenttool.Call, args PromptArgs) (agenttool.Result, error) {
	_, inTask := agenttool.TaskIDFrom(ctx)
	out := agenttool.TaskWriter(ctx)
	obs := Observer{
		Started: func(ti TurnInfo) {
			ref, err := json.Marshal(TaskRef{Agent: ti.Agent, SessionID: ti.SessionID, Cwd: ti.Cwd, PID: ti.PID, PIDStart: processStart(ti.PID)})
			if err == nil {
				err = agenttool.SetTaskRef(ctx, ref)
			}
			if err != nil {
				a.logger.Warn("task ref", "err", err)
			}
		},
		Status: func(line string) {
			if inTask {
				agenttool.SetTaskMessage(ctx, line)
				_, _ = io.WriteString(out, "\n"+line+"\n") // task output is best effort
				return
			}
			r := agenttool.Text(line)
			r.Details = agenttool.ProgressInfo{Message: line}
			call.Update(r)
		},
		Text: func(chunk string) {
			_, _ = io.WriteString(out, chunk) // io.Discard outside a task
		},
	}
	tr, err := a.Prompt(ctx, PromptInput{Prompt: args.Prompt, SessionID: args.SessionID, Cwd: args.Cwd, Mode: args.Mode, Attachments: args.Attachments, CallID: call.ID}, obs)
	if err != nil {
		if tr.SessionID != "" {
			err = fmt.Errorf("%s (session %s): %w", a.Name(), tr.SessionID, err)
		}
		return agenttool.Result{Details: &tr}, err
	}
	res := agenttool.Text(Render(&tr))
	if len(tr.Images) > 0 {
		parts := []openresponses.Content{&openresponses.InputText{Text: res.Output.Text}}
		for _, img := range tr.Images {
			parts = append(parts, &openresponses.InputImage{ImageURL: "data:" + img.MimeType + ";base64," + img.Data})
		}
		res = agenttool.Parts(parts...)
	}
	res.Details = &tr
	return res, nil
}

// Render is the text the primary model reads for a finished turn: the
// agent's answer, then a footer naming the session to continue.
func Render(tr *Transcript) string {
	var b strings.Builder
	final := tr.Final()
	if final == "" {
		final = "(the agent ended its turn without a message)"
	}
	b.WriteString(strings.TrimSpace(final))
	b.WriteString("\n\n---\n")
	fmt.Fprintf(&b, "agent: %s · session: %s · stop: %s", tr.Agent, tr.SessionID, tr.StopReason)
	if n := len(tr.ToolCalls); n > 0 {
		failed := 0
		for _, tc := range tr.ToolCalls {
			if tc.Status == "failed" {
				failed++
			}
		}
		fmt.Fprintf(&b, " · %d tool calls", n)
		if failed > 0 {
			fmt.Fprintf(&b, " (%d failed)", failed)
		}
	}
	if len(tr.Images) > 0 {
		fmt.Fprintf(&b, " · %d images", len(tr.Images))
	}
	if len(tr.Questions) > 0 {
		fmt.Fprintf(&b, " · %d questions to the user", len(tr.Questions))
	}
	if len(tr.Permissions) > 0 {
		var allowed, refused []string
		for _, p := range tr.Permissions {
			if strings.HasPrefix(p.Kind, "allow") {
				allowed = append(allowed, p.Title)
			} else {
				refused = append(refused, p.Title)
			}
		}
		fmt.Fprintf(&b, " · permissions: %d allowed, %d refused", len(allowed), len(refused))
		if len(refused) > 0 {
			fmt.Fprintf(&b, "\nrefused: %s", strings.Join(refused, "; "))
		}
	}
	switch tr.StopReason {
	case "end_turn", "":
	case "max_tokens", "max_turn_requests":
		b.WriteString("\nThe turn stopped early (" + tr.StopReason + "); continuing the session lets the agent go on.")
	case "refusal":
		b.WriteString("\nThe agent refused this prompt.")
	}
	fmt.Fprintf(&b, "\nTo follow up, call %s again with session_id %q.", tr.Agent, tr.SessionID)
	return b.String()
}

func promptDescription(s Spec) string {
	var b strings.Builder
	if s.Description != "" {
		b.WriteString(strings.TrimSpace(s.Description))
		b.WriteString("\n\n")
	}
	fmt.Fprintf(&b, "Delegate a task to %q, an independent coding agent with its own tools, driven over the Agent Client Protocol, and get back its final answer. ", s.Name)
	b.WriteString("Leave session_id empty to start a fresh session: the agent sees nothing of this conversation, so brief it completely. ")
	b.WriteString("Pass the session_id from an earlier answer to follow up in that session. Calls on different sessions run in parallel; calls on one session wait their turn.")
	switch s.permission() {
	case PermissionAllow:
		b.WriteString(" Its requests to run tools are allowed.")
	case PermissionDeny:
		b.WriteString(" Its requests to run tools that need permission are refused.")
	default:
		b.WriteString(" Its requests to run tools that need permission are put to the user, and refused when nobody can be asked.")
	}
	return b.String()
}

// ListTool is the tool that lists agents, their processes and sessions.
func ListTool(agents ...*Agent) agenttool.Tool {
	return agenttool.New(ListToolName, "List the ACP agents available as tools, whether each is running, and their open sessions (id, cwd, busy, turns).",
		func(context.Context, agenttool.NoArgs) ([]Status, error) {
			out := make([]Status, 0, len(agents))
			for _, a := range agents {
				out = append(out, a.Status())
			}
			return out, nil
		},
		agenttool.WithAnnotations(agenttool.Annotations{Title: "List ACP agents", ReadOnly: true, Idempotent: true}),
	)
}

// CloseSessionTool is the tool that closes a session on an agent.
func CloseSessionTool(agents ...*Agent) agenttool.Tool {
	names := make([]string, 0, len(agents))
	for _, a := range agents {
		names = append(names, a.Name())
	}
	return agenttool.New(CloseToolName, "Close an ACP agent's session that is no longer needed, freeing what the agent holds for it.",
		func(ctx context.Context, args CloseArgs) (string, error) {
			i := slices.Index(names, args.Agent)
			if i < 0 {
				return "", fmt.Errorf("no agent %q; agents: %s", args.Agent, strings.Join(names, ", "))
			}
			if err := agents[i].CloseSession(ctx, args.SessionID); err != nil {
				return "", err
			}
			return fmt.Sprintf("closed session %s on %s", args.SessionID, args.Agent), nil
		},
		agenttool.WithAnnotations(agenttool.Annotations{Title: "Close ACP session", Destructive: true, Idempotent: true}),
	)
}
