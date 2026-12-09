// Package acpagent drives Agent Client Protocol agents as a client and
// offers each one as an agenttool.Tool, so any harness that runs
// agenttool tools, or reaches them over MCP through agenttool/mcpserver,
// can hand work to an independent coding agent (Claude Code, Codex,
// Gemini, another dax rig) as a subagent.
//
// An [Agent] is one configured agent: a process started on first use,
// spoken to over ACP on its stdin and stdout, and kept for the sessions
// opened on it. [Tools] turns a set of agents into tools: one per agent
// that sends it a prompt, plus tools to list agents and close sessions.
package acpagent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"time"

	acp "github.com/coder/acp-go-sdk"
)

// Permission is how an [Agent] answers its agent's requests to run a
// tool (ACP session/request_permission).
type Permission string

const (
	// PermissionAsk puts each request to the user through the
	// agenttool.Elicitor on the calling tool's context, which mcpserver
	// maps to MCP elicitation. With nobody to ask the request is
	// rejected, and the transcript says so.
	PermissionAsk Permission = "ask"
	// PermissionAllow selects the agent's allow-once option, or its
	// allow-always option when it offers no allow-once.
	PermissionAllow Permission = "allow"
	// PermissionDeny selects the agent's reject option.
	PermissionDeny Permission = "deny"
)

// Spec configures one ACP agent. Its JSON form is what a config file
// holds; see [Config].
type Spec struct {
	// Name is the agent's name and the name of its prompt tool. It is
	// letters, digits, '_' and '-'.
	Name string `json:"name"`
	// Description tells the primary model what the agent is good at; it
	// leads the prompt tool's description.
	Description string `json:"description,omitempty"`
	// Command and Args start the agent, which speaks ACP on stdio.
	Command string   `json:"command"`
	Args    []string `json:"args,omitempty"`
	// Env is added to the environment the agent inherits.
	Env map[string]string `json:"env,omitempty"`
	// Cwd is the default working directory of a new session, and the
	// agent process's working directory. Empty is this process's.
	Cwd string `json:"cwd,omitempty"`
	// Roots, when set, are the directories a caller may name as a
	// session's working directory, and with it the directories the
	// agent may read and write through the client's fs methods. Empty
	// allows any absolute directory as cwd and confines fs to the
	// session's cwd.
	Roots []string `json:"roots,omitempty"`
	// Permission answers the agent's permission requests; empty is
	// [PermissionAsk].
	Permission Permission `json:"permission,omitempty"`
	// FS offers the agent the client's fs/read_text_file and
	// fs/write_text_file, confined to the session's cwd and Roots.
	FS bool `json:"fs,omitempty"`
	// Terminal offers the agent the client's terminal/* methods, which
	// run commands on this host.
	Terminal bool `json:"terminal,omitempty"`
	// MCPServers are passed to every session the agent opens, in ACP's
	// wire form ({"name","command","args","env"} for stdio, or with
	// "type":"http"/"sse" and "url","headers").
	MCPServers []acp.McpServer `json:"mcp_servers,omitempty"`
	// Mode is the session mode set on each new session, such as
	// "default" or "plan"; empty leaves the agent's default.
	Mode string `json:"mode,omitempty"`
	// AuthMethod, when set, is the ACP auth method id the client
	// authenticates with after initialize.
	AuthMethod string `json:"auth_method,omitempty"`
	// Timeout bounds one prompt turn; zero is no bound beyond the
	// caller's.
	Timeout Duration `json:"timeout,omitempty"`
}

// Duration is a time.Duration that reads and writes as a Go duration
// string ("10m") in JSON.
type Duration time.Duration

// MarshalJSON writes d as a duration string.
func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Duration(d).String())
}

// UnmarshalJSON reads a duration string, or a number of seconds.
func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		v, err := time.ParseDuration(s)
		if err != nil {
			return fmt.Errorf("duration %q: %w", s, err)
		}
		*d = Duration(v)
		return nil
	}
	var secs float64
	if err := json.Unmarshal(b, &secs); err != nil {
		return fmt.Errorf("duration: want a string like \"10m\" or seconds: %w", err)
	}
	*d = Duration(time.Duration(secs * float64(time.Second)))
	return nil
}

var validName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// ErrInvalidSpec is wrapped by every error [Spec.Validate] returns.
var ErrInvalidSpec = errors.New("invalid agent spec")

// Validate reports the first problem with s.
func (s Spec) Validate() error {
	bad := func(format string, args ...any) error {
		return fmt.Errorf("%w %q: %s", ErrInvalidSpec, s.Name, fmt.Sprintf(format, args...))
	}
	if !validName.MatchString(s.Name) {
		return bad("name must be 1-64 letters, digits, '_' or '-'")
	}
	if s.Command == "" {
		return bad("command is required")
	}
	switch s.Permission {
	case "", PermissionAsk, PermissionAllow, PermissionDeny:
	default:
		return bad("permission must be ask, allow or deny, not %q", s.Permission)
	}
	if s.Cwd != "" && !filepath.IsAbs(s.Cwd) {
		return bad("cwd must be absolute")
	}
	for _, r := range s.Roots {
		if !filepath.IsAbs(r) {
			return bad("root %q must be absolute", r)
		}
	}
	if s.Timeout < 0 {
		return bad("timeout must not be negative")
	}
	return nil
}

func (s Spec) permission() Permission {
	if s.Permission == "" {
		return PermissionAsk
	}
	return s.Permission
}

// Config is the file a server reads its agents from.
type Config struct {
	Agents []Spec `json:"agents"`
}

// LoadConfig reads and validates the JSON config at path. Environment
// variables in commands, args, env values, cwd and roots are expanded.
func LoadConfig(path string) (Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read config: %w", err)
	}
	return ParseConfig(b)
}

// ParseConfig is [LoadConfig] for config bytes.
func ParseConfig(b []byte) (Config, error) {
	var c Config
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return Config{}, fmt.Errorf("parse config: %w", err)
	}
	seen := map[string]bool{}
	for i := range c.Agents {
		s := &c.Agents[i]
		s.Command = os.ExpandEnv(s.Command)
		s.Cwd = os.ExpandEnv(s.Cwd)
		for j := range s.Args {
			s.Args[j] = os.ExpandEnv(s.Args[j])
		}
		for k, v := range s.Env {
			s.Env[k] = os.ExpandEnv(v)
		}
		for j := range s.Roots {
			s.Roots[j] = os.ExpandEnv(s.Roots[j])
		}
		if err := s.Validate(); err != nil {
			return Config{}, err
		}
		if seen[s.Name] {
			return Config{}, fmt.Errorf("%w %q: duplicate name", ErrInvalidSpec, s.Name)
		}
		seen[s.Name] = true
	}
	return c, nil
}
