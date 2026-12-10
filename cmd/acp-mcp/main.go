// Command acp-mcp offers Agent Client Protocol agents (Claude Code,
// Codex, Gemini, another harness) as tools: over MCP to any harness that
// takes MCP servers, or from the command line to one that has only a
// shell.
//
//	acp-mcp [serve] [-config FILE] [-http ADDR]   serve the agents' tools over MCP (stdio by default)
//	acp-mcp run [flags] AGENT PROMPT...           send one prompt and print the answer
//	acp-mcp list [-config FILE]                   list the configured agents
//
// The config is JSON, {"agents": [...]}; see acpagent.Spec. It is read
// from -config, else $ACP_MCP_CONFIG, else $XDG_CONFIG_HOME/acp-mcp/config.json.
package main

import (
	"bufio"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	"github.com/ChristopherDavenport/agenttool/mcpserver"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/acp-mcp/acpagent"
)

const instructions = `Each tool named after an agent delegates a task to an independent coding agent driven over the Agent Client Protocol, and answers with the agent's final message and a session id. Use a fresh session (no session_id) for an independent task and brief it completely; pass session_id to follow up. Independent tasks may run in parallel. acp_agents lists the agents and their sessions; acp_close_session frees a session you are done with.`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "acp-mcp:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	cmd := "serve"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	switch cmd {
	case "serve":
		return serve(ctx, args)
	case "run":
		return runOnce(ctx, args)
	case "list":
		return list(args)
	case "help", "-h", "--help":
		fmt.Println(usage)
		return nil
	case "version":
		fmt.Println(acpagent.Version)
		return nil
	}
	return fmt.Errorf("unknown command %q\n%s", cmd, usage)
}

const usage = `usage:
  acp-mcp [serve] [-config FILE] [-http ADDR] [-token TOKEN] [-v]   serve the agents' tools over MCP
  acp-mcp run [-config FILE] [-session ID] [-cwd DIR] [-mode MODE] [-attach FILE]... [-permission ask|allow|deny] [-json] [-stream] AGENT PROMPT...
  acp-mcp list [-config FILE]`

func configPath(flagValue string) (string, error) {
	if flagValue != "" {
		return flagValue, nil
	}
	if p := os.Getenv("ACP_MCP_CONFIG"); p != "" {
		return p, nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("no -config and no user config dir: %w", err)
	}
	return filepath.Join(dir, "acp-mcp", "config.json"), nil
}

func loadAgents(path string, logger *slog.Logger, opts ...acpagent.Option) ([]*acpagent.Agent, error) {
	p, err := configPath(path)
	if err != nil {
		return nil, err
	}
	cfg, err := acpagent.LoadConfig(p)
	if err != nil {
		return nil, err
	}
	if len(cfg.Agents) == 0 {
		return nil, fmt.Errorf("%s configures no agents", p)
	}
	agents := make([]*acpagent.Agent, 0, len(cfg.Agents))
	for _, s := range cfg.Agents {
		a, err := acpagent.New(s, append([]acpagent.Option{acpagent.WithLogger(logger)}, opts...)...)
		if err != nil {
			return nil, err
		}
		agents = append(agents, a)
	}
	return agents, nil
}

func newLogger(verbose bool) *slog.Logger {
	level := slog.LevelWarn
	if verbose {
		level = slog.LevelDebug
	}
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
}

func serve(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	config := fs.String("config", "", "config file")
	addr := fs.String("http", "", "serve streamable HTTP on this address instead of stdio")
	token := fs.String("token", os.Getenv("ACP_MCP_TOKEN"), "bearer token HTTP clients must send (default $ACP_MCP_TOKEN); required off loopback")
	verbose := fs.Bool("v", false, "log debug output to stderr")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *addr != "" {
		if err := checkListen(*addr, *token); err != nil {
			return err
		}
	}
	logger := newLogger(*verbose)
	activity := &agenttool.LocalEvents{}
	agents, err := loadAgents(*config, logger, acpagent.WithEvents(activity))
	if err != nil {
		return err
	}
	tools := acpagent.Tools(agents...)
	defer func() {
		if err := tools.Close(); err != nil {
			logger.Warn("stopping agents", "err", err)
		}
	}()
	srv, events, err := newServer(ctx, tools, activity, logger)
	if err != nil {
		return err
	}
	defer events.Close()
	if *addr == "" {
		err := srv.Run(ctx, &sdk.StdioTransport{})
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	hs := &http.Server{Addr: *addr, Handler: httpHandler(srv, events, *token), ReadHeaderTimeout: 10 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- hs.ListenAndServe() }()
	logger.Info("serving MCP over HTTP", "addr", *addr)
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return hs.Shutdown(sctx)
	}
}

