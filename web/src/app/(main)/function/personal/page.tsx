"use client";

// J-02（0.15.220）Personal Agent 入口页（Owner 今日视图）：只读汇总——进行中
// 渗透测试项目、待复核发现数、阻塞任务、闲置项目提醒。不做通用助手对话、
// 不接非渗透测试任务；写操作入口在项目/目标两个子页。
//
// PA-DUET-5（孤儿端点前端闭环）：今日视图内补齐已实现但无前端入口的只读端点
// /personal/summaries、/personal/reminders、/personal/token/summary|daily|budget；
// 各类失败独立显示「读取失败」，不伪装成 0。
// PA-DUET-1：今日视图内折叠展示 Owner 设定面（白名单/枚举/四级来源/凭据纪律）。

import * as React from "react";

import Link from "next/link";

import {
  BellRingIcon,
  FolderKanbanIcon,
  ListChecksIcon,
  Loader2Icon,
  RefreshCwIcon,
  ShieldAlertIcon,
  TimerIcon,
} from "lucide-react";
import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { ApiError, http } from "@/lib/api";
import { cn } from "@/lib/utils";

import { OwnerSettings } from "./_components/owner-settings";
import { PersonalNav } from "./_components/personal-nav";
import { type PersonalControls, ProactiveControls } from "./_components/proactive-controls";
import { PSAdapt } from "./_components/ps-adapt";
import { PersonalRoutines } from "./_components/routines";

type PersonalProjectRow = {
  id: number;
  name: string;
  status: string;
  objectives_met: number;
  objectives_total: number;
  stats: { running_tasks: number; blocked_tasks: number; idle_days: number };
};

type FindingStats = { total: number; pending: number };

// 闲置阈值（天）：与 projects 页同一口径。
const IDLE_WARN_DAYS = 7;

// ReminderItem 是调度器主动提醒的未处理项（events 表 unhandled 行；
// payload 是确定性模板 {title, body}——提醒文案不经模型）。
type ReminderItem = {
  id: number;
  event_type: string;
  created_at: string;
  payload?: { title?: string; body?: string };
};

// TaskSummaryRow 对齐 GET /personal/summaries 的任务级确定性摘要。
type TaskSummaryRow = {
  task_id: number;
  task_name: string;
  task_status: string;
  goals_met: number;
  goals_total: number;
  findings: number;
  confirmed: number;
  retests_pass: number;
  delegation_state?: string | null;
};

// ReminderFeedItem 对齐 GET /personal/reminders（未处理事件提醒视图）。
type ReminderFeedItem = {
  event_id: number;
  event_type: string;
  project_id?: number | null;
  task_id?: number | null;
  payload?: { title?: string; body?: string } | null;
  age?: string;
};

// Token 三类只读聚合对齐 /personal/token/summary|daily|budget。
type TokenTotal = {
  tokens: number;
  input: number;
  output: number;
  cache_read: number;
  cache_write: number;
  cost: number;
  currency: string;
  cache_hit_rate: number;
  prices_missing?: string[];
};

type TokenDailyRow = {
  profile_name: string;
  date: string;
  input_tokens: number;
  output_tokens: number;
  cache_read_tokens: number;
};

type TokenDailyView = {
  days: number;
  totalTokens: number;
  activeDays: number;
  topDays: { date: string; tokens: number }[];
};

type TokenBudgetRow = {
  id: number;
  scope: string;
  task_id: string;
  task_label: string;
  period: string;
  token_limit: number | null;
  cost_limit_cny: number | null;
  tokens_used: number;
  cost_used_cny: number;
  token_ratio: number;
  cost_ratio: number;
  level: string;
};

const REMINDER_LABELS: Record<string, string> = {
  task_blocked: "任务阻塞/逾期",
  finding_pending_review: "发现待复核",
  project_idle: "项目闲置",
  delegation_transition: "委派迁移",
  delegation_created: "新委派",
  personal_routine: "例行巡检草稿",
};

// DailyBriefItem 对齐 GET /personal/brief 的确定性事实条目（附证据与深链）。
type DailyBriefItem = {
  bucket: string;
  section: string;
  priority: number;
  title: string;
  body: string;
  deep_link: string;
  project_id?: number | null;
  task_id?: number | null;
  finding_id?: number | null;
  delegation_id?: number | null;
  severity?: string;
  deadline_at?: string;
  age_label?: string;
};

type DailyBrief = {
  enabled?: boolean;
  policy: string;
  generated_at: string;
  sections: {
    needs_decision: DailyBriefItem[];
    waitable: DailyBriefItem[];
    drafts_pending_review: DailyBriefItem[];
  };
  items: DailyBriefItem[];
  counts: Record<string, number>;
};

const BRIEF_BUCKET_LABELS: Record<string, string> = {
  deadline: "临近/逾期截止",
  blocked: "阻塞委派",
  finding: "超 SLA 发现",
  decision: "待确认决策",
  idle: "闲置项目",
  draft: "草稿待审",
};

const BRIEF_SECTIONS: { key: keyof DailyBrief["sections"]; label: string; hint: string }[] = [
  { key: "needs_decision", label: "需你决策", hint: "临近/逾期截止、阻塞委派、待你确认决策" },
  { key: "waitable", label: "可等待", hint: "超 SLA 待复核发现、闲置项目（非阻断）" },
  { key: "drafts_pending_review", label: "草稿待审", hint: "新打法草稿一律人工审批后生效" },
];

