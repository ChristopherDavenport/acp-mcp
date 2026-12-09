package acpagent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	"github.com/ChristopherDavenport/openresponses"
)

func TestElicitation(t *testing.T) {
	tests := []struct {
		name   string
		prompt string
		answer *agenttool.Answer
		want   string
	}{
		{"form accept", "ask", &agenttool.Answer{Action: agenttool.ActionAccept, Content: json.RawMessage(`{"host":"example.com"}`)}, "host: example.com"},
		{"form decline", "ask", &agenttool.Answer{Action: agenttool.ActionDecline}, "declined"},
		{"form bad answer", "ask", &agenttool.Answer{Action: agenttool.ActionAccept, Content: json.RawMessage(`{"host":3}`)}, "cancelled"},
		{"form nobody", "ask", nil, "cancelled"},
		{"url accept", "askurl", &agenttool.Answer{Action: agenttool.ActionAccept}, "url accepted"},
		{"url nobody", "askurl", nil, "url not accepted"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := newAgent(t, fakeSpec(t))
			ctx := t.Context()
			var asked agenttool.Elicitation
			if tt.answer != nil {
				ctx = agenttool.ContextWithElicitor(ctx, elicitor(*tt.answer, &asked))
			}
			tr := prompt(t, ctx, a, PromptInput{Prompt: tt.prompt})
			if got := tr.Final(); got != tt.want {
				t.Errorf("Final = %q, want %q", got, tt.want)
			}
			if len(tr.Questions) != 1 {
				t.Fatalf("Questions = %+v", tr.Questions)
			}
			if tt.answer != nil && tt.prompt == "askurl" && asked.URL != "https://example.com/login" {
				t.Errorf("asked = %+v", asked)
			}
			if tt.answer != nil && tt.prompt == "ask" && !strings.Contains(string(asked.Schema), `"host"`) {
				t.Errorf("schema = %s", asked.Schema)
			}
		})
	}
}

// collect is an EventSink that keeps what it is given.
type collect struct {
	mu  sync.Mutex
	evs []agenttool.EventOccurrence
}

func (c *collect) Emit(_ context.Context, ev agenttool.EventOccurrence) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.evs = append(c.evs, ev)
	return nil
}

func (c *collect) Gap(context.Context, string) error { return nil }

// wait returns the activities once there are n.
func (c *collect) wait(t *testing.T, n int) ([]Activity, []agenttool.EventOccurrence) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		evs := append([]agenttool.EventOccurrence(nil), c.evs...)
		c.mu.Unlock()
		if len(evs) >= n {
			acts := make([]Activity, len(evs))
			for i, ev := range evs {
				if err := json.Unmarshal(ev.Data, &acts[i]); err != nil {
					t.Fatal(err)
				}
			}
			return acts, evs
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d events", n)
	return nil, nil
}

func TestActivityEvents(t *testing.T) {
	sink := &collect{}
	a, err := New(fakeSpec(t), WithEvents(sink))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	ctx := t.Context()

	tr := prompt(t, ctx, a, PromptInput{Prompt: "bg hello", CallID: "call_9"})
	if tr.Final() != "started" {
		t.Fatalf("Final = %q", tr.Final())
	}
	acts, evs := sink.wait(t, 2)
	if acts[0].Kind != ActivityMessage || acts[0].Text != "background hello" || acts[0].SessionID != tr.SessionID {
		t.Errorf("first = %+v", acts[0])
	}
	if acts[1].Kind != ActivityToolCall || acts[1].Title != "npm test" || acts[1].Status != "completed" {
		t.Errorf("second = %+v", acts[1])
	}
	for _, ev := range evs {
		if ev.Name != ActivityEvent || ev.Cause != "call_9" || ev.ID == "" {
			t.Errorf("event = %+v", ev)
		}
	}
	if evs[0].ID == evs[1].ID {
		t.Error("event ids repeat")
	}

	prompt(t, ctx, a, PromptInput{Prompt: "bgperm", SessionID: tr.SessionID})
	acts, _ = sink.wait(t, 3)
	if acts[2].Kind != ActivityPermissionRefused || acts[2].Title != "git push" {
		t.Errorf("third = %+v", acts[2])
	}

	// A session left open when the process dies hears of it; the one
	// whose turn crashed it hears through its call.
	if _, err := a.Prompt(ctx, PromptInput{Prompt: "crash"}, Observer{}); !errors.Is(err, ErrExited) {
		t.Fatalf("crash: %v", err)
	}
	acts, _ = sink.wait(t, 4)
	if acts[3].Kind != ActivityExited || acts[3].SessionID != tr.SessionID {
		t.Errorf("fourth = %+v", acts[3])
	}
	time.Sleep(100 * time.Millisecond)
	if acts, _ := sink.wait(t, 4); len(acts) != 4 {
		t.Errorf("events = %+v", acts)
	}
}

