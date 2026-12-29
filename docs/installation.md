# Installation

LeanProxy-MCP is a single Go binary. Releases are published for macOS and
Linux, on amd64 (x86_64) and arm64.

## Prerequisites

- **macOS or Linux**, amd64 or arm64. There is no Windows release.
- **An MCP client**: Claude Code, Claude Desktop, Cursor, VS Code (GitHub
  Copilot), OpenCode, or any other client that can start a stdio MCP server
  or connect to a Streamable HTTP one.
- **Go 1.26 or later**, only if you build from source.

## Supported platforms

| OS | Architecture | Release asset |
|---|---|---|
| macOS | arm64 (Apple Silicon) | `leanproxy-mcp_<version>_darwin_arm64.tar.gz` |
| macOS | amd64 (Intel) | `leanproxy-mcp_<version>_darwin_amd64.tar.gz` |
| Linux | amd64 (x86_64) | `leanproxy-mcp_<version>_linux_amd64.tar.gz` |
| Linux | arm64 (aarch64) | `leanproxy-mcp_<version>_linux_arm64.tar.gz` |

`<version>` is the release tag without the leading `v` (tag `v1.5.0` gives
`leanproxy-mcp_1.5.0_linux_amd64.tar.gz`). Each release also has a
`checksums.txt` file and an SBOM (`.sbom.json`) per archive.

!!! note "Windows"
    No Windows binary is released and Windows is not tested. `make build`
    does not build it either; `make build-windows` cross-compiles one if you
    want to try.

## Download the binary

### Install script (macOS and Linux)

The install script picks the latest release, detects your OS and
architecture, checks the archive against the release's `checksums.txt`, and
installs the binary to `/usr/local/bin`:

```bash
curl -fsSL https://raw.githubusercontent.com/mmornati/leanproxy-mcp/main/install/install.sh | sh
```

