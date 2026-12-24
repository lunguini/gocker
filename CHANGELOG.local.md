# Changelog

## Unreleased

### Docker Engine mode (`sharedVM.engine: docker`, default for new setups in shared/hybrid)

- feat: one VM runs Docker Engine itself; docker, compose, buildx, Testcontainers and SDKs talk to the real API
- feat: data lives on its own volume, so the VM can be updated or recreated without losing images, containers or volumes
- feat: ports on localhost before `docker run` returns, TCP and UDP; `publish: all` or `-p 0.0.0.0:` for other machines
- feat: ports of `--network host` containers on the Mac
- feat: containers are told about files changed on the Mac, so hot reload works in bind mounts
- feat: host.docker.internal, SSH agent, amd64 images through Rosetta, `~/.gocker/daemon.json`
- feat: recovers by itself from a dead dockerd, link, daemon or VM, and from a VM that hangs
- feat: works without a docker CLI on the Mac
- feat: `gocker daemon autostart on` starts it at login
- change: a bind mount of a folder the VM cannot see is refused instead of silently using the VM's disk

### Sandboxes

- feat: `--network-policy deny` is enforced outside the VM, by host name, with presets, `sandbox allow` and `sandbox network`
- feat: API keys stay on the Mac; the sandbox sees a placeholder
- feat: Codex and Gemini sandboxes: `gocker sandbox run codex`, `gocker sandbox run gemini`
- feat: `sandbox exec`; `sandbox run --detach` keeps the sandbox up and waits for a session
- change: the VM stops with the last session and resumes with the same command
- change: agent settings are copied through an allowlist, never mounted
- change: `syncClaudeSession` is off by default; `sandbox.isolation: shared` is ignored, sandboxes always get their own VM
- change: the home folder and folders above it are refused as workspace

### Other

- fix: `rmi` no longer reports "no such image" after a successful removal when some other image is damaged
- feat: `doctor` reports damaged images
- fix: `gocker setup` leaves a running container service alone
- build: Go 1.27.5 (fixes 5 known vulnerabilities in the standard library)

### Stop the harm (data loss, exit codes, dropped options)

- fix: a failed status check no longer deletes and recreates the shared VM; symlinked paths such as /tmp no longer trigger a recreate
- fix: `compose down` in full isolation keeps the VM while other projects or named volumes are in it
- fix: `daemon vm rm` and `daemon vm update` work in shared/hybrid mode, ask first, and pull before removing
- fix: prune never removes gocker's VMs or sandboxes
- change: prune asks for confirmation; scripts need `-f`
- fix: `sandbox run` never deletes a live sandbox or an unrelated container; a sandbox survives a failing agent
- fix: `run` and `exec` return the container's exit code
- fix: `run` applies --user, --entrypoint, --mount, --tmpfs, --read-only, --cap-add/--cap-drop, --dns*, --shm-size, --ulimit; unsupported flags no longer swallow the image name
- fix: `exec -it`, `-i`, `-u`, `-e` and `sandbox attach` work in full isolation
- fix: API create works with a command in full isolation and applies Mounts, User, capabilities and read-only
- change: API list endpoints reject unsupported filters instead of returning everything
- fix: compose accepts relative `-f` paths, `logs -f`, and passes env values through unchanged
- fix: the first command after a VM restart waits for containerd; `daemon stop` ends with streams open
- fix: release builds use `base-latest`
- fix: shared mode and compose work on Apple container 1.2 and later (/proc/sys became read-only)
- feat: `gocker setup --update` updates Apple container (Homebrew or signed package)
- feat: `doctor` warns about Apple container versions with known security issues

### Harness compatibility (TTY-aware sandbox + dynamic mount expansion)

- fix: `gocker sandbox run` no longer fails with ENODEV when invoked without a TTY (e.g., from external harnesses like Crush)
- feat: TTY detection — sandbox skips `-t` flag when stdin is not a terminal, uses `-i` only for piped input
- feat: dynamic mount expansion — bind mount paths outside configured `workspaceDirs` are auto-detected and the shared VM is recreated with the additional mounts
- feat: mount path safety — broad system directories (`/`, `/tmp`, `/var`, `/etc`, `/private`) are blocked from auto-mounting
- feat: clear error messages when mount paths cannot be resolved
- fix: `TranslatePath` and `TranslateVolumeSpec` now surface errors instead of silently returning untranslated paths

