# QuickRun

Local-first execution gateway. Go modular monolith, official MCP Go SDK,
embedded web UI, pure-Go SQLite. No Python, Node, Docker or external DB at runtime.

## Quick start (macOS)

```sh
make build
./bin/quickrun serve
# In another terminal
./bin/quickrun token
./bin/quickrun dashboard
```

The dashboard opens http://127.0.0.1:18780. Paste the local administrator token.
Or register a trusted project and create a client credential using the CLI:

```sh
./bin/quickrun workspace add example /absolute/project/path --programs git,go,make
./bin/quickrun client add gemini-local example
./bin/quickrun exec example -- git status -sb
```

Only explicit `--shell` enables arbitrary shell syntax for a workspace.
Client tokens are returned once and stored as SHA-256 hashes.
For stdio MCP, configure a client to launch the absolute path of `bin/quickrun`
with argument `mcp` and environment `QUICKRUN_TOKEN` containing its issued token.
For Streamable HTTP MCP, use http://127.0.0.1:18780/mcp with
Authorization: Bearer CLIENT_TOKEN. A client without HTTP support can use stdio.
The adapter fails if the daemon is unavailable; it never executes locally as a fallback.
Existing cloud tunnel clients can launch the stdio adapter, subject to their own
connection and tool policy. No public listener or tunnel is created by QuickRun.

```sh
./bin/quickrun install  # user LaunchAgent on macOS; stable binary location
./bin/quickrun status
./bin/quickrun uninstall
```

Use either a manually started server or the LaunchAgent, not both.
The default data directory is ~/.quickrun, override QUICKRUN_HOME for isolated tests.
A custom loopback origin can be set with QUICKRUN_URL for clients and --addr for serve.

## Design

One daemon is the authority for workspace policy, authorization and job admission.
CLI, Web, HTTP MCP and stdio MCP share the same execution path.
SQLite WAL stores workspace/client/job metadata and audit events; bounded log files
store command output. A detached supervisor (same executable, worker subcommand)
owns each process group. Jobs survive a client disconnect and daemon restart while
the supervisor is alive; an expired heartbeat is marked lost, never silently retried.
The supervisor applies timeouts and cancellation; run/wait returns at most 25 seconds
and exposes the job ID for subsequent wait/logs. Default deadline 600s, max 7200s.
At most eight active jobs, 16 MiB stored output per job. Logs support byte offsets.
The UI refreshes output by polling. No interactive terminal yet.

## Trust boundary

This release is for one trusted OS user. A workspace/argv allowlist controls which
requests the gateway accepts, **not what an authorized subprocess can access**.
Programs such as Git, Go or Make can execute arbitrary code; shell mode grants the
local user's shell capability. Never give an untrusted party a token. For untrusted
code, use a dedicated least-privilege OS account and OS/container/VM isolation.
The gateway does not defeat an upstream client's sandbox, approval or tool policy.

Loopback-only binding, Host/Origin checks, bearer tokens, restrictive data directory,
explicit workspace authorization, no ambient environment injection from requests.
Revoking a client cancels its active jobs. Commands and output are sensitive data;
avoid secrets in command arguments. The local administrator can access all jobs.
Do not expose the daemon directly to the Internet. TLS, remote identity, explicit
approval flows, PTY, resource isolation, safe port/browser lifecycle and Windows
support are future work; no external tunnel implementation is included.

## Tests

`make test` — unit and HTTP authorization tests.
`make build` — pure Go binary.
`node scripts/smoke.mjs` — real isolated daemon, CLI/MCP/API execution, log output,
cross-workspace refusal, revocation, cancellation and daemon restart.

The smoke test can also exercise a real Chrome browser when QUICKRUN_PLAYWRIGHT
points to a package.json whose node_modules has @playwright/test installed.
