# acp-mcp

Use independent coding agents as subagents. `acp-mcp` is an
[Agent Client Protocol](https://agentclientprotocol.com) **client** that
drives any ACP agent (Claude Code, Codex, Gemini, another harness) and
offers each one as a **tool**:

- as [agenttool](https://github.com/ChristopherDavenport/agenttool) tools
  (`acpagent.Tools`), for a Go harness that runs agenttool tools in
  process (dax, agentturn);
- over **MCP** (`acp-mcp serve`), for any harness that takes MCP servers
  (Claude Code, Codex, Cursor, Zed, dax);
- from the **command line** (`acp-mcp run`), for a harness with only a shell.

```
primary harness ──tool call / MCP──▶ acp-mcp ──ACP (stdio)──▶ claude-agent-acp, codex-acp, …
                ◀── final answer ───         ◀── updates, permission requests
```

## Tools

| Tool | What it does |
|---|---|
| `<agent name>` | Send `prompt` to the agent and return its final message plus a footer with the `session_id`. Args: `prompt`, `session_id` (continue a session), `cwd` (new session's directory), `mode` (e.g. `plan`). |
| `acp_agents` | List agents, whether each is running, and their sessions. |
| `acp_close_session` | Close a session (`agent`, `session_id`). |

How the tools behave:
- **Progress.** Each agent tool call or plan change becomes a progress update (MCP progress notifications).
- **Tasks.** If the harness declares MCP Tasks (or puts an `agenttool.Tasks` on the context), a prompt runs as a task. The harness gets the task id at once and the answer when the task ends. Otherwise the prompt runs inside the call.
- **Permissions.** When the agent asks permission (`session/request_permission`), the `permission` policy answers. `ask` (the default) puts the question to the user through the harness's elicitor, which is MCP elicitation over MCP. If nobody can be asked, the request is refused, and the answer footer lists what was refused.
- **Cancellation.** Cancelling the call sends `session/cancel` and waits briefly for the agent to stop.
- **Sessions.** Different sessions run in parallel; prompts to the same session queue. One agent process is shared by all its sessions. If it exits, it restarts on the next call, and its sessions are reloaded when the agent supports `session/load`.

## Config

JSON, read from `-config`, else `$ACP_MCP_CONFIG`, else
`~/.config/acp-mcp/config.json`. See [`examples/config.json`](examples/config.json).

```json
{
  "agents": [
    {
      "name": "claude_code",
      "description": "Claude Code: strong at multi-file edits and refactors.",
      "command": "npx",
      "args": ["-y", "@agentclientprotocol/claude-agent-acp@0.116.0"],
      "permission": "ask",
      "timeout": "30m"
    }
  ]
}
```

| Field | Meaning |
|---|---|
| `name` | Agent and tool name: letters, digits, `_`, `-`. |
| `description` | Leads the tool description; tell the primary model what this agent is for. |
| `command`, `args`, `env` | Starts the agent; it must speak ACP on stdio. `$VARS` are expanded. |
| `cwd` | Default session directory (absolute); default is acp-mcp's own directory. |
| `roots` | If set, a caller's `cwd` must be inside one of these, and client fs access is confined to them. |
| `permission` | `ask` (default), `allow` or `deny`. |
| `mode` | Session mode set on each new session (agent-specific, e.g. `default`, `acceptEdits`, `plan`). |
| `fs`, `terminal` | Offer the client's `fs/*` methods (confined to the session cwd and `roots`) and `terminal/*` methods (which run commands on this host). Both are off by default, and the agent then uses its own tools. |
| `mcp_servers` | MCP servers passed to every session, in ACP wire form. |
| `auth_method` | ACP auth method id to authenticate with after initialize. |
| `timeout` | Upper bound on one prompt turn (`"30m"` or seconds). |

**Permissions are layered.** acp-mcp only sees the permission requests
the agent chooses to send. An agent configured to approve actions itself
never asks. Claude Code with `defaultMode: auto` or `acceptEdits` in
`~/.claude/settings.json` is an example. Set `"mode": "default"` (or the
agent's equivalent) when you want every edit to come through the policy
here.

## Use it

```sh
go install github.com/ChristopherDavenport/acp-mcp/cmd/acp-mcp@latest
```

**Claude Code** – `claude mcp add acp -- acp-mcp -config ~/.config/acp-mcp/config.json`

**Codex** – in `~/.codex/config.toml`:

```toml
[mcp_servers.acp]
command = "acp-mcp"
args = ["-config", "/home/you/.config/acp-mcp/config.json"]
```

**Any MCP client over HTTP** – `acp-mcp serve -http 127.0.0.1:8765` (streamable HTTP).

**A Go harness** – take the tools directly:

```go
cfg, _ := acpagent.LoadConfig(path)
var agents []*acpagent.Agent
for _, s := range cfg.Agents {
	a, err := acpagent.New(s)
	if err != nil { return err }
	agents = append(agents, a)
}
tools := acpagent.Tools(agents...) // agenttool.Set; tools.Close() stops the agents
```

The prompt tool's `Result.Details` is an `*acpagent.Transcript` (agent
messages, tool calls, permission decisions, plan), which is
`agenttool.Recordable` under `acp-mcp:turn`.

**A shell** –

```sh
acp-mcp run claude_code "Summarise the failing tests in ./pkg/foo"
acp-mcp run -cwd "$PWD" -mode plan -json codex - < brief.md
```

In `run`, status lines go to stderr and the answer to stdout (`-stream`
streams the text as it arrives; `-json` prints the transcript instead).
Permission questions are asked on the terminal when there is one;
otherwise they are refused. `-session` works only with agents that support
`session/load`, because every `run` starts a new agent process.

## Develop

```sh
make check   # gofmt, go vet, go test -race
```

The tests drive a fake ACP agent: the test binary re-executes itself as
the agent, so the real process, stdio and protocol path is exercised.
`TestMCP` goes through `agenttool/mcpserver` end to end, including
elicitation.
