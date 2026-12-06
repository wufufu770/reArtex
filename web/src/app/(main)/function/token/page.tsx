"use client";

// J-06（0.15.224）Token Intelligence 页：用量、缓存命中、预算三件事可视化。
// 只做「读 + 可视化」（卡面口径）：数据全部来自 /personal/token/* 三条只读聚合
// （后端转调 llm_usage / token_budgets / knowledge_cache 既有口径，不另造数）；
// 无改预算、无换模型入口（那是系统配置页的职责）；超 80% 黄、超 100% 红——只
// 提示收尾，不自动停任务（停任务是 H-05 budget.go 的职责）。
//
// 缓存分层口径（卡面）：prompt 层 = llm_usage cache_read/cache_write（命中率的
// 分母 input 已含 cache_read，故比值 ≤1，这是字段语义不是误差）；知识层 =
// knowledge_cache hit_count（G-04 落地字段直读）；工具 schema 指纹层（G-03）无
// 落地表 → 显示「未启用」，不编造数字。

import * as React from "react";

import Link from "next/link";

import {
  AlertTriangleIcon,
  CoinsIcon,
  DatabaseZapIcon,
  GaugeIcon,
  Loader2Icon,
  RefreshCwIcon,
  TrendingUpIcon,
} from "lucide-react";
import { Bar, BarChart, CartesianGrid, Tooltip as ChartTooltip, ResponsiveContainer, XAxis, YAxis } from "recharts";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { Progress } from "@/components/ui/progress";
import { ApiError, api } from "@/lib/api";
import { cn } from "@/lib/utils";