// checkListen refuses to serve on an address other hosts can reach
// without a token: whoever reaches the port drives the agents, and with
// terminal on runs commands on this host.
func checkListen(addr, token string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("-http %q: %w", addr, err)
	}
	if token != "" || host == "localhost" {
		return nil
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return nil
	}
	return fmt.Errorf("-http %q is reachable from other hosts: set -token or $ACP_MCP_TOKEN, or listen on 127.0.0.1", addr)
}

// httpHandler serves srv and its events over streamable HTTP. Browser
// requests from another origin are refused (the SDK already refuses a
// foreign Host on a loopback address), and with a token every request
// must carry it as a bearer token.
func httpHandler(srv *sdk.Server, events *mcpserver.Events, token string) http.Handler {
	h := events.HTTPHandler(sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return srv },
		&sdk.StreamableHTTPOptions{CrossOriginProtection: http.NewCrossOriginProtection()}))
	if token == "" {
		return h
	}
	want := []byte("Bearer " + token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), want) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="acp-mcp"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// newServer is the MCP server of tools: their calls, MCP Tasks for a
// client that takes them, and the agents' activity as MCP Events.
func newServer(ctx context.Context, tools agenttool.Set, activity *agenttool.LocalEvents, logger *slog.Logger) (*sdk.Server, *mcpserver.Events, error) {
	opts := mcpserver.Options{Instructions: instructions, Logger: logger}
	srv, err := opts.NewServer("acp-mcp", acpagent.Version, tools...)
	if err != nil {
		return nil, nil, err
	}
	if _, err := mcpserver.AddTasks(srv, mcpserver.TasksOptions{}); err != nil {
		return nil, nil, err
	}
	events, err := mcpserver.AddEvents(srv, mcpserver.EventsOptions{})
	if err != nil {
		return nil, nil, err
	}
	if err := serveActivity(ctx, events, activity, logger); err != nil {
		events.Close()
		return nil, nil, err
	}
	return srv, events, nil
}

const activityArgs = `{"type":"object","properties":{` +
	`"agent":{"type":"string","description":"Only this agent's activity; empty for every agent's."},` +
	`"session_id":{"type":"string","description":"Only this session's activity; empty for every session's."}}}`

// serveActivity serves the agents' activity outside their turns as the
// MCP event type acpagent.ActivityEvent, filtered by agent and session.
func serveActivity(ctx context.Context, events *mcpserver.Events, activity *agenttool.LocalEvents, logger *slog.Logger) error {
	et, err := events.Register(mcpserver.EventDef{
		Name:          acpagent.ActivityEvent,
		Description:   "What an ACP agent does while no prompt is waiting on it: a message or tool call from work that went on after its turn, a permission request nobody could be asked, its process exiting with sessions open.",
		InputSchema:   json.RawMessage(activityArgs),
		PayloadSchema: acpagent.ActivitySchema,
		EmitOnly:      true,
		Match: func(_ mcpserver.EventContext, ev mcpserver.Event, args json.RawMessage) bool {
			var want, got struct {
				Agent     string `json:"agent"`
				SessionID string `json:"session_id"`
			}
			if len(args) > 0 && json.Unmarshal(args, &want) != nil {
				return false
			}
			if json.Unmarshal(ev.Data, &got) != nil {
				return false
			}
			return (want.Agent == "" || want.Agent == got.Agent) && (want.SessionID == "" || want.SessionID == got.SessionID)
		},
	})
	if err != nil {
		return err
	}
	go func() {
		if err := activity.Watch(ctx, "", sinkFunc(func(ev agenttool.EventOccurrence) error {
			return et.Emit(mcpserver.Event{ID: ev.ID, Time: ev.Time, Data: ev.Data})
		})); err != nil && ctx.Err() == nil {
			logger.Warn("activity events stopped", "err", err)
		}
	}()
	return nil
}

