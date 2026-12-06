import {
  Activity,
  Ban,
  BellRing,
  Blocks,
  Bot,
  Brain,
  Bug,
  Cable,
  ClipboardList,
  Coins,
  Compass,
  FileText,
  FolderKanban,
  FolderOpen,
  FolderSync,
  GitCompareArrows,
  GitFork,
  Globe,
  History,
  LayoutDashboard,
  LibraryBig,
  ListChecks,
  type LucideIcon,
  MessageSquare,
  Network,
  Plug,
  Radar,
  Radio,
  RefreshCcw,
  ScanSearch,
  ScrollText,
  Settings2,
  ShieldAlert,
  ShieldCheck,
  Smartphone,
  Sparkles,
  Target,
  Telescope,
  Terminal,
  UserRound,
  Users,
  Waypoints,
  Wrench,
} from "lucide-react";

export type NavBadge = "new" | "soon";

export interface NavSubItem {
  id: string;
  title: string;
  url: string;
  icon?: LucideIcon;
  badge?: NavBadge;
  disabled?: boolean;
  newTab?: boolean;
}

interface NavItemBase {
  id: string;
  title: string;
  icon?: LucideIcon;
  badge?: NavBadge;
  disabled?: boolean;
  newTab?: boolean;
}

export interface NavMainLinkItem extends NavItemBase {
  url: string;
  subItems?: never;
}

export interface NavMainParentItem extends NavItemBase {
  subItems: NavSubItem[];
}

export type NavMainItem = NavMainLinkItem | NavMainParentItem;

export interface NavGroup {
  id: number;
  label?: string;
  items: NavMainItem[];
}

export const sidebarItems: NavGroup[] = [
  {
    id: 1,
    label: "功能",
    items: [
      { id: "dashboard", title: "仪表盘", url: "/dashboard", icon: LayoutDashboard },
      { id: "chat", title: "对话", url: "/chat", icon: MessageSquare },
      { id: "tasks", title: "任务", url: "/function/tasks", icon: Target },
      { id: "task-hall", title: "任务大厅", url: "/task-hall", icon: Users },
      // J-02（0.15.220）Personal Agent 三面：Owner 今日视图 / 项目 / 目标。
      // 只承载渗透测试项目，不出现通用任务、日程、邮件入口。
      { id: "personal", title: "Personal Agent", url: "/function/personal", icon: UserRound },
      { id: "personal-projects", title: "渗透项目", url: "/function/projects", icon: FolderKanban },
      { id: "personal-objectives", title: "项目目标", url: "/function/objectives", icon: ListChecks },
      { id: "personal-delegations", title: "委派监控", url: "/function/delegations", icon: Waypoints },
      // J-06（0.15.224）Token Intelligence：用量/缓存/预算可视化（只读，无改预算入口）。
      { id: "token-intel", title: "Token 用量", url: "/function/token", icon: Coins },
      { id: "legacy", title: "传承图", url: "/legacy", icon: History },
      // K-04（0.15.230）工作链接浏览器：会话/任务/探索/发现/资产的只读聚合图（G6）。
      { id: "worklink", title: "工作链接", url: "/worklink", icon: GitFork },
      { id: "strategies", title: "策略库", url: "/strategies", icon: LibraryBig },
      { id: "sod", title: "职责分离", url: "/sod", icon: ShieldCheck },
      { id: "findings", title: "发现", url: "/function/findings", icon: Bug },
      { id: "traffic", title: "流量", url: "/function/traffic", icon: Activity },
      // L-04（0.15.242）MITM 中心：按项目代理启停/CA 指引/实时流量；工作台在 /mitm/webfuzz。
      { id: "mitm", title: "MITM 中心", url: "/mitm", icon: Cable },
      { id: "commands", title: "工具执行", url: "/function/commands", icon: Terminal },
      { id: "llm-records", title: "LLM 录制", url: "/function/llm-records", icon: Radio },
      { id: "assets", title: "资产", url: "/function/assets", icon: Network },
      // K-05（0.15.231）离线身份扫描：指纹比对资产库 + 流量录制覆盖率 + 人工复核（不出网）。
      { id: "idscan", title: "离线身份扫描", url: "/idscan", icon: ScanSearch },
      { id: "business-graph", title: "业务建模", url: "/function/business-graph", icon: Waypoints },
      { id: "biz-diffs", title: "差异面板", url: "/function/business-graph/diffs", icon: GitCompareArrows },
      { id: "edge-exploration", title: "偏锋探索", url: "/function/pianfeng", icon: Compass },
      { id: "miniprogram", title: "小程序渗透", url: "/function/miniprogram", icon: Smartphone },
      { id: "sync", title: "资产同步", url: "/function/sync", icon: FolderSync },
      { id: "workspace", title: "工作空间", url: "/function/workspace", icon: FolderOpen },
      { id: "peak-search", title: "尖峰探索", url: "/function/peak-search", icon: Telescope },
      // K-01（0.15.226）Nuclei POC 库：模板检索/订阅源管理/同步记录（只读引用面）。
      { id: "nuclei", title: "Nuclei 库", url: "/nuclei", icon: Radar },
    ],
  },
  {
    id: 2,
    label: "系统",
    items: [
      { id: "llm", title: "LLM", url: "/system/llm", icon: Brain },
      // K-02（0.15.228）测绘源管理：凭据/验证/启停（验证通过才挂载 agent 查询工具）。
      { id: "recon-sources", title: "测绘源", url: "/system/recon", icon: Globe },
      { id: "agents", title: "Agent", url: "/system/agents", icon: Bot },
      { id: "mcp", title: "MCP", url: "/system/mcp", icon: Plug },
      // K-03（0.15.229）MCP 与插件中心：聚合读面+插件注册表+同源前端挂载点。
      { id: "mcp-center", title: "MCP 插件中心", url: "/mcp", icon: Blocks },
      { id: "skills", title: "Skill", url: "/system/skills", icon: Sparkles },
      { id: "tools", title: "工具", url: "/system/tools", icon: Wrench },
      // K-10（0.15.236）设备测试：Android/iOS 登记+能力调用（未 root/未越狱置灰不可调用）。
      { id: "devices", title: "设备测试", url: "/system/devices", icon: Smartphone },
      { id: "notify", title: "通知推送", url: "/system/notify", icon: BellRing },
      { id: "memory", title: "记忆治理", url: "/system/memory", icon: Brain },
      { id: "self-evolve", title: "自进化 RSI", url: "/system/self-evolve", icon: RefreshCcw },
      { id: "intercept", title: "拦截规则", url: "/system/intercept", icon: ShieldAlert },
      { id: "asset-intercept", title: "资产拦截", url: "/system/intercept/assets", icon: Ban },
      { id: "approvals", title: "审批记录", url: "/system/intercept/approvals", icon: ClipboardList },
      { id: "logs", title: "日志", url: "/system/logs", icon: ScrollText },
      { id: "reports", title: "报告中心", url: "/system/reports", icon: FileText },
      { id: "settings", title: "系统配置", url: "/system/settings", icon: Settings2 },
    ],
  },
];
