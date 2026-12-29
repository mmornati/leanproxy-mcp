# Architecture

How LeanProxy-MCP is put together. This page describes the code as it is;
package paths are relative to the repository root.

## Overview

LeanProxy-MCP is a local MCP proxy. An MCP client (an IDE or an agent)
connects to one LeanProxy front end. LeanProxy connects to every configured
upstream MCP server, and every request and response passes through one
middleware pipeline.

```mermaid
graph LR
    subgraph Clients
        IDE[MCP client<br/>Claude Code, Cursor,<br/>VS Code, OpenCode, ...]
    end

    subgraph LeanProxy["LeanProxy-MCP"]
        FE[Front end<br/>stdio or Streamable HTTP]
        PL[Middleware pipeline<br/>pkg/mcp]
        HD[Handler<br/>router tools, routing,<br/>aggregation, relay]
        PO[Server pool<br/>pkg/pool]
    end

    subgraph Upstreams["Upstream MCP servers"]
        S1[stdio servers]
        S2[HTTP / SSE servers]
    end

    IDE <--> FE
    FE <--> PL
    PL <--> HD
    HD <--> PO
    PO <--> S1
    PO <--> S2
```

## Front ends

| Front end | Command | Code | Notes |
|-----------|---------|------|-------|
| stdio | `server run --stdio` | `cmd/stdio_frontend.go` | One client per process. Newline-delimited JSON-RPC on stdin/stdout. Requests are handled concurrently (`server.max_concurrent_requests`). |
| Streamable HTTP | `server run --http <addr>` | `pkg/streamhttp`, `cmd/http_frontend.go` | One shared local gateway at `/mcp` for many clients. Bearer token, Host/Origin checks, per-client sessions. |

Both use the same `mcp.Handler` and the same middleware stages, assembled in
one place (`Pipeline` in `pkg/mcp/pipeline.go`).

`leanproxy-mcp connect` (`cmd/connect.go`, `pkg/bridge`, `internal/gateway`) is
not a third front end: it relays one client's stdin and stdout to a running
HTTP gateway, and starts that gateway when none runs. It has no pipeline of its own.
`leanproxy-mcp daemon` (`cmd/daemon.go`) installs the HTTP gateway as a user
service. See [Shared Gateway](shared-gateway.md).

## Request pipeline

Each middleware can change the request, answer it directly, or change the
response. The first stage in the list is the outermost: it sees the request
first and the response last. The order below is the one registered in
`pkg/mcp/pipeline.go`; `cmd/server.go` then adds code mode:

```mermaid
flowchart TB
    C[Client request] --> E
    E[1. Exposure<br/>maps server__tool names<br/>to server.tool] --> L
    L[2. Call log<br/>recent calls for the dashboard] --> T
    T[3. Telemetry<br/>counters, spans] --> G
    G[4. Response governor<br/>opt-in: projection, dedup,<br/>truncation, summaries] --> P
    P[5. Tool pinning<br/>tool definition changes] --> PO
    PO[6. Policy<br/>allow / deny / confirm] --> RC
    RC[7. Response cache<br/>opt-in] --> RR
    RR[8. Redact response] --> RQ
    RQ[9. Redact request] --> IJ
    IJ[10. Injection guard<br/>opt-in, request and response] --> CM
    CM[11. Code mode<br/>experimental, build tag] --> D
    D[Dispatch<br/>pkg/mcp handlers] --> U[Upstream server<br/>via pkg/pool]
```

| # | Stage | Code | Default |
|---|-------|------|---------|
| 1 | Exposure | `pkg/mcp/exposure.go`, `pkg/mcp/exposure` | On. Rewrites a passthrough name (`<server>__<tool>`) to `<server>.<tool>` so later stages see the real server and tool. |
| 2 | Call log | `pkg/mcp/calllog.go` | On. Keeps the last 500 tool calls in memory, without arguments or results. |
| 3 | Telemetry | `pkg/mcp/telemetry.go` | Counters always on; OTLP export only when `telemetry.enabled`. |
| 4 | Response governor | `pkg/mcp/middleware_governor.go`, `pkg/mcp/governor` | Off (`response.enabled`). |
| 5 | Tool pinning | `pkg/mcp/toolpins.go`, `pkg/toolpin` | `warn`. |
| 6 | Policy | `pkg/mcp/middleware_policy.go`, `pkg/policy` | Allow known tools, deny unknown ones. |
| 7 | Response cache | `pkg/mcp/middleware_cache.go`, `pkg/mcp/responsecache` | Off (`response_cache.enabled`). |
| 8–9 | Redaction | `pkg/mcp/middleware_redact.go`, `pkg/bouncer` | On, 36 built-in patterns. |
| 10 | Injection guard | `pkg/mcp/middleware_injection.go`, `pkg/bouncer/injection` | Off (`injection.enabled`). |
| 11 | Code mode | `pkg/mcp/middleware_codemode.go`, `pkg/codemode` | Only in binaries built with `-tags codemode`, and only when `code_mode.enabled`. Innermost, so every tool call its program makes passes all stages above. |

