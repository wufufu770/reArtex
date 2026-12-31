// 字典（唯一文案表）。
//
// 现状与边界（如实登记）：
//   - 本仓前端没有任何 i18n 依赖（next-intl / i18next / react-intl 全无），且 CI
//     走静态导出（output: "export"）——所以框架自建、零依赖、纯客户端。
//   - 本批只抽取**集中管理点**的文案：侧边栏导航（7 组 + 35 项）、搜索弹窗、
//     布局偏好面板。页面级散点文案（app/ 与 components/ 下上万处中文串）**未**
//     抽取——那是逐页迁移，不是一次提交能做完的事，也不该在一次提交里假装做完。
//   - 主题预设名（THEME_PRESET_OPTIONS）与字体名（fontOptions）来自各自注册表，
//     属数据不属文案，本批**未**抽取。
//
// 「默认语言 zh 逐字等于改造前文案」是硬约束：改造前面板与搜索弹窗本来就是英文
// 原文、导航是中文，所以 zh 字典里 panel.*/search.* 就是那些英文串——不是漏译，
// 是保证默认部署零行为变化。切到 en 才是新能力（导航 35 项 + 面板里 4 处中文串
// 翻成英文）。
//
// 键命名：nav.group.<分组 id> / nav.<条目 id>（id 是 sidebar-items.ts 的稳定
// 标识，不随文案改动）；面板类用 panel.*；搜索用 search.*。

export type Locale = "zh" | "en";

export const LOCALES: readonly Locale[] = ["zh", "en"];

export const LOCALE_LABELS: Record<Locale, string> = {
  zh: "中文",
  en: "English",
};

const zh = {
  // ── 侧边栏分组 ────────────────────────────────────────────────
  "nav.group.1": "工作台",
  "nav.group.2": "测试执行",
  "nav.group.3": "资产与发现",
  "nav.group.4": "知识与策略",
  "nav.group.5": "治理",
  "nav.group.6": "Personal Agent",
  "nav.group.7": "系统",
  // ── 侧边栏条目（35 项）────────────────────────────────────────
  "nav.dashboard": "仪表盘",
  "nav.chat": "对话",
  "nav.tasks": "任务",
  "nav.workspace": "工作空间",
  "nav.traffic": "流量与代理",
  "nav.commands": "工具执行",
  "nav.idscan": "离线身份扫描",
  "nav.miniprogram": "小程序渗透",
  "nav.edge-exploration": "偏锋探索",
  "nav.peak-search": "尖峰探索",
  "nav.findings": "发现",
  "nav.assets": "资产",
  "nav.sync": "资产同步",
  "nav.business-graph": "业务建模",
  "nav.intel": "情报与监控",
  "nav.strategies": "策略库",
  "nav.nuclei": "Nuclei 库",
  "nav.memory": "记忆治理",
  "nav.graph": "链路图谱",
  "nav.sod": "职责分离",
  "nav.intercept": "拦截中心",
  "nav.self-evolve": "自进化 RSI",
  "nav.logs": "日志",
  "nav.reports": "报告中心",
  "nav.personal": "Personal Agent",
  "nav.llm": "LLM",
  "nav.llm-records": "LLM 录制",
  "nav.recon-sources": "测绘源",
  "nav.agents": "Agent",
  "nav.mcp": "MCP 中心",
  "nav.skills": "Skill",
  "nav.tools": "工具",
  "nav.devices": "设备测试",
  "nav.notify": "通知推送",
  "nav.settings": "系统配置",
  // ── 搜索弹窗（改造前即英文原文）───────────────────────────────
  "search.button": "Search",
  "search.placeholder": "Search dashboards, users, and more…",
  "search.empty": "No results found.",
  "search.other": "Other",
  // ── 布局偏好面板 ──────────────────────────────────────────────
  "panel.aria": "布局偏好设置",
  "panel.title": "Preferences",
  "panel.subtitle": "Customize your dashboard layout preferences.",
  "panel.themePreset": "Theme Preset",
  "panel.themePreset.placeholder": "Preset",
  "panel.fonts": "Fonts",
  "panel.fonts.placeholder": "Select font",
  "panel.themeMode": "Theme Mode",
  "panel.themeMode.light": "Light",
  "panel.themeMode.dark": "Dark",
  "panel.themeMode.system": "System",
  "panel.themeMode.lightAria": "Toggle light",
  "panel.themeMode.darkAria": "Toggle dark",
  "panel.themeMode.systemAria": "Toggle system",
  "panel.pageLayout": "Page Layout",
  "panel.pageLayout.centered": "Centered",
  "panel.pageLayout.full-width": "Full Width",
  "panel.pageLayout.centeredAria": "Toggle centered",
  "panel.pageLayout.full-widthAria": "Toggle full-width",
  "panel.navbarBehavior": "Navbar Behavior",
  "panel.navbarBehavior.sticky": "Sticky",
  "panel.navbarBehavior.scroll": "Scroll",
  "panel.navbarBehavior.stickyAria": "Toggle sticky",
  "panel.navbarBehavior.scrollAria": "Toggle scroll",
  "panel.sidebarStyle": "Sidebar Style",
  "panel.sidebarStyle.inset": "Inset",
  "panel.sidebarStyle.sidebar": "Sidebar",
  "panel.sidebarStyle.floating": "Floating",
  "panel.sidebarStyle.insetAria": "Toggle inset",
  "panel.sidebarStyle.sidebarAria": "Toggle sidebar",
  "panel.sidebarStyle.floatingAria": "Toggle floating",
  "panel.sidebarCollapse": "Sidebar Collapse Mode",
  "panel.sidebarCollapse.icon": "Icon",
  "panel.sidebarCollapse.offcanvas": "OffCanvas",
  "panel.sidebarCollapse.iconAria": "Toggle icon",
  "panel.sidebarCollapse.offcanvasAria": "Toggle offcanvas",
  "panel.navEntries": "导航入口",
  "panel.showAll": "恢复全部显示",
  "panel.resetOrder": "恢复默认排序",
  "panel.restoreDefaults": "Restore Defaults",
  "panel.language": "界面语言",
  "panel.dragHandle": "拖动调整顺序",
} as const;

