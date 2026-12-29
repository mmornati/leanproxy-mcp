# Graceful Shutdown

This page describes what LeanProxy-MCP does when it stops: which requests
still get an answer, how upstream servers are stopped, and what is cleaned
up. The behaviour differs by front end.

## Summary

| | `server run --stdio` | `server run --http` |
|---|---|---|
| Stopped by | `SIGINT`/`SIGTERM`, stdin EOF, a `shutdown` request | `SIGINT`/`SIGTERM`, or no client for `--idle-exit` |
| In-flight client requests | Signal: dropped. EOF or `shutdown`: up to **5 s** to finish, then canceled | Canceled at once; the HTTP server waits up to **5 s** for handlers to return |
| Upstream stdio servers | `SIGTERM` to the process group, `SIGKILL` after **5 s** | same |
| Spilled results, status file | Removed | Removed |
| Second signal | Kills the upstream servers and exits at once with status `1` | same |
| Exit status | `0` (`1` if reading stdin failed) | `0` |

## Stdio front end (`server run --stdio`)

This is the mode an IDE runs. It stops in three ways.

### The client closes stdin, or sends `shutdown`

This is the normal end of a session.

1. The proxy stops reading stdin.
2. Requests still running get up to **5 seconds** to finish. Their responses
   are written as usual.
3. Requests still running after 5 seconds are canceled. The proxy waits at
   most **2 more seconds** for them to return.
4. For a `shutdown` request, the proxy now answers it with
   `{"status": "shutdown"}`. The answer comes last, so the client knows every
   earlier request is done.
