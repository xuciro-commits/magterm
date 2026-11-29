---
name: computer-use
description: Operate desktop windows in the background using Cua Driver, inspect accessibility trees and capture window images without taking over the mouse.
---
# Computer Use

Call `nodes(action="discover")` first. When `cua-driver` is listed on the target node, call `nodes(action="describe", capability="cua-driver", node="local", operation="get_window_state")` to inspect parameters.

Use the native MCP proxy `exec(capability="cua-driver", operation="list_windows", arguments={})` when `proxy_allowed` is true; otherwise invoke `exec(argv=["cua-driver", "list-tools"])` and the CLI subcommands directly.

1. Clarify the target application or window only when the task itself is ambiguous.
2. Call `list_windows` to locate `pid` and `window_id`, then read a fresh accessibility tree via `get_window_state` (`include_screenshot=false` first; request screenshots only when visual layout matters).
3. Pass fresh AX `element_token` values with `delivery_mode="background"` so the user's cursor and active focus remain undisturbed.
4. Re-check window state after mutating actions, and claim visual inspection only when an actual `ImageContent` block is returned.