const BUDGET_WARN = 0.8;
const BUDGET_CRITICAL = 1;

function errText(e: unknown): string {
  return e instanceof ApiError ? `HTTP ${e.status}：${e.message}` : (e as Error).message;
}

function budgetRatio(row: TokenBudgetRow): number {
  return Math.max(row.token_ratio, row.cost_ratio);
}

function budgetTone(row: TokenBudgetRow): string {
  const ratio = budgetRatio(row);
  if (ratio >= BUDGET_CRITICAL) return "text-destructive";
  if (ratio >= BUDGET_WARN) return "text-amber-600";
  return "";
}

function budgetBadgeClass(row: TokenBudgetRow): string {
  const ratio = budgetRatio(row);
  if (ratio >= BUDGET_CRITICAL) return "border-destructive/50 bg-destructive/10 text-destructive";
  if (ratio >= BUDGET_WARN) return "border-amber-500/50 bg-amber-500/10 text-amber-600";
  return "border-muted-foreground/40 bg-muted/30 text-muted-foreground";
}

function formatBudgetRatio(row: TokenBudgetRow): string {
  const pct = (budgetRatio(row) * 100).toFixed(1);
  if (budgetRatio(row) >= BUDGET_CRITICAL) return `≥100%（${pct}%）`;
  if (budgetRatio(row) >= BUDGET_WARN) return `≥80%（${pct}%）`;
  return `${pct}%`;
}

function normalizeProject(raw: unknown): PersonalProjectRow | null {
  const p = (raw ?? {}) as Partial<PersonalProjectRow>;
  if (typeof p.id !== "number" || typeof p.name !== "string" || !p.name) return null;
  const s = (p.stats ?? {}) as Partial<PersonalProjectRow["stats"]>;
  return {
    id: p.id,
    name: p.name,
    status: typeof p.status === "string" ? p.status : "active",
    objectives_met: typeof p.objectives_met === "number" ? p.objectives_met : 0,
    objectives_total: typeof p.objectives_total === "number" ? p.objectives_total : 0,
    stats: {
      running_tasks: typeof s.running_tasks === "number" ? s.running_tasks : 0,
      blocked_tasks: typeof s.blocked_tasks === "number" ? s.blocked_tasks : 0,
      idle_days: typeof s.idle_days === "number" ? s.idle_days : 0,
    },
  };
}

function normalizeReminder(raw: unknown): ReminderItem | null {
  const e = (raw ?? {}) as Partial<ReminderItem> & { payload?: unknown };
  if (typeof e.id !== "number" || typeof e.event_type !== "string") return null;
  const p = (e.payload ?? {}) as { title?: string; body?: string };
  return {
    id: e.id,
    event_type: e.event_type,
    created_at: typeof e.created_at === "string" ? e.created_at : "",
    payload: {
      title: typeof p.title === "string" ? p.title : undefined,
      body: typeof p.body === "string" ? p.body : undefined,
    },
  };
}

function normalizeReminderFeedItem(raw: unknown): ReminderFeedItem | null {
  const e = (raw ?? {}) as Partial<ReminderFeedItem> & { payload?: unknown };
  if (typeof e.event_id !== "number" || typeof e.event_type !== "string") return null;
  const p = (e.payload ?? {}) as { title?: string; body?: string };
  return {
    event_id: e.event_id,
    event_type: e.event_type,
    project_id: typeof e.project_id === "number" ? e.project_id : null,
    task_id: typeof e.task_id === "number" ? e.task_id : null,
    age: typeof e.age === "string" ? e.age : "",
    payload: {
      title: typeof p.title === "string" ? p.title : undefined,
      body: typeof p.body === "string" ? p.body : undefined,
    },
  };
}

function normalizeTaskSummary(raw: unknown): TaskSummaryRow | null {
  const s = (raw ?? {}) as Partial<TaskSummaryRow>;
  if (typeof s.task_id !== "number" || typeof s.task_name !== "string") return null;
  return {
    task_id: s.task_id,
    task_name: s.task_name,
    task_status: typeof s.task_status === "string" ? s.task_status : "",
    goals_met: typeof s.goals_met === "number" ? s.goals_met : 0,
    goals_total: typeof s.goals_total === "number" ? s.goals_total : 0,
    findings: typeof s.findings === "number" ? s.findings : 0,
    confirmed: typeof s.confirmed === "number" ? s.confirmed : 0,
    retests_pass: typeof s.retests_pass === "number" ? s.retests_pass : 0,
    delegation_state: typeof s.delegation_state === "string" ? s.delegation_state : null,
  };
}

function normalizeTokenDaily(daily: unknown[]): TokenDailyView {
  const byDate = new Map<string, number>();
  for (const raw of daily) {
    const d = (raw ?? {}) as Partial<TokenDailyRow>;
    if (typeof d.date !== "string") continue;
    const tokens =
      (typeof d.input_tokens === "number" ? d.input_tokens : 0) +
      (typeof d.output_tokens === "number" ? d.output_tokens : 0);
    byDate.set(d.date, (byDate.get(d.date) ?? 0) + tokens);
  }
  const topDays = [...byDate.entries()]
    .map(([date, tokens]) => ({ date, tokens }))
    .sort((a, b) => a.date.localeCompare(b.date));
  return {
    days: 30,
    totalTokens: topDays.reduce((sum, d) => sum + d.tokens, 0),
    activeDays: topDays.length,
    topDays: topDays.slice(-7),
  };
}