func TestAttachments(t *testing.T) {
	a := newAgent(t, fakeSpec(t))
	dir := t.TempDir()
	png := filepath.Join(dir, "a.png")
	txt := filepath.Join(dir, "b.txt")
	bin := filepath.Join(dir, "c.bin")
	for p, b := range map[string][]byte{png: {0x89, 'P', 'N', 'G'}, txt: []byte("notes"), bin: {0xff, 0xfe, 0x00}} {
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	tr := prompt(t, t.Context(), a, PromptInput{Prompt: "blocks", Attachments: []string{png, txt, bin, "https://example.com/spec.md"}})
	want := "image:image/png resource:notes link:file://" + bin + " link:https://example.com/spec.md"
	if got := tr.Final(); got != want {
		t.Errorf("blocks = %q\nwant      %q", got, want)
	}
	if _, err := a.Prompt(t.Context(), PromptInput{Prompt: "blocks", Attachments: []string{"relative.txt"}}, Observer{}); err == nil {
		t.Error("relative attachment accepted")
	}
}

func TestImageOutput(t *testing.T) {
	a := newAgent(t, fakeSpec(t))
	res, err := PromptTool(a).Execute(t.Context(), agenttool.Call{ID: "1", Args: json.RawMessage(`{"prompt":"img"}`)})
	if err != nil {
		t.Fatal(err)
	}
	parts := res.Output.Parts
	if len(parts) != 2 {
		t.Fatalf("parts = %#v", res.Output)
	}
	if txt, ok := parts[0].(*openresponses.InputText); !ok || !strings.HasPrefix(txt.Text, "here it is") || !strings.Contains(txt.Text, "1 images") {
		t.Errorf("text part = %#v", parts[0])
	}
	if img, ok := parts[1].(*openresponses.InputImage); !ok || img.ImageURL != "data:image/png;base64,aGk=" {
		t.Errorf("image part = %#v", parts[1])
	}
}

// TestTaskQuestion runs a prompt as a task whose questions go through
// the task, as mcpserver serves it: the permission request turns the
// task input required until it is answered.
func TestTaskQuestion(t *testing.T) {
	a := newAgent(t, fakeSpec(t))
	tasks := &agenttool.LocalTasks{AskThroughTask: true}
	ctx := agenttool.ContextWithTasks(t.Context(), tasks)
	res, err := PromptTool(a).Execute(ctx, agenttool.Call{ID: "1", Args: json.RawMessage(`{"prompt":"tool"}`)})
	if err != nil || res.Task == nil {
		t.Fatalf("Execute = %+v, %v", res, err)
	}
	var st agenttool.TaskState
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if st, err = res.Task.State(t.Context()); err != nil {
			t.Fatal(err)
		}
		if st.Status == agenttool.TaskInputRequired {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if st.Status != agenttool.TaskInputRequired || len(st.Questions) != 1 {
		t.Fatalf("state = %+v", st)
	}
	for key, q := range st.Questions {
		if !strings.Contains(q.Message, "rm -rf build") {
			t.Errorf("question = %q", q.Message)
		}
		ans := agenttool.Answer{Action: agenttool.ActionAccept, Content: json.RawMessage(`{"option":"allow-once"}`)}
		if err := res.Task.(agenttool.TaskAnswerer).Answer(t.Context(), key, ans); err != nil {
			t.Fatal(err)
		}
	}
	<-res.Task.Done()
	if st, _ = res.Task.State(t.Context()); st.Result == nil || !strings.HasPrefix(st.Result.Output.Text, "permission: allow-once") {
		t.Errorf("end = %+v", st)
	}
}

func TestTaskRefAndResume(t *testing.T) {
	a := newAgent(t, fakeSpec(t))
	var (
		mu      sync.Mutex
		started []agenttool.Background
	)
	rec := func(_ context.Context, r *agenttool.Record) error {
		var b agenttool.Background
		if r.NS == agenttool.BackgroundNS && json.Unmarshal(r.Data, &b) == nil && b.Phase == agenttool.BackgroundStarted {
			mu.Lock()
			started = append(started, b)
			mu.Unlock()
		}
		return nil
	}
	ctx := agenttool.ContextWithRecorder(agenttool.ContextWithTasks(t.Context(), &agenttool.LocalTasks{}), rec)
	res, err := PromptTool(a).Execute(ctx, agenttool.Call{ID: "1", Args: json.RawMessage(`{"prompt":"echo x"}`)})
	if err != nil || res.Task == nil {
		t.Fatalf("Execute = %+v, %v", res, err)
	}
	<-res.Task.Done()
	mu.Lock()
	last := started[len(started)-1]
	mu.Unlock()
	var ref TaskRef
	if err := json.Unmarshal(last.Ref, &ref); err != nil || ref.SessionID != "s1" || ref.Agent != "fake" || ref.PID == 0 {
		t.Fatalf("ref = %s (%v)", last.Ref, err)
	}

	// The agent's own live process is never ended from a ref.
	_, err = agenttool.ResumeTaskOf(t.Context(), PromptTool(a), last)
	if !errors.Is(err, agenttool.ErrTaskLost) || !strings.Contains(err.Error(), `session_id "s1"`) {
		t.Errorf("resume = %v", err)
	}
	if !a.Status().Running {
		t.Error("resume ended the live agent")
	}
}

func TestResumeReapsLeftover(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs /proc")
	}
	left := exec.Command("sleep", "30")
	setProcessGroup(left)
	if err := left.Start(); err != nil {
		t.Fatal(err)
	}
	waited := make(chan error, 1)
	go func() { waited <- left.Wait() }()
	t.Cleanup(func() { signalGroup(left, true) })
	ref, _ := json.Marshal(TaskRef{Agent: "fake", SessionID: "s7", PID: left.Process.Pid, PIDStart: processStart(left.Process.Pid)})
	err := resumeTask(newAgent(t, fakeSpec(t)), agenttool.Background{Ref: ref})
	if !errors.Is(err, agenttool.ErrTaskLost) || !strings.Contains(err.Error(), "was ended") {
		t.Errorf("resume = %v", err)
	}
	select {
	case <-waited:
	case <-time.After(5 * time.Second):
		t.Error("leftover process still running")
	}

	// A ref whose start time does not match names another process.
	ref, _ = json.Marshal(TaskRef{Agent: "fake", SessionID: "s7", PID: os.Getpid(), PIDStart: "other"})
	if err := resumeTask(newAgent(t, fakeSpec(t)), agenttool.Background{Ref: ref}); strings.Contains(err.Error(), "was ended") {
		t.Errorf("resume = %v", err)
	}
}