5. The upstream servers are stopped (see
   [Stopping upstream servers](#stopping-upstream-servers)), the usage data
   is flushed, and the status file is removed.
6. The process exits with status `0`.

`shutdown` is LeanProxy's own request, not part of the MCP specification.
Clients that never send it are fine: closing stdin has the same effect.

### `SIGINT` or `SIGTERM`

A signal does not wait for running requests. The proxy:

1. removes the status file and closes the dashboard and `/metrics` ports;
2. stops the upstream servers;
3. deletes spilled results, flushes telemetry (at most 5 seconds) and writes
   a last usage snapshot;
4. exits with status `0`.

Requests that were running get no response.

## Streamable HTTP front end (`server run --http`)

The HTTP front end stops on `SIGINT` or `SIGTERM`, or, with `--idle-exit`,
once no client has been connected for that long (a gateway started by
`connect` uses 10 minutes):

1. The usage data is flushed.
2. New sessions are refused. Every open session is ended: its running
   requests are canceled and its streams are closed.
3. The dashboard, `/metrics` and MCP ports are released, so that a new
   gateway can start on them while this one finishes.
4. The HTTP server waits up to **5 seconds** for handlers to return, then
   closes what is left. The upstream servers start being stopped 2 seconds
   after the shutdown began, without waiting for that.
5. Spilled results are deleted, telemetry is flushed, a last usage snapshot
   is written and the status file is removed.
6. The process exits with status `0`.

A client that sends `shutdown` over HTTP gets `{"status": "shutdown"}`, but
the proxy keeps running for its other clients. To end one session, the
client sends `DELETE` with its `Mcp-Session-Id`. Idle sessions end on their
own after `server.http.session_idle_timeout` (default `30m`).

## A second signal

If a shutdown takes too long, send the signal again (a second Ctrl-C, for
example). The proxy then kills the upstream servers, and removes sandbox
containers for at most 3 seconds, and exits with status `1`. Nothing else is
cleaned up.

## Stopping upstream servers

Both front ends stop upstream servers the same way, in parallel:

- **Requests waiting on a stdio server fail at once** with
  `pool: server <name> is stopping`, instead of waiting for their timeout.
- **stdio servers** run in their own process group (Unix). The proxy sends
  `SIGTERM` to the whole group, so processes started by `npx`, `uvx`,
  `docker run` or `sh -c` stop too. A server that is still running after
  **5 seconds** gets `SIGKILL`. Any process left in its group at that
  point is killed as well.
- **Sandboxed servers**: the container is removed with `docker rm -f` (or
  `podman rm -f`), bounded to 5 seconds.
- **HTTP and SSE servers**: their connections are closed. A remote server
  that does not answer is given at most **5 seconds** more once the stdio
  servers are stopped.
- The proxy waits at most **10 seconds** in total for all stdio servers to
  stop, then logs `timed out waiting for stdio servers to stop` and goes on.

On Windows, a server is killed at once; there is no process group or
`SIGTERM`.

The same stop sequence runs when a single server is stopped or restarted
while the proxy keeps running: after its `idle_timeout`, or after failed
health checks.

## What is cleaned up

| Item | Location | On shutdown |
|------|----------|-------------|
| Status file | `~/.config/leanproxy/status/proxy-<pid>.json` | Removed. `status --running` then no longer lists this proxy |
| Record of started servers | `~/.config/leanproxy/status/children-<pid>.json` | Removed |
| Spilled tool results (`response.spill`) | Memory, or `~/.leanproxy/results/<pid>-<id>/` with `spill.disk: true` | Deleted. If the process was killed, the directory is deleted by the next start once it is older than `spill.ttl` |
| Usage data for `report` | `~/.leanproxy/usage/` | Flushed to disk, kept |
| Tool cache, pins, quarantine | `~/.config/leanproxy/`, `~/.leanproxy/quarantine/` | Kept |
| Telemetry | OTLP collector | Pending spans and metrics are sent, at most 5 seconds |

## If the proxy is killed

`SIGKILL`, a crash or a power cut skips all of this. The next start of any
LeanProxy on the machine cleans up:

- Its stdio servers get no signal. Most exit when their stdin closes. The
  proxy records the servers it starts in
  `~/.config/leanproxy/status/children-<pid>.json`; the next start stops
  those that are still running. It only stops a process whose id **and**
  start time match the record, so a process that reused the id is safe. If
  the server itself is gone but a process it started is not, that process is
  left alone: stop it by hand.
- The status file is ignored, because its process is gone, and removed.
- Spilled results on disk are deleted once they are older than `spill.ttl`.

## For contributors

The shutdown order lives in `cmd/`:

- `cmd/server.go` (`runServerRun`) builds a `closePools` function. It
  releases the dashboard and metrics ports, waits up to 2 seconds for a pin
  update in progress, stops the background refresh and the health checker,
  then closes `StdioPool`, `HTTPClientPool`, `SSEPool` and the telemetry
  provider side by side, and last `Governor.Close()` and a final usage
  snapshot. It runs once, whatever started the shutdown.
- `beginShutdown`, in the same function, runs when the MCP listener closes
  and calls `closePools` after `poolCloseDelay` (2 s). `forceExit` handles
  the second signal.
- `cmd/stdio_frontend.go` (`serveStdio`) implements the drain:
  `defaultStdioShutdownGrace` (5 s), then cancel, then `stdioCancelWait`
  (2 s). The handler's own `shutdown` method (`pkg/mcp`) only acknowledges;
  the front end owns the order.
- `cmd/http_frontend.go` (`handleHTTP`) calls `streamhttp.Server.Shutdown`
  with `httpShutdownGrace` (5 s).
- `pkg/pool`: `StdioPool.Close()` stops every server in parallel with
  `defaultStopGracePeriod` (5 s) and waits at most that plus
  `closeDeadlineMargin` (5 s). `proc_registry.go` keeps the record of
  started servers and stops the ones a dead proxy left.
- `pkg/mcp/governor`: `Store.Close()` deletes the spill store, and
  `pruneStaleDirs` removes stale per-process directories at start.

## Next Steps

- [Configuration](./configuration.md) - Every key of `leanproxy_servers.yaml`
- [Architecture](./architecture.md) - System architecture
