# AGENTS.md

- `acpagent/`: the library. `spec.go` holds the config, `agent.go` the process, sessions and prompt turn, `client.go` the ACP client callbacks (permission, fs, terminal), `turn.go` the transcript, and `tools.go` the agenttool tools.
- `cmd/acp-mcp/`: the binary (`serve` over MCP stdio/HTTP, `run`, `list`).
- Tools follow the agenttool contract. Serving goes through `agenttool/mcpserver`; there is no MCP code of our own.
- Run `make check` (gofmt, vet, `go test -race`) before calling a change done.
- Tests use the fake agent in `acpagent/fakeagent_test.go`. To cover a new protocol path, add a prompt verb there.
- Commits end with `Co-Authored-By: Dax {model} <noreply+dax@christopherdavenport.tech>`.
