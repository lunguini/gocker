<p align="center">
    <img src="./assets/header.jpg" alt="gocker logo" width="360">
</p>

# gocker

Docker-compatible CLI and API daemon for [Apple Container](https://github.com/apple/container) on macOS 26+. Also runs natively on Linux via containerd/nerdctl.

Two ways to run containers, plus sandboxes for coding agents:

- **Docker Engine in one Apple Container VM** (`shared` and `hybrid` isolation). Full Docker compatibility, because it *is* Docker Engine: Compose, Buildx, Testcontainers, ports on localhost. See [Docker Engine mode](docs/docker-engine.md).
- **One microVM per container** (`full` isolation), backed by Apple's `Virtualization.framework`, with a Docker-like CLI.

## Why gocker?

| | Docker Desktop | gocker |
|---|---|---|
| **How it works** | Runs a hidden Linux VM, then runs containers inside it | The same with an Apple Container VM, or a lightweight VM per container |
| **Setup** | Download installer, sign in, allocate resources | `gocker setup` — one command, done |
| **CLI** | `docker run`, `docker ps`, ... | Same commands — just swap `docker` for `gocker` |
| **Compose** | `docker compose up` | `gocker compose up` — same compose files |
| **AI sandboxing** | `docker sandbox` — requires Docker Desktop | `gocker sandbox run claude ./` — native, no Docker needed |
| **Tooling** | Portainer, lazydocker, Testcontainers | Same tools, talking to Docker Engine |
| **Isolation** | Process-level (namespaces/cgroups) | Process-level in `shared`, hardware-level in `full` and for sandboxes |
| **Linux support** | Docker Engine | gocker + nerdctl (same CLI, same behavior) |
| **License** | Proprietary (free tier) | Apache 2.0 (fully open source) |

## Requirements

- macOS 26+ (Tahoe) on Apple Silicon, **or** Linux with containerd + nerdctl
- Apple's `container` CLI (macOS) — installed automatically via `gocker setup`

## Install

```bash
# Homebrew (recommended)
brew tap lunguini/tap
brew install gocker
# or a pre-release, instead of the stable version:
brew install lunguini/tap/gocker-alpha

# Or with Go
go install github.com/lunguini/gocker@latest
```

## Getting Started

```bash
# First-run wizard — see "Setup" below for what it asks
gocker setup

# Run a container
gocker run ubuntu:latest echo "hello"

# Run an interactive container
gocker run -it ubuntu:latest /bin/bash
```

## Setup

`gocker setup` is the first-run flow. It checks prerequisites, installs Apple Container CLI if missing, and then runs a short interactive wizard:

- **Isolation mode** — `full` / `hybrid` / `shared` (see [Isolation Modes](#isolation-modes)). The prompt explains the trade-offs.
- **Docker Engine** — offered for `shared` and `hybrid`; the default for new setups.
- **VM resources** — CPU and memory for the shared VM, defaulted from your host specs and chosen mode.
- **Shell integration** *(opt-in)* — adds `DOCKER_HOST` and `TESTCONTAINERS_DOCKER_SOCKET_OVERRIDE` to your shell rc (`bash` / `zsh` / `fish`), inside sentinel-marked blocks. Skipped if your rc already exports DOCKER_HOST to the gocker socket.
- **Docker context** *(opt-in)* — creates a `gocker` docker context and makes it active, so `docker` commands route through gocker.

Re-running `gocker setup` is safe — existing config is preserved unless you change an answer.

For CI / non-interactive environments:

```bash
gocker setup --yes   # uses 'shared' isolation, skips shell + docker-context prompts
```

## Usage

gocker mirrors Docker's CLI interface:

```bash
gocker run -d --name web -p 8080:80 nginx     # Run in background
gocker ps                                       # List containers
gocker logs web                                 # View logs
gocker exec -it web /bin/sh                     # Exec into container
gocker stop web                                 # Stop container
gocker rm web                                   # Remove container
```

Images, networks, and volumes work the same way:

```bash
gocker pull ubuntu:latest
gocker images
gocker network create mynet
gocker volume create mydata
```

Use `--format json` on any command for JSON output.

## Compose

Run multi-container applications with standard `docker-compose.yml` files:

```bash
gocker compose up                 # Start all services
gocker compose up -d              # Start in background
gocker compose ps                 # List service containers
gocker compose logs               # View all logs
gocker compose logs api           # View logs for one service
gocker compose restart redis      # Restart a service
gocker compose down               # Stop and remove everything
gocker compose down -v            # Also remove volumes
```

Supports `-f <file>` for custom compose file paths and `-p <name>` for project name override.

## AI Agent Sandboxing

Run coding agents in a VM of their own, with an enforced network allowlist and your API key kept outside:

```bash
# Run Claude Code in a sandbox with access to the current folder
gocker sandbox run claude ./

# Or Codex, or Gemini
gocker sandbox run codex ./

# Only allow GitHub and npm (the agent's own API always works)
gocker sandbox run claude ./ --network-policy deny --allow-host github --allow-host npm

# Run with a custom name
gocker sandbox run claude ./ --name my-project

# Run in background
gocker sandbox run claude ./ -d

# Manage sandboxes
gocker sandbox ls
gocker sandbox attach my-project
gocker sandbox logs my-project
gocker sandbox stop my-project
gocker sandbox rm my-project
```

- The workspace is mounted at its own path; nothing else of your Mac is visible.
- Network rules are enforced on the Mac, outside the VM. Even root in the sandbox cannot change them.
- `ANTHROPIC_API_KEY` is added to requests outside the sandbox, which never sees it.
- Claude settings are copied in without hooks, credentials or account data.

Details and limits: [Sandboxes](docs/sandbox.md).

## Isolation Modes

Pick the mode during `gocker setup`, or edit `~/.gocker/config.yaml` directly:

```yaml
isolation: hybrid  # full | hybrid | shared
```

| Mode | Behavior |
|------|----------|
| `shared` | Containers share one VM with Docker Engine. What `gocker setup` suggests |
| `hybrid` | The same as `shared` |
| `full` | Every container is its own microVM. Strongest isolation, but only part of Docker's features ([list](docs/docker-compatibility.md)) |

Sandboxes always get a VM of their own. Without a config file, gocker uses `full`.

Override per-command: `gocker --isolation full compose up`

## Docker API & Portainer

Docker tools like Portainer, lazydocker, and Testcontainers connect to `~/.gocker/gocker.sock`. In `shared` and `hybrid` isolation they talk to Docker Engine. In `full` isolation gocker emulates a part of the API.

### Portainer setup

```bash
# Start the gocker API daemon
gocker daemon start

# Create volume and run Portainer
gocker volume create portainer_data
gocker run -d -p 9443:9443 --name portainer -v ~/.gocker/gocker.sock:/var/run/docker.sock -v portainer_data:/data portainer/portainer-ce:sts

# Open https://localhost:9443
```

### Daemon management

```bash
gocker daemon start          # Start API daemon
gocker daemon stop           # Stop API daemon
gocker daemon status         # Show daemon + shared VM status
gocker daemon autostart on   # Start at login (Docker Engine mode)
```

## AI Agent Integration

Get a complete CLI reference optimized for AI agents — every command, flag, and example in one output:

```bash
gocker ai
```

This outputs a structured reference that agents can consume directly, plus workspace context (detected compose files, running containers, Dockerfiles). Pipe it into a system prompt, paste it into CLAUDE.md, or let your agent call it at the start of a session.

```bash
# Add to a project's CLAUDE.md
gocker ai >> CLAUDE.md

# Use in a prompt
gocker ai | claude --prompt "help me set up a postgres + redis stack"
```

## Migrating from Docker

Most Docker commands work by replacing `docker` with `gocker`:

```bash
# Docker                                    # gocker
docker run -d -p 80:80 nginx                gocker run -d -p 80:80 nginx
docker compose up -d                        gocker compose up -d
docker ps                                   gocker ps
docker exec -it myapp sh                    gocker exec -it myapp sh
docker build -t myimg .                     gocker build -t myimg .
```

### Known differences

With Docker Engine: ports are published on localhost only unless you ask for more, and only shared folders can be mounted. See [what to expect](docs/docker-engine.md#what-to-expect).

In `full` isolation:

| Docker flag | gocker behavior |
|-------------|-----------------|
| `--restart=always` | Accepted with warning (not supported by Apple Container CLI) |
| `docker login` | Use `container registry login` directly |

### Socket path

Docker tools expect a socket at `/var/run/docker.sock`. The easiest way to wire this up is to run `gocker setup` and accept the shell-integration and docker-context prompts — they handle `DOCKER_HOST`, `TESTCONTAINERS_DOCKER_SOCKET_OVERRIDE`, and the `docker` CLI context for you.

Manual alternatives:

```bash
# Export so docker / SDK clients pick it up
export DOCKER_HOST=unix://$HOME/.gocker/gocker.sock
```

Or mount the gocker socket when running tools inside a container:

```bash
-v ~/.gocker/gocker.sock:/var/run/docker.sock
```

## Shell Completions

```bash
# Bash
gocker completion bash >> ~/.bashrc

# Zsh
gocker completion zsh >> ~/.zshrc

# Fish
gocker completion fish > ~/.config/fish/completions/gocker.fish
```

## Benchmarks

Compare gocker vs Docker Desktop performance:

```bash
make benchmark
```

Measures container startup time, image pull speed, `ps` latency, memory overhead, and binary size. Results are averaged over multiple runs. Only compares against Docker if it's installed — otherwise shows gocker results only.

## Building

```bash
make build          # Build the binary
make build-linux    # Cross-compile for Linux/arm64
make install        # Build and install to /usr/local/bin
make test           # Run tests
make lint           # Run linter
make smoke          # End-to-end smoke test
make acceptance     # Docker Engine mode with the real docker CLI
make resilience     # Crash and hang recovery of Docker Engine mode
make benchmark      # Performance comparison vs Docker Desktop
```

### Template Images

```bash
make template-push-claude   # Build and push Claude sandbox image (also: -codex, -gemini)
make template-push-base     # Build and push gocker-base shared VM image
make template-push          # Build and push all template images
```

## Roadmap

- [x] Core container commands (`run`, `ps`, `stop`, `rm`, `exec`, `logs`, `inspect`, `start`)
- [x] Image management (`pull`, `push`, `images`, `rmi`, `build`)
- [x] Network management (`network create/ls/rm/connect/disconnect`)
- [x] Volume management (`volume create/ls/rm/inspect`)
- [x] Docker REST API daemon on Unix socket (`gocker daemon start`)
- [x] AI sandbox — `gocker sandbox run claude ./` with config sync
- [x] Interactive setup wizard (`gocker setup` installs Apple Container CLI, configures isolation mode + VM resources, optionally wires shell + docker context; `--yes` for CI)
- [x] Template images published to Docker Hub
- [x] `gocker compose up/down/ps/logs/restart` with standard docker-compose.yml
- [x] Smoke test suite (`make smoke`) for end-to-end CLI validation
- [x] Golden file parser tests for Apple CLI output format changes
- [x] Configurable VM isolation modes (`full`, `hybrid`, `shared`) with shared VM support
- [x] Config file support (`~/.gocker/config.yaml`)
- [x] Cross-platform runtime: Apple Container (macOS) + nerdctl (Linux)
- [x] Shell completions (`gocker completion bash/zsh/fish`)
- [x] Gocker-base image for shared VM (`make template-push-base`)
- [x] Docker API compatibility (Portainer, lazydocker, Testcontainers)
- [x] Performance benchmarks (`make benchmark`)
- [x] AI agent CLI reference (`gocker ai`)
- [x] Claude Code session sync across host and sandbox (`/resume` works)
- [x] GoReleaser + GitHub Actions release workflow
- [x] Homebrew formula (`brew tap lunguini/tap && brew install gocker`)
**Planned work** is tracked as GitHub issues with the `roadmap` label:
[github.com/lunguini/gocker/issues?q=label%3Aroadmap](https://github.com/lunguini/gocker/issues?q=label%3Aroadmap).


## License

Apache 2.0