It installs only the binary. It writes no config file and installs no shell
completions (see [Shell completions](#shell-completions)). It reads three
environment variables:

| Variable | Default | What it does |
|---|---|---|
| `VERSION` | `latest` | Release to install, for example `v1.5.0` or `1.5.0` |
| `INSTALL_DIR` | `/usr/local/bin` | Where to put the binary. The script uses `sudo` only if this directory is not writable |
| `VERIFY_ATTESTATION` | `auto` | Whether to check the [build provenance](#check-the-build-provenance) of the archive. `auto`: check it when the GitHub CLI (`gh`) is installed and logged in, else say how to do it by hand. `require`: stop when it cannot be checked. `skip`: do not check |

For example, to install v1.5.0 into `~/.local/bin` without `sudo`:

```bash
curl -fsSL https://raw.githubusercontent.com/mmornati/leanproxy-mcp/main/install/install.sh | VERSION=v1.5.0 INSTALL_DIR="$HOME/.local/bin" sh
```

When the provenance check runs and fails, nothing is installed.

### Manual download

Download the archive for your platform and `checksums.txt` from the
[GitHub Releases page](https://github.com/mmornati/leanproxy-mcp/releases),
check the archive, extract it, and put `leanproxy-mcp` somewhere on your
`PATH`. For example, v1.5.0 on Apple Silicon:

```bash
curl -fsSLO https://github.com/mmornati/leanproxy-mcp/releases/download/v1.5.0/leanproxy-mcp_1.5.0_darwin_arm64.tar.gz
curl -fsSLO https://github.com/mmornati/leanproxy-mcp/releases/download/v1.5.0/checksums.txt

# Must print "OK". On Linux use: sha256sum --check --ignore-missing checksums.txt
shasum -a 256 --check --ignore-missing checksums.txt

tar -xzf leanproxy-mcp_1.5.0_darwin_arm64.tar.gz leanproxy-mcp
sudo install -m 0755 leanproxy-mcp /usr/local/bin/leanproxy-mcp
```

### Check the build provenance

`checksums.txt` comes from the same release as the archive, so it only
catches a damaged download. The provenance attestation says more: that the
archive was built by this repository's release workflow. Checking it needs
the [GitHub CLI](https://cli.github.com/), logged in:

```bash
gh attestation verify leanproxy-mcp_1.5.0_darwin_arm64.tar.gz --repo mmornati/leanproxy-mcp
```

## Install with Homebrew (macOS and Linux)

```bash
brew tap mmornati/leanproxy-mcp https://github.com/mmornati/leanproxy-mcp
brew install leanproxy-mcp
```

!!! note
    The formula is updated by a pull request after each release, so it can
    lag behind the latest release. Run `leanproxy-mcp version` to check what
    you got, and use the install script above if you need the newest
    version.

The formula also installs bash, zsh and fish completions.

## Build from source

```bash
git clone https://github.com/mmornati/leanproxy-mcp.git
cd leanproxy-mcp
go build -o leanproxy-mcp .
sudo mv leanproxy-mcp /usr/local/bin/
```

The Makefile has related targets:

| Target | What it does |
|---|---|
| `make build` | Builds the released platforms (macOS and Linux, amd64 and arm64) into `dist/` |
| `make build-local` | Builds for your platform into `dist/leanproxy-mcp` |
| `make install` | Runs `go install`, which puts the binary in `$(go env GOPATH)/bin`. Make sure that directory is on your `PATH`. It does not install to `/usr/local/bin` and does not need `sudo` |

## Verify the installation

```bash
leanproxy-mcp version
```

Example output:

```
leanproxy-mcp version 1.5.0
build date: 2026-12-29T10:00:00Z
platform: darwin/arm64
go: go1.27.5
```

A binary built with plain `go build` reports `version dev` and
`build date: unknown`.

## Connect your IDE

LeanProxy reads its upstream MCP servers from one file,
`~/.config/leanproxy_servers.yaml`. Your IDE then starts a single MCP
server, LeanProxy, instead of each server separately.

### Step 1: import your existing MCP servers

```bash
# Preview what would be imported
leanproxy-mcp migrate --dry-run

# Import
leanproxy-mcp migrate
```

`migrate` reads these files and writes the servers it finds to
`~/.config/leanproxy_servers.yaml` (or to `--target`, or to
`$LEANPROXY_CONFIG`):

| Source | File | Key read |
|---|---|---|
| OpenCode | `~/.config/opencode/opencode.json` | `mcp` (`local` and `remote` entries) |
| Claude Code | `~/.claude.json`, `~/.config/claude/mcp_config.json` | top-level `mcpServers` (user scope) |
| Claude Desktop | `~/Library/Application Support/Claude/claude_desktop_config.json` (macOS), `~/.config/Claude/claude_desktop_config.json` (Linux), `%APPDATA%\Claude\claude_desktop_config.json` (Windows) | `mcpServers` |
| Cursor | `~/.cursor/mcp.json` | `mcpServers` |
| VS Code | `mcp.json` and `settings.json` in the user profile folder (`~/Library/Application Support/Code/User/` on macOS, `~/.config/Code/User/` on Linux, `%APPDATA%\Code\User\` on Windows, plus the `Code - Insiders` and `VSCodium` equivalents); `.vscode/mcp.json` in the current directory | `servers` in `mcp.json`, `mcp.servers` in `settings.json` |
| Generic | `~/.config/mcp.json` | `mcp_servers` or `mcpServers` |

How entries are converted:

- An entry with a `command` becomes a `stdio` server. `env` can be an object
  (`{"KEY": "value"}`) or an array of `"KEY=value"` strings. Cursor and VS
  Code `${env:NAME}` references become `${NAME}`, which LeanProxy expands from
  its own environment.
- An entry with a `url` becomes an `http` server, or an `sse` server when its
  `type` is `sse` (or it has no `type` and the URL path ends in `/sse`). The
  URL goes to `http.url` and `headers` are copied as they are.
- Entries that run LeanProxy itself (`leanproxy-mcp` as the command, or run
  through `npx`/`go run`/`env`, or named `leanproxy`) are skipped, so the
  proxy does not start itself as an upstream server.
- A file or entry that cannot be read is printed as a warning; the other
  files are still imported.
- If `leanproxy_servers.yaml` exists, it keeps its other sections, comments
  and unknown keys. Servers are added to it, and the previous content is
  saved as `leanproxy_servers.yaml.bak`.
- Servers found in the current directory (`.vscode/mcp.json`) are written
  with `enabled: false`, because whoever wrote that repository chose their
  commands. With `--yes` they are skipped unless you add
  `--include-workspace`.

Example output:

```
Skipping leanproxy (claude-desktop): it runs leanproxy-mcp itself
Found 4 MCP server(s) from 3 source(s):

  OpenCode:       0 server(s)
  Claude Code:    2 server(s)
  Claude Desktop: 1 server(s)
  VS Code:        0 server(s)
  Cursor:         1 server(s)
  Generic:        0 server(s)

  [1] filesystem (claude)
        command: npx -y @modelcontextprotocol/server-filesystem /home/me/notes
        from:    /home/me/.claude.json
  [2] linear (claude)
        url:     http https://mcp.linear.app/mcp
        from:    /home/me/.claude.json
  ...

Import to /home/me/.config/leanproxy_servers.yaml? [y/N]:
```

!!! warning "What `migrate` does not find"
    - Project-scoped servers: Claude Code's `.mcp.json` and `projects`
      entries in `~/.claude.json`, and Cursor's `.cursor/mcp.json`.
    - LeanProxy does not expand `${...}` in HTTP headers. Replace such
      references in the imported `headers` with the value.
    - VS Code `${input:...}` values are copied as-is; replace them by hand.

    Check the preview (`--dry-run`) and add anything missing with
    [`server add`](quickstart.md#1-configure-mcp-servers) or by editing the
    YAML file.

### Step 2: point your IDE at LeanProxy

Every client starts one command: `leanproxy-mcp server run --stdio` (one
LeanProxy per client), or `leanproxy-mcp connect` (one
[shared gateway](shared-gateway.md) for all of them, started on demand).
The [Quick Start](quickstart.md#connect-your-client) has the snippet for
Claude Code, Claude Desktop, Cursor, VS Code and OpenCode.

For example, Cursor (`~/.cursor/mcp.json`):

```json
{
  "mcpServers": {
    "leanproxy": {
      "command": "leanproxy-mcp",
      "args": ["server", "run", "--stdio"]
    }
  }
}
```

The client starts LeanProxy when it connects and stops it when it
disconnects. You do not run anything by hand. LeanProxy then starts the
upstream servers from `leanproxy_servers.yaml`.

!!! warning "Remove the original entries"
    After you import your servers, remove them from the IDE's own MCP
    configuration. Otherwise the IDE starts them twice (once directly, once
    through LeanProxy) and sees every tool twice.

## Shell completions

```bash
# Bash (needs the bash-completion package)
leanproxy-mcp completion bash | sudo tee /etc/bash_completion.d/leanproxy-mcp > /dev/null

# Zsh (the directory must be in your $fpath)
mkdir -p ~/.zsh/completions
leanproxy-mcp completion zsh > ~/.zsh/completions/_leanproxy-mcp

# Fish
leanproxy-mcp completion fish > ~/.config/fish/completions/leanproxy-mcp.fish
```

Add `--no-desc` to leave command descriptions out of the suggestions.

## Next steps

- [Quick Start](quickstart.md)
- [Configuration](configuration.md)
- [Commands Reference](commands.md)