export type DictKey = keyof typeof zh;

// en 必须与 zh 同键（Record<DictKey, string> 在编译期钉住，漏译即红）。
const en: Record<DictKey, string> = {
  "nav.group.1": "Workbench",
  "nav.group.2": "Testing",
  "nav.group.3": "Assets & Findings",
  "nav.group.4": "Knowledge & Strategy",
  "nav.group.5": "Governance",
  "nav.group.6": "Personal Agent",
  "nav.group.7": "System",
  "nav.dashboard": "Dashboard",
  "nav.chat": "Chat",
  "nav.tasks": "Tasks",
  "nav.workspace": "Workspace",
  "nav.traffic": "Traffic & Proxy",
  "nav.commands": "Tool Execution",
  "nav.idscan": "Offline Identity Scan",
  "nav.miniprogram": "Mini-Program Pentest",
  "nav.edge-exploration": "Edge Exploration",
  "nav.peak-search": "Peak Exploration",
  "nav.findings": "Findings",
  "nav.assets": "Assets",
  "nav.sync": "Asset Sync",
  "nav.business-graph": "Business Modeling",
  "nav.intel": "Intel & Monitoring",
  "nav.strategies": "Strategy Library",
  "nav.nuclei": "Nuclei Library",
  "nav.memory": "Memory Governance",
  "nav.graph": "Link Graph",
  "nav.sod": "Separation of Duties",
  "nav.intercept": "Intercept Center",
  "nav.self-evolve": "Self-Evolution (RSI)",
  "nav.logs": "Logs",
  "nav.reports": "Report Center",
  "nav.personal": "Personal Agent",
  "nav.llm": "LLM",
  "nav.llm-records": "LLM Recordings",
  "nav.recon-sources": "Recon Sources",
  "nav.agents": "Agents",
  "nav.mcp": "MCP Center",
  "nav.skills": "Skills",
  "nav.tools": "Tools",
  "nav.devices": "Device Testing",
  "nav.notify": "Notifications",
  "nav.settings": "System Settings",
  "search.button": "Search",
  "search.placeholder": "Search dashboards, users, and more…",
  "search.empty": "No results found.",
  "search.other": "Other",
  "panel.aria": "Layout preferences",
  "panel.title": "Preferences",
  "panel.subtitle": "Customize your dashboard layout preferences.",
  "panel.themePreset": "Theme Preset",
  "panel.themePreset.placeholder": "Preset",
  "panel.fonts": "Fonts",
  "panel.fonts.placeholder": "Select font",
  "panel.themeMode": "Theme Mode",
  "panel.themeMode.light": "Light",
  "panel.themeMode.dark": "Dark",
  "panel.themeMode.system": "System",
  "panel.themeMode.lightAria": "Toggle light",
  "panel.themeMode.darkAria": "Toggle dark",
  "panel.themeMode.systemAria": "Toggle system",
  "panel.pageLayout": "Page Layout",
  "panel.pageLayout.centered": "Centered",
  "panel.pageLayout.full-width": "Full Width",
  "panel.pageLayout.centeredAria": "Toggle centered",
  "panel.pageLayout.full-widthAria": "Toggle full-width",
  "panel.navbarBehavior": "Navbar Behavior",
  "panel.navbarBehavior.sticky": "Sticky",
  "panel.navbarBehavior.scroll": "Scroll",
  "panel.navbarBehavior.stickyAria": "Toggle sticky",
  "panel.navbarBehavior.scrollAria": "Toggle scroll",
  "panel.sidebarStyle": "Sidebar Style",
  "panel.sidebarStyle.inset": "Inset",
  "panel.sidebarStyle.sidebar": "Sidebar",
  "panel.sidebarStyle.floating": "Floating",
  "panel.sidebarStyle.insetAria": "Toggle inset",
  "panel.sidebarStyle.sidebarAria": "Toggle sidebar",
  "panel.sidebarStyle.floatingAria": "Toggle floating",
  "panel.sidebarCollapse": "Sidebar Collapse Mode",
  "panel.sidebarCollapse.icon": "Icon",
  "panel.sidebarCollapse.offcanvas": "OffCanvas",
  "panel.sidebarCollapse.iconAria": "Toggle icon",
  "panel.sidebarCollapse.offcanvasAria": "Toggle offcanvas",
  "panel.navEntries": "Navigation Entries",
  "panel.showAll": "Show All Entries",
  "panel.resetOrder": "Restore Default Order",
  "panel.restoreDefaults": "Restore Defaults",
  "panel.language": "Language",
  "panel.dragHandle": "Drag to reorder",
};

export const dictionaries: Record<Locale, Record<DictKey, string>> = { zh, en };

/**
 * translate 取字典值；键缺失时回落到 fallback（缺省=键名本身）。
 * fallback 的存在是为了让「字典还没抽到的文案」保持原样——抽取是渐进的，
 * 未抽取处不能因为框架上线而变成裸键名。
 */
export function translate(locale: Locale, key: string, fallback?: string): string {
  const dict = dictionaries[locale] as Record<string, string>;
  const hit = dict[key];
  if (typeof hit === "string") return hit;
  return fallback ?? key;
}
