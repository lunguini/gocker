# Sandboxes

`gocker sandbox run claude ./` runs a coding agent in a VM of its own: `claude`, `codex`, `gemini`, or any other with
`custom --image IMAGE`. It can read and change the workspace folder, which is
mounted at the same path as on the Mac, and nothing else of yours.

```bash
gocker sandbox run claude .                                   # start, or continue
gocker sandbox run claude . --network-policy deny \
    --allow-host github --allow-host npm                      # only these hosts
gocker sandbox allow claude-app example.com                   # allow more while it runs
gocker sandbox network claude-app                             # what it connected to, and what was denied
gocker sandbox attach claude-app                              # a shell next to the agent
gocker sandbox exec claude-app git status                     # one command
gocker sandbox rm claude-app
```

The VM stops when the last session ends and keeps its state until `rm`. With `--detach` it stays up until
`gocker sandbox stop`. To run a task unattended, give the command: `--detach --entrypoint "bash task.sh"`, then read
`gocker sandbox logs`.

## Network policy

With `--network-policy deny` the VM has **no network card**. The only way out leads to a guard process on the Mac, which decides
by host name, connects, and logs. Nothing the agent does in the VM, even as root, changes those decisions.

- `--allow-host` takes `example.com` (ports 80 and 443), `*.example.com`, `example.com:8443`, `host.docker.internal:3000`
  (a service on your Mac), or a preset: `anthropic`, `crates`, `debian`, `gemini`, `github`, `go`, `npm`, `openai`, `pypi`.
- Programs need no proxy settings: allowed names simply resolve, others do not.
- Only TCP. Names that resolve to your Mac are always refused; names in your local network only work if named exactly.

The default policy, `allow`, gives unrestricted internet access, and other Apple Container VMs and your local network are
reachable too.

## Keys and settings

- With `ANTHROPIC_API_KEY`, `OPENAI_API_KEY` or `GEMINI_API_KEY` set on the Mac, its agent sees a placeholder, and the guard adds
  the real key to requests to that API. The key never enters the VM. A key passed with `--env` does.
- Without a key, sign in inside the sandbox. For Codex, choose the device code: its browser sign-in cannot reach the sandbox.
- The agent's settings and preferences are copied in when the sandbox is created, without hooks, credentials, account data or
  MCP servers. For Codex and Gemini these are the model, its options, the theme, and your `AGENTS.md` or `GEMINI.md`. The
  sandbox never writes to your own files.
- `sandbox.syncClaudeSession: true` shares session transcripts, so `/resume` works on both sides. It is off by default, because
  the agent could then edit transcripts that Claude Code on your Mac later resumes.

## What a sandbox does not protect against

- **The workspace is yours and writable.** An agent can plant code there that you run later: build scripts, git hooks,
  `.git/config`, editor tasks. Review changes before running anything on the Mac.
- **Allowed hosts can receive data.** Anything the agent can read can be sent to a host you allowed, for instance as a gist.
  The decision is by host name only: a host on a shared CDN can give access to other sites on the same CDN.
- **A host you name exactly may be in your local network.** Whoever controls its DNS can point it there. Wildcards cannot.
- **API access is usable.** The agent cannot read the key, but it can spend money with it. Only the endpoints for messages and
  models work.
- **Shared sessions are writable.** With `syncClaudeSession`, the agent can change that project's folder in `~/.claude`.
