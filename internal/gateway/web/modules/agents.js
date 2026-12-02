export const localGuides = {
  gemini: ["Gemini", "本机软件自动接入", "/icons/gemini-color.svg", false],
  claude: ["Claude 桌面版", "本机软件自动接入", "/icons/claude-color.svg", false],
  codex: ["Codex", "命令行与桌面端自动接入", "/icons/codex-color.svg", true],
  cursor: ["Cursor", "编辑器自动接入", "/icons/cursor.svg", false, true],
  vscode: ["VS Code", "编辑器自动接入", "/icons/vscode.svg", false, true]
};
export const isLocal = p => Object.prototype.hasOwnProperty.call(localGuides, p);

export const agentPresets = [
  { key: "codex", provider: "codex", defaultId: "codex", title: "Codex", ver: "桌面版与命令行", icon: "/icons/codex-color.svg", tile: true, hint: "未开启 · 打开右侧开关即可自动配置好 Codex" },
  { key: "claude-code", provider: "claude", defaultId: "claude-code", title: "Claude Code", ver: "命令行工具", icon: "/icons/claudecode-color.svg", tile: true, hint: "未开启 · 打开右侧开关即可自动接入 Claude Code" },
  { key: "claude", provider: "claude", defaultId: "claude-desktop", title: "Claude Desktop", ver: "桌面软件", icon: "/icons/claude-color.svg", hint: "未开启 · 打开右侧开关即可自动写入桌面版配置" },
  { key: "gemini", provider: "gemini", defaultId: "gemini", title: "Gemini", ver: "本机桌面版与命令行", icon: "/icons/gemini-color.svg", hint: "未开启 · 打开右侧开关即可一键接入本机 Gemini" },
  { key: "antigravity", provider: "cursor", defaultId: "antigravity", title: "Antigravity", ver: "开发工具", icon: "/icons/antigravity-color.svg", hint: "未开启 · 打开右侧开关即可自动配置接入" },
  { key: "cursor", provider: "cursor", defaultId: "cursor", title: "Cursor", ver: "代码编辑器", icon: "/icons/cursor.svg", mono: true, hint: "未开启 · 打开右侧开关即可自动接入 Cursor" },
  { key: "vscode", provider: "vscode", defaultId: "vscode", title: "VS Code", ver: "代码编辑器", icon: "/icons/vscode.svg", mono: true, hint: "未开启 · 打开右侧开关即可自动接入 VS Code" },
  { key: "opencode", provider: "claude", defaultId: "opencode", title: "OpenCode", ver: "命令行工具", icon: "/icons/opencode.svg", mono: true, hint: "未开启 · 打开右侧开关即可生成连接配置" },
  { key: "zed", provider: "claude", defaultId: "zed", title: "Zed", ver: "代码编辑器", icon: "/icons/zed.svg", mono: true, hint: "未开启 · 打开右侧开关即可自动配置 Zed" },
  { key: "chatgpt", provider: "chatgpt", defaultId: "chatgpt", title: "ChatGPT", ver: "网页与桌面版", icon: "/icons/openai.svg", mono: true, hint: "未开启 · 需填入 OpenAI 隧道编号与密钥" },
  { key: "remote-mcp", provider: "generic", defaultId: "remote-mcp", title: "网页版或跨网 AI（标准远程 MCP）", ver: "支持网页版 Claude / Gemini 等外网连入", icon: "", hint: "未开启 · 打开右侧开关即可生成专属远程连接网址" }
];
