---
name: magterm-setup
description: Provision, bind, verify or troubleshoot remote Mac, Linux, container or NAT-behind machines into Magterm over SSH or E2EE blind relay, check Cua Driver and Glass readiness, and relay only on-screen permission switches to the owner.
---
# Magterm Cross-Machine Setup & Fleet Onboarding

Onboard a target machine owned by the user into this Magterm gateway with zero unnecessary prompts, verify real command execution, and ask the human only for physical on-screen OS permission toggles or missing credentials.

## Ground Rules

- Confirm the target hostname/IP and OS with the user if ambiguous; never touch third-party machines on a shared network.
- Use non-interactive `ssh -o BatchMode=yes -o ConnectTimeout=5` and `sudo -n` only. Never guess passwords; if a password, 2FA code or macOS TCC switch is needed, call `exec(capability="human", operation="ask", arguments={"prompt": "..."})` and resume via `io(id="mcpjob-...")`.
- Prefer the lightest connection bridge that satisfies reachability:
  1. **Direct / VPN / Tailscale SSH (`reliable_ssh`)**: zero daemon required on the target; supports lossless streaming, PTY and remote `cua-driver mcp` over SSH stdio.
  2. **E2EE Blind Relay (`relay`)**: for machines behind NAT, dynamic IPs, laptops or containers; automatically races 150ms LAN/VPN direct TCP against `/v2/bridge` blind relay fallback under pinned Ed25519 TLS 1.3.

## Step 1: Probe Target Reachability & Runtime

Run from `local`:

```sh
ssh -o BatchMode=yes -o ConnectTimeout=5 <user>@<host> 'uname -srm; command -v magterm python3 node cua-driver glass 2>/dev/null || true'
```

- If SSH succeeds on a stable LAN/Tailscale/public host and no NAT callback is needed, register the node as `reliable_ssh`.
- If the target has no inbound SSH when roaming (or lives inside a container without sshd), issue a `mtjoin1_` invitation via the gateway API (`/api/v1/poly-join`) or install the `magterm` release binary on the target.

## Step 2: Install or Update `magterm` Daemon (When Full Node or Relay Needed)

Fetch the matching release archive from `https://github.com/xuciro-commits/magterm/releases/latest` (`darwin-arm64`, `linux-amd64`, or `linux-arm64`), verify the binary runs (`magterm version`), and install the user background service (`magterm install` — runs as current user, never root).

For zero-binary containers or restricted hosts, run the polymorphic Python 3 or Node.js agent command bound to the active blind relay (`~/.magterm/relay.url`).

## Step 3: Consolidated Node Permissions & Desktop Readiness (macOS / Linux)

On macOS targets, run a conservative, zero-popup permission check up front so common Privacy & Security switches can be reviewed in one pass instead of interrupting tasks piecemeal:

```sh
ssh -o BatchMode=yes <user>@<host> 'magterm permissions 2>/dev/null || true; /opt/homebrew/bin/cua-driver permissions status 2>/dev/null || cua-driver permissions status 2>/dev/null || echo cua-not-installed'
```

- Inspect `items` (`state`: `"granted" | "not_verified" | "unknown"` — never treat `"not_verified"` or `"unknown"` on the indirect Full Disk Access probe as proof of explicit refusal) and ask the owner once via `exec(capability="human", operation="ask", ...)` only for switches the intended workload actually needs:
  1. **Protected Folder / Disk Work (`full_disk_access`, `tier="recommended"`)**: Suggest **System Settings -> Privacy & Security -> Full Disk Access** (`magterm permissions --open full_disk_access`) to reduce repeated Desktop/Documents/Downloads prompts (note: does not replace Automation/AppleEvents, Local Network, or Removable Volume prompts).
  2. **Optional GUI Automation (`accessibility`, `screen_capture`, `tier="optional_desktop"`)**: Request only when desktop UI control or screen capture is needed (`magterm permissions --open accessibility` / `--open screen_capture` or `cua-driver permissions grant`).
- If `glass` (`~/.glass/bin/glass`) is installed, run `glass status --json` to confirm optional 20ms browser visual takeover readiness.

## Step 4: Verify Real Execution Loop

1. Call `nodes()` and confirm the new node shows `state=online` with real latency and transport diagnostics.
2. Run a real verification command `exec(node="<name>", command="uname -a && pwd")` and, on macOS desktop nodes, `nodes(action="describe", node="<name>", capability="cua-driver")`.
3. Report the node name, active transport path (direct vs relay), RTT, and any remaining on-screen permission step.
