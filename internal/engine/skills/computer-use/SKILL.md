---
name: computer-use
description: Operate an authorized desktop window using Cua Driver in the background, inspect accessibility trees and capture window images without taking over the user's mouse.
---
# Computer Use

Use Magterm's node discovery first. If the target lists Cua Driver, call nodes with action=describe, capability=cua-driver, node=local and an operation to obtain its usage and parameters.

Prefer the approved local Cua Driver MCP binding via exec(capability="cua-driver", operation="list_windows", arguments={}). If no proxy is approved but the user has authorized native shell and desktop operations, use exec argv=["cua-driver","list-tools"], then ["cua-driver","describe","list_windows"] and the CLI documented there.

1. Confirm the intended app, window and task with the user when ambiguous.
2. List windows, identify its PID and window ID, and get a fresh accessibility snapshot. Prefer text trees; request an image only when useful.
3. Use fresh AX element tokens. Use background delivery only; never automatically fall back to foreground. Respect host approvals and OS permissions.
4. Verify the actual state after each action. Do not claim an image was seen if only a text summary was returned.
5. Stop if the target cannot be identified, permissions are missing, or the background operation fails.

A skill is guidance, not permission to use a tool. Do not bypass approvals or read unrelated windows.
