const builtinSkillLabels = {
  "magterm-setup": { title: "帮我连接新电脑", desc: "告诉 AI 对方电脑的地址或网络情况，让 AI 自动帮你把另一台电脑、服务器或容器连进来。" },
  "computer-use": { title: "操控电脑桌面软件", desc: "让 AI 在后台查看软件窗口、截图、点按钮和输入文字，默认不会抢走你的鼠标。" },
  "agent-browser": { title: "自动操作网页浏览器", desc: "让 AI 打开网页、查资料、填表，并可直接使用你浏览器里已登录的网站状态。" }
};
export const skillDisplayInfo = (name, desc) => builtinSkillLabels[name] || { title: name, desc: desc || "" };
