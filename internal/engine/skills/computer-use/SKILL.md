---
name: computer-use
description: Operate local and remote macOS desktop apps using Cua Driver batching (run_steps with structural diff), off-screen virtual displays (agent_display), resumable human handoffs, and optional Glass visual takeover.
---
# Computer Use

Call `nodes(action="discover")` first, or inspect full schemas with `nodes(action="describe", capability="cua-driver", node=NODE)` (pass `operation=NAME` for a single tool's input schema).

1. **Prefer Batched Actions & Structural Diffs (`run_steps`)**: Once you know the next sequence of clicks/fills/checks, execute them in a single `exec(node=NODE, capability="cua-driver", operation="run_steps", arguments={"steps":[...], "observe":{}})` call instead of step-by-step round-trips and sleeps. Use `wait_for` and `expect` predicates inside steps rather than fixed delays.
2. **Use Virtual Displays for Zero-Disturbance Work (`agent_display`)**: For multi-step background work, create an isolated virtual screen via `exec(node=NODE, capability="cua-driver", operation="agent_display", arguments={"action":"create"})` and move target windows onto its coordinates with `set_window_frame` so the owner's physical monitor, cursor, and 5-second keyboard/mouse courtesy window are never disturbed.
3. **Respect Password & Human Handoff Boundaries**: Password fields (`AXSecureTextField`) are redacted and blocked from plaintext writes. Whenever you hit a login password, SMS/authenticator 2FA code, CAPTCHA, or irreversible action, call `exec(node=NODE, capability="human", operation="ask"|"confirm", arguments={"prompt":"..."})` (or `capability="glass", operation="request_takeover"` when visual browser takeover helps) and collect the owner's reply via `io(id="mcpjob-...")`.
4. **Honest Visual Claims**: Request `include_screenshot=false` first when AX text suffices, and claim visual inspection only when an actual `ImageContent` payload is returned.