function normalizeBriefItem(raw: unknown): DailyBriefItem | null {
  const i = (raw ?? {}) as Partial<DailyBriefItem>;
  if (typeof i.title !== "string" || typeof i.deep_link !== "string" || !i.deep_link) return null;
  return {
    bucket: typeof i.bucket === "string" ? i.bucket : "",
    section: typeof i.section === "string" ? i.section : "",
    priority: typeof i.priority === "number" ? i.priority : 0,
    title: i.title,
    body: typeof i.body === "string" ? i.body : "",
    deep_link: i.deep_link,
    project_id: typeof i.project_id === "number" ? i.project_id : null,
    task_id: typeof i.task_id === "number" ? i.task_id : null,
    finding_id: typeof i.finding_id === "number" ? i.finding_id : null,
    delegation_id: typeof i.delegation_id === "number" ? i.delegation_id : null,
    severity: typeof i.severity === "string" ? i.severity : undefined,
    deadline_at: typeof i.deadline_at === "string" ? i.deadline_at : undefined,
    age_label: typeof i.age_label === "string" ? i.age_label : undefined,
  };
}

function normalizeBudget(raw: unknown): TokenBudgetRow | null {
  const b = (raw ?? {}) as Partial<TokenBudgetRow>;
  if (typeof b.id !== "number") return null;
  return {
    id: b.id,
    scope: typeof b.scope === "string" ? b.scope : "",
    task_id: typeof b.task_id === "string" ? b.task_id : "",
    task_label: typeof b.task_label === "string" ? b.task_label : "",
    period: typeof b.period === "string" ? b.period : "",
    token_limit: typeof b.token_limit === "number" ? b.token_limit : null,
    cost_limit_cny: typeof b.cost_limit_cny === "number" ? b.cost_limit_cny : null,
    tokens_used: typeof b.tokens_used === "number" ? b.tokens_used : 0,
    cost_used_cny: typeof b.cost_used_cny === "number" ? b.cost_used_cny : 0,
    token_ratio: typeof b.token_ratio === "number" ? b.token_ratio : 0,
    cost_ratio: typeof b.cost_ratio === "number" ? b.cost_ratio : 0,
    level: typeof b.level === "string" ? b.level : "ok",
  };
}