### Compose: Full Docker Compose compatibility via nerdctl proxy

- feat: proxy all compose commands to `nerdctl compose` inside the shared VM, giving full Docker Compose compatibility (multi-file, build, profiles, extends, exec, cp, etc.) without maintaining a custom orchestrator
- feat: add `compose build` support via BuildKit inside the shared VM
- feat: add per-project VMs for compose in full isolation mode (`gocker-compose-<project>`)
- feat: support all compose subcommands (up, down, build, ps, logs, exec, run, stop, start, pull, config, top, images, restart, cp)
- feat: forward and translate host environment variables into the VM for compose file variable substitution
- feat: translate host paths in compose args (`-f`, `--project-directory`, `cp` source paths) to VM-internal paths
- feat: add `-T` (no-TTY) support for non-interactive compose exec
- feat: accept Docker-only flags (`--rmi`, `--wait`) gracefully (stripped before forwarding to nerdctl)
- feat: raw arg passthrough via `SkipFlagParsing` — all Docker Compose flags are forwarded without needing explicit definitions

### Docker API compatibility fixes

- fix: image routes use `{name...}` rest patterns for slashed image names (e.g., `alexgshaw/image:tag`)
- fix: image inspect returns `Created` as RFC3339 string instead of Unix timestamp (Docker SDK expects string)
- fix: image delete returns 404 for missing images instead of 500
- fix: container inspect handles Apple CLI's empty array `[]` response (returns 404 instead of 500)
- fix: container inspect unwraps Apple CLI's JSON array responses into single objects
- feat: add top-level `gocker info` command (alias for `system info`) for Docker CLI compatibility

### Daemon logging

- feat: rolling 5-line terminal display for daemon foreground mode with ANSI cursor control
- feat: persistent request log at `~/.gocker/daemon.log`
- feat: log error response bodies for 4xx/5xx responses to aid debugging

### CLI improvements

- fix: `gocker exec` uses `SkipFlagParsing` to handle `bash -c "command"` correctly (previously `-c` was treated as a flag)
- feat: compose persistent flags (`-f`, `-p`, `--project-directory`) propagate to all subcommands via urfave/cli v3 flag inheritance

### SharedVM / Architecture

- feat: configurable VM names via `NewManagerWithName()` for per-project compose VMs
- feat: add BuildKit (`buildkitd` + `buildctl`) to the gocker-base VM image
- feat: cgroup v2 delegation setup in VM init script for nested container support
- feat: daemon API routes through `SharedVMRuntime` in shared/hybrid mode (previously always used host runtime)
- feat: `docker` symlink to `gocker` at `/usr/local/bin/docker` for subprocess compatibility

### Documentation

- feat: add `docs/docker-compatibility.md` — full Docker CLI and API compatibility matrix
- docs: update CLAUDE.md with flag passthrough architecture, shared/hybrid isolation details, Docker alias note, logging docs, and key architectural insights from harbor integration work

## v0.5.0

