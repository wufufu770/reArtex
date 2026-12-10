import {
  Activity,
  BellRing,
  Bot,
  Brain,
  Bug,
  Compass,
  FileText,
  FolderOpen,
  FolderSync,
  GitFork,
  Globe,
  LayoutDashboard,
  LibraryBig,
  type LucideIcon,
  MessageSquare,
  Network,
  Plug,
  Radar,
  Radio,
  RefreshCcw,
  Satellite,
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

// 0.17.86 侧边栏 IA 重组：45 项两大组 → 35 项七分类。同类功能合并到一个功能页
// （拦截中心/流量与代理/业务建模/链路图谱/Personal Agent/MCP 中心/情报与监控
// 七 hub，子面走页内页签导航，strategy-nav 同款模式）；Token 用量与任务大厅
// 两个独立面已按用户拍板删除（0.17.85）。分组是默认序，用户可自排（0.17.87）。
export const sidebarItems: NavGroup[] = [
  {
    id: 1,
    label: "工作台",
    items: [
      { id: "dashboard", title: "仪表盘", url: "/dashboard", icon: LayoutDashboard },
      { id: "chat", title: "对话", url: "/chat", icon: MessageSquare },
      { id: "tasks", title: "任务", url: "/function/tasks", icon: Target },
      { id: "workspace", title: "工作空间", url: "/function/workspace", icon: FolderOpen },
    ],
  },
  {
    id: 2,
    label: "测试执行",
    items: [
      // 0.17.86 重复面合并：流量记录（证据浏览）/MITM 代理/WebFuzz 工作台三入口
      // 合一（TrafficNav 页内页签，子面各自有地址）。
      { id: "traffic", title: "流量与代理", url: "/function/traffic", icon: Activity },
      { id: "commands", title: "工具执行", url: "/function/commands", icon: Terminal },
      // K-05（0.15.231）离线身份扫描：指纹比对资产库 + 流量录制覆盖率 + 人工复核（不出网）。
      { id: "idscan", title: "离线身份扫描", url: "/idscan", icon: ScanSearch },
      { id: "miniprogram", title: "小程序渗透", url: "/function/miniprogram", icon: Smartphone },
      { id: "edge-exploration", title: "偏锋探索", url: "/function/pianfeng", icon: Compass },
      { id: "peak-search", title: "尖峰探索", url: "/function/peak-search", icon: Telescope },
    ],
  },
  {
    id: 3,
    label: "资产与发现",
    items: [
      { id: "findings", title: "发现", url: "/function/findings", icon: Bug },
      { id: "assets", title: "资产", url: "/function/assets", icon: Network },
      { id: "sync", title: "资产同步", url: "/function/sync", icon: FolderSync },
      // 0.17.86：业务建模与其「差异面板」子面合一（BizNav 页内页签）。
      { id: "business-graph", title: "业务建模", url: "/function/business-graph", icon: Waypoints },
      // 0.17.86：CVE 情报流+组件监控两个孤儿路由合一挂回（IntelNav 页内页签；
      // 后端 cve-batch/monitor-poll 一直在跑，藏起来反而坏）。
      { id: "intel", title: "情报与监控", url: "/function/cve-feed", icon: Satellite },
    ],
  },
  {
    id: 4,
    label: "知识与策略",
    items: [
      { id: "strategies", title: "策略库", url: "/strategies", icon: LibraryBig },
      // K-01（0.15.226）Nuclei POC 库：模板检索/订阅源管理/同步记录（只读引用面）。
      { id: "nuclei", title: "Nuclei 库", url: "/nuclei", icon: Radar },
      { id: "memory", title: "记忆治理", url: "/system/memory", icon: Brain },
      // 0.17.86：工作链接（G6 聚合图）与传承图（血缘链路）合一（GraphNav 页内页签）。
      { id: "graph", title: "链路图谱", url: "/worklink", icon: GitFork },
    ],
  },
  {
    id: 5,
    label: "治理",
    items: [
      { id: "sod", title: "职责分离", url: "/sod", icon: ShieldCheck },
      // 0.17.86 重复面合并：拦截规则/资产拦截/审批记录三入口合一（InterceptNav
      // 页内页签）；审批待办角标随入口挂在这里。
      { id: "intercept", title: "拦截中心", url: "/system/intercept", icon: ShieldAlert },
      { id: "self-evolve", title: "自进化 RSI", url: "/system/self-evolve", icon: RefreshCcw },
      { id: "logs", title: "日志", url: "/system/logs", icon: ScrollText },
      { id: "reports", title: "报告中心", url: "/system/reports", icon: FileText },
    ],
  },
  {
    id: 6,
    label: "Personal Agent",
    items: [
      // J-02（0.15.220）+0.17.86：今日视图/渗透项目/项目目标/委派监控四入口合一
      // （PersonalNav 页内页签）——只承载渗透测试项目，不出现通用任务、日程、邮件入口。
      { id: "personal", title: "Personal Agent", url: "/function/personal", icon: UserRound },
    ],
  },
  {
    id: 7,
    label: "系统",
    items: [
      { id: "llm", title: "LLM", url: "/system/llm", icon: Brain },
      { id: "llm-records", title: "LLM 录制", url: "/function/llm-records", icon: Radio },
      // K-02（0.15.228）测绘源管理：凭据/验证/启停（验证通过才挂载 agent 查询工具）。
      { id: "recon-sources", title: "测绘源", url: "/system/recon", icon: Globe },
      { id: "agents", title: "Agent", url: "/system/agents", icon: Bot },
      // 0.17.86：MCP 服务配置与 MCP 插件中心合一（McpNav 页内页签）。
      { id: "mcp", title: "MCP 中心", url: "/system/mcp", icon: Plug },
      { id: "skills", title: "Skill", url: "/system/skills", icon: Sparkles },
      { id: "tools", title: "工具", url: "/system/tools", icon: Wrench },
      // K-10（0.15.236）设备测试：Android/iOS 登记+能力调用（未 root/未越狱置灰不可调用）。
      { id: "devices", title: "设备测试", url: "/system/devices", icon: Smartphone },
      { id: "notify", title: "通知推送", url: "/system/notify", icon: BellRing },
      { id: "settings", title: "系统配置", url: "/system/settings", icon: Settings2 },
    ],
  },
];
