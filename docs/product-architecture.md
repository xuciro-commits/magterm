# Magterm — Universal Agent Execution Gateway

Status: concise English architectural summary (authoritative 6-part Chinese product & system contract suite: [docs/design/README.md](design/README.md)). Existing five execution primitives remain compatible. v0.8.2–v0.8.3 implement the node capability library, local Cua Driver MCP proxy, standard SEP-2640 Skills transport, and zero-friction local client wiring/restart. Generic on-demand downstream MCP proxy and reversible stash uninstall are scheduled for v0.9.

## Product boundary

Magterm gives an authorized agent access to execution environments as if they were local, without pretending remote paths, processes, credentials or GUI state are identical. It is a gateway, not an agent host, model gateway, IDE, workflow engine or replacement OS.

Three participants: Agent (decision/context), Gateway (access/discovery/routing/transport), Terminal (execution and state). The gateway machine is also an execution terminal named `local`, with the same logical node contract as SSH or other remote nodes. Gateway management and execution authorization are separate even when colocated.

## Ownership and placement

| Object | Agent | Gateway | Terminal / service |
|---|---|---|---|
| Model and conversation | Owns | Never impersonates model context | No ownership |
| Shell/PTY | Invokes | Authenticates/routes/streams | Owns process, cwd, env and filesystem |
| CLI | Selects | Indexes approved command contracts | Owns installation, version and execution |
| MCP server | May connect directly | May run shared services or proxy approved downstream services | Node-bound MCP runs where its state and credentials live |
| Skill | Loads and interprets; may have private skills | Registers, indexes, caches, serves shared or remote skills | Owns tool-specific skills and source files where appropriate |
| Resources | Reads | Authorizes and proxies typed content | Owns source data |
| Credentials | Owns its client identity | Owns connection grants and secrets for its own services | Owns node and application credentials |

An agent-local MCP/Skill is not automatically exposed to other agents. Import is explicit. Gateway shared skills are authoritative only for gateway-owned content; terminal-owned skills remain authoritative at the terminal. No implicit synchronization of entire home directories. A gateway can also expose external services without pretending they are local binaries.

MCP is the capability protocol, not the model's context itself. Skills are instructions plus optional resources/scripts; they must not grant execution rights. An MCP server may offer tools, resources and prompts; SEP-2640 Skills over MCP adds skill discovery and manifest/resource retrieval. The host decides what to load into the model context. Legacy clients need explicit discovery fallback. Reference: https://github.com/modelcontextprotocol/ext-skills and https://github.com/modelcontextprotocol/modelcontextprotocol/blob/main/seps/2640-skills-extension.md.

## Logical layers inside the gateway (not additional deployed services)

1. **Ingress:** local stdio and scoped remote MCP, authenticated management HTTP; desktop and Web share the same management backend.
2. **Control plane:** Agent registry, Node registry, Capability registry with MCP/CLI/Skill views, policy, health, audit. One authoritative source for each object.
3. **Data plane:** existing exec/session/io/jobs/nodes; node routing; typed MCP proxy; resource reads; stream and connection recovery. Preserve native execution, process semantics, cancellation and MCP content.
4. **Transport adapters:** local, SSH, reliable SSH, Tailscale, MCP stdio/HTTP. These are not independent product layers or mandatory remote services.

Terminal-specific MCP stdio can be spawned through an authorized local or SSH transport with stdout reserved for protocol frames and stderr for diagnostics. HTTP MCP is routed to a configured authenticated endpoint. Do not flatten MCP requests into shell text or flatten typed results to stdout. Keep protocol sessions, cancellation, tool errors, resources and notifications intact. Restrict client/server capabilities to the intersection of supported, approved features; never silently claim unsupported sampling or elicitation.

## Capability model (initial registry implemented)

One catalog with separate ownership and binding. A capability descriptor has stable ID, kind (cli/mcp/skill), display name, description, source origin, version/revision, owner, schema/manifest references. A binding has capability ID, node or endpoint, adapter, availability/last probe, credential reference (not secret), and explicit grant. A skill can reference multiple capabilities; dependency and version checks must not install or execute scripts without authorization.

Examples:
- `cua-driver` on local and macserver: distinct installations, permissions, version and process state, same logical capability family.
- `company/engineering` skill: gateway-owned, served on request.
- `github` MCP: gateway-managed shared service or explicitly bound external endpoint.

Do not scan arbitrary agent configs, tokens, home directories or expose discovered services until the owner approves. Capability discovery is filtered by the requesting principal, workspace, target node and grant. Discovery cache entries are scoped and invalidated by revision, node availability, grant change and service schema change.

## Product matrix

| Surface | Status today | Target |
|---|---|---|
| Agents | local stdio clients, remote tunnel, client grants | consistent identity, connectivity and capabilities |
| Terminals | local/SSH nodes, status, workspaces | symmetric node contract, OS/runtime inventory, capability bindings |
| Sessions | exec/PTY/jobs/io, stream recovery | history, live streams, cancellation and provenance |
| Capabilities | built-in CLI catalog, node bindings, explicit local Cua MCP grants, compatibility evidence | approved CLI/MCP/Skill catalog, typed route and lifecycle |
| Desktop | native macOS shell being implemented | default native window, tray, real status, independent service lifetime |
| Web | existing loopback control plane | retain feature parity and browser fallback |
| Security | workspace/program/PTY/node/ingress grants | per-capability authorization for brokered calls, audit and explicit credential boundaries |