export default function PersonalAgentPage() {
  const [projects, setProjects] = React.useState<PersonalProjectRow[]>([]);
  const [pendingFindings, setPendingFindings] = React.useState<number | null>(null);
  const [statsError, setStatsError] = React.useState("");
  const [loading, setLoading] = React.useState(true);
  const [error, setError] = React.useState("");

  // PA-DUET-5：孤儿只读端点的独立数据/错误位（失败不伪装成 0 或空列表）。
  const [summaries, setSummaries] = React.useState<TaskSummaryRow[] | null>(null);
  const [summariesError, setSummariesError] = React.useState("");
  const [reminderFeed, setReminderFeed] = React.useState<ReminderFeedItem[] | null>(null);
  const [reminderFeedError, setReminderFeedError] = React.useState("");
  const [tokenTotal, setTokenTotal] = React.useState<TokenTotal | null>(null);
  const [tokenSummaryError, setTokenSummaryError] = React.useState("");
  const [tokenDaily, setTokenDaily] = React.useState<TokenDailyView | null>(null);
  const [tokenDailyError, setTokenDailyError] = React.useState("");
  const [tokenBudgets, setTokenBudgets] = React.useState<TokenBudgetRow[] | null>(null);
  const [tokenBudgetError, setTokenBudgetError] = React.useState("");

  // PA-DUET-2：确定性每日 Brief（失败独立显示「读取失败」，不伪装成空简报）。
  const [brief, setBrief] = React.useState<DailyBrief | null>(null);
  const [briefError, setBriefError] = React.useState("");
  // 控制面 brief_enabled 是今日视图是否渲染 Brief 的唯一开关（后端 /personal/brief 也回显 enabled）。
  const [briefEnabled, setBriefEnabled] = React.useState<boolean | null>(null);
  const onControlsChange = React.useCallback((c: PersonalControls) => {
    setBriefEnabled(c.brief_enabled !== false);
  }, []);

  // 加载序号 / 卸载守卫 / 在途锁：并发刷新与重试不得让旧响应覆盖最新结果。
  const loadSeqRef = React.useRef(0);
  const mountedRef = React.useRef(true);
  const loadInFlightRef = React.useRef(false);
  React.useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

  // 每个端点独立捕获，互不拖累；读失败只置对应错误位并清空该位数据。
  const loadOrphanViews = React.useCallback(async (seq: number) => {
    const [sumRes, remRes, tokSumRes, tokDailyRes, tokBudgetRes, briefRes, controlsRes] = await Promise.allSettled([
      http<{ summaries: unknown[] }>("/personal/summaries"),
      http<{ reminders: unknown[] }>("/personal/reminders"),
      http<{ total: TokenTotal }>("/personal/token/summary"),
      http<{ days: number; daily: unknown[] }>("/personal/token/daily"),
      http<{ budgets: unknown[] }>("/personal/token/budget"),
      http<{ brief: unknown }>("/personal/brief"),
      http<{ brief_enabled: boolean }>("/personal/controls"),
    ]);
    if (!mountedRef.current || seq !== loadSeqRef.current) return;

    if (sumRes.status === "fulfilled") {
      setSummaries(sumRes.value.summaries.map(normalizeTaskSummary).filter((s): s is TaskSummaryRow => s !== null));
      setSummariesError("");
    } else {
      setSummaries(null);
      setSummariesError(errText(sumRes.reason));
    }
    if (remRes.status === "fulfilled") {
      setReminderFeed(
        remRes.value.reminders.map(normalizeReminderFeedItem).filter((r): r is ReminderFeedItem => r !== null),
      );
      setReminderFeedError("");
    } else {
      setReminderFeed(null);
      setReminderFeedError(errText(remRes.reason));
    }
    if (tokSumRes.status === "fulfilled") {
      setTokenTotal(tokSumRes.value.total);
      setTokenSummaryError("");
    } else {
      setTokenTotal(null);
      setTokenSummaryError(errText(tokSumRes.reason));
    }
    if (tokDailyRes.status === "fulfilled") {
      const view = normalizeTokenDaily(tokDailyRes.value.daily);
      view.days = tokDailyRes.value.days ?? 30;
      setTokenDaily(view);
      setTokenDailyError("");
    } else {
      setTokenDaily(null);
      setTokenDailyError(errText(tokDailyRes.reason));
    }
    if (tokBudgetRes.status === "fulfilled") {
      setTokenBudgets(tokBudgetRes.value.budgets.map(normalizeBudget).filter((b): b is TokenBudgetRow => b !== null));
      setTokenBudgetError("");
    } else {
      setTokenBudgets(null);
      setTokenBudgetError(errText(tokBudgetRes.reason));
    }
    if (controlsRes.status === "fulfilled") {
      setBriefEnabled(controlsRes.value.brief_enabled !== false);
    }
    if (briefRes.status === "fulfilled") {
      const raw = (briefRes.value.brief ?? {}) as Partial<DailyBrief>;
      const norm = (arr: unknown[]) => arr.map(normalizeBriefItem).filter((x): x is DailyBriefItem => x !== null);
      const sections = (raw.sections ?? {}) as Partial<DailyBrief["sections"]>;
      if (raw.enabled === false) setBriefEnabled(false);
      setBrief({
        enabled: raw.enabled,
        policy: typeof raw.policy === "string" ? raw.policy : "deadline_first",
        generated_at: typeof raw.generated_at === "string" ? raw.generated_at : "",
        sections: {
          needs_decision: norm(sections.needs_decision ?? []),
          waitable: norm(sections.waitable ?? []),
          drafts_pending_review: norm(sections.drafts_pending_review ?? []),
        },
        items: norm(raw.items ?? []),
        counts: raw.counts ?? {},
      });
      setBriefError("");
    } else {
      setBrief(null);
      setBriefError(errText(briefRes.reason));
    }
  }, []);

  const load = React.useCallback(async () => {
    if (loadInFlightRef.current) return;
    loadInFlightRef.current = true;
    const seq = ++loadSeqRef.current;
    setLoading(true);
    setError("");
    setStatsError("");
    try {
      // PERSONAL-FE-STATS-ERR-1：发现统计独立捕获，失败显示「读取失败」而非 0
      // （后端已诚实 500，前端不得再把请求失败伪装成「无待复核发现」）。
      // 所有端点并发且逐路 allSettled：/personal/projects 失败不再阻断 6 张孤儿卡。
      const [projRes, statsResult] = await Promise.allSettled([
        http<{ projects: unknown[] }>("/personal/projects"),
        http<Partial<FindingStats>>("/exploration/findings/stats"),
        loadOrphanViews(seq),
      ]);
      if (!mountedRef.current || seq !== loadSeqRef.current) return;
      if (projRes.status === "fulfilled") {
        setProjects(projRes.value.projects.map(normalizeProject).filter((p): p is PersonalProjectRow => p !== null));
      } else {
        const msg = errText(projRes.reason);
        setError(`加载失败：${msg}`);
      }
      if (statsResult.status === "fulfilled") {
        setPendingFindings(typeof statsResult.value.pending === "number" ? statsResult.value.pending : null);
      } else {
        const msg = errText(statsResult.reason);
        setStatsError(msg);
        setPendingFindings(null);
      }
    } finally {
      loadInFlightRef.current = false;
      if (mountedRef.current && seq === loadSeqRef.current) setLoading(false);
    }
  }, [loadOrphanViews]);

  React.useEffect(() => {
    void load();
  }, [load]);

  const active = projects.filter((p) => p.status === "active");
  const idle = active.filter((p) => p.stats.idle_days >= IDLE_WARN_DAYS);
  const blockedTotal = projects.reduce((sum, p) => sum + p.stats.blocked_tasks, 0);

  // ── J-04（0.15.222）顶部提醒摘要：调度器主动提醒的未处理项（出事才响），
  //    逐条确认（ack → handled=true，不再重复展示）。复用 events 面板，不做
  //    独立提醒中心页（卡面口径）。
  const [reminders, setReminders] = React.useState<ReminderItem[]>([]);
  const [remindersError, setRemindersError] = React.useState("");
  const [ackingIds, setAckingIds] = React.useState<Record<number, boolean>>({});
  const ackingRef = React.useRef<Record<number, boolean>>({});
  const remindersSeqRef = React.useRef(0);
  const remindersInFlightRef = React.useRef(false);

  const loadReminders = React.useCallback(async () => {
    if (remindersInFlightRef.current) return;
    remindersInFlightRef.current = true;
    const seq = ++remindersSeqRef.current;
    try {
      const r = await http<{ events: unknown[] }>("/personal/events?unhandled=1");
      if (!mountedRef.current || seq !== remindersSeqRef.current) return;
      setReminders(r.events.map(normalizeReminder).filter((x): x is ReminderItem => x !== null));
      setRemindersError("");
    } catch (e) {
      // 提醒摘要读失败不打断今日视图主面，但必须明确报「读取失败」，不得伪装成空列表。
      if (mountedRef.current && seq === remindersSeqRef.current) setRemindersError(errText(e));
    } finally {
      remindersInFlightRef.current = false;
    }
  }, []);

  React.useEffect(() => {
    void loadReminders();
  }, [loadReminders]);

  const ackReminder = async (id: number) => {
    if (ackingIds[id] || ackingRef.current[id]) return;
    setAckingIds((prev) => ({ ...prev, [id]: true }));
    ackingRef.current = { ...ackingRef.current, [id]: true };
    try {
      await http(`/personal/events/${id}/ack`, { method: "POST" });
      setReminders((rs) => rs.filter((x) => x.id !== id));
      setReminderFeed((rs) => (rs ? rs.filter((x) => x.event_id !== id) : rs));
    } catch (e) {
      const msg =
        e instanceof ApiError ? `确认失败（HTTP ${e.status}）：${e.message}` : `确认失败：${(e as Error).message}`;
      toast.error(msg);
    } finally {
      setAckingIds((prev) => ({ ...prev, [id]: false }));
      const next = { ...ackingRef.current };
      delete next[id];
      ackingRef.current = next;
    }
  };

  let briefBadge = "加载中…";
  if (briefError) briefBadge = "读取失败";
  else if (brief) briefBadge = `策略 ${brief.policy}`;

  return (
    <div className="p-4 md:p-6">
      <div className="mb-4">
        <PersonalNav current="today" />
      </div>
      <div className="mb-4 flex flex-wrap items-start justify-between gap-3">
        <div>
          <h1 className="font-semibold text-xl">Personal Agent</h1>
          <p className="text-muted-foreground text-sm">
            Owner 今日视图：全部渗透测试项目在跑什么、目标达成与否、哪里阻塞、哪个闲置。只读汇总；
            项目与目标操作在对应子页。
          </p>
        </div>
        <Button size="sm" variant="outline" onClick={() => void load()} disabled={loading}>
          {loading ? <Loader2Icon className="animate-spin" /> : <RefreshCwIcon />}
          刷新
        </Button>
      </div>

      {error && (
        <Card className="border-destructive/40">
          <CardContent className="flex flex-col items-center gap-3 py-12 text-center">
            <div className="text-destructive text-sm">{error}</div>
            <Button size="sm" variant="outline" disabled={loading} onClick={() => void load()}>
              重试
            </Button>
          </CardContent>
        </Card>
      )}

      {/* J-04 顶部提醒摘要：调度器主动提醒（出事才响），逐条确认后不再展示。 */}
      {remindersError && (
        <Card className="mb-4 border-destructive/40">
          <CardContent className="flex flex-wrap items-center justify-between gap-2 py-3 text-sm">
            <span className="text-destructive">提醒读取失败：{remindersError}</span>
            <Button size="sm" variant="outline" onClick={() => void loadReminders()}>
              重试
            </Button>
          </CardContent>
        </Card>
      )}
      {reminders.length > 0 && (
        <Card className="mb-4 border-amber-500/40">
          <CardHeader className="pb-2">
            <CardTitle className="flex items-center gap-2 text-base">
              <BellRingIcon className="size-4 text-amber-600" />
              提醒（{reminders.length} 条未处理）
            </CardTitle>
          </CardHeader>
          <CardContent className="flex flex-col gap-2">
            {reminders.slice(0, 8).map((r) => (
              <div key={r.id} className="flex flex-wrap items-center justify-between gap-2 text-sm">
                <div className="min-w-0">
                  <div className="flex items-center gap-2">
                    <Badge variant="outline">{REMINDER_LABELS[r.event_type] ?? r.event_type}</Badge>
                    <span className="truncate font-medium">{r.payload?.title || r.event_type}</span>
                  </div>
                  {r.payload?.body && <div className="text-muted-foreground text-xs">{r.payload.body}</div>}
                </div>
                <Button size="sm" variant="outline" disabled={ackingIds[r.id]} onClick={() => void ackReminder(r.id)}>
                  {ackingIds[r.id] ? "确认中…" : "确认"}
                </Button>
              </div>
            ))}
            {reminders.length > 8 && (
              <div className="text-muted-foreground text-xs">
                还有 {reminders.length - 8} 条未展示——确认上面的项后会显示。
              </div>
            )}
          </CardContent>
        </Card>
      )}

      {/* PA-DUET-2：确定性每日 Brief（需你决策 / 可等待 / 草稿待审三段）；brief_enabled 关闭时不渲染。 */}
      {briefEnabled === true && brief?.enabled !== false && (
        <Card className="mb-4">
          <CardHeader className="pb-2">
            <CardTitle className="flex flex-wrap items-center justify-between gap-2 text-base">
              <span>每日 Brief · 确定性优先级</span>
              <Badge variant="outline" className="font-mono text-[11px]">
                {briefBadge}
              </Badge>
            </CardTitle>
            <p className="text-muted-foreground text-xs">
              全部条目来自确定性事实与深链证据，零 LLM；排序由 priority_policy 决定。
            </p>
          </CardHeader>
          <CardContent className="flex flex-col gap-3">
            {briefError ? (
              <div className="text-destructive">读取失败：{briefError}</div>
            ) : brief === null ? (
              <div className="text-muted-foreground text-sm">加载中…</div>
            ) : (
              BRIEF_SECTIONS.map((sec) => {
                const items = brief.sections[sec.key];
                return (
                  <div key={sec.key} className="flex flex-col gap-2">
                    <div className="flex flex-wrap items-center gap-2 text-sm">
                      <span className="font-medium">{sec.label}</span>
                      <Badge variant="outline">{items.length}</Badge>
                      <span className="text-muted-foreground text-xs">{sec.hint}</span>
                    </div>
                    {items.length === 0 ? (
                      <div className="text-muted-foreground text-xs">暂无条目</div>
                    ) : (
                      items.map((item) => (
                        <div
                          key={`${item.bucket}-${item.priority}-${item.title}`}
                          className="flex flex-wrap items-center justify-between gap-2 rounded-md border px-3 py-2 text-sm"
                        >
                          <div className="min-w-0">
                            <div className="flex flex-wrap items-center gap-2">
                              <Badge variant="outline">{BRIEF_BUCKET_LABELS[item.bucket] ?? item.bucket}</Badge>
                              <span className="font-medium">{item.title}</span>
                              {item.severity && <Badge variant="secondary">{item.severity}</Badge>}
                            </div>
                            {item.body && <div className="text-muted-foreground text-xs">{item.body}</div>}
                            <div className="text-muted-foreground text-xs">
                              证据：
                              {[
                                item.project_id !== null ? `project=${item.project_id}` : null,
                                item.task_id !== null ? `task=${item.task_id}` : null,
                                item.finding_id !== null ? `finding=${item.finding_id}` : null,
                                item.delegation_id !== null ? `delegation=${item.delegation_id}` : null,
                              ]
                                .filter(Boolean)
                                .join(" · ") || "全局"}
                            </div>
                          </div>
                          <Link className="shrink-0 text-xs underline" href={item.deep_link}>
                            查看
                          </Link>
                        </div>
                      ))
                    )}
                  </div>
                );
              })
            )}
          </CardContent>
        </Card>
      )}

      <div className="grid gap-3 md:grid-cols-2 xl:grid-cols-4">
        <Card>
          <CardHeader className="pb-2">
            <CardTitle className="flex items-center gap-2 text-base">
              <FolderKanbanIcon className="size-4 text-primary" /> 进行中项目
            </CardTitle>
          </CardHeader>
          <CardContent>
            <div className="font-semibold text-2xl">{active.length}</div>
            <div className="text-muted-foreground text-xs">
              共 {projects.length} 个渗透测试项目 ·{" "}
              <Link className="underline" href="/function/projects">
                项目面板
              </Link>
            </div>
          </CardContent>
        </Card>
        <Card>
          <CardHeader className="pb-2">
            <CardTitle className="flex items-center gap-2 text-base">
              <ShieldAlertIcon className="size-4 text-primary" /> 待复核发现
            </CardTitle>
          </CardHeader>
          <CardContent>
            <div
              className={cn(
                "font-semibold text-2xl",
                statsError && "text-destructive",
                (pendingFindings ?? 0) > 0 && "text-destructive",
              )}
            >
              {statsError ? "读取失败" : pendingFindings}
            </div>
            <div className="text-muted-foreground text-xs">
              {statsError ? `待复核发现统计不可用：${statsError}` : "模型已报、人工未确认（status=pending） ·"}{" "}
              <Link className="underline" href="/function/findings">
                发现面板
              </Link>
            </div>
          </CardContent>
        </Card>
        <Card>
          <CardHeader className="pb-2">
            <CardTitle className="flex items-center gap-2 text-base">
              <ListChecksIcon className="size-4 text-primary" /> 阻塞任务
            </CardTitle>
          </CardHeader>
          <CardContent>
            <div className={cn("font-semibold text-2xl", blockedTotal > 0 && "text-amber-600")}>{blockedTotal}</div>
            <div className="text-muted-foreground text-xs">委派链上 state=blocked 的任务数（跨项目合计）</div>
          </CardContent>
        </Card>
        <Card>
          <CardHeader className="pb-2">
            <CardTitle className="flex items-center gap-2 text-base">
              <TimerIcon className="size-4 text-primary" /> 闲置项目
            </CardTitle>
          </CardHeader>
          <CardContent>
            <div className={cn("font-semibold text-2xl", idle.length > 0 && "text-amber-600")}>{idle.length}</div>
            <div className="text-muted-foreground text-xs">{IDLE_WARN_DAYS} 天以上无任务活动（按最近任务时间）</div>
          </CardContent>
        </Card>
      </div>

      <div className="mt-4 grid gap-3 md:grid-cols-2">
        <Card>
          <CardHeader className="pb-2">
            <CardTitle className="text-base">进行中的渗透测试项目</CardTitle>
          </CardHeader>
          <CardContent className="flex flex-col gap-2">
            {active.length === 0 && <div className="text-muted-foreground text-sm">暂无进行中的项目</div>}
            {active.map((p) => (
              <div key={p.id} className="flex flex-wrap items-center justify-between gap-2 text-sm">
                <span className="truncate font-medium" title={p.name}>
                  {p.name}
                </span>
                <span className="text-muted-foreground text-xs">
                  目标 {p.objectives_met}/{p.objectives_total} · 任务 {p.stats.running_tasks} · 闲置 {p.stats.idle_days}{" "}
                  天
                </span>
              </div>
            ))}
          </CardContent>
        </Card>
        <Card>
          <CardHeader className="pb-2">
            <CardTitle className="text-base">闲置提醒摘要</CardTitle>
          </CardHeader>
          <CardContent className="flex flex-col gap-2">
            {idle.length === 0 && (
              <div className="text-muted-foreground text-sm">
                <Badge variant="outline">健康</Badge> 没有 {IDLE_WARN_DAYS} 天以上的闲置项目
              </div>
            )}
            {idle.map((p) => (
              <div key={p.id} className="flex flex-wrap items-center justify-between gap-2 text-sm">
                <span className="truncate font-medium" title={p.name}>
                  {p.name}
                </span>
                <Badge className="border-amber-500/50 bg-amber-500/10 text-amber-600">
                  闲置 {p.stats.idle_days} 天
                </Badge>
              </div>
            ))}
          </CardContent>
        </Card>
      </div>

      {/* PA-DUET-5：孤儿只读端点消费（并入今日视图，不新增导航项）。 */}
      <div className="mt-4 grid gap-3 md:grid-cols-2">
        <Card>
          <CardHeader className="pb-2">
            <CardTitle className="text-base">任务级摘要</CardTitle>
          </CardHeader>
          <CardContent className="flex flex-col gap-2 text-sm">
            {summariesError ? (
              <div className="text-destructive">读取失败：{summariesError}</div>
            ) : summaries === null ? (
              <div className="text-muted-foreground">加载中…</div>
            ) : summaries.length === 0 ? (
              <div className="text-muted-foreground">暂无委派任务摘要</div>
            ) : (
              summaries.map((s) => (
                <div
                  key={s.task_id}
                  className="flex flex-wrap items-center justify-between gap-2 rounded-md border px-3 py-2"
                >
                  <div className="min-w-0">
                    <div className="truncate font-medium" title={s.task_name}>
                      #{s.task_id} {s.task_name}
                    </div>
                    <div className="text-muted-foreground text-xs">
                      目标 {s.goals_met}/{s.goals_total} · 发现 {s.findings}（确认 {s.confirmed}）· 复测通过{" "}
                      {s.retests_pass}
                    </div>
                  </div>
                  <div className="flex items-center gap-1">
                    <Badge variant="outline">{s.task_status || "未知状态"}</Badge>
                    {s.delegation_state && <Badge variant="secondary">委派 {s.delegation_state}</Badge>}
                  </div>
                </div>
              ))
            )}
          </CardContent>
        </Card>

        <Card>
          <CardHeader className="pb-2">
            <CardTitle className="text-base">未处理提醒列表</CardTitle>
          </CardHeader>
          <CardContent className="flex flex-col gap-2 text-sm">
            {reminderFeedError ? (
              <div className="text-destructive">读取失败：{reminderFeedError}</div>
            ) : reminderFeed === null ? (
              <div className="text-muted-foreground">加载中…</div>
            ) : reminderFeed.length === 0 ? (
              <div className="text-muted-foreground">暂无未处理提醒</div>
            ) : (
              reminderFeed.map((r) => (
                <div
                  key={r.event_id}
                  className="flex flex-wrap items-center justify-between gap-2 rounded-md border px-3 py-2"
                >
                  <div className="min-w-0">
                    <div className="flex items-center gap-2">
                      <Badge variant="outline">{REMINDER_LABELS[r.event_type] ?? r.event_type}</Badge>
                      <span className="truncate font-medium">{r.payload?.title || r.event_type}</span>
                    </div>
                    {r.payload?.body && <div className="text-muted-foreground text-xs">{r.payload.body}</div>}
                    {r.age && <div className="text-muted-foreground text-xs">已等待 {r.age}</div>}
                  </div>
                  <Button
                    size="sm"
                    variant="outline"
                    disabled={ackingIds[r.event_id]}
                    onClick={() => void ackReminder(r.event_id)}
                  >
                    {ackingIds[r.event_id] ? "确认中…" : "确认"}
                  </Button>
                </div>
              ))
            )}
          </CardContent>
        </Card>
      </div>

      <div className="mt-4 grid gap-3 md:grid-cols-2 xl:grid-cols-3">
        <Card>
          <CardHeader className="pb-2">
            <CardTitle className="text-base">Token 总成本与缓存命中</CardTitle>
          </CardHeader>
          <CardContent className="flex flex-col gap-1 text-sm">
            <div className="flex items-baseline gap-2">
              <span className="text-muted-foreground text-xs">总成本</span>
              <span className={cn("font-semibold text-xl", tokenSummaryError && "text-destructive")}>
                {tokenSummaryError
                  ? "读取失败"
                  : tokenTotal
                    ? `${tokenTotal.cost} ${tokenTotal.currency ?? "CNY"}`
                    : "加载中…"}
              </span>
            </div>
            <div className="flex items-baseline gap-2">
              <span className="text-muted-foreground text-xs">缓存命中率</span>
              <span className={cn("font-semibold text-lg", tokenSummaryError && "text-destructive")}>
                {tokenSummaryError
                  ? "读取失败"
                  : tokenTotal
                    ? `${(tokenTotal.cache_hit_rate * 100).toFixed(1)}%`
                    : "加载中…"}
              </span>
            </div>
            <div className="text-muted-foreground text-xs">
              {tokenSummaryError
                ? tokenSummaryError
                : tokenTotal
                  ? `总 tokens ${tokenTotal.tokens} · 命中率 = cache_read / input（input 已含 cache_read，≤1）`
                  : ""}
            </div>
            {tokenTotal?.prices_missing && tokenTotal.prices_missing.length > 0 && (
              <div className="text-amber-600 text-xs">
                未配价 profile（按 0 计，不猜价）：{tokenTotal.prices_missing.join("、")}
              </div>
            )}
          </CardContent>
        </Card>

        <Card>
          <CardHeader className="pb-2">
            <CardTitle className="text-base">近 N 天 Token 用量</CardTitle>
          </CardHeader>
          <CardContent className="flex flex-col gap-1 text-sm">
            <div className="flex items-baseline gap-2">
              <span className="text-muted-foreground text-xs">累计 tokens</span>
              <span className={cn("font-semibold text-xl", tokenDailyError && "text-destructive")}>
                {tokenDailyError ? "读取失败" : tokenDaily ? tokenDaily.totalTokens : "加载中…"}
              </span>
            </div>
            <div className="text-muted-foreground text-xs">
              {tokenDailyError
                ? tokenDailyError
                : tokenDaily
                  ? `近 ${tokenDaily.days} 天 · ${tokenDaily.activeDays} 个活跃日（仅统计 llm_usage）`
                  : ""}
            </div>
            {tokenDaily && tokenDaily.topDays.length > 0 && (
              <div className="flex flex-wrap gap-2 pt-1">
                {tokenDaily.topDays.map((d) => (
                  <Badge key={d.date} variant="outline" className="font-mono text-[11px]">
                    {d.date}: {d.tokens}
                  </Badge>
                ))}
              </div>
            )}
          </CardContent>
        </Card>

        <Card>
          <CardHeader className="pb-2">
            <CardTitle className="text-base">预算占比（仅提示，不停任务）</CardTitle>
          </CardHeader>
          <CardContent className="flex flex-col gap-2 text-sm">
            {tokenBudgetError ? (
              <div className="text-destructive">读取失败：{tokenBudgetError}</div>
            ) : tokenBudgets === null ? (
              <div className="text-muted-foreground">加载中…</div>
            ) : tokenBudgets.length === 0 ? (
              <div className="text-muted-foreground">未配置预算行</div>
            ) : (
              tokenBudgets.map((b) => (
                <div
                  key={b.id}
                  className="flex flex-wrap items-center justify-between gap-2 rounded-md border px-3 py-2"
                >
                  <div className="min-w-0">
                    <div className="truncate font-medium" title={b.task_label}>
                      {b.task_label || b.task_id || "全局"}
                    </div>
                    <div className="text-muted-foreground text-xs">
                      {b.scope} · {b.period} · 已用 {b.tokens_used} tokens / {b.cost_used_cny} CNY
                    </div>
                  </div>
                  <Badge className={budgetBadgeClass(b)}>
                    <span className={budgetTone(b)}>{formatBudgetRatio(b)}</span>
                  </Badge>
                </div>
              ))
            )}
            <div className="text-muted-foreground text-xs">
              占比 ≥80% 黄、≥100% 红；超线只提示，不停止任务（停任务由 H-05 负责）。
            </div>
          </CardContent>
        </Card>
      </div>

      {/* PA-DUET-6：主动工作暂停开关与预算联动（并入今日视图，不新增导航项）。 */}
      <ProactiveControls onControlsChange={onControlsChange} />

      {/* PA-DUET-3：例行巡检 CRUD/启停（并入今日视图，不新增导航项）。 */}
      <PersonalRoutines />

      {/* PA-DUET-8：我的 PS 只读编译校验（并入今日视图，不新增导航项）。 */}
      <PSAdapt />

      {/* PA-DUET-1：Owner 设定面只读折叠展示（并入今日视图，不新增导航项）。 */}
      <OwnerSettings />
    </div>
  );
}