On a request, redaction runs before the injection check. On a response, the
injection check runs first, then redaction, then the response cache, policy,
pinning and finally the governor. So the governor and the cache only ever see
redacted, checked results.

Traffic that upstream servers start themselves (sampling, roots, elicitation,
progress, resource updates) does not go through this chain. The relay in
`pkg/mcp/relay.go` routes it to the right client session and runs it through
the same redaction and injection checks. See
[Security](./security.md#which-modes-are-protected).

## Dispatch

After the last stage, `Handler.dispatch` (`pkg/mcp/handlers.go`) handles the
method:

- `initialize`: negotiates the protocol revision and decides the client's
  exposure mode (`pkg/mcp/protocol.go`, `pkg/mcp/exposure`).
- `tools/list`: returns the router tools, the upstream tools, or both,
  depending on the exposure mode.
- `tools/call`: a LeanProxy tool (`search_tools`, `list_servers`,
  `list_tools`, `invoke_tool`, `read_result`) is answered locally. Any other
  name is split into server and tool (`server_tool` or `server.tool`,
  longest matching server name wins, `pkg/mcp/toolname.go`) and sent to that
  server through the pool. There is exactly one server per name; there is no
  load balancing.
- `resources/*` and `prompts/*`: fanned out to the upstreams that declare the
  capability and merged (`pkg/mcp/aggregate.go`).
- `ping`, `shutdown`.

## Key concepts

### JIT Discovery

Most MCP clients load every tool definition of every server into the model's
context. With many servers this costs thousands of tokens on every turn.

In `router` mode, LeanProxy lists only four small tools instead of the full
catalogue. The model finds tools with `search_tools` (a BM25 index,
`pkg/toolsearch`), and calls them with `invoke_tool` or by their namespaced
name. Tool definitions come from the persistent tool cache
(`pkg/toolstore`), so the proxy answers immediately at start and refreshes
each server's `tools/list` in the background (`pkg/mcp/toolrefresh.go`).

Clients that already defer tool definitions themselves (Claude Code, Claude
Desktop, Cursor, VS Code) get `passthrough` mode by default instead: every
upstream tool, with its full metadata. See
[Exposure Modes](./configuration.md#exposure-modes-exposure).

```mermaid
flowchart LR
    subgraph Router["router mode"]
        A1[tools/list] --> B1[search_tools, list_servers,<br/>list_tools, invoke_tool]
        B1 --> C1[Model calls search_tools]
        C1 --> D1[Model calls invoke_tool]
    end

    subgraph Pass["passthrough mode"]
        A2[tools/list] --> B2[Every upstream tool<br/>as server__tool]
        B2 --> C2[Client's own tool search<br/>or deferred loading]
        C2 --> D2[tools/call server__tool]
    end
```

### Token Firewall

The firewall is the redaction and injection stages of the pipeline
(`pkg/mcp` `Firewall`, `Redaction`, `InjectionGuard`, with the detectors in
`pkg/bouncer`).

- Redaction is on by default. It replaces secrets that match one of the 36
  built-in patterns (cloud keys, tokens, private keys, connection strings and
  similar) or your own `bouncer.patterns` in requests and responses. An
  optional entropy detector catches unknown high-entropy strings. There is no
  detection of personal data such as email addresses or phone numbers.
- The injection guard is off by default. When on, it scores requests and
  tool results for prompt-injection patterns and blocks, quarantines, redacts
  or logs them according to `injection` policies.

Run `leanproxy-mcp bouncer list-patterns` to see the patterns. See
[Security](./security.md) and
[Configuration](./configuration.md#response-token-governor-response) for the
governor that runs outside the firewall.

### Response governor

The governor (#319–#321) is opt-in. It works on tool results that have
already passed redaction and the injection check. In order, it:

1. projects JSON results to the configured fields (`response.projections`,
   or the `fields` argument of `invoke_tool`);
2. replaces a result identical to one already returned in this session with
   a short stub (`response.dedup`);
3. shortens results over their token budget, structurally, or with a local
   LLM summary for allowlisted tools (`response.summarize`).

The full result is kept in a per-session spill store. The client can fetch it
with `read_result` or `resources/read leanproxy://results/<id>`.

## Server pool

`pkg/pool` owns the upstream connections:

- **stdio servers**: one child process per server, spawned with a
  least-privilege environment (`childenv.go`), optionally inside a Docker or
  Podman sandbox (`sandbox.go`). Requests are multiplexed over one process
  with a per-server in-flight limit (`max_in_flight`) and response-size limit
  (`max_response_bytes`). Idle processes stop after `idle_timeout`.
- **HTTP and SSE servers**: every MCP method is relayed as raw JSON over the
  mcp-go transport (`rawcall.go`), so results and upstream errors arrive
  byte for byte.
- **Handshake** (`session.go`): the pool sends `initialize` and
  `notifications/initialized` once per process generation or connection, and
  stores each server's `InitializeResult`.
- **Reliability**: health checks and automatic restart with backoff
  (`health.go`, `reconnect.go`, `reconnect:` block), and a per-server rate
  limit (`ratelimit.go`, `rate_limit:`).
- **No orphans**: the proxy records the processes it starts
  (`proc_registry.go`), so the next start can stop those a killed proxy left.
  See [If the proxy is killed](./shutdown.md#if-the-proxy-is-killed).

A remote server with `auth.type: oauth2` uses tokens from the OAuth database
(`pkg/oauthstore`). `pkg/oauthutil` finds the authorization server and
refuses endpoints that a public server has no reason to name, such as a
private address.

## Package layout

```
leanproxy-mcp/
├── main.go
├── cmd/                 # Cobra commands: server run, connect, daemon, report, doctor,
│                        # policy, tools pins, marketplace, migrate, bouncer, status, ...
├── internal/
│   ├── atomicfile/      # Replaces a small private file in one step
│   ├── gateway/         # Starts the shared gateway once, and checks that it is ours
│   ├── logx/            # Payload logging helpers
│   ├── paths/           # Where the config, state and token files live
│   ├── procinfo/        # Tells a process from a later one with the same pid
│   ├── stdioserver/     # JSON-RPC loop shared by the first-party servers
│   └── version/         # Build version information
├── pkg/
│   ├── mcp/             # Handler, middleware pipeline, router tools, exposure,
│   │   │                # aggregation, relay, telemetry counters
│   │   ├── exposure/    # Exposure modes and client rules
│   │   ├── governor/    # Response governor internals (truncation, spill store)
│   │   └── responsecache/
│   ├── streamhttp/      # Streamable HTTP front end
│   ├── bridge/          # Relay behind `connect`, and the challenge it sends
│   ├── httpsec/         # Host/Origin checks, bearer tokens, security headers
│   ├── pool/            # Upstream connections: stdio, HTTP, SSE, sandbox, reconnect
│   ├── oauthstore/      # OAuth tokens (SQLite)
│   ├── oauthutil/       # OAuth discovery and endpoint checks
│   ├── bouncer/         # Redaction patterns and engine
│   │   └── injection/   # Injection detection, judge, quarantine
│   ├── policy/          # Per-tool allow / deny / confirm rules
│   ├── toolpin/         # Tool pinning store and scanner
│   ├── toolsearch/      # BM25 / hybrid index behind search_tools
│   ├── toolstore/       # Persistent tool cache (~/.config/leanproxy/toolcache)
│   ├── codemode/        # execute_code sandbox (build tag codemode)
│   ├── telemetry/       # OpenTelemetry OTLP/HTTP exporters
│   ├── usage/           # Usage store behind `report` (~/.leanproxy/usage)
│   ├── metrics/         # JSON /metrics endpoint
│   ├── dashboard/       # Web dashboard and admin API
│   ├── reporter/        # Token estimator and cost tracker
│   ├── cache/embedder/  # Embeddings for hybrid tool search
│   ├── sidecar/         # Client of a local Ollama model (governor summaries)
│   ├── registry/        # Marketplace registry, sync, trust; server metadata
│   ├── migrate/         # Config types, loading and validation; import from IDE configs
│   ├── statusfile/      # Status files read by `status`, `daemon` and `connect`
│   ├── compactor/       # `compactor rebuild` (not used by the proxy at runtime)
│   ├── ratelimit/       # Token bucket (GitHub server)
│   ├── postgresql/      # Tools of servers/postgres
│   ├── redistools/      # Tools of servers/redis
│   ├── filesystemtools/ # Tools of servers/filesystem
│   ├── githubtools/     # Tools of servers/github
│   ├── errors/          # Shared error types
│   └── utils/           # Small helpers
├── servers/             # First-party MCP servers: postgres, redis, filesystem, github
├── extensions/          # IDE extensions: vscode, jetbrains
├── docs/                # This documentation (MkDocs)
└── install/             # Install script
```

See [First-party MCP servers](./servers.md) and
[IDE Extensions](./extensions.md).

## Files on disk

Directories LeanProxy creates are mode `0700`; files that hold tokens, pins
or usage data are `0600`.

| Path | Contents |
|------|----------|
| `~/.config/leanproxy_servers.yaml` | Configuration (default location) |
| `~/.config/leanproxy/toolcache/` | Persistent tool cache (`LEANPROXY_TOOLCACHE_DIR` overrides) |
| `~/.config/leanproxy/status/proxy-<pid>.json` | Status of running instances (`LEANPROXY_STATUS_DIR` overrides the directory) |
| `~/.config/leanproxy/status/children-<pid>.json` | The upstream processes an instance started |
| `~/.config/leanproxy/pins.json` | Tool pins (`LEANPROXY_PINS_FILE` overrides) |
| `~/.config/leanproxy/serve.token` | Bearer token of the `server run --http` gateway |
| `~/.config/leanproxy/dashboard.token` | Bearer token of the dashboard of `daemon` and `connect` gateways |
| `~/.config/leanproxy/gateway.start.lock` | Lets one `connect` at a time start the gateway |
| `~/.leanproxy/logs/daemon.log` | Log of the shared gateway, with `daemon.log.1` and `daemon.log.stderr` |
| `<user config dir>/leanproxy/oauth.db` | OAuth tokens of `server login` (`~/Library/Application Support` on macOS, `~/.config` on Linux) |
| `~/.leanproxy/registry/index.json` | Marketplace registry cache |
| `~/.leanproxy/usage/` | Daily usage records for `report` (`LEANPROXY_USAGE_DIR` overrides) |
| `~/.leanproxy/quarantine/` | Quarantined injection findings |
| `~/.leanproxy/results/` | Governor spill files, when `response.spill.disk` is on |

`~/.leanproxy/cache/` was the semantic cache of a removed command. Nothing
uses it any more; you can delete it. How much disk each path may take is in
[Files on disk](./configuration.md#files-on-disk).

## Logging

LeanProxy uses Go's `log/slog` with the text handler. Logs go to **stderr**
(stdout carries the MCP protocol on the stdio front end), or to the file
given with `--log-file` (created `0600`).

| Flag | Effect |
|------|--------|
| `--log-level` | `debug`, `info` (default), `warn`, `error` |
| `-v`, `--verbose` | Same as `--log-level debug` |
| `--log-file <path>` | Write logs to this file instead of stderr |

There is no `logging:` block in the configuration file, and
`LEANPROXY_LOG_LEVEL` does not set the level. (`doctor security` only reads it
to warn when it is `debug`.)

Debug logs can include fragments of request and response payloads. Do not
leave debug logging on in shared environments.

## Errors

Errors reach the client as JSON-RPC error responses:

| Code | Meaning |
|------|---------|
| `-32700` | Parse error: invalid JSON |
| `-32600` | Invalid request |
| `-32601` | Method not found |
| `-32602` | Invalid params (for example an unknown `server_tool` name) |
| `-32603` | Internal error |
| `-32000` | Server error (implementation-specific) |
| `-32001` | Request timeout (a relayed server-to-client request got no answer) |
| `-32002` | Resource not found |

An error returned by an upstream server is passed to the client unchanged.

## Next Steps

- [Commands Reference](./commands.md) - Full command documentation
- [Configuration](./configuration.md) - Customize behavior
- [Security](./security.md) - Threat model and protections