type IntelRow = {
  key: string;
  label: string;
  calls: number;
  input_tokens: number;
  output_tokens: number;
  cache_read_tokens: number;
  cache_write_tokens: number;
  cost: number;
};
type IntelResult = { rows: IntelRow[]; prices_missing: string[] | null };
type LaneRow = {
  worker: string;
  calls: number;
  input_tokens: number;
  output_tokens: number;
  cache_read: number;
  cache_write: number;
  ok: number;
  fails: number;
  cost: number;
  models: string[] | null;
};
type BudgetRow = {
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

type Summary = {
  total: {
    tokens: number;
    input: number;
    output: number;
    cache_read: number;
    cache_write: number;
    cost: number;
    currency: string;
    cache_hit_rate: number;
    prices_missing: string[] | null;
  };
  top_by_model: IntelResult;
  top_by_task: IntelResult;
  by_role: LaneRow[];
  by_profile: {
    profile_name: string;
    calls: number;
    tasks: number;
    input_tokens: number;
    output_tokens: number;
    cache_read_tokens: number;
    cache_write_tokens: number;
  }[];
  knowledge_cache: { entries: number; hits: number };
};

type Daily = {
  days: number;
  daily: {
    profile_name: string;
    date: string;
    input_tokens: number;
    output_tokens: number;
    cache_read_tokens: number;
  }[];
  judge: {
    calls: number;
    input_tokens: number;
    output_tokens: number;
    cache_read_tokens: number;
    cache_write_tokens: number;
    daily: { date: string; calls: number; input_tokens: number; output_tokens: number }[];
  };
};

// K-07（0.15.233）模型判官五项按天（/metrics/adjudicator，worker='adjudicator'
// 分账——与兜底判官 judge lane 是两本账，互不混淆）。
type AdjudicatorMetrics = {
  days: number;
  total: {
    day: string;
    calls: number;
    input_tokens: number;
    output_tokens: number;
    cache_read: number;
    cache_write: number;
  };
  daily: {
    day: string;
    calls: number;
    input_tokens: number;
    output_tokens: number;
    cache_read: number;
    cache_write: number;
  }[];
};

// 紧凑格式化 token 数（与 overview-tab 同公式）。
function fmtTokens(n: number): string {
  if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(n >= 10_000_000 ? 0 : 1)}M`;
  if (n >= 1000) return `${(n / 1000).toFixed(n >= 10000 ? 0 : 1)}k`;
  return String(n);
}

function fmtCost(n: number, currency: string): string {
  return `${n.toFixed(2)} ${currency}`;
}

const ROLE_LABELS: Record<string, string> = {
  planner: "规划",
  worker: "执行",
  judge: "判官",
  adjudicator: "模型判官",
  reminder: "提醒",
  system: "系统",
};

const ATTR_TAB_LABELS: Record<"model" | "role" | "task", string> = {
  model: "按模型",
  role: "按角色",
  task: "按任务",
};

// 每日归并：UsageDaily 行是 (profile, day) 粒度，趋势图按日求和。
function mergeDailyByDate(
  daily: Daily["daily"],
): { date: string; input: number; output: number; cache_read: number }[] {
  const byDate = new Map<string, { date: string; input: number; output: number; cache_read: number }>();
  for (const row of daily) {
    const cur = byDate.get(row.date) ?? { date: row.date, input: 0, output: 0, cache_read: 0 };
    cur.input += row.input_tokens;
    cur.output += row.output_tokens;
    cur.cache_read += row.cache_read_tokens;
    byDate.set(row.date, cur);
  }
  return [...byDate.values()].sort((a, b) => a.date.localeCompare(b.date));
}

// K-07：模型判官近 N 天迷你柱图——纯 CSS 柱（卡面：不引入新图表库），柱数与
// 接口 daily 数组一一对应（零填充，含 0 的天；0 值天用低透明度矮柱表示）。
function AdjudicatorBars({ daily }: { daily: AdjudicatorMetrics["daily"] }) {
  const max = Math.max(...daily.map((d) => d.input_tokens + d.output_tokens), 1);
  return (
    <div className="flex h-16 items-end gap-[2px]" role="img" aria-label={`模型判官近 ${daily.length} 天 token 柱图`}>
      {daily.map((d) => {
        const dayTotal = d.input_tokens + d.output_tokens;
        const h = Math.max((dayTotal / max) * 100, dayTotal > 0 ? 6 : 1.5);
        return (
          <div
            key={d.day}
            className="min-w-0 flex-1"
            title={`${d.day}：${d.calls} 次 · 输入 ${fmtTokens(d.input_tokens)} · 输出 ${fmtTokens(d.output_tokens)}`}
          >
            <div
              className="w-full rounded-t-[1px]"
              style={{
                height: `${h}%`,
                background: "var(--color-chart-3, #f59e0b)",
                opacity: dayTotal > 0 ? 1 : 0.35,
              }}
            />
          </div>
        );
      })}
    </div>
  );
}

export default function TokenIntelPage() {
  const [summary, setSummary] = React.useState<Summary | null>(null);
  const [daily, setDaily] = React.useState<Daily | null>(null);
  const [budgets, setBudgets] = React.useState<BudgetRow[]>([]);
  const [adjudicator, setAdjudicator] = React.useState<AdjudicatorMetrics | null>(null);
  const [loading, setLoading] = React.useState(true);
  const [error, setError] = React.useState("");
  // 归因表档位：model / role / task（卡面三档切换）。
  const [attribution, setAttribution] = React.useState<"model" | "role" | "task">("model");

  const load = React.useCallback(async () => {
    setLoading(true);
    setError("");
    try {
      const [s, d, b, adj] = await Promise.all([
        api.tokenIntelSummary(),
        api.tokenIntelDaily(30),
        api.tokenIntelBudget(),
        api.adjudicatorMetrics(30),
      ]);
      setSummary(s);
      setDaily(d);
      setBudgets(Array.isArray(b.budgets) ? b.budgets : []);
      setAdjudicator(adj);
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

  const total = summary?.total;
  const trend = React.useMemo(() => mergeDailyByDate(daily?.daily ?? []), [daily]);
  const judge = daily?.judge;
  const attrRows: { key: string; label: string; tokens: number; calls: number; cost: number; href?: string }[] =
    React.useMemo(() => {
      if (!summary) return [];
      if (attribution === "model") {
        return summary.top_by_model.rows.map((r) => ({
          key: r.key,
          label: r.label,
          tokens: r.input_tokens + r.output_tokens,
          calls: r.calls,
          cost: r.cost,
        }));
      }
      if (attribution === "task") {
        return summary.top_by_task.rows.map((r) => ({
          key: r.key,
          label: r.label,
          tokens: r.input_tokens + r.output_tokens,
          calls: r.calls,
          cost: r.cost,
          href: `/function/tasks/detail?id=${encodeURIComponent(r.key)}`,
        }));
      }
      return summary.by_role.map((r) => ({
        key: r.worker,
        label: ROLE_LABELS[r.worker] ?? r.worker,
        tokens: r.input_tokens + r.output_tokens,
        calls: r.calls,
        cost: r.cost,
      }));
    }, [summary, attribution]);
  const attrTotal = attrRows.reduce((sum, r) => sum + r.tokens, 0);

  return (
    <div className="p-4 md:p-6">
      <div className="mb-4 flex flex-wrap items-start justify-between gap-3">
        <div>
          <h1 className="font-semibold text-xl">Token Intelligence</h1>
          <p className="text-muted-foreground text-sm">
            用量、缓存命中、预算三件事随时看得见。只读视图：不提供改预算/换模型入口 （系统配置页职责）；自动停任务在
            H-05 执行层，这里只提示。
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

      {/* (a) 总览卡片 */}
      {total && (
        <div className="grid gap-3 md:grid-cols-2 xl:grid-cols-4">
          <Card>
            <CardHeader className="pb-2">
              <CardTitle className="flex items-center gap-2 text-base">
                <CoinsIcon className="size-4 text-primary" /> 总 token
              </CardTitle>
            </CardHeader>
            <CardContent>
              <div className="font-semibold text-2xl">{fmtTokens(total.tokens)}</div>
              <div className="text-muted-foreground text-xs">
                输入 {fmtTokens(total.input)} · 输出 {fmtTokens(total.output)}（缓存含在输入）
              </div>
            </CardContent>
          </Card>
          <Card>
            <CardHeader className="pb-2">
              <CardTitle className="flex items-center gap-2 text-base">
                <TrendingUpIcon className="size-4 text-primary" /> 总成本
              </CardTitle>
            </CardHeader>
            <CardContent>
              <div className="font-semibold text-2xl">{fmtCost(total.cost, total.currency)}</div>
              <div className="text-muted-foreground text-xs">
                单价表 × token；无单价按 0 计不猜价
                {(total.prices_missing?.length ?? 0) > 0 && (
                  <span className="text-amber-600">（{total.prices_missing?.length} 个模型未配价）</span>
                )}
              </div>
            </CardContent>
          </Card>
          <Card>
            <CardHeader className="pb-2">
              <CardTitle className="flex items-center gap-2 text-base">
                <GaugeIcon className="size-4 text-primary" /> 缓存命中率
              </CardTitle>
            </CardHeader>
            <CardContent>
              <div className="font-semibold text-2xl">{(total.cache_hit_rate * 100).toFixed(1)}%</div>
              <div className="text-muted-foreground text-xs">
                cache_read / input（分母 input 已含 cache_read，故 ≤100%）
              </div>
            </CardContent>
          </Card>
          <Card>
            <CardHeader className="pb-2">
              <CardTitle className="flex items-center gap-2 text-base">
                <DatabaseZapIcon className="size-4 text-primary" /> 判官用量
              </CardTitle>
            </CardHeader>
            <CardContent>
              <div className="font-semibold text-2xl">
                {judge ? fmtTokens(judge.input_tokens + judge.output_tokens) : "—"}
              </div>
              <div className="text-muted-foreground text-xs">
                {judge ? `${judge.calls} 次调用 · 近 ${daily?.days ?? 30} 天序列在下图` : "加载中"}
              </div>
            </CardContent>
          </Card>
        </div>
      )}

      {/* (b) 用量趋势 + 判官五项 */}
      {daily && (
        <div className="mt-4 grid gap-3 lg:grid-cols-3">
          <Card className="lg:col-span-2">
            <CardHeader className="pb-2">
              <CardTitle className="text-base">用量趋势（近 {daily.days} 天，全角色）</CardTitle>
              <CardDescription>按日归并（llm_usage (profile, day) 粒度求和）</CardDescription>
            </CardHeader>
            <CardContent className="h-64">
              {trend.length === 0 ? (
                <div className="flex h-full items-center justify-center text-muted-foreground text-sm">
                  近 {daily.days} 天无用量记录
                </div>
              ) : (
                <ResponsiveContainer width="100%" height="100%">
                  <BarChart data={trend}>
                    <CartesianGrid strokeDasharray="3 3" vertical={false} />
                    <XAxis dataKey="date" fontSize={11} tickLine={false} axisLine={false} />
                    <YAxis fontSize={11} tickLine={false} axisLine={false} width={44} />
                    <ChartTooltip />
                    <Bar dataKey="input" name="输入" fill="var(--color-chart-1, #3b82f6)" radius={[2, 2, 0, 0]} />
                    <Bar dataKey="output" name="输出" fill="var(--color-chart-2, #10b981)" radius={[2, 2, 0, 0]} />
                    <Bar
                      dataKey="cache_read"
                      name="缓存读"
                      fill="var(--color-chart-4, #a855f7)"
                      radius={[2, 2, 0, 0]}
                    />
                  </BarChart>
                </ResponsiveContainer>
              )}
            </CardContent>
          </Card>
          <Card>
            <CardHeader className="pb-2">
              <CardTitle className="text-base">判官用量（五项累计）</CardTitle>
              <CardDescription>worker='judge'（兜底判官 lane，llm_usage 账本同源）</CardDescription>
            </CardHeader>
            <CardContent className="flex flex-col gap-2 text-sm">
              {judge ? (
                <>
                  <div className="flex justify-between">
                    <span className="text-muted-foreground">调用次数</span>
                    <span className="font-medium">{judge.calls}</span>
                  </div>
                  <div className="flex justify-between">
                    <span className="text-muted-foreground">输入 token</span>
                    <span className="font-medium">{fmtTokens(judge.input_tokens)}</span>
                  </div>
                  <div className="flex justify-between">
                    <span className="text-muted-foreground">输出 token</span>
                    <span className="font-medium">{fmtTokens(judge.output_tokens)}</span>
                  </div>
                  <div className="flex justify-between">
                    <span className="text-muted-foreground">缓存读</span>
                    <span className="font-medium">{fmtTokens(judge.cache_read_tokens)}</span>
                  </div>
                  <div className="flex justify-between">
                    <span className="text-muted-foreground">缓存写</span>
                    <span className="font-medium">{fmtTokens(judge.cache_write_tokens)}</span>
                  </div>
                  {judge.daily.length > 0 && (
                    <div className="mt-1 h-24">
                      <ResponsiveContainer width="100%" height="100%">
                        <BarChart data={judge.daily}>
                          <XAxis dataKey="date" fontSize={10} tickLine={false} axisLine={false} />
                          <Bar
                            dataKey="input_tokens"
                            name="判官输入"
                            fill="var(--color-chart-3, #f59e0b)"
                            radius={[2, 2, 0, 0]}
                          />
                        </BarChart>
                      </ResponsiveContainer>
                    </div>
                  )}
                </>
              ) : (
                <div className="text-muted-foreground">—</div>
              )}
            </CardContent>
          </Card>
          {/* K-07（0.15.233）模型判官卡：审批/裁决 lane（worker='adjudicator'）
              五项按天——与上面 worker='judge' 的兜底判官是两本账。 */}
          <Card>
            <CardHeader className="pb-2">
              <CardTitle className="text-base">模型判官（五项累计）</CardTitle>
              <CardDescription>
                worker='adjudicator'（审批/裁决 lane，近 {adjudicator?.days ?? 30} 天零填充序列）
              </CardDescription>
            </CardHeader>
            <CardContent className="flex flex-col gap-2 text-sm">
              {adjudicator ? (
                <>
                  <div className="flex justify-between">
                    <span className="text-muted-foreground">调用次数</span>
                    <span className="font-medium">{adjudicator.total.calls}</span>
                  </div>
                  <div className="flex justify-between">
                    <span className="text-muted-foreground">输入 token</span>
                    <span className="font-medium">{fmtTokens(adjudicator.total.input_tokens)}</span>
                  </div>
                  <div className="flex justify-between">
                    <span className="text-muted-foreground">输出 token</span>
                    <span className="font-medium">{fmtTokens(adjudicator.total.output_tokens)}</span>
                  </div>
                  <div className="flex justify-between">
                    <span className="text-muted-foreground">缓存读</span>
                    <span className="font-medium">{fmtTokens(adjudicator.total.cache_read)}</span>
                  </div>
                  <div className="flex justify-between">
                    <span className="text-muted-foreground">缓存写</span>
                    <span className="font-medium">{fmtTokens(adjudicator.total.cache_write)}</span>
                  </div>
                  <div className="mt-1">
                    <AdjudicatorBars daily={adjudicator.daily} />
                    <div className="text-muted-foreground text-xs">
                      {adjudicator.daily.length} 根柱与接口逐日一一对应（含 0 的天）
                    </div>
                  </div>
                </>
              ) : (
                <div className="text-muted-foreground">—</div>
              )}
            </CardContent>
          </Card>
        </div>
      )}

      {/* (c) 归因表三档 */}
      {summary && (
        <Card className="mt-4">
          <CardHeader className="pb-2">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <CardTitle className="text-base">归因 Top-10（按 token 降序）</CardTitle>
              <div className="flex gap-1">
                {(["model", "role", "task"] as const).map((k) => (
                  <Button
                    key={k}
                    size="sm"
                    variant={attribution === k ? "default" : "outline"}
                    onClick={() => setAttribution(k)}
                  >
                    {ATTR_TAB_LABELS[k]}
                  </Button>
                ))}
              </div>
            </div>
          </CardHeader>
          <CardContent>
            {attrRows.length === 0 ? (
              <div className="text-muted-foreground text-sm">无用量记录</div>
            ) : (
              <div className="flex flex-col gap-1.5">
                <div className="flex items-center gap-3 text-muted-foreground text-xs">
                  <span className="w-40 shrink-0">名称</span>
                  <span className="w-16 shrink-0 text-right">调用</span>
                  <span className="w-20 shrink-0 text-right">token</span>
                  <span className="w-20 shrink-0 text-right">成本</span>
                  <span className="min-w-24 flex-1">占比</span>
                </div>
                {attrRows.map((r) => (
                  <div key={r.key} className="flex items-center gap-3 text-sm">
                    <span className="w-40 shrink-0 truncate" title={r.label}>
                      {r.href ? (
                        <Link className="underline" href={r.href}>
                          {r.label}
                        </Link>
                      ) : (
                        r.label
                      )}
                    </span>
                    <span className="w-16 shrink-0 text-right tabular-nums">{r.calls}</span>
                    <span className="w-20 shrink-0 text-right font-medium tabular-nums">{fmtTokens(r.tokens)}</span>
                    <span className="w-20 shrink-0 text-right tabular-nums">
                      {r.cost > 0 ? r.cost.toFixed(2) : "0"}
                    </span>
                    <div className="flex min-w-24 flex-1 items-center gap-2">
                      <Progress value={attrTotal > 0 ? (r.tokens / attrTotal) * 100 : 0} className="h-2" />
                      <span className="text-muted-foreground text-xs tabular-nums">
                        {attrTotal > 0 ? ((r.tokens / attrTotal) * 100).toFixed(0) : 0}%
                      </span>
                    </div>
                  </div>
                ))}
                {attribution === "model" && (summary.top_by_model.prices_missing?.length ?? 0) > 0 && (
                  <div className="text-amber-600 text-xs">
                    未配价模型（成本按 0 计）：{summary.top_by_model.prices_missing?.join("、")}
                  </div>
                )}
              </div>
            )}
          </CardContent>
        </Card>
      )}

      {/* (d) 预算条 + 缓存分层 */}
      <div className="mt-4 grid gap-3 lg:grid-cols-2">
        <Card>
          <CardHeader className="pb-2">
            <CardTitle className="text-base">预算用量（G-06 口径）</CardTitle>
            <CardDescription>超 80% 黄色、超 100% 红色并提示收尾——只提示，不停任务</CardDescription>
          </CardHeader>
          <CardContent className="flex flex-col gap-3">
            {budgets.length === 0 && (
              <div className="text-muted-foreground text-sm">未配置任何 token 预算（系统配置页可配）</div>
            )}
            {budgets.map((b) => {
              const limit = b.token_limit ?? 0;
              const pct = limit > 0 ? (b.tokens_used / limit) * 100 : 0;
              const over = pct >= 100;
              const warn = pct >= 80 && !over;
              const unlabeled = limit <= 0;
              let budgetLabel = `已用 ${fmtTokens(b.tokens_used)}（未设上限）`;
              if (!unlabeled) {
                budgetLabel = `${fmtTokens(b.tokens_used)} / ${fmtTokens(limit)}（${pct.toFixed(0)}%）`;
              }
              return (
                <div key={b.id} className="flex flex-col gap-1">
                  <div className="flex flex-wrap items-center justify-between gap-2 text-sm">
                    <span className="flex items-center gap-2">
                      {over && <AlertTriangleIcon className="size-4 text-destructive" />}
                      <span className="font-medium">{b.scope === "global" ? "全局默认档" : b.task_label}</span>
                      <Badge variant="outline" className="text-xs">
                        {b.period === "daily" ? "按日" : "按任务"}
                      </Badge>
                    </span>
                    <span
                      className={cn("tabular-nums", over && "font-medium text-destructive", warn && "text-amber-600")}
                    >
                      {budgetLabel}
                    </span>
                  </div>
                  {!unlabeled && (
                    <Progress value={Math.min(100, pct)} className={cn("h-2", over && "[&>div]:bg-destructive")} />
                  )}
                  {over && (
                    <div className="text-destructive text-xs">已超预算 100%——建议收尾（H-05 会按软预算自动暂停）</div>
                  )}
                </div>
              );
            })}
          </CardContent>
        </Card>
        <Card>
          <CardHeader className="pb-2">
            <CardTitle className="text-base">缓存分层</CardTitle>
            <CardDescription>三层缓存各自的命中情况；未落地的层显示「未启用」，不编造数字</CardDescription>
          </CardHeader>
          <CardContent className="flex flex-col gap-3 text-sm">
            <div className="flex items-center justify-between gap-2">
              <span className="font-medium">Prompt 缓存（llm_usage）</span>
              {total && (
                <span className="text-muted-foreground text-xs tabular-nums">
                  读 {fmtTokens(total.cache_read)} · 写 {fmtTokens(total.cache_write)} · 命中率{" "}
                  {(total.cache_hit_rate * 100).toFixed(1)}%
                </span>
              )}
            </div>
            <div className="flex items-center justify-between gap-2">
              <span className="font-medium">知识缓存（knowledge_cache，G-04）</span>
              {summary && (
                <span className="text-muted-foreground text-xs tabular-nums">
                  条目 {summary.knowledge_cache.entries} · 累计命中 {summary.knowledge_cache.hits}
                </span>
              )}
            </div>
            <div className="flex items-center justify-between gap-2">
              <span className="font-medium">工具 schema 指纹缓存（G-03）</span>
              <Badge variant="outline" className="text-muted-foreground">
                未启用
              </Badge>
            </div>
          </CardContent>
        </Card>
      </div>
    </div>
  );
}
