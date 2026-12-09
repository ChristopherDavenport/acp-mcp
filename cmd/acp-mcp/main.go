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
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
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
  acp-mcp [serve] [-config FILE] [-http ADDR] [-v]   serve the agents' tools over MCP
  acp-mcp run [-config FILE] [-session ID] [-cwd DIR] [-mode MODE] [-permission ask|allow|deny] [-json] [-stream] AGENT PROMPT...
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

func loadAgents(path string, logger *slog.Logger) ([]*acpagent.Agent, error) {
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
		a, err := acpagent.New(s, acpagent.WithLogger(logger))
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
	verbose := fs.Bool("v", false, "log debug output to stderr")
	if err := fs.Parse(args); err != nil {
		return err
	}
	logger := newLogger(*verbose)
	agents, err := loadAgents(*config, logger)
	if err != nil {
		return err
	}
	tools := acpagent.Tools(agents...)
	defer func() {
		if err := tools.Close(); err != nil {
			logger.Warn("stopping agents", "err", err)
		}
	}()
	opts := mcpserver.Options{Instructions: instructions, Logger: logger}
	newServer := func() (*sdk.Server, error) {
		srv, err := opts.NewServer("acp-mcp", acpagent.Version, tools...)
		if err != nil {
			return nil, err
		}
		if _, err := mcpserver.AddTasks(srv, mcpserver.TasksOptions{}); err != nil {
			return nil, err
		}
		return srv, nil
	}
	srv, err := newServer()
	if err != nil {
		return err
	}
	if *addr == "" {
		err := srv.Run(ctx, &sdk.StdioTransport{})
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	h := sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return srv }, nil)
	hs := &http.Server{Addr: *addr, Handler: h, ReadHeaderTimeout: 10 * time.Second}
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

func runOnce(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	config := fs.String("config", "", "config file")
	session := fs.String("session", "", "continue this session (requires an agent that can load sessions, since each run is a new process)")
	cwd := fs.String("cwd", "", "working directory of a new session")
	mode := fs.String("mode", "", "session mode to switch to first")
	perm := fs.String("permission", "", "override the agent's permission policy: ask, allow or deny")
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
	tr, err := a.Prompt(ctx, acpagent.PromptInput{Prompt: prompt, SessionID: *session, Cwd: *cwd, Mode: *mode}, obs)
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

// ttyElicitor asks permission questions on the controlling terminal, or
// is nil when there is none, so a run under a harness refuses them.
func ttyElicitor() agenttool.Elicitor {
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return nil
	}
	r := bufio.NewReader(tty)
	return func(ctx context.Context, q agenttool.Elicitation) (agenttool.Answer, error) {
		var form struct {
			Properties struct {
				Option struct {
					OneOf []struct {
						Const string `json:"const"`
						Title string `json:"title"`
					} `json:"oneOf"`
				} `json:"option"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(q.Schema, &form); err != nil {
			return agenttool.Answer{}, err
		}
		choices := form.Properties.Option.OneOf
		fmt.Fprintln(tty, "\n"+q.Message)
		for i, c := range choices {
			fmt.Fprintf(tty, "  %d) %s\n", i+1, c.Title)
		}
		fmt.Fprint(tty, "choice (empty to refuse): ")
		line, err := r.ReadString('\n')
		if err != nil {
			return agenttool.Answer{Action: agenttool.ActionCancel}, nil
		}
		n, err := strconv.Atoi(strings.TrimSpace(line))
		if err != nil || n < 1 || n > len(choices) {
			return agenttool.Answer{Action: agenttool.ActionDecline, By: agenttool.ByHuman}, nil
		}
		content, err := json.Marshal(map[string]string{"option": choices[n-1].Const})
		if err != nil {
			return agenttool.Answer{}, err
		}
		return agenttool.Answer{Action: agenttool.ActionAccept, Content: content, By: agenttool.ByHuman}, nil
	}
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