// sinkFunc is an agenttool.EventSink that hands each event to a func and
// has no use for gaps: the MCP ring reports its own.
type sinkFunc func(agenttool.EventOccurrence) error

func (f sinkFunc) Emit(_ context.Context, ev agenttool.EventOccurrence) error { return f(ev) }
func (f sinkFunc) Gap(context.Context, string) error                          { return nil }

func runOnce(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	config := fs.String("config", "", "config file")
	session := fs.String("session", "", "continue this session (requires an agent that can load sessions, since each run is a new process)")
	cwd := fs.String("cwd", "", "working directory of a new session")
	mode := fs.String("mode", "", "session mode to switch to first")
	perm := fs.String("permission", "", "override the agent's permission policy: ask, allow or deny")
	var attach multiFlag
	fs.Var(&attach, "attach", "file (absolute or relative path) or URI to send with the prompt; repeatable")
	asJSON := fs.Bool("json", false, "print the transcript as JSON")
	stream := fs.Bool("stream", false, "stream the agent's text to stdout as it arrives")
	verbose := fs.Bool("v", false, "log debug output to stderr")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() < 2 {
		return errors.New("run needs AGENT and PROMPT\n" + usage)
	}
	name, prompt := fs.Arg(0), strings.Join(fs.Args()[1:], " ")
	if prompt == "-" {
		b, err := io.ReadAll(os.Stdin)
		if err != nil {
			return fmt.Errorf("read prompt from stdin: %w", err)
		}
		prompt = string(b)
	}
	logger := newLogger(*verbose)
	p, err := configPath(*config)
	if err != nil {
		return err
	}
	cfg, err := acpagent.LoadConfig(p)
	if err != nil {
		return err
	}
	var spec *acpagent.Spec
	for i := range cfg.Agents {
		if cfg.Agents[i].Name == name {
			spec = &cfg.Agents[i]
		}
	}
	if spec == nil {
		return fmt.Errorf("no agent %q in %s", name, p)
	}
	if *perm != "" {
		spec.Permission = acpagent.Permission(*perm)
	}
	a, err := acpagent.New(*spec, acpagent.WithLogger(logger))
	if err != nil {
		return err
	}
	defer a.Close()

	ctx = agenttool.ContextWithElicitor(ctx, ttyElicitor())
	obs := acpagent.Observer{Status: func(line string) { fmt.Fprintln(os.Stderr, line) }}
	if *stream {
		obs.Text = func(chunk string) { fmt.Print(chunk) }
	}
	for i, f := range attach {
		if !strings.Contains(f, "://") && !filepath.IsAbs(f) {
			if attach[i], err = filepath.Abs(f); err != nil {
				return err
			}
		}
	}
	tr, err := a.Prompt(ctx, acpagent.PromptInput{Prompt: prompt, SessionID: *session, Cwd: *cwd, Mode: *mode, Attachments: attach}, obs)
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if jerr := enc.Encode(tr); jerr != nil {
			return jerr
		}
		return err
	}
	if err != nil {
		return err
	}
	if *stream {
		fmt.Println()
		return nil
	}
	fmt.Println(acpagent.Render(&tr))
	return nil
}

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

// ttyElicitor asks questions on the controlling terminal, or is nil when
// there is none, so a run under a harness refuses them.
func ttyElicitor() agenttool.Elicitor {
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return nil
	}
	r := bufio.NewReader(tty)
	var mu sync.Mutex
	return func(ctx context.Context, q agenttool.Elicitation) (agenttool.Answer, error) {
		mu.Lock()
		defer mu.Unlock()
		return askTTY(tty, r, q)
	}
}

type formProp struct {
	Type        string   `json:"type"`
	Title       string   `json:"title"`
	Description string   `json:"description"`
	Enum        []string `json:"enum"`
	OneOf       []struct {
		Const string `json:"const"`
		Title string `json:"title"`
	} `json:"oneOf"`
}