### Shared VM Improvements
- **Fix: containers and images invisible in shared mode** — JSON parsers now handle both JSON arrays (from gocker's `--format json`) and newline-delimited JSON objects (from nerdctl), fixing `gocker ps`, `gocker images`, `gocker network ls`, and `gocker volume ls` returning empty results when using shared/hybrid isolation
- **Fix: `--format json` flag positioning** — root-level `--format` flag was incorrectly placed after subcommands when proxying into the shared VM, causing urfave/cli to ignore it
- **Shared VM port visibility** — `gocker ps` now rewrites `0.0.0.0` in port bindings to the actual VM IP address, making ports directly usable from the host. `gocker run -p` prints the VM IP when publishing ports in shared mode
- **VM IP discovery** — new `Manager.VMIP()` method extracts the shared VM's IP from Apple Container inspect output

### Docker API in Shared VM
- **Gocker daemon auto-starts inside the shared VM** — `gocker-init.sh` now launches `gocker daemon` with a Docker-compatible socket at `/var/run/docker.sock`, enabling tools like Portainer to manage containers inside the VM
- **`--socket` flag for `gocker daemon start`** — allows specifying a custom socket path (defaults to `~/.gocker/gocker.sock`)

### Bug Fixes
- Prevent shared VM recreation on transient inspect failures
- Fix installer to find latest release with actual assets
- Resolve golangci-lint v2 errcheck and staticcheck warnings

### Testing & CI
- Integration tests for system, container, sharedvm, and nerdctl
- Unit tests for VM state persistence, EnsureRunning, EnsureSystemRunning
- MockRuntime for unit testing Runtime consumers
- CI workflow with Apple Container CLI installation

## v0.4.3

- fix: brew formula incorrectly installing go as a dependency chore: update docs to showcase brew installation

## v0.4.2

- fix: template update mechanism conflicting with claude code's update mechanism
- fix: update deps

## v0.4.1

- fix: sandbox using subsystem instead of sandbox config

## v0.4.0

### Compose Support
- `gocker compose up/down/ps/logs/restart` with standard `docker-compose.yml` files
- Dependency ordering (topological sort) for service startup
- Environment variable substitution (`${VAR:-default}`) and `.env` file support
- Named volume support with automatic ext4 `lost+found` workaround for PostgreSQL/MySQL
- Project-scoped networks, volumes, and container naming

### Isolation Modes
- Three configurable modes: `full` (default), `hybrid`, `shared`
- `full`: every container is its own Apple Container microVM
- `hybrid`: compose and run share a persistent VM; sandboxes get dedicated microVMs
- `shared`: everything in one VM (with safety warning for sandboxes)
- Per-command override via `--isolation` flag
- Shared VM lifecycle management: `gocker daemon vm status/stop/rm`

### Cross-Platform Runtime
- `engine.Runtime` interface abstracting over container backends
- Apple Container CLI backend (macOS) — existing behavior
- NerdctlRuntime backend (Linux) — gocker works natively on Linux with containerd/nerdctl
- Auto-detection based on platform (`runtime.GOOS`)
- Platform-specific terminal state management (`term_darwin.go`, `term_linux.go`)

### Configuration
- YAML config file at `~/.gocker/config.yaml`
- Isolation mode, shared VM settings, runtime override, workspace directories
- Per-subsystem isolation overrides (compose, sandbox)

### Docker API Compatibility
- Portainer, lazydocker, and Testcontainers work via `~/.gocker/gocker.sock`
- Socket mount: `-v ~/.gocker/gocker.sock:/var/run/docker.sock`

### Claude Code Session Sync
- Sandbox sessions persist back to the host — `/resume` works across host and sandbox
- Automatic session directory mapping between host and VM workspace paths
- Configurable via `sandbox.syncClaudeSession` in config (default: enabled)

### AI Agent Integration
- `gocker ai` — outputs complete CLI reference optimized for AI agent consumption
- Includes workspace context detection (compose files, Dockerfiles, running containers)

### Shell Completions
- `gocker completion bash/zsh/fish` — built-in shell completion generation

### Template Images
- Gocker-base image (`adyjay/gocker:base-latest`) for shared VM with containerd + nerdctl + gocker
- Restructured Makefile: `template-push-claude`, `template-push-base`, `template-push` (all)
- `build-linux` target for cross-compiling gocker for Linux/arm64

### Testing
- End-to-end smoke test suite (`make smoke`) — exercises every CLI interaction
- Golden file parser tests for Apple Container CLI output format changes
- Compose unit tests — YAML parsing, dependency ordering, volume resolution, env injection
- Performance benchmarks (`make benchmark`) — gocker vs Docker Desktop comparison

### CI/CD
- GoReleaser configuration for cross-platform binary releases
- GitHub Actions release workflow — triggered on version tags
- Template images workflow — versioned tags on release, weekly `:latest` rebuilds
- Homebrew formula auto-generation via GoReleaser tap integration

### Other
- `--restart` flag accepted with graceful warning (not supported by Apple Container CLI)
- `--hostname` flag support
- Code signing in `make install` to prevent macOS SIGKILL