Important: an unrestricted native Shell on a node can invoke installed programs itself. A capability-level deny in the MCP broker is not a security sandbox for unrestricted Shell. Strong isolation requires restricted execution identity, program policy or OS-level containment. Terminal access must be treated as equivalent to its actual OS authority.

## Protocol strategy

Preserve the five original MCP execution primitives. Add discovery and descriptor retrieval without eagerly enumerating every downstream tool. For capable hosts implement standards-native tools/resources/skills and preserve typed results; for incompatible hosts provide a small discover/describe/invoke fallback with explicit schema. Do not invent a parallel Skill format; use Agent Skills and the supported MCP extension. Test both local and remote transports; report unsupported extension negotiation honestly. Avoid binding a model's global context to one implicit current node.

## Phases and acceptance

- P0 Desktop: signed app host, bird branding, native tray left popover/right menu, system WebView, browser fallback. UI exit cannot terminate the daemon or jobs. Verify native launch, menu interactions, TCC continuity and live gateway.
- P1 Registry: authorized descriptors and node bindings; Cua Driver first generic capability, node-specific probe; discover/describe with deterministic filters and explicit unknown/offline states.
- P2 MCP proxy: approved stdio/HTTP connections, schema cache, namespacing, typed image/resource/structured results; lifecycle, cancellation, auth and audit. Verify Cua window image reaches a compatible MCP client as image content.
- P3 Skills: gateway- and node-owned Skill sources, versioned manifests, resources and compatibility fallback; verify progressive disclosure, dependency references and revocation.
- P4 Fleet and desktop UX: real Agent→Gateway→Terminal graph, node and capability availability, live activity, minimal idle resource usage.

Do not restart or replace the active daemon during a live remote editing session without a verified recovery path. Keep desktop presentation isolated from transport and security.


## v0.8.2 resource library

The UI uses Magpie's Library interaction pattern (local reference revision 700f412, libHead, serverRow, openByAgent): category tabs, concise resource rows, node selection, enable switches, per-Agent assignment and expandable details. The underlying contract is Magterm's own execution protocol, not Magpie's file/config distribution. User-facing labels express resource availability rather than protocol internals; schemas and instructions are in an advanced disclosure.

Discovery is available via nodes() and nodes(action=discover/describe), plus MCP server Instructions and tool descriptions. Built-in descriptors are trusted code; bindings, explicit Cua grants and administrator-confirmed compatibility reports are persisted in SQLite. Local Cua uses a bounded per-actor stdio lease (90-second idle timeout), a background-only operation subset, typed MCP forwarding, audit and revalidation of node/workspace/actor grants. Arbitrary CLI access remains governed by existing Shell policy; this is not an OS sandbox. CLI discovery is filtered by full Shell and node grant; no blanket auto-grant of native proxy.

Prepared payload counters are volatile, separate from actual client verification. The prior v0.8.1 ChatGPT image test succeeded; the Gemini Mac client returned only text to its model despite the stdio wire containing ImageContent. This is a client compatibility observation, not proof of a permanent limitation. No server-side inference of model receipt. The current library supports built-in CLI entries and the local Cua adapter, not arbitrary custom MCP servers, HTTP downstream proxy, remote stdio proxy, or Skills distribution.

## v0.8.3 — standard Skills transport

Reference: official Magpie main 069cbe34 (fast-forward from 700f412, 797 commits). The latest Magpie library includes remote skill retrieval (get_skill), pull script distribution, remote change notifications, and more granular MCP server idle/timeout policy. Magterm uses the official Skills extension instead of inventing a new remote skill transport.

The implemented gateway-owned skill library imports reviewed, immutable file snapshots into SQLite, with server-scoped identity, complete SHA-256 manifests, independent enable and explicit per-client assignment. No original source files are changed. The built-in computer-use skill is guidance, not a capability grant. The UI exposes Skills alongside MCP servers and programs; advanced protocol details stay hidden. Import is default-off, paths are validated, no scripts are executed by import/read.

The existing MCP server advertises io.modelcontextprotocol/skills and resources, implements skills/list (paginated), skills/get and resources/read, plus normal resource discovery of assigned skill roots. Cache hints are private and immediately stale; actual reads recheck current authorization. Optional resources/directory/read is not advertised. Older hosts use nodes(action=skills/list|skills/get|skills/read) with uri/cursor. The same dispatch is used by both named stdio and scoped HTTP. No host activation or model receipt is inferred from a read.

Current limits: 512 files and 16 MiB total; 4 MiB per file due to the current gateway JSON transport. Imported packages are snapshots, not live directory links. Arbitrary downstream MCP registration, remote node skill discovery, project override policy, Agent-native configuration writeback, optional directory reads and client-side extension activation verification are subsequent work. Do not claim support for those features until their own E2E tests pass.