// askTTY puts q on the terminal: a URL to visit, or a form one field at a
// time. An empty answer to a required field declines.
func askTTY(w io.Writer, r *bufio.Reader, q agenttool.Elicitation) (agenttool.Answer, error) {
	human := agenttool.Answer{By: agenttool.ByHuman}
	read := func() (string, bool) {
		line, err := r.ReadString('\n')
		return strings.TrimSpace(line), err == nil
	}
	fmt.Fprintln(w, "\n"+q.Message)
	if q.URL != "" {
		fmt.Fprintf(w, "open %s\nthen press Enter when done (n to decline): ", q.URL)
		line, ok := read()
		if !ok {
			return agenttool.Answer{Action: agenttool.ActionCancel}, nil
		}
		human.Action = agenttool.ActionAccept
		if strings.EqualFold(line, "n") {
			human.Action = agenttool.ActionDecline
		}
		return human, nil
	}
	var form struct {
		Properties map[string]formProp `json:"properties"`
		Required   []string            `json:"required"`
	}
	if err := json.Unmarshal(q.Schema, &form); err != nil {
		return agenttool.Answer{}, err
	}
	names := make([]string, 0, len(form.Properties))
	for n := range form.Properties {
		names = append(names, n)
	}
	sort.Strings(names)
	content := map[string]any{}
	for _, n := range names {
		p := form.Properties[n]
		required := slices.Contains(form.Required, n)
		choices := p.OneOf
		for _, e := range p.Enum {
			choices = append(choices, struct {
				Const string `json:"const"`
				Title string `json:"title"`
			}{e, e})
		}
		label := cmpOr(p.Title, n)
		if p.Description != "" {
			label += " (" + p.Description + ")"
		}
		if len(choices) > 0 {
			fmt.Fprintln(w, label+":")
			for i, c := range choices {
				fmt.Fprintf(w, "  %d) %s\n", i+1, cmpOr(c.Title, c.Const))
			}
			fmt.Fprint(w, "choice (empty to refuse): ")
		} else {
			fmt.Fprintf(w, "%s [%s]: ", label, p.Type)
		}
		line, ok := read()
		if !ok {
			return agenttool.Answer{Action: agenttool.ActionCancel}, nil
		}
		if line == "" {
			if required {
				human.Action = agenttool.ActionDecline
				return human, nil
			}
			continue
		}
		if len(choices) > 0 {
			k, err := strconv.Atoi(line)
			if err != nil || k < 1 || k > len(choices) {
				human.Action = agenttool.ActionDecline
				return human, nil
			}
			content[n] = choices[k-1].Const
			continue
		}
		switch p.Type {
		case "integer":
			v, err := strconv.ParseInt(line, 10, 64)
			if err != nil {
				return agenttool.Answer{Action: agenttool.ActionCancel}, nil
			}
			content[n] = v
		case "number":
			v, err := strconv.ParseFloat(line, 64)
			if err != nil {
				return agenttool.Answer{Action: agenttool.ActionCancel}, nil
			}
			content[n] = v
		case "boolean":
			content[n] = strings.HasPrefix(strings.ToLower(line), "y") || line == "true"
		default:
			content[n] = line
		}
	}
	b, err := json.Marshal(content)
	if err != nil {
		return agenttool.Answer{}, err
	}
	human.Action, human.Content = agenttool.ActionAccept, b
	return human, nil
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func list(args []string) error {
	fs := flag.NewFlagSet("list", flag.ContinueOnError)
	config := fs.String("config", "", "config file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	p, err := configPath(*config)
	if err != nil {
		return err
	}
	cfg, err := acpagent.LoadConfig(p)
	if err != nil {
		return err
	}
	for _, s := range cfg.Agents {
		perm := s.Permission
		if perm == "" {
			perm = acpagent.PermissionAsk
		}
		fmt.Printf("%s\t%s %s\tpermission=%s\t%s\n", s.Name, s.Command, strings.Join(s.Args, " "), perm, s.Description)
	}
	return nil
}
