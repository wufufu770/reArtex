"use client";

// J-02（0.15.220）Personal Agent 入口页（Owner 今日视图）：只读汇总——进行中
// 渗透测试项目、待复核发现数、阻塞任务、闲置项目提醒。不做通用助手对话、
// 不接非渗透测试任务；写操作入口在项目/目标两个子页。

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

import { PersonalNav } from "./_components/personal-nav";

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

const REMINDER_LABELS: Record<string, string> = {
  task_blocked: "任务阻塞/逾期",
  finding_pending_review: "发现待复核",
  project_idle: "项目闲置",
  delegation_transition: "委派迁移",
  delegation_created: "新委派",
};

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

export default function PersonalAgentPage() {
  const [projects, setProjects] = React.useState<PersonalProjectRow[]>([]);
  const [pendingFindings, setPendingFindings] = React.useState<number | null>(null);
  const [statsError, setStatsError] = React.useState("");
  const [loading, setLoading] = React.useState(true);
  const [error, setError] = React.useState("");

  const load = React.useCallback(async () => {
    setLoading(true);
    setError("");
    setStatsError("");
    try {
      // PERSONAL-FE-STATS-ERR-1：发现统计独立捕获，失败显示「读取失败」而非 0
      // （后端已诚实 500，前端不得再把请求失败伪装成「无待复核发现」）。
      const [projRes, statsResult] = await Promise.all([
        http<{ projects: unknown[] }>("/personal/projects"),
        http<Partial<FindingStats>>("/exploration/findings/stats").then(
          (s) => ({ ok: true as const, stats: s }),
          (e: unknown) => ({ ok: false as const, err: e }),
        ),
      ]);
      setProjects(projRes.projects.map(normalizeProject).filter((p): p is PersonalProjectRow => p !== null));
      if (statsResult.ok) {
        setPendingFindings(typeof statsResult.stats.pending === "number" ? statsResult.stats.pending : null);
      } else {
        const msg =
          statsResult.err instanceof ApiError
            ? `HTTP ${statsResult.err.status}：${statsResult.err.message}`
            : (statsResult.err as Error).message;
        setStatsError(msg);
        setPendingFindings(null);
      }
    } catch (e) {
      const msg =
        e instanceof ApiError ? `加载失败（HTTP ${e.status}）：${e.message}` : `加载失败：${(e as Error).message}`;
      setError(msg);
    } finally {
      setLoading(false);
    }
  }, []);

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

  const loadReminders = React.useCallback(async () => {
    try {
      const r = await http<{ events: unknown[] }>("/personal/events?unhandled=1");
      setReminders(r.events.map(normalizeReminder).filter((x): x is ReminderItem => x !== null));
    } catch {
      // 提醒摘要读失败不打断今日视图主面（主面有自己的错误呈现）。
      setReminders([]);
    }
  }, []);

  React.useEffect(() => {
    void loadReminders();
  }, [loadReminders]);

  const ackReminder = async (id: number) => {
    try {
      await http(`/personal/events/${id}/ack`, { method: "POST" });
      setReminders((rs) => rs.filter((x) => x.id !== id));
    } catch (e) {
      const msg =
        e instanceof ApiError ? `确认失败（HTTP ${e.status}）：${e.message}` : `确认失败：${(e as Error).message}`;
      toast.error(msg);
    }
  };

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
            <Button size="sm" variant="outline" onClick={() => void load()}>
              重试
            </Button>
          </CardContent>
        </Card>
      )}

      {/* J-04 顶部提醒摘要：调度器主动提醒（出事才响），逐条确认后不再展示。 */}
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
                <Button size="sm" variant="outline" onClick={() => void ackReminder(r.id)}>
                  确认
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
    </div>
  );
}
