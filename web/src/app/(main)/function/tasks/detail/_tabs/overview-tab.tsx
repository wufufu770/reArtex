"use client";

import * as React from "react";

import {
  ActivityIcon,
  AlertTriangleIcon,
  BugIcon,
  CheckIcon,
  ClockIcon,
  CoinsIcon,
  GaugeIcon,
  ListChecksIcon,
  Loader2Icon,
  PencilIcon,
  PlusIcon,
  RefreshCwIcon,
  ShieldAlertIcon,
  ShieldCheckIcon,
  TargetIcon,
  Trash2Icon,
  XIcon,
} from "lucide-react";
import { toast } from "sonner";

import { StatusBadge } from "@/components/status-badge";
import { DifficultyBadge, GradeBadge, ImpactBadge } from "@/components/task-level-badge";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import {
  Dialog,
  DialogClose,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { NativeSelect, NativeSelectOption } from "@/components/ui/native-select";
import { Progress } from "@/components/ui/progress";
import { Spinner } from "@/components/ui/spinner";
import { Switch } from "@/components/ui/switch";
import { Textarea } from "@/components/ui/textarea";
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip";
import { ApiError, api } from "@/lib/api";
import type {
  AssetInterceptKind,
  AssetInterceptRule,
  Finding,
  ModelTokenStat,
  Stats,
  Task,
  TaskConstraint,
  TaskGoal,
  TaskNode,
  TaskScopeRow,
} from "@/lib/types";
import { cn } from "@/lib/utils";
import { visibleSetInterval } from "@/lib/visible-interval";

function formatApiError(e: unknown): string {
  return e instanceof ApiError ? `HTTP ${e.status}：${e.message}` : (e as Error)?.message || String(e);
}

// J-05（0.15.223）任务总结卡片：跑动=确定性进度面（计划节点/发现分布/预算），
// 终态=结果面（一句话 headline + 结构化数字 + C-03 评级 + 人工编辑）。与
// Delegations 抽屉同源（/tasks/{id}/summary）——同一份摘要，两处呈现。
type TaskSummaryView = {
  task_id: number;
  status: string;
  terminal: boolean;
  progress?: {
    plan_total: number;
    plan_completed: number;
    findings_total: number;
    findings_pending: number;
    findings_confirmed: number;
    findings_by_severity: Record<string, number> | null;
    delegation_blocked: boolean;
    budget: { used: number; limit: number; used_pct: number };
  } | null;
  result?: {
    grade: string;
    grade_summary: string;
    goals_met: number;
    goals_total: number;
    findings_total: number;
    findings_verified: number;
    top_severity: string;
    top_impact: number;
    retest_reproduced: number;
    retest_fixed: number;
    retest_inconclusive: number;
  } | null;
  headline: string;
  llm_rejected: boolean;
  edited_by: string;
};

const SUMMARY_SEVERITY_LABELS: Record<string, string> = {
  critical: "严重",
  high: "高危",
  medium: "中危",
  low: "低危",
  informational: "信息",
};

function TaskSummaryCard({ taskId }: { taskId: string }) {
  const [sum, setSum] = React.useState<TaskSummaryView | null>(null);
  const [loadErr, setLoadErr] = React.useState("");
  const [editing, setEditing] = React.useState(false);
  const [draft, setDraft] = React.useState("");
  const [saving, setSaving] = React.useState(false);

  const aliveRef = React.useRef(true);
  const taskIdRef = React.useRef(taskId);
  const seqRef = React.useRef(0);
  React.useEffect(() => {
    aliveRef.current = true;
    return () => {
      aliveRef.current = false;
    };
  }, []);
  React.useEffect(() => {
    taskIdRef.current = taskId;
    seqRef.current += 1;
    setSum(null);
    setLoadErr("");
    setEditing(false);
  }, [taskId]);

  const load = React.useCallback(async () => {
    const id = taskId;
    const seq = ++seqRef.current;
    const fresh = () => aliveRef.current && id === taskIdRef.current && seq === seqRef.current;
    try {
      const data = await api.taskSummary(id);
      if (!fresh()) return;
      setSum(data);
      setLoadErr("");
    } catch (e) {
      if (!fresh()) return;
      // 总结读失败不打断详情页主面，但必须显式留错，不能伪装成「无总结」。
      setSum(null);
      setLoadErr(e instanceof Error ? e.message : String(e));
    }
  }, [taskId]);

  React.useEffect(() => {
    void load();
  }, [load]);

  const save = async () => {
    if (!draft.trim()) return;
    setSaving(true);
    try {
      await api.editTaskSummary(taskId, draft.trim());
      setEditing(false);
      toast.success("总结已保存（人工编辑后自动重算不再覆盖）");
      await load();
    } catch (e) {
      const msg =
        e instanceof ApiError ? `保存失败（HTTP ${e.status}）：${e.message}` : `保存失败：${(e as Error).message}`;
      toast.error(msg);
    } finally {
      setSaving(false);
    }
  };

  if (!sum) {
    return loadErr ? (
      <Card className="border-destructive/40">
        <CardContent className="flex flex-wrap items-center justify-between gap-2 p-3 text-xs text-destructive">
          <span>任务总结加载失败：{loadErr}（不是「无总结」，点击重试）</span>
          <Button size="sm" variant="outline" onClick={() => void load()}>
            重试
          </Button>
        </CardContent>
      </Card>
    ) : null;
  }
  const prog = sum.progress ?? null;
  const res = sum.result ?? null;
  const sevRows = Object.entries(sum.progress?.findings_by_severity ?? {}).sort((a, b) => b[1] - a[1]);
  // 无 headline 时的占位文案（终态=可能仍在生成/失败；跑动=尚未到生成点）。
  let headlineText = sum.headline;
  if (!headlineText) {
    headlineText = sum.terminal ? "（总结生成中/生成失败——稍后刷新）" : "（跑动中——终态收口时生成一句话总结）";
  }

  return (
    <Card>
      <CardHeader className="pb-2">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <CardTitle className="flex items-center gap-2 text-base">任务总结</CardTitle>
          <div className="flex items-center gap-2">
            {sum.edited_by === "owner" && <Badge variant="outline">人工编辑</Badge>}
            {sum.llm_rejected && (
              <Badge variant="outline" className="border-amber-500/50 bg-amber-500/10 text-amber-600">
                模板（LLM 文案未过数字校验）
              </Badge>
            )}
            <Button
              size="sm"
              variant="ghost"
              onClick={() => {
                setDraft(sum.headline);
                setEditing(true);
              }}
            >
              <PencilIcon /> 编辑
            </Button>
          </div>
        </div>
      </CardHeader>
      <CardContent className="flex flex-col gap-3">
        {editing ? (
          <div className="flex flex-col gap-2">
            <Textarea
              aria-label="总结文案"
              value={draft}
              onChange={(e) => setDraft(e.target.value)}
              placeholder="一句话总结（300 字以内）"
              rows={2}
            />
            <div className="flex items-center gap-2">
              <Button size="sm" onClick={() => void save()} disabled={saving || !draft.trim()}>
                {saving ? <Loader2Icon className="animate-spin" /> : <CheckIcon />}
                保存
              </Button>
              <Button size="sm" variant="outline" onClick={() => setEditing(false)}>
                取消
              </Button>
            </div>
            <p className="text-muted-foreground text-xs">人工编辑后，终态自动重算不再覆盖这条文案。</p>
          </div>
        ) : (
          <p className="text-sm">{headlineText}</p>
        )}
        {res && (
          <div className="flex flex-wrap gap-x-6 gap-y-1.5 text-sm">
            <span>
              <span className="text-muted-foreground">目标：</span>
              {res.goals_met}/{res.goals_total}
            </span>
            <span>
              <span className="text-muted-foreground">发现：</span>
              {res.findings_total}（人工确认 {res.findings_verified}）
            </span>
            {res.top_severity && (
              <span>
                <span className="text-muted-foreground">最高严重度：</span>
                {SUMMARY_SEVERITY_LABELS[res.top_severity] ?? res.top_severity}
              </span>
            )}
            {res.top_impact > 0 && (
              <span>
                <span className="text-muted-foreground">最高影响层级：</span>L{res.top_impact}
              </span>
            )}
            {(res.retest_reproduced > 0 || res.retest_fixed > 0 || res.retest_inconclusive > 0) && (
              <span>
                <span className="text-muted-foreground">复测：</span>
                复现 {res.retest_reproduced} · 修复 {res.retest_fixed} · 无结论 {res.retest_inconclusive}
              </span>
            )}
            {res.grade && <GradeBadge g={res.grade} />}
          </div>
        )}
        {!res && prog && (
          <div className="flex flex-col gap-2">
            <div className="flex flex-wrap gap-x-6 gap-y-1.5 text-sm">
              <span>
                <span className="text-muted-foreground">计划节点：</span>
                {prog.plan_completed}/{prog.plan_total}
              </span>
              <span>
                <span className="text-muted-foreground">发现：</span>共 {prog.findings_total}（待复核{" "}
                {prog.findings_pending} · 已确认 {prog.findings_confirmed}）
              </span>
              {prog.delegation_blocked && <span className="text-amber-600">委派链阻塞中——需要关注</span>}
            </div>
            {sevRows.length > 0 && (
              <div className="flex flex-wrap gap-1.5">
                {sevRows.map(([sev, n]) => (
                  <Badge key={sev} variant="outline">
                    {SUMMARY_SEVERITY_LABELS[sev] ?? sev} ×{n}
                  </Badge>
                ))}
              </div>
            )}
            {prog.budget.limit > 0 && (
              <div className="flex items-center gap-2 text-sm">
                <span className="text-muted-foreground">Token 预算：</span>
                <Progress value={Math.min(100, prog.budget.used_pct)} className="h-2 w-40" />
                <span>
                  {fmtTokens(prog.budget.used)} / {fmtTokens(prog.budget.limit)}（{prog.budget.used_pct.toFixed(0)}%）
                </span>
              </div>
            )}
          </div>
        )}
      </CardContent>
    </Card>
  );
}

// 紧凑格式化 token 数（12345 → 12.3k，2000000 → 2M）。
function fmtTokens(n: number): string {
  if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(n >= 10_000_000 ? 0 : 1)}M`;
  if (n >= 1000) return `${(n / 1000).toFixed(n >= 10000 ? 0 : 1)}k`;
  return String(n);
}

// 缓存命中率 = 缓存读 / 输入（InputTokens 已含 cache_read 子集，故比值在 0–100%）。
function cacheHitRate(cacheRead: number, input: number): string {
  if (input <= 0) return "—";
  return `${Math.round((cacheRead / input) * 100)}%`;
}

// 测试范围一条的显示值：域名 / 网段 / 公司。
function scopeValue(row: TaskScopeRow): string {
  if (row.value) return row.value;
  if (row.domain) return row.domain;
  if (row.net) return row.net;
  if (row.company_id) return row.company_name?.trim() ? row.company_name : `企业 #${row.company_id}`;
  return "—";
}

const SCOPE_KIND_LABELS: Record<TaskScopeRow["kind"], string> = {
  company: "公司",
  root_domain: "根域名",
  subdomain: "子域名",
  ip: "IP",
  cidr: "网段",
  icp: "ICP",
  keyword: "关键词",
};

const SCOPE_SOURCE_LABELS: Record<TaskScopeRow["source"], string> = {
  auto: "自动",
  agent: "Agent",
  manual: "手动",
};

function StatCard({
  label,
  value,
  sub,
  icon: Icon,
}: {
  label: string;
  value: React.ReactNode;
  sub?: string;
  icon: React.ElementType;
}) {
  return (
    <Card className="gap-1.5">
      <CardHeader className="pb-0">
        <CardDescription className="flex items-center gap-1.5">
          <Icon className="size-3.5" /> {label}
        </CardDescription>
        <CardTitle className="text-2xl tabular-nums">{value}</CardTitle>
      </CardHeader>
      {sub && <CardContent className="text-muted-foreground text-xs">{sub}</CardContent>}
    </Card>
  );
}

export function OverviewTab({ taskId }: { taskId: string }) {
  const [task, setTask] = React.useState<Task | null>(null);
  const [stats, setStats] = React.useState<Stats | null>(null);
  const [intents, setIntents] = React.useState<TaskNode[]>([]);
  const [findings, setFindings] = React.useState<Finding[]>([]);
  const [coverage, setCoverage] = React.useState<{
    enabled: boolean;
    scope_rows: number;
    denominator: number;
    tested: number;
    pct: number | null;
    by_type: { type: string; total: number; tested: number }[];
  } | null>(null);
  // 正在重跑的意图 id（含 "__all__" 表示批量），用于禁用按钮 + 转圈。
  const [rerunning, setRerunning] = React.useState<Set<string>>(new Set());
  // 重跑写失败：留持久错误条目 + 重试，避免静默吞掉让用户误以为已生效。
  const [rerunErr, setRerunErr] = React.useState<{ key: string; msg: string } | null>(null);
  // 测试范围列表 + 新增表单状态。
  const [scope, setScope] = React.useState<TaskScopeRow[]>([]);
  const [scopeKind, setScopeKind] = React.useState<TaskScopeRow["kind"]>("root_domain");
  const [scopeValueInput, setScopeValueInput] = React.useState("");
  const [scopeBusy, setScopeBusy] = React.useState(false);
  const [scopeErr, setScopeErr] = React.useState("");
  // 按模型的 token 用量（来自常开的 llm_usage 计量账本，逐次精确）。
  const [modelTokens, setModelTokens] = React.useState<ModelTokenStat[]>([]);
  // 目标管理：目标列表 + 新增表单 + 行内编辑状态。
  const [goals, setGoals] = React.useState<TaskGoal[]>([]);
  const [goalText, setGoalText] = React.useState("");
  const [goalVuln, setGoalVuln] = React.useState("");
  const [goalBusy, setGoalBusy] = React.useState(false);
  const [goalErr, setGoalErr] = React.useState("");
  const [editingGoalId, setEditingGoalId] = React.useState<string | null>(null);
  const [editText, setEditText] = React.useState("");
  const [editVuln, setEditVuln] = React.useState("");
  // 目标不可达标定/解除（reason 为空即解除，仅暂停不结算）。
  const [unreachableTarget, setUnreachableTarget] = React.useState<(TaskGoal & { blocked_reason?: string }) | null>(
    null,
  );
  const [unreachableReason, setUnreachableReason] = React.useState("");
  const [unreachableBusy, setUnreachableBusy] = React.useState(false);
  const [regrading, setRegrading] = React.useState(false);
  // 约束管理：约束列表 + 新增表单 + 行内编辑状态。
  const [constraints, setConstraints] = React.useState<TaskConstraint[]>([]);
  const [conText, setConText] = React.useState("");
  const [conKind, setConKind] = React.useState<TaskConstraint["kind"]>("deny");
  const [conBusy, setConBusy] = React.useState(false);
  const [conErr, setConErr] = React.useState("");
  const [editingConId, setEditingConId] = React.useState<string | null>(null);
  const [editConText, setEditConText] = React.useState("");
  const [editConKind, setEditConKind] = React.useState<TaskConstraint["kind"]>("deny");

  // 子加载器读失败必须留错，不得吞成「暂无…」的假空态；alive/任务/序号三重守卫
  // 防止 A 任务迟到响应写进 B 任务（taskId 变化时先失效所有在途请求）。
  const [mainLoadErr, setMainLoadErr] = React.useState("");
  const [tokensLoadErr, setTokensLoadErr] = React.useState("");
  const [scopeLoadErr, setScopeLoadErr] = React.useState("");
  const [goalsLoadErr, setGoalsLoadErr] = React.useState("");
  const [constraintsLoadErr, setConstraintsLoadErr] = React.useState("");
  const [reloadTick, setReloadTick] = React.useState(0);
  const aliveRef = React.useRef(true);
  const taskIdRef = React.useRef(taskId);
  const mainSeqRef = React.useRef(0);
  const tokensSeqRef = React.useRef(0);
  const scopeSeqRef = React.useRef(0);
  const goalsSeqRef = React.useRef(0);
  const constraintsSeqRef = React.useRef(0);

  React.useEffect(() => {
    aliveRef.current = true;
    return () => {
      aliveRef.current = false;
    };
  }, []);
  React.useEffect(() => {
    taskIdRef.current = taskId;
    mainSeqRef.current += 1;
    tokensSeqRef.current += 1;
    scopeSeqRef.current += 1;
    goalsSeqRef.current += 1;
    constraintsSeqRef.current += 1;
    setMainLoadErr("");
    setRerunErr(null);
    setTokensLoadErr("");
    setScopeLoadErr("");
    setGoalsLoadErr("");
    setConstraintsLoadErr("");
    setTask(null);
    setStats(null);
    setIntents([]);
    setFindings([]);
    setCoverage(null);
    setModelTokens([]);
    setScope([]);
    setGoals([]);
    setConstraints([]);
    setEditingGoalId(null);
    setEditingConId(null);
  }, [taskId]);

  const loadTokens = React.useCallback(async () => {
    const id = taskId;
    const seq = ++tokensSeqRef.current;
    const fresh = () => aliveRef.current && id === taskIdRef.current && seq === tokensSeqRef.current;
    try {
      const resp = await api.tokensByModel(id);
      if (!fresh()) return;
      setModelTokens(resp.models);
      setTokensLoadErr("");
    } catch (e) {
      if (!fresh()) return;
      setTokensLoadErr(e instanceof Error ? e.message : String(e));
    }
  }, [taskId]);

  const loadScope = React.useCallback(async () => {
    const id = taskId;
    const seq = ++scopeSeqRef.current;
    const fresh = () => aliveRef.current && id === taskIdRef.current && seq === scopeSeqRef.current;
    try {
      const resp = await api.taskScope(id);
      if (!fresh()) return;
      setScope(resp.scope);
      setScopeLoadErr("");
    } catch (e) {
      if (!fresh()) return;
      setScopeLoadErr(e instanceof Error ? e.message : String(e));
    }
  }, [taskId]);

  const loadGoals = React.useCallback(async () => {
    const id = taskId;
    const seq = ++goalsSeqRef.current;
    const fresh = () => aliveRef.current && id === taskIdRef.current && seq === goalsSeqRef.current;
    try {
      const resp = await api.taskGoals(id);
      if (!fresh()) return;
      setGoals(resp.goals);
      setGoalsLoadErr("");
    } catch (e) {
      if (!fresh()) return;
      setGoalsLoadErr(e instanceof Error ? e.message : String(e));
    }
  }, [taskId]);

  const addGoal = async () => {
    const text = goalText.trim();
    if (!text) return;
    setGoalBusy(true);
    setGoalErr("");
    try {
      await api.addGoal(taskId, text, goalVuln.trim() || undefined);
      setGoalText("");
      setGoalVuln("");
      await loadGoals();
    } catch (e) {
      setGoalErr(e instanceof Error ? e.message : "添加失败");
    } finally {
      setGoalBusy(false);
    }
  };

  const startEditGoal = (g: TaskGoal) => {
    setEditingGoalId(g.id);
    setEditText(g.text);
    setEditVuln(g.vulnclass ?? "");
  };

  const cancelEditGoal = () => {
    setEditingGoalId(null);
    setEditText("");
    setEditVuln("");
  };

  const saveEditGoal = async (g: TaskGoal) => {
    const text = editText.trim();
    if (!text) return;
    setGoalBusy(true);
    setGoalErr("");
    try {
      await api.updateGoal(taskId, g.id, text, editVuln.trim() || undefined);
      cancelEditGoal();
      await loadGoals();
    } catch (e) {
      setGoalErr(e instanceof Error ? e.message : "保存失败");
    } finally {
      setGoalBusy(false);
    }
  };

  // G3-a：open 目标可标为不可达（只暂停不结算）；空理由=解除标记。
  const markUnreachable = async (g: TaskGoal, reason: string) => {
    setGoalBusy(true);
    setGoalErr("");
    try {
      await api.markGoalUnreachable(taskId, g.id, reason);
      toast.success(reason ? "目标已标为不可达（任务仅暂停，不结算）" : "已解除目标不可达标记");
      setUnreachableTarget(null);
      setUnreachableReason("");
      await loadGoals();
    } catch (e) {
      setGoalErr(e instanceof Error ? e.message : "标记失败");
      toast.error(`标记不可达失败：${(e as Error).message}`);
    } finally {
      setGoalBusy(false);
    }
  };

  // 终态任务人工重新评级（写入审计链，等级可能不变）。
  const regrade = async () => {
    if (regrading) return;
    setRegrading(true);
    try {
      const updated = await api.regradeTask(taskId);
      setTask(updated);
      toast.success(`已重新评级：${updated.grade || "—"}`);
    } catch (e) {
      toast.error(`重新评级失败：${(e as Error).message}`);
    } finally {
      setRegrading(false);
    }
  };

  const removeGoal = async (g: TaskGoal) => {
    setGoals((prev) => prev.filter((x) => x.id !== g.id));
    try {
      await api.deleteGoal(taskId, g.id);
    } catch {
      await loadGoals(); // 删除失败：重新拉取还原
    }
  };

  const loadConstraints = React.useCallback(async () => {
    const id = taskId;
    const seq = ++constraintsSeqRef.current;
    const fresh = () => aliveRef.current && id === taskIdRef.current && seq === constraintsSeqRef.current;
    try {
      const resp = await api.taskConstraints(id);
      if (!fresh()) return;
      setConstraints(resp.constraints);
      setConstraintsLoadErr("");
    } catch (e) {
      if (!fresh()) return;
      setConstraintsLoadErr(e instanceof Error ? e.message : String(e));
    }
  }, [taskId]);

  const addConstraint = async () => {
    const text = conText.trim();
    if (!text) return;
    setConBusy(true);
    setConErr("");
    try {
      await api.addConstraint(taskId, text, conKind);
      setConText("");
      await loadConstraints();
    } catch (e) {
      setConErr(e instanceof Error ? e.message : "添加失败");
    } finally {
      setConBusy(false);
    }
  };

  const startEditConstraint = (c: TaskConstraint) => {
    setEditingConId(c.id);
    setEditConText(c.text);
    setEditConKind(c.kind);
  };

  const cancelEditConstraint = () => {
    setEditingConId(null);
    setEditConText("");
    setEditConKind("deny");
  };

  const saveEditConstraint = async (c: TaskConstraint) => {
    const text = editConText.trim();
    if (!text) return;
    setConBusy(true);
    setConErr("");
    try {
      await api.updateConstraint(taskId, c.id, text, editConKind);
      cancelEditConstraint();
      await loadConstraints();
    } catch (e) {
      setConErr(e instanceof Error ? e.message : "保存失败");
    } finally {
      setConBusy(false);
    }
  };

  const removeConstraint = async (c: TaskConstraint) => {
    setConstraints((prev) => prev.filter((x) => x.id !== c.id));
    try {
      await api.deleteConstraint(taskId, c.id);
    } catch {
      await loadConstraints(); // 删除失败：重新拉取还原
    }
  };

  const addScope = async () => {
    const value = scopeValueInput.trim();
    if (!value) return;
    setScopeBusy(true);
    setScopeErr("");
    try {
      await api.addTaskScope(taskId, scopeKind, value);
      setScopeValueInput("");
      await loadScope();
    } catch (e) {
      setScopeErr(e instanceof Error ? e.message : "添加失败");
    } finally {
      setScopeBusy(false);
    }
  };

  const removeScope = async (row: TaskScopeRow) => {
    setScope((prev) => prev.filter((s) => s.id !== row.id));
    try {
      await api.deleteTaskScope(taskId, row.id);
    } catch {
      await loadScope(); // 删除失败：重新拉取还原
    }
  };

  const markRerun = (key: string, on: boolean) =>
    setRerunning((prev) => {
      const next = new Set(prev);
      if (on) next.add(key);
      else next.delete(key);
      return next;
    });

  // 重跑单条：置回 open（乐观更新本地 state，3s 轮询兜底），worker 会重新认领、从头再跑。
  const rerunOne = async (id: string) => {
    setRerunErr(null);
    markRerun(id, true);
    try {
      await api.rerunIntent(taskId, id);
      setIntents((prev) => prev.map((i) => (i.id === id ? { ...i, state: "open" } : i)));
    } catch (e) {
      const msg = `重跑意图 #${id} 失败：${formatApiError(e)}（未生效，可重试）`;
      setRerunErr({ key: id, msg });
      toast.error(msg);
    } finally {
      markRerun(id, false);
    }
  };

  // 批量重跑本任务全部 blocked。
  const rerunAll = async () => {
    setRerunErr(null);
    markRerun("__all__", true);
    try {
      await api.rerunBlocked(taskId);
      setIntents((prev) => prev.map((i) => (i.state === "blocked" ? { ...i, state: "open" } : i)));
    } catch (e) {
      const msg = `全部重跑失败：${formatApiError(e)}（未生效，可重试）`;
      setRerunErr({ key: "__all__", msg });
      toast.error(msg);
    } finally {
      markRerun("__all__", false);
    }
  };

  // biome-ignore lint/correctness/useExhaustiveDependencies: reloadTick 是显式重试触发器
  React.useEffect(() => {
    let cancelled = false;
    let loading = false;

    const load = async () => {
      if (loading) return;
      loading = true;
      const id = taskId;
      const seq = ++mainSeqRef.current;
      const fresh = () => !cancelled && aliveRef.current && id === taskIdRef.current && seq === mainSeqRef.current;
      try {
        const [taskResp, statsResp, intentsResp, findingsResp] = await Promise.all([
          api.task(id),
          api.stats(id),
          api.intents(id),
          api.findings(id),
        ]);
        if (!fresh()) return;
        const activeTask = statsResp.active_task;
        setTask(
          activeTask
            ? {
                ...taskResp,
                in_flight: activeTask.in_flight,
                goals_total: activeTask.goals_total,
                goals_met: activeTask.goals_met,
                engine_mode: statsResp.engine_mode ?? activeTask.engine_mode,
                paused: activeTask.paused,
              }
            : taskResp,
        );
        setStats(statsResp);
        setIntents(intentsResp);
        setFindings(findingsResp);
        setMainLoadErr("");
        // coverage is independent + may 503 when no asset store — fetch separately so
        // its failure never blocks the others.
        api
          .taskCoverage(id)
          .then((c) => {
            if (fresh()) setCoverage(c);
          })
          .catch(() => {
            // A transient coverage failure is retried by the next poll.
          });
      } catch (e) {
        if (!fresh()) return;
        // 主面读失败不得静默成「无任务/无意图/无发现」的假空态；3s 轮询会自动重试。
        setMainLoadErr(e instanceof Error ? e.message : String(e));
      } finally {
        loading = false;
      }
    };

    void load();
    void loadScope();
    void loadTokens();
    void loadGoals();
    void loadConstraints();
    // 测试范围不纳入 3s 轮询（避免持续失败放大）；失败由错误态显式「重试」触发。
    const timer = visibleSetInterval(() => {
      void load();
      void loadTokens();
      void loadGoals();
      void loadConstraints();
    }, 3000);
    return () => {
      cancelled = true;
      timer();
    };
  }, [taskId, loadScope, loadTokens, loadGoals, loadConstraints, reloadTick]);

  const running = intents.filter((i) => i.state === "running");
  const open = intents.filter((i) => i.state === "open");
  const blocked = intents.filter((i) => i.state === "blocked");
  const taskFindings = findings.filter((f) => f.task_id === taskId);
  const goalsPct = task?.goals_total ? Math.round(((task.goals_met ?? 0) / task.goals_total) * 100) : 0;
  // token 合计（跨全部模型），用于卡片头部总览。
  const tokenTotals = modelTokens.reduce(
    (acc, m) => {
      acc.input += m.input_tokens;
      acc.output += m.output_tokens;
      acc.cacheRead += m.cache_read_tokens;
      acc.cacheWrite += m.cache_write_tokens;
      acc.calls += m.calls;
      return acc;
    },
    { input: 0, output: 0, cacheRead: 0, cacheWrite: 0, calls: 0 },
  );

  const suggestionDiffers = Boolean(task?.suggested_difficulty) && task?.suggested_difficulty !== task?.task_difficulty;

  return (
    <div className="flex flex-col gap-4">
      {mainLoadErr ? (
        <div className="flex flex-wrap items-center justify-between gap-2 rounded-md border border-destructive/40 bg-destructive/10 px-3 py-2 text-xs text-destructive">
          <span>总览主数据加载失败：{mainLoadErr}（下方空态不可信，3 秒后自动重试）</span>
          <Button size="sm" variant="outline" onClick={() => setReloadTick((n) => n + 1)}>
            重试
          </Button>
        </div>
      ) : null}
      {/* J-05（0.15.223）顶部总结卡片：跑动=确定性进度面，终态=结果面（一句话
          headline + 结构化数字）。与 Delegations 抽屉同源（/tasks/{id}/summary）。 */}
      <TaskSummaryCard taskId={taskId} />
      <Card>
        <CardHeader>
          <CardTitle className="text-base">难度与评级</CardTitle>
          <CardDescription>已存难度用来筛选。系统建议按目标文本计算，不会自动改掉已存难度。</CardDescription>
        </CardHeader>
        <CardContent className="grid grid-cols-1 gap-4 sm:grid-cols-2 lg:grid-cols-5">
          <div className="flex flex-col gap-1.5">
            <div className="font-medium text-muted-foreground text-xs">难度</div>
            <DifficultyBadge d={task?.task_difficulty} title={task?.difficulty_reason} />
            {/* AUTO 判定面（AUTO-07）：manual=用户锁定（不被自动改写），auto=等判定。 */}
            {task?.difficulty_mode ? (
              <p className="text-muted-foreground text-xs">
                判定面：{task.difficulty_mode === "manual" ? "手动锁定" : "AUTO 判定"}
                {task.auto_fallback ? "（规则回退）" : ""}
              </p>
            ) : null}
            {task?.difficulty_reason?.trim() ? (
              <p className="break-words text-muted-foreground text-xs">{task.difficulty_reason.trim()}</p>
            ) : null}
            {task?.suggested_difficulty ? (
              <p className="break-words text-muted-foreground text-xs">
                系统建议：{task.suggested_difficulty}
                {task.suggested_difficulty_reason?.trim() ? `（${task.suggested_difficulty_reason.trim()}）` : ""}
                {suggestionDiffers ? "" : "，与已存难度一致"}
              </p>
            ) : null}
          </div>
          {/* 执行深度与拓扑（AUTO-07）：创建后当前版本只读展示；深度/拓扑显式锁定
              在创建表单「AUTO 执行档位」里做，详情改档入口随 AUTO-26。 */}
          <div className="flex flex-col gap-1.5">
            <div className="font-medium text-muted-foreground text-xs">执行深度与拓扑</div>
            <p className="break-words text-sm">
              深度：{task?.execution_depth ? task.execution_depth : "—"}
              {task?.execution_depth_mode === "manual" ? "（手动锁定）" : ""}
            </p>
            <p className="break-words text-sm">
              拓扑：{task?.execution_topology ? task.execution_topology : "—"}
              {task?.resolved_topology && task.resolved_topology !== task.execution_topology
                ? `（生效：${task.resolved_topology}）`
                : ""}
            </p>
            {typeof task?.auto_confidence === "number" ? (
              <p className="text-muted-foreground text-xs">
                判定置信：{task.auto_confidence.toFixed(2)}
                {task?.auto_fallback ? " · 规则回退" : ""}
              </p>
            ) : null}
            {/* EXEC-HONESTY-1：画像≠运行时约束，明确告知避免把深度/拓扑误读为并发或轮次上限 */}
            <p className="text-muted-foreground text-xs">
              说明：执行深度与拓扑是创建期规划画像与自动判定记录，不直接改变引擎的并发、轮次或超时上限。
            </p>
          </div>
          <div className="flex flex-col gap-1.5">
            <div className="flex items-center gap-2">
              <div className="font-medium text-muted-foreground text-xs">评级</div>
              {["done", "failed", "timeout"].includes(task?.status ?? "") && (
                <Button
                  size="sm"
                  variant="outline"
                  className="h-6 px-2 text-xs"
                  disabled={regrading}
                  onClick={() => void regrade()}
                  title="按当前证据重新计算终态评级（写入审计链）"
                >
                  {regrading && <Spinner data-icon="inline-start" />}
                  重新评级
                </Button>
              )}
            </div>
            <GradeBadge g={task?.grade} />
          </div>
          <div className="flex flex-col gap-1.5">
            <div className="font-medium text-muted-foreground text-xs">最高影响层级</div>
            <ImpactBadge level={task?.max_impact_level} />
          </div>
          <div className="flex flex-col gap-1.5">
            <div className="font-medium text-muted-foreground text-xs">评级摘要</div>
            <p className="whitespace-pre-wrap break-words text-sm">
              {task?.grade_summary?.trim() ? task.grade_summary.trim() : "—"}
            </p>
          </div>
        </CardContent>
      </Card>
      {/* 原始任务描述与目标(创建时填写的),置顶便于随时回看。 */}
      <Card>
        <CardHeader>
          <CardTitle className="flex items-center gap-2 text-base">
            <TargetIcon className="size-4 text-primary" /> 任务描述与目标
          </CardTitle>
        </CardHeader>
        <CardContent className="grid grid-cols-1 gap-4 sm:grid-cols-2">
          <div className="flex flex-col gap-1.5">
            <div className="font-medium text-muted-foreground text-xs">描述</div>
            <p className="whitespace-pre-wrap break-words text-sm">{task?.description?.trim() || "—"}</p>
          </div>
          <div className="flex flex-col gap-1.5">
            <div className="font-medium text-muted-foreground text-xs">目标</div>
            <p className="whitespace-pre-wrap break-words text-sm">{task?.goal?.trim() || "—"}</p>
          </div>
        </CardContent>
      </Card>
      {/* 执行档位（0.15.17）：难度×模式，只调请求级推理强度与资源帽——切档即时生效且缓存安全 */}
      <ExecutionProfileCard taskId={taskId} />
      {/* 运行档位（D-03-W3）：治理裁决档 L1/L2/L3——动作自动/升级人工/直接拒绝的口径 */}
      <RunProfileCard taskId={taskId} />
      <ResourceModeCard taskId={taskId} />
      {task?.unmet_goals_error ? (
        <Card className="border-destructive/40">
          <CardContent className="p-3 text-xs text-destructive">
            未达成目标读取失败：{task.unmet_goals_error}（不得据此认定任务已全部完成）
          </CardContent>
        </Card>
      ) : null}
      {Array.isArray(task?.unmet_goals) && (
        <Card>
          <CardHeader>
            <CardTitle className="flex items-center gap-2 text-base">
              <TargetIcon className="size-4 text-primary" /> 未达成目标
              <span className="font-normal text-muted-foreground text-xs">（还有条目时，收尾不会记为完成）</span>
            </CardTitle>
          </CardHeader>
          <CardContent>
            {task.unmet_goals.length === 0 ? (
              <p className="text-muted-foreground text-sm">无未达成目标</p>
            ) : (
              <ul className="flex flex-col gap-2">
                {task.unmet_goals.map((g) => (
                  <li key={g.node_id} className="rounded-md border px-3 py-2 text-sm">
                    <div className="font-medium">{g.text?.trim() || `目标 #${g.node_id}`}</div>
                    <div className="mt-1 text-muted-foreground">判定标准：{g.criteria?.trim() || "（无判定标准）"}</div>
                    <div className="text-muted-foreground">未达成原因：{g.reason?.trim() || "未标记达成"}</div>
                  </li>
                ))}
              </ul>
            )}
          </CardContent>
        </Card>
      )}
      {/* 目标管理：查看/新增/修改/删除本任务的探索目标。新增与修改会通知规划者并复活任务，
          删除仅通知规划者（不复活）。目标 = 最终可交付/可核验的结果，不是攻击步骤或侦察动作。 */}
      <Card>
        <CardHeader>
          <CardTitle className="flex items-center gap-2 text-base">
            <ListChecksIcon className="size-4 text-primary" /> 目标管理
            <span className="font-normal text-muted-foreground text-xs">
              （最终可核验的目标，共 {goals.length} 条；新增/修改会通知规划者并复活任务）
            </span>
          </CardTitle>
        </CardHeader>
        <CardContent className="flex flex-col gap-3">
          {/* 新增表单 */}
          <div className="flex flex-wrap items-center gap-2">
            <Input
              className="h-7 min-w-56 flex-1 text-sm"
              placeholder="新增目标，如『拿到管理员账号的越权访问』"
              value={goalText}
              onChange={(e) => setGoalText(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === "Enter") void addGoal();
              }}
              disabled={goalBusy}
            />
            <Input
              className="h-7 w-32 text-sm"
              placeholder="漏洞类(可选)"
              value={goalVuln}
              onChange={(e) => setGoalVuln(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === "Enter") void addGoal();
              }}
              disabled={goalBusy}
            />
            <Button size="sm" variant="outline" disabled={goalBusy || !goalText.trim()} onClick={() => void addGoal()}>
              <PlusIcon className="size-3.5" /> 添加
            </Button>
            {goalErr && <span className="text-red-500 text-xs">{goalErr}</span>}
            {goalsLoadErr && <span className="text-destructive text-xs">目标列表读取失败：{goalsLoadErr}</span>}
          </div>
          {/* 目标列表 */}
          {goals.length > 0 ? (
            /* 列表限高滚动：页面不被拉长（0.17.88） */
            <div className="flex max-h-[36rem] flex-col gap-1.5 overflow-y-auto pr-1">
              {goals.map((g) =>
                editingGoalId === g.id ? (
                  <div key={g.id} className="flex flex-wrap items-center gap-2 rounded-md border px-2.5 py-1.5">
                    <Input
                      className="h-7 min-w-56 flex-1 text-sm"
                      value={editText}
                      onChange={(e) => setEditText(e.target.value)}
                      onKeyDown={(e) => {
                        if (e.key === "Enter") void saveEditGoal(g);
                        if (e.key === "Escape") cancelEditGoal();
                      }}
                      disabled={goalBusy}
                      autoFocus
                    />
                    <Input
                      className="h-7 w-32 text-sm"
                      placeholder="漏洞类(可选)"
                      value={editVuln}
                      onChange={(e) => setEditVuln(e.target.value)}
                      onKeyDown={(e) => {
                        if (e.key === "Enter") void saveEditGoal(g);
                        if (e.key === "Escape") cancelEditGoal();
                      }}
                      disabled={goalBusy}
                    />
                    <Button
                      size="sm"
                      variant="ghost"
                      className="h-6 shrink-0 px-1.5"
                      disabled={goalBusy || !editText.trim()}
                      onClick={() => void saveEditGoal(g)}
                    >
                      <CheckIcon className="size-3.5 text-emerald-500" />
                    </Button>
                    <Button
                      size="sm"
                      variant="ghost"
                      className="h-6 shrink-0 px-1.5"
                      disabled={goalBusy}
                      onClick={cancelEditGoal}
                    >
                      <XIcon className="size-3.5" />
                    </Button>
                  </div>
                ) : (
                  <div key={g.id} className="flex items-center gap-2 rounded-md border px-2.5 py-1.5 text-sm">
                    <StatusBadge domain="goal" value={g.state} />
                    <span className="min-w-0 flex-1 break-words">{g.text}</span>
                    {g.vulnclass && (
                      <span className="shrink-0 rounded bg-muted px-1.5 py-0.5 text-muted-foreground text-xs">
                        {g.vulnclass}
                      </span>
                    )}
                    {(g as TaskGoal & { blocked_reason?: string }).blocked_reason ? (
                      <Badge
                        variant="outline"
                        className="shrink-0 text-[10px] text-amber-600"
                        title={(g as TaskGoal & { blocked_reason?: string }).blocked_reason}
                      >
                        不可达
                      </Badge>
                    ) : null}
                    {g.state === "open" && !["done", "failed", "timeout"].includes(task?.status ?? "") && (
                      <Button
                        size="sm"
                        variant="ghost"
                        className="h-6 shrink-0 px-1.5 text-xs"
                        disabled={goalBusy}
                        onClick={() => {
                          if ((g as TaskGoal & { blocked_reason?: string }).blocked_reason) {
                            void markUnreachable(g, "");
                            return;
                          }
                          setUnreachableTarget(g as TaskGoal & { blocked_reason?: string });
                          setUnreachableReason("");
                        }}
                        title="标记目标不可达（仅暂停不结算）；已有标记时可解除"
                      >
                        {(g as TaskGoal & { blocked_reason?: string }).blocked_reason ? "解除不可达" : "标记不可达"}
                      </Button>
                    )}
                    <Button
                      size="sm"
                      variant="ghost"
                      className="h-6 shrink-0 px-1.5"
                      disabled={goalBusy}
                      onClick={() => startEditGoal(g)}
                    >
                      <PencilIcon className="size-3.5" />
                    </Button>
                    <Button
                      size="sm"
                      variant="ghost"
                      className="h-6 shrink-0 px-1.5"
                      disabled={goalBusy}
                      onClick={() => void removeGoal(g)}
                    >
                      <Trash2Icon className="size-3.5 text-red-500" />
                    </Button>
                  </div>
                ),
              )}
            </div>
          ) : goalsLoadErr ? (
            <p className="text-destructive text-xs">
              目标列表加载失败：{goalsLoadErr}（不是「暂无目标」，下次轮询自动重试）
            </p>
          ) : (
            <p className="text-muted-foreground text-sm">暂无目标，添加后规划者会据此派发探索意图并判定达成。</p>
          )}
        </CardContent>
      </Card>
      {/* 操作约束管理：allow=允许 / deny=禁止。约束会在下一轮规划时注入 planner/worker 的系统
          提示以框定探索边界（注入范围可在 系统设置 里按 planner/worker 开关）。改动不即时打断，
          下一轮规划自然读到。 */}
      <Card>
        <CardHeader>
          <CardTitle className="flex items-center gap-2 text-base">
            <ShieldAlertIcon className="size-4 text-amber-500" /> 操作约束
            <span className="font-normal text-muted-foreground text-xs">
              （框定 planner/worker 的探索边界，共 {constraints.length} 条；改动下一轮规划生效）
            </span>
          </CardTitle>
        </CardHeader>
        <CardContent className="flex flex-col gap-3">
          {/* 新增表单 */}
          <div className="flex flex-wrap items-center gap-2">
            <NativeSelect
              size="sm"
              value={conKind}
              onChange={(e) => setConKind(e.target.value as TaskConstraint["kind"])}
            >
              <NativeSelectOption value="deny">禁止</NativeSelectOption>
              <NativeSelectOption value="allow">允许</NativeSelectOption>
            </NativeSelect>
            <Input
              className="h-7 min-w-56 flex-1 text-sm"
              placeholder="一条操作约束，如『仅测当前端口，不扫其他端口』"
              value={conText}
              onChange={(e) => setConText(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === "Enter") void addConstraint();
              }}
              disabled={conBusy}
            />
            <Button
              size="sm"
              variant="outline"
              disabled={conBusy || !conText.trim()}
              onClick={() => void addConstraint()}
            >
              <PlusIcon className="size-3.5" /> 添加
            </Button>
            {conErr && <span className="text-red-500 text-xs">{conErr}</span>}
            {constraintsLoadErr && (
              <span className="text-destructive text-xs">约束列表读取失败：{constraintsLoadErr}</span>
            )}
          </div>
          {/* 约束列表 */}
          {constraints.length > 0 ? (
            /* 列表限高滚动：页面不被拉长（0.17.88） */
            <div className="flex max-h-[36rem] flex-col gap-1.5 overflow-y-auto pr-1">
              {constraints.map((c) =>
                editingConId === c.id ? (
                  <div key={c.id} className="flex flex-wrap items-center gap-2 rounded-md border px-2.5 py-1.5">
                    <NativeSelect
                      size="sm"
                      value={editConKind}
                      onChange={(e) => setEditConKind(e.target.value as TaskConstraint["kind"])}
                    >
                      <NativeSelectOption value="deny">禁止</NativeSelectOption>
                      <NativeSelectOption value="allow">允许</NativeSelectOption>
                    </NativeSelect>
                    <Input
                      className="h-7 min-w-56 flex-1 text-sm"
                      value={editConText}
                      onChange={(e) => setEditConText(e.target.value)}
                      onKeyDown={(e) => {
                        if (e.key === "Enter") void saveEditConstraint(c);
                        if (e.key === "Escape") cancelEditConstraint();
                      }}
                      disabled={conBusy}
                      autoFocus
                    />
                    <Button
                      size="sm"
                      variant="ghost"
                      className="h-6 shrink-0 px-1.5"
                      disabled={conBusy || !editConText.trim()}
                      onClick={() => void saveEditConstraint(c)}
                    >
                      <CheckIcon className="size-3.5 text-emerald-500" />
                    </Button>
                    <Button
                      size="sm"
                      variant="ghost"
                      className="h-6 shrink-0 px-1.5"
                      disabled={conBusy}
                      onClick={cancelEditConstraint}
                    >
                      <XIcon className="size-3.5" />
                    </Button>
                  </div>
                ) : (
                  <div key={c.id} className="flex items-center gap-2 rounded-md border px-2.5 py-1.5 text-sm">
                    <span
                      className={`shrink-0 rounded px-1.5 py-0.5 text-xs ${
                        c.kind === "allow"
                          ? "bg-emerald-500/15 text-emerald-600 dark:text-emerald-400"
                          : "bg-red-500/15 text-red-600 dark:text-red-400"
                      }`}
                    >
                      {c.kind === "allow" ? "允许" : "禁止"}
                    </span>
                    <span className="min-w-0 flex-1 break-words">{c.text}</span>
                    <Button
                      size="sm"
                      variant="ghost"
                      className="h-6 shrink-0 px-1.5"
                      disabled={conBusy}
                      onClick={() => startEditConstraint(c)}
                    >
                      <PencilIcon className="size-3.5" />
                    </Button>
                    <Button
                      size="sm"
                      variant="ghost"
                      className="h-6 shrink-0 px-1.5"
                      disabled={conBusy}
                      onClick={() => void removeConstraint(c)}
                    >
                      <Trash2Icon className="size-3.5 text-red-500" />
                    </Button>
                  </div>
                ),
              )}
            </div>
          ) : constraintsLoadErr ? (
            <p className="text-destructive text-xs">
              操作约束加载失败：{constraintsLoadErr}（不是「暂无约束」，下次轮询自动重试）
            </p>
          ) : (
            <p className="text-muted-foreground text-sm">
              暂无操作约束。建任务时会自动从描述/目标抽取；也可在此手动增删改，用来框定「允许/禁止做哪些操作」。
            </p>
          )}
        </CardContent>
      </Card>
      <TaskInterceptRulesCard taskId={taskId} />
      {coverage?.enabled && coverage.scope_rows > 0 && (
        <Card>
          <CardHeader>
            <CardTitle className="flex items-center gap-2 text-base">
              <TargetIcon className="size-4 text-emerald-500" /> 资产测试覆盖度
              <span className="font-normal text-muted-foreground text-xs">（粗估，仅供参考）</span>
            </CardTitle>
          </CardHeader>
          <CardContent className="flex flex-col gap-3">
            <div className="flex items-baseline gap-3">
              <span className="font-semibold text-2xl tabular-nums">
                {coverage.pct != null ? `${Math.round(coverage.pct * 100)}%` : "—"}
              </span>
              <span className="text-muted-foreground text-sm">
                已测 {coverage.tested} / 范围内 {coverage.denominator}
              </span>
            </div>
            {coverage.pct != null && <Progress value={Math.round(coverage.pct * 100)} />}
            {coverage.by_type.length > 0 && (
              <div className="flex flex-wrap gap-1.5 text-xs">
                {coverage.by_type.map((b) => (
                  <span key={b.type} className="rounded bg-muted px-1.5 py-0.5">
                    <span className="text-muted-foreground">{b.type}</span>{" "}
                    <span className="font-medium tabular-nums">
                      {b.tested}/{b.total}
                    </span>
                  </span>
                ))}
              </div>
            )}
          </CardContent>
        </Card>
      )}
      {/* LLM Token 用量：按模型分组，数据来自 llm_records（需开启 LLM 录制）。 */}
      <Card>
        <CardHeader>
          <CardTitle className="flex items-center gap-2 text-base">
            <CoinsIcon className="size-4 text-amber-500" /> LLM Token 用量
            <span className="font-normal text-muted-foreground text-xs">
              （按模型统计{tokenTotals.calls > 0 ? `，共 ${tokenTotals.calls} 次调用` : ""}）
            </span>
          </CardTitle>
        </CardHeader>
        <CardContent className="flex flex-col gap-3">
          {modelTokens.length > 0 ? (
            <>
              {/* 合计总览 */}
              <div className="flex flex-wrap items-baseline gap-x-4 gap-y-1 text-sm">
                <span className="tabular-nums">
                  <span className="text-muted-foreground">输入 </span>
                  <span className="font-semibold">{fmtTokens(tokenTotals.input)}</span>
                </span>
                <span className="tabular-nums">
                  <span className="text-muted-foreground">输出 </span>
                  <span className="font-semibold">{fmtTokens(tokenTotals.output)}</span>
                </span>
                <span className="tabular-nums">
                  <span className="text-muted-foreground">缓存读 </span>
                  <span className="font-semibold">{fmtTokens(tokenTotals.cacheRead)}</span>
                </span>
                <span className="tabular-nums">
                  <span className="text-muted-foreground">缓存命中率 </span>
                  <span className="font-semibold text-emerald-500">
                    {cacheHitRate(tokenTotals.cacheRead, tokenTotals.input)}
                  </span>
                </span>
              </div>
              {/* 按模型明细表 */}
              <div className="overflow-x-auto">
                <table className="w-full text-sm">
                  <thead>
                    <tr className="border-b text-left text-muted-foreground text-xs">
                      <th className="py-1.5 pr-3 font-medium">模型</th>
                      <th className="py-1.5 pr-3 text-right font-medium">调用</th>
                      <th className="py-1.5 pr-3 text-right font-medium">输入</th>
                      <th className="py-1.5 pr-3 text-right font-medium">输出</th>
                      <th className="py-1.5 pr-3 text-right font-medium">缓存读</th>
                      <th className="py-1.5 text-right font-medium">命中率</th>
                    </tr>
                  </thead>
                  <tbody>
                    {modelTokens.map((m) => (
                      <tr key={m.model} className="border-b last:border-0">
                        <td className="max-w-[16rem] truncate py-1.5 pr-3 font-mono text-xs" title={m.model}>
                          {m.model}
                        </td>
                        <td className="py-1.5 pr-3 text-right tabular-nums">{m.calls}</td>
                        <td className="py-1.5 pr-3 text-right tabular-nums">{fmtTokens(m.input_tokens)}</td>
                        <td className="py-1.5 pr-3 text-right tabular-nums">{fmtTokens(m.output_tokens)}</td>
                        <td className="py-1.5 pr-3 text-right tabular-nums">{fmtTokens(m.cache_read_tokens)}</td>
                        <td className="py-1.5 text-right text-emerald-500 tabular-nums">
                          {cacheHitRate(m.cache_read_tokens, m.input_tokens)}
                        </td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            </>
          ) : tokensLoadErr ? (
            <p className="text-destructive text-xs">
              LLM 用量加载失败：{tokensLoadErr}（不是「暂无用量」，下次轮询自动重试）
            </p>
          ) : (
            <p className="text-muted-foreground text-sm">暂无 LLM 用量（任务尚未产生调用，或记录仍在写入）。</p>
          )}
        </CardContent>
      </Card>
      {/* 测试范围：覆盖度分母 + 授权边界，可手动增删。 */}
      <Card>
        <CardHeader>
          <CardTitle className="flex items-center gap-2 text-base">
            <ShieldCheckIcon className="size-4 text-emerald-500" /> 测试范围
            <span className="font-normal text-muted-foreground text-xs">
              （覆盖度分母 + 授权边界，共 {scope.length} 条）
            </span>
          </CardTitle>
        </CardHeader>
        <CardContent className="flex flex-col gap-3">
          {/* 新增表单 */}
          <div className="flex flex-wrap items-center gap-2">
            <NativeSelect
              size="sm"
              value={scopeKind}
              onChange={(e) => setScopeKind(e.target.value as TaskScopeRow["kind"])}
            >
              <NativeSelectOption value="root_domain">根域名</NativeSelectOption>
              <NativeSelectOption value="subdomain">子域名</NativeSelectOption>
              <NativeSelectOption value="ip">IP</NativeSelectOption>
              <NativeSelectOption value="cidr">网段</NativeSelectOption>
              <NativeSelectOption value="icp">ICP</NativeSelectOption>
              <NativeSelectOption value="keyword">关键词</NativeSelectOption>
              <NativeSelectOption value="company">公司</NativeSelectOption>
            </NativeSelect>
            <Input
              className="h-7 w-56 text-sm"
              placeholder={
                scopeKind === "company"
                  ? "公司名或 id"
                  : scopeKind === "ip" || scopeKind === "cidr"
                    ? "如 10.0.0.1 或 10.0.0.0/24"
                    : scopeKind === "icp"
                      ? "如 京ICP备12345678号-1"
                      : scopeKind === "keyword"
                        ? "如 企业名称关键词"
                        : "如 example.com"
              }
              value={scopeValueInput}
              onChange={(e) => setScopeValueInput(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === "Enter") void addScope();
              }}
              disabled={scopeBusy}
            />
            <Button
              size="sm"
              variant="outline"
              disabled={scopeBusy || !scopeValueInput.trim()}
              onClick={() => void addScope()}
            >
              <PlusIcon className="size-3.5" /> 添加
            </Button>
            {scopeErr && <span className="text-red-500 text-xs">{scopeErr}</span>}
          </div>
          {/* 范围列表 */}
          {scope.length > 0 ? (
            /* 列表限高滚动：页面不被拉长（0.17.88） */
            <div className="flex max-h-[36rem] flex-col gap-1.5 overflow-y-auto pr-1">
              {scope.map((row) => (
                <div key={row.id} className="flex items-center gap-2 rounded-md border px-2.5 py-1.5 text-sm">
                  <span className="shrink-0 rounded bg-muted px-1.5 py-0.5 text-muted-foreground text-xs">
                    {SCOPE_KIND_LABELS[row.kind]}
                  </span>
                  <span className="min-w-0 flex-1 truncate font-mono text-xs">{scopeValue(row)}</span>
                  <span className="shrink-0 text-muted-foreground text-xs">{SCOPE_SOURCE_LABELS[row.source]}</span>
                  {row.task_id.toString() === taskId ? (
                    <Button
                      size="sm"
                      variant="ghost"
                      className="h-6 shrink-0 px-1.5"
                      onClick={() => void removeScope(row)}
                    >
                      <Trash2Icon className="size-3.5 text-red-500" />
                    </Button>
                  ) : (
                    <span className="shrink-0 text-muted-foreground text-xs">继承</span>
                  )}
                </div>
              ))}
            </div>
          ) : scopeLoadErr ? (
            <div className="flex flex-wrap items-center gap-2">
              <p className="text-destructive text-xs">测试范围加载失败：{scopeLoadErr}（不是「暂无范围」，点击重试）</p>
              <Button size="sm" variant="outline" onClick={() => void loadScope()}>
                重试
              </Button>
            </div>
          ) : (
            <p className="text-muted-foreground text-sm">暂无测试范围，添加后可作为资产覆盖度的分母。</p>
          )}
        </CardContent>
      </Card>
      {/* Heartbeat */}
      <Card>
        <CardHeader>
          <CardTitle className="flex items-center gap-2 text-base">
            <ActivityIcon className="size-4 text-blue-500" /> 心跳
          </CardTitle>
        </CardHeader>
        <CardContent className="grid grid-cols-2 gap-4 sm:grid-cols-4">
          <div>
            <div className="text-muted-foreground text-xs">引擎态</div>
            <StatusBadge
              domain="engine"
              value={stats?.engine_mode ?? task?.engine_mode ?? "idle"}
              dot
              className="mt-1"
            />
          </div>
          <div>
            <div className="text-muted-foreground text-xs">运行中 Worker</div>
            <div className="mt-1 font-semibold text-lg tabular-nums">{running.length}</div>
          </div>
          <div>
            <div className="text-muted-foreground text-xs">最近活动</div>
            <div className="mt-1 inline-flex items-center gap-1 text-sm">
              <ClockIcon className="size-3.5" />
              {task?.last_activity ? new Date(task.last_activity).toLocaleTimeString("zh-CN") : "—"}
            </div>
          </div>
          <div>
            <div className="text-muted-foreground text-xs">
              目标 {task?.goals_met ?? 0}/{task?.goals_total ?? 0}
            </div>
            <Progress value={goalsPct} className="mt-2" />
          </div>
          {task?.completed_unix && task.completed_unix > 0 ? (
            <div>
              <div className="text-muted-foreground text-xs">完成时间</div>
              <div className="mt-1 inline-flex items-center gap-1 text-sm">
                <ClockIcon className="size-3.5" />
                {new Date(task.completed_unix * 1000).toLocaleString("zh-CN")}
              </div>
            </div>
          ) : null}
        </CardContent>
      </Card>

      {/* Work set */}
      <div className="grid grid-cols-1 gap-4 lg:grid-cols-3">
        <Card>
          <CardHeader>
            <CardTitle className="flex items-center gap-2 text-sm">
              <TargetIcon className="size-4" /> 进行中意图
            </CardTitle>
          </CardHeader>
          <CardContent className="flex flex-col gap-2">
            {running.slice(0, 6).map((i) => (
              <div key={i.id} className="flex items-center gap-2 text-sm">
                <StatusBadge domain="intent" value={i.state} />
                <span className="min-w-0 flex-1 truncate">{i.payload}</span>
              </div>
            ))}
            {running.length === 0 && <p className="text-muted-foreground text-sm">暂无进行中意图</p>}
          </CardContent>
        </Card>

        <Card>
          <CardHeader>
            <CardTitle className="flex items-center gap-2 text-sm">
              <AlertTriangleIcon className="size-4 text-amber-500" /> 需要关注
            </CardTitle>
          </CardHeader>
          <CardContent className="grid grid-cols-2 gap-3 text-sm">
            <div>
              <div className="font-semibold text-2xl text-red-600 tabular-nums">{taskFindings.length}</div>
              <div className="text-muted-foreground text-xs">确认漏洞</div>
            </div>
            <div>
              <div className="font-semibold text-2xl text-blue-600 tabular-nums">{running.length}</div>
              <div className="text-muted-foreground text-xs">执行中</div>
            </div>
            <div>
              <div className="font-semibold text-2xl tabular-nums">{open.length}</div>
              <div className="text-muted-foreground text-xs">frontier 待领</div>
            </div>
            <div>
              <div className="font-semibold text-2xl text-red-600 tabular-nums">{blocked.length}</div>
              <div className="text-muted-foreground text-xs">被拦意图</div>
            </div>
          </CardContent>
        </Card>

        <Card>
          <CardHeader>
            <CardTitle className="flex items-center gap-2 text-sm">
              <BugIcon className="size-4 text-red-500" /> 最近发现
            </CardTitle>
          </CardHeader>
          <CardContent className="flex flex-col gap-2">
            {taskFindings.slice(0, 6).map((f) => (
              <div key={f.id} className="flex items-center gap-2 text-sm">
                <StatusBadge domain="severity" value={f.severity} dot />
                <span className="min-w-0 flex-1 truncate">{f.summary}</span>
              </div>
            ))}
            {taskFindings.length === 0 && <p className="text-muted-foreground text-sm">暂无发现</p>}
          </CardContent>
        </Card>
      </div>

      {/* Blocked intents — 出错/被拦(如 LLM 网络问题)的意图，可一键重跑：置回 open，
          worker 会重新认领、从头再跑（已写回图谱的数据保留）；任务若已终态/暂停会自动复活。 */}
      {blocked.length > 0 && (
        <Card className="border-red-500/30">
          <CardHeader className="flex-row items-center justify-between gap-2 space-y-0">
            <CardTitle className="flex items-center gap-2 text-sm">
              <AlertTriangleIcon className="size-4 text-red-500" /> 被拦/出错意图
              <span className="font-normal text-muted-foreground text-xs">（共 {blocked.length} 条，可重跑）</span>
            </CardTitle>
            <Button size="sm" variant="outline" disabled={rerunning.has("__all__")} onClick={() => void rerunAll()}>
              <RefreshCwIcon className={`size-3.5 ${rerunning.has("__all__") ? "animate-spin" : ""}`} />
              全部重跑
            </Button>
          </CardHeader>
          <CardContent className="flex flex-col gap-2">
            {rerunErr && (
              <div
                role="alert"
                className="flex flex-wrap items-center gap-2 rounded-md border border-destructive/40 bg-destructive/10 px-2.5 py-1.5 text-destructive text-xs"
              >
                <span>{rerunErr.msg}</span>
                <Button
                  size="sm"
                  variant="outline"
                  className="h-6 px-2 text-[11px]"
                  disabled={rerunning.size > 0}
                  onClick={() => void (rerunErr.key === "__all__" ? rerunAll() : rerunOne(rerunErr.key))}
                >
                  重试
                </Button>
              </div>
            )}
            {blocked.slice(0, 20).map((i) => (
              <div key={i.id} className="flex items-center gap-2 text-sm">
                <StatusBadge domain="intent" value={i.state} />
                <span className="min-w-0 flex-1 truncate">{i.payload}</span>
                <Button
                  size="sm"
                  variant="ghost"
                  className="h-7 shrink-0 px-2 text-xs"
                  disabled={rerunning.has(i.id)}
                  onClick={() => void rerunOne(i.id)}
                >
                  <RefreshCwIcon className={`size-3 ${rerunning.has(i.id) ? "animate-spin" : ""}`} />
                  重跑
                </Button>
              </div>
            ))}
            {blocked.length > 20 && (
              <p className="text-muted-foreground text-xs">
                仅显示前 20 条，点「全部重跑」处理剩余 {blocked.length - 20} 条。
              </p>
            )}
          </CardContent>
        </Card>
      )}

      {/* Stat cards */}
      <div className="grid grid-cols-2 gap-4 lg:grid-cols-3">
        <StatCard label="待领意图" value={open.length} icon={ShieldCheckIcon} sub="frontier 开放" />
        <StatCard label="确认发现" value={taskFindings.length} icon={BugIcon} sub="本任务" />
        <StatCard label="意图总数" value={intents.length} icon={AlertTriangleIcon} sub="本任务全部意图" />
      </div>

      {/* 标记目标不可达：reason 必填，只暂停不结算 */}
      <Dialog
        open={unreachableTarget !== null}
        onOpenChange={(open) => {
          if (!open && !unreachableBusy) {
            setUnreachableTarget(null);
            setUnreachableReason("");
          }
        }}
      >
        <DialogContent className="sm:max-w-md">
          <DialogHeader>
            <DialogTitle>标记目标不可达</DialogTitle>
            <DialogDescription>
              写明不可达原因后只暂停该目标（不会结算任务）；后续可在目标行点「解除不可达」清标记。
            </DialogDescription>
          </DialogHeader>
          <div className="grid gap-2">
            <div className="rounded-md border px-3 py-2 text-sm">{unreachableTarget?.text}</div>
            <Textarea
              aria-label="不可达原因"
              value={unreachableReason}
              onChange={(e) => setUnreachableReason(e.target.value)}
              placeholder="例如：入口已下线、目标无授权范围"
              rows={3}
            />
          </div>
          <DialogFooter>
            <DialogClose asChild>
              <Button variant="outline" disabled={unreachableBusy}>
                取消
              </Button>
            </DialogClose>
            <Button
              disabled={unreachableBusy || !unreachableReason.trim()}
              onClick={() => {
                if (!unreachableTarget) return;
                setUnreachableBusy(true);
                void markUnreachable(unreachableTarget, unreachableReason.trim()).finally(() =>
                  setUnreachableBusy(false),
                );
              }}
            >
              确认标为不可达
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </div>
  );
}

const TASK_RULE_KIND_OPTIONS: { value: AssetInterceptKind; label: string; placeholder: string }[] = [
  { value: "exact_domain", label: "域名(全等)", placeholder: "example.gov.cn" },
  { value: "exact_ip", label: "IP(全等)", placeholder: "203.0.113.10" },
  { value: "exact_url", label: "URL(全等)", placeholder: "https://example.com/login" },
  { value: "fuzzy_domain", label: "域名(模糊)", placeholder: ".gov.cn" },
  { value: "fuzzy_ip", label: "IP(模糊)", placeholder: "203.0.113." },
  { value: "fuzzy_url", label: "URL(模糊)", placeholder: "/admin" },
  { value: "cidr", label: "CIDR 网段", placeholder: "192.168.0.0/16" },
];

const TASK_RULE_KIND_LABEL: Record<AssetInterceptKind, string> = Object.fromEntries(
  TASK_RULE_KIND_OPTIONS.map((o) => [o.value, o.label]),
) as Record<AssetInterceptKind, string>;

// TaskInterceptRulesCard 在任务详情总览里管理「任务级资产拦截 / 允许规则」：
// 列表 + 新增 + 行内编辑 + 删除 + 启用开关。规则仅本任务生效，不进全局表。
function TaskInterceptRulesCard({ taskId }: { taskId: string }) {
  const [rules, setRules] = React.useState<AssetInterceptRule[]>([]);
  const [busy, setBusy] = React.useState(false);
  const [err, setErr] = React.useState("");
  const [newAction, setNewAction] = React.useState<"block" | "allow">("block");
  const [newKind, setNewKind] = React.useState<AssetInterceptKind>("fuzzy_domain");
  const [newPattern, setNewPattern] = React.useState("");
  const [newNote, setNewNote] = React.useState("");
  const [editId, setEditId] = React.useState<number | null>(null);
  const [editAction, setEditAction] = React.useState<"block" | "allow">("block");
  const [editKind, setEditKind] = React.useState<AssetInterceptKind>("fuzzy_domain");
  const [editPattern, setEditPattern] = React.useState("");
  const [editNote, setEditNote] = React.useState("");

  const aliveRef = React.useRef(true);
  const taskIdRef = React.useRef(taskId);
  const seqRef = React.useRef(0);
  React.useEffect(() => {
    aliveRef.current = true;
    return () => {
      aliveRef.current = false;
    };
  }, []);
  React.useEffect(() => {
    taskIdRef.current = taskId;
    seqRef.current += 1;
    setRules([]);
    setErr("");
    setEditId(null);
  }, [taskId]);

  const load = React.useCallback(async () => {
    const id = taskId;
    const seq = ++seqRef.current;
    const fresh = () => aliveRef.current && id === taskIdRef.current && seq === seqRef.current;
    try {
      const data = await api.taskInterceptRules(id);
      if (!fresh()) return;
      setRules(data);
    } catch (e) {
      if (!fresh()) return;
      toast.error(`读取任务级拦截规则失败：${formatApiError(e)}`);
    }
  }, [taskId]);

  React.useEffect(() => {
    void load();
  }, [load]);

  async function add() {
    if (!newPattern.trim()) return;
    setBusy(true);
    setErr("");
    try {
      await api.createTaskInterceptRule(taskId, {
        action: newAction,
        kind: newKind,
        pattern: newPattern.trim(),
        note: newNote.trim(),
        enabled: true,
      });
      setNewPattern("");
      setNewNote("");
      await load();
    } catch (e) {
      setErr((e as Error).message);
    } finally {
      setBusy(false);
    }
  }

  function startEdit(r: AssetInterceptRule) {
    setEditId(r.id);
    setEditAction(r.action ?? "block");
    setEditKind(r.kind);
    setEditPattern(r.pattern);
    setEditNote(r.note);
    setErr("");
  }

  async function saveEdit(r: AssetInterceptRule) {
    if (!editPattern.trim()) return;
    setBusy(true);
    setErr("");
    try {
      await api.updateTaskInterceptRule(taskId, r.id, {
        action: editAction,
        kind: editKind,
        pattern: editPattern.trim(),
        note: editNote.trim(),
        enabled: r.enabled,
      });
      setEditId(null);
      await load();
    } catch (e) {
      setErr((e as Error).message);
    } finally {
      setBusy(false);
    }
  }

  async function remove(r: AssetInterceptRule) {
    setRules((prev) => prev.filter((x) => x.id !== r.id));
    try {
      await api.deleteTaskInterceptRule(taskId, r.id);
    } catch (e) {
      toast.error(`删除规则失败：${formatApiError(e)}；正在重新加载列表以回滚`);
      await load();
    }
  }

  async function toggle(r: AssetInterceptRule) {
    setRules((prev) => prev.map((x) => (x.id === r.id ? { ...x, enabled: !x.enabled } : x)));
    try {
      await api.toggleTaskInterceptRule(taskId, r.id, !r.enabled);
    } catch (e) {
      toast.error(`切换规则启用状态失败：${formatApiError(e)}；正在重新加载列表以回滚`);
      await load();
    }
  }

  const placeholder = TASK_RULE_KIND_OPTIONS.find((o) => o.value === newKind)?.placeholder ?? "";

  return (
    <Card>
      <CardHeader>
        <CardTitle className="flex items-center gap-2 text-base">
          <ShieldCheckIcon className="size-4 text-sky-500" /> 任务级资产拦截 / 允许
          <span className="font-normal text-muted-foreground text-xs">
            （仅本任务生效，不进全局；先拦截后允许，共 {rules.length} 条）
          </span>
        </CardTitle>
      </CardHeader>
      <CardContent className="flex flex-col gap-3">
        {/* 新增表单 */}
        <div className="flex flex-wrap items-center gap-2">
          <NativeSelect size="sm" value={newAction} onChange={(e) => setNewAction(e.target.value as "block" | "allow")}>
            <NativeSelectOption value="block">拦截</NativeSelectOption>
            <NativeSelectOption value="allow">允许</NativeSelectOption>
          </NativeSelect>
          <NativeSelect size="sm" value={newKind} onChange={(e) => setNewKind(e.target.value as AssetInterceptKind)}>
            {TASK_RULE_KIND_OPTIONS.map((o) => (
              <NativeSelectOption key={o.value} value={o.value}>
                {o.label}
              </NativeSelectOption>
            ))}
          </NativeSelect>
          <Input
            className="h-7 min-w-56 flex-1 text-sm"
            placeholder={placeholder}
            value={newPattern}
            onChange={(e) => setNewPattern(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === "Enter") void add();
            }}
            disabled={busy}
          />
          <Input
            className="h-7 w-36 text-sm"
            placeholder="备注(可选)"
            value={newNote}
            onChange={(e) => setNewNote(e.target.value)}
            disabled={busy}
          />
          <Button size="sm" variant="outline" disabled={busy || !newPattern.trim()} onClick={() => void add()}>
            <PlusIcon className="size-3.5" /> 添加
          </Button>
          {err && <span className="text-red-500 text-xs">{err}</span>}
        </div>
        {/* 规则列表 */}
        {rules.length > 0 ? (
          /* 列表限高滚动：页面不被拉长（0.17.88） */
          <div className="flex max-h-[36rem] flex-col gap-1.5 overflow-y-auto pr-1">
            {rules.map((r) =>
              editId === r.id ? (
                <div key={r.id} className="flex flex-wrap items-center gap-2 rounded-md border px-2.5 py-1.5">
                  <NativeSelect
                    size="sm"
                    value={editAction}
                    onChange={(e) => setEditAction(e.target.value as "block" | "allow")}
                  >
                    <NativeSelectOption value="block">拦截</NativeSelectOption>
                    <NativeSelectOption value="allow">允许</NativeSelectOption>
                  </NativeSelect>
                  <NativeSelect
                    size="sm"
                    value={editKind}
                    onChange={(e) => setEditKind(e.target.value as AssetInterceptKind)}
                  >
                    {TASK_RULE_KIND_OPTIONS.map((o) => (
                      <NativeSelectOption key={o.value} value={o.value}>
                        {o.label}
                      </NativeSelectOption>
                    ))}
                  </NativeSelect>
                  <Input
                    className="h-7 min-w-56 flex-1 text-sm"
                    value={editPattern}
                    onChange={(e) => setEditPattern(e.target.value)}
                    onKeyDown={(e) => {
                      if (e.key === "Enter") void saveEdit(r);
                      if (e.key === "Escape") setEditId(null);
                    }}
                    disabled={busy}
                    autoFocus
                  />
                  <Input
                    className="h-7 w-36 text-sm"
                    placeholder="备注(可选)"
                    value={editNote}
                    onChange={(e) => setEditNote(e.target.value)}
                    disabled={busy}
                  />
                  <Button
                    size="sm"
                    variant="ghost"
                    className="h-6 shrink-0 px-1.5"
                    disabled={busy || !editPattern.trim()}
                    onClick={() => void saveEdit(r)}
                  >
                    <CheckIcon className="size-3.5 text-emerald-500" />
                  </Button>
                  <Button
                    size="sm"
                    variant="ghost"
                    className="h-6 shrink-0 px-1.5"
                    disabled={busy}
                    onClick={() => setEditId(null)}
                  >
                    <XIcon className="size-3.5" />
                  </Button>
                </div>
              ) : (
                <div key={r.id} className="flex items-center gap-2 rounded-md border px-2.5 py-1.5 text-sm">
                  <span
                    className={`shrink-0 rounded px-1.5 py-0.5 text-xs ${
                      r.action === "allow"
                        ? "bg-emerald-500/15 text-emerald-600 dark:text-emerald-400"
                        : "bg-red-500/15 text-red-600 dark:text-red-400"
                    }`}
                  >
                    {r.action === "allow" ? "允许" : "拦截"}
                  </span>
                  <span className="shrink-0 text-muted-foreground text-xs">
                    {TASK_RULE_KIND_LABEL[r.kind] ?? (r.kind === "command_regex" ? "命令级" : r.kind)}
                  </span>
                  <code className="min-w-0 flex-1 truncate rounded bg-muted px-1.5 py-0.5 text-xs">{r.pattern}</code>
                  {r.note && (
                    <span className="max-w-[120px] shrink-0 truncate text-muted-foreground text-xs">{r.note}</span>
                  )}
                  {r.kind === "command_regex" ? (
                    // W11②：命令级规则是任务的安全控制本身（证据保全策略装的）——
                    // 只读展示 + 锁标，不提供启停/编辑/删除（API 侧同样拒改）。
                    <span className="flex shrink-0 items-center gap-1 text-muted-foreground text-xs">
                      <ShieldCheckIcon className="size-3.5 text-sky-500" /> 证据保全 · 不可改
                    </span>
                  ) : (
                    <>
                      <Switch checked={r.enabled} onCheckedChange={() => void toggle(r)} />
                      <Button
                        size="sm"
                        variant="ghost"
                        className="h-6 shrink-0 px-1.5"
                        disabled={busy}
                        onClick={() => startEdit(r)}
                      >
                        <PencilIcon className="size-3.5" />
                      </Button>
                      <Button
                        size="sm"
                        variant="ghost"
                        className="h-6 shrink-0 px-1.5"
                        disabled={busy}
                        onClick={() => void remove(r)}
                      >
                        <Trash2Icon className="size-3.5 text-red-500" />
                      </Button>
                    </>
                  )}
                </div>
              ),
            )}
          </div>
        ) : (
          <p className="text-muted-foreground text-sm">
            暂无任务级规则。「拦截」命中即禁止测试；「允许」为白名单——配置后本任务只允许命中允许规则的资产（未配置则不启用白名单）。
          </p>
        )}
      </CardContent>
    </Card>
  );
}

// ExecutionProfileCard（0.15.17）：执行档位查看与切换。难度收紧资源帽
// （Simple 256K 窗口），模式定请求级推理强度（fast=低/balanced=中/super_heavy=高
// + 800K 熔断预算信号）；切档只动请求级参数——system 与 tools 不动，缓存安全。
function ExecutionProfileCard({ taskId }: { taskId: string }) {
  const [profile, setProfile] = React.useState<{
    difficulty: string;
    mode: string;
    reasoning_effort: string;
    context_window_cap_k: number;
    hard_token_budget: number;
  } | null>(null);
  const [autoScaling, setAutoScaling] = React.useState(false);
  const [engagement, setEngagement] = React.useState("authorized_active");
  const [loaded, setLoaded] = React.useState(false);
  const [err, setErr] = React.useState("");
  const [saving, setSaving] = React.useState(false);

  const aliveRef = React.useRef(true);
  const taskIdRef = React.useRef(taskId);
  const seqRef = React.useRef(0);
  React.useEffect(() => {
    aliveRef.current = true;
    return () => {
      aliveRef.current = false;
    };
  }, []);
  React.useEffect(() => {
    taskIdRef.current = taskId;
    seqRef.current += 1;
    setProfile(null);
    setAutoScaling(false);
    setEngagement("authorized_active");
    setLoaded(false);
    setErr("");
  }, [taskId]);

  const load = React.useCallback(() => {
    const id = taskId;
    const seq = ++seqRef.current;
    const fresh = () => aliveRef.current && id === taskIdRef.current && seq === seqRef.current;
    api
      .executionProfile(id)
      .then((r) => {
        if (!fresh()) return;
        setProfile(r.profile);
        setAutoScaling(r.auto_scaling);
        setEngagement(r.engagement_profile ?? "authorized_active");
        setErr("");
      })
      .catch((e) => {
        if (!fresh()) return;
        // 读失败保留上次成功快照并显式留错，不把授权面收紧入口静默隐去。
        setErr((e as Error).message || "读取执行档位失败");
      })
      .finally(() => {
        if (!fresh()) return;
        setLoaded(true);
      });
  }, [taskId]);

  React.useEffect(() => {
    load();
  }, [load]);

  const switchTo = (patch: { difficulty?: string; mode?: string; engagement_profile?: string }) => {
    setSaving(true);
    api
      .patchExecutionProfile(taskId, patch)
      .then(() => {
        load(); // 重新拉全量档位（帽/预算由后端解析，局部合并会漏字段）
        toast.success(
          patch.engagement_profile
            ? "任务授权面已切换（下个动作起按档收紧）"
            : "执行档位已切换（即时生效，上下文与工具面不变）",
        );
      })
      .catch((e) => toast.error(`切换失败：${(e as Error).message}`))
      .finally(() => setSaving(false));
  };

  const DIFF_LABEL: Record<string, string> = { auto: "自动", simple: "轻量", medium: "标准", hard: "困难" };
  const MODE_LABEL: Record<string, string> = { auto: "自动", fast: "轻快", balanced: "均衡", super_heavy: "重火力" };
  const modeOptions = ["auto", "fast", "balanced", "super_heavy"] as const;
  // 任务授权面（0.15.26）：authorized_active=默认现状 / passive_recon=出网先确认 /
  // strict_manual=除平台内安全读写外先确认。收紧发生在合并闸自动放行出口。
  const ENGAGE_LABEL: Record<string, string> = {
    authorized_active: "默认授权",
    passive_recon: "被动侦察",
    strict_manual: "全人工",
  };
  const ENGAGE_HINT: Record<string, string> = {
    authorized_active: "范围内动作自动进行（现状）",
    passive_recon: "对目标的出网动作先经人工确认",
    strict_manual: "除平台内安全读写外一律先经人工确认",
  };
  const engageOptions = ["authorized_active", "passive_recon", "strict_manual"] as const;

  if (loaded && !profile && !err) return null; // 端点不可用（旧后端）时整卡隐去

  return (
    <Card>
      <CardHeader>
        <CardTitle className="flex items-center gap-2 text-base">
          <GaugeIcon className="size-4 text-primary" /> 执行档位
          <span className="font-normal text-muted-foreground text-xs">
            只调请求级推理强度与资源帽，上下文与工具面不变
            {autoScaling && "；自动缩放已开启（按轮信号升降档）"}
          </span>
        </CardTitle>
      </CardHeader>
      <CardContent className="flex flex-wrap items-center gap-2">
        {err && (
          <div className="flex w-full items-center justify-between gap-2 rounded-md border border-destructive/40 bg-destructive/10 px-2 py-1 text-destructive text-xs">
            <span>
              执行档位读取失败：{err}
              {profile ? "（以下为上次结果）" : "；授权面收紧仍可操作"}
            </span>
            <Button size="sm" variant="outline" onClick={load}>
              重试
            </Button>
          </div>
        )}
        {profile && (
          <>
            <span className="text-muted-foreground text-xs">难度</span>
            <span className="rounded-md border px-2 py-0.5 text-xs">
              {DIFF_LABEL[profile?.difficulty ?? "medium"] ?? profile?.difficulty}
            </span>
            {profile.context_window_cap_k ? (
              <Badge variant="outline" className="text-[10px]">
                窗口帽 {profile.context_window_cap_k}K
              </Badge>
            ) : null}
            {profile.hard_token_budget ? (
              <Badge variant="outline" className="text-[10px]">
                熔断预算 {(profile.hard_token_budget / 1000).toFixed(0)}K tokens
              </Badge>
            ) : null}
            <span className="ml-2 text-muted-foreground text-xs">模式</span>
            {modeOptions.map((m) => (
              <button
                key={m}
                type="button"
                disabled={saving}
                onClick={() => switchTo({ mode: m })}
                className={cn(
                  "rounded-full border px-2.5 py-0.5 text-xs transition-colors disabled:opacity-50",
                  profile.mode === m
                    ? "border-primary bg-primary/10 text-primary"
                    : "text-muted-foreground hover:text-foreground",
                )}
              >
                {MODE_LABEL[m] ?? m}
              </button>
            ))}
          </>
        )}
        {saving && <Spinner className="size-3.5" />}
        {/* 任务授权面（0.15.26）：授权收紧独立于算力档 */}
        <span className="ml-2 text-muted-foreground text-xs">授权面</span>
        {engageOptions.map((p) => (
          <Tooltip key={p}>
            <TooltipTrigger asChild>
              <button
                type="button"
                disabled={saving}
                onClick={() => switchTo({ engagement_profile: p })}
                className={cn(
                  "rounded-full border px-2.5 py-0.5 text-xs transition-colors disabled:opacity-50",
                  engagement === p
                    ? "border-primary bg-primary/10 text-primary"
                    : "text-muted-foreground hover:text-foreground",
                  p !== "authorized_active" && engagement !== p && "border-amber-500/40",
                )}
              >
                {ENGAGE_LABEL[p] ?? p}
              </button>
            </TooltipTrigger>
            <TooltipContent side="bottom" className="max-w-xs">
              {ENGAGE_HINT[p]}
            </TooltipContent>
          </Tooltip>
        ))}
      </CardContent>
    </Card>
  );
}

// RunProfileCard（D-03-W3，0.15.144）：运行档位查看与人工改档。level 是治理
// 裁决档位（T1/T2/T3 动作 自动/升级人工/直接拒绝 的口径），与上面的执行档位
// （请求级推理强度）不同面。乐观锁：保存带 version，409（他人先改）时读回最新
// 档位提示重试。L2/L3 的自动能力受 run_profile_l2l3_enabled 控制：flag 关时
// 变更仍落库留审计，但实际裁决按 L1（effective_level）——提示常显不藏错。
function RunProfileCard({ taskId }: { taskId: string }) {
  const [prof, setProf] = React.useState<{
    level: string;
    version: number;
    is_default: boolean;
    flag_enabled: boolean;
    effective_level: string;
    updated_by: string;
  } | null>(null);
  const [loaded, setLoaded] = React.useState(false);
  const [err, setErr] = React.useState("");
  const [saving, setSaving] = React.useState(false);

  const aliveRef = React.useRef(true);
  const taskIdRef = React.useRef(taskId);
  const seqRef = React.useRef(0);
  React.useEffect(() => {
    aliveRef.current = true;
    return () => {
      aliveRef.current = false;
    };
  }, []);
  React.useEffect(() => {
    taskIdRef.current = taskId;
    seqRef.current += 1;
    setProf(null);
    setLoaded(false);
    setErr("");
  }, [taskId]);

  const load = React.useCallback(() => {
    const id = taskId;
    const seq = ++seqRef.current;
    const fresh = () => aliveRef.current && id === taskIdRef.current && seq === seqRef.current;
    api
      .runProfile(id)
      .then((r) => {
        if (!fresh()) return;
        setProf(r);
        setErr("");
      })
      .catch((e) => {
        if (!fresh()) return;
        // 读失败保留上次成功快照并显式留错，不让运行档位与授权收紧入口静默消失。
        setErr((e as Error).message || "读取运行档位失败");
      })
      .finally(() => {
        if (!fresh()) return;
        setLoaded(true);
      });
  }, [taskId]);

  React.useEffect(() => {
    load();
  }, [load]);

  const switchTo = (level: string) => {
    if (!prof) return;
    setSaving(true);
    api
      .setRunProfile(taskId, { level, version: prof.version })
      .then(() => {
        load(); // 版本由后端推进，局部合并会拿旧 version——重拉全量
        toast.success("运行档位已变更（审计已留痕）");
      })
      .catch((e) => {
        load(); // 409 = 他人已先改：读回最新档位与版本再提示
        toast.error(`改档失败：${(e as Error).message}`);
      })
      .finally(() => setSaving(false));
  };

  const LEVEL_LABEL: Record<string, string> = { L1: "L1 人工监督", L2: "L2 半自动", L3: "L3 自主" };
  const LEVEL_HINT: Record<string, string> = {
    L1: "T1/T2 放行，T3 一律升级人工（默认档，最严）",
    L2: "同 L1；T3 升级的异常中心能力未上线前与 L1 等效",
    L3: "包内 T1/T2 自动，包外直接拒绝（不产生审批卡片），T3 仍升级人工",
  };
  const levelOptions = ["L1", "L2", "L3"] as const;

  if (loaded && !prof) {
    if (!err) return null; // 端点不可用（旧后端）时整卡隐去
    return (
      <Card>
        <CardHeader>
          <CardTitle className="flex items-center gap-2 text-base">
            <ShieldCheckIcon className="size-4 text-primary" /> 运行档位
          </CardTitle>
        </CardHeader>
        <CardContent className="flex flex-wrap items-center justify-between gap-2">
          <p className="text-destructive text-xs">运行档位读取失败：{err}</p>
          <Button size="sm" variant="outline" onClick={load}>
            重试
          </Button>
        </CardContent>
      </Card>
    );
  }

  return (
    <Card>
      <CardHeader>
        <CardTitle className="flex items-center gap-2 text-base">
          <ShieldCheckIcon className="size-4 text-primary" /> 运行档位
          <span className="font-normal text-muted-foreground text-xs">
            治理裁决档位（与执行档位不同面）
            {prof && !prof.is_default && prof.effective_level !== prof.level
              ? `；当前生效 ${prof.effective_level}`
              : ""}
          </span>
        </CardTitle>
      </CardHeader>
      <CardContent className="flex flex-col gap-2">
        {err && (
          <div className="flex flex-wrap items-center justify-between gap-2 rounded-md border border-destructive/40 bg-destructive/10 px-2 py-1 text-destructive text-xs">
            <span>运行档位读取失败：{err}（以下为上次结果）</span>
            <Button size="sm" variant="outline" onClick={load}>
              重试
            </Button>
          </div>
        )}
        <div className="flex flex-wrap items-center gap-2">
          {levelOptions.map((lv) => (
            <Tooltip key={lv}>
              <TooltipTrigger asChild>
                <button
                  type="button"
                  disabled={saving || !prof}
                  onClick={() => switchTo(lv)}
                  className={cn(
                    "rounded-full border px-2.5 py-0.5 text-xs transition-colors disabled:opacity-50",
                    prof?.level === lv
                      ? "border-primary bg-primary/10 text-primary"
                      : "text-muted-foreground hover:text-foreground",
                    lv !== "L1" && prof?.level !== lv && "border-amber-500/40",
                  )}
                >
                  {LEVEL_LABEL[lv] ?? lv}
                </button>
              </TooltipTrigger>
              <TooltipContent side="bottom" className="max-w-xs">
                {LEVEL_HINT[lv]}
              </TooltipContent>
            </Tooltip>
          ))}
          {saving && <Spinner className="size-3.5" />}
          {prof && !prof.is_default ? (
            <span className="text-muted-foreground text-xs">最后修改：{prof.updated_by}</span>
          ) : (
            <span className="text-muted-foreground text-xs">默认档（未落库）</span>
          )}
        </div>
        <p className="text-muted-foreground text-xs">{LEVEL_HINT[prof?.level ?? "L1"] ?? ""}</p>
        {/* 卡面提示：L2/L3 自动能力受全局 flag 控制，关时变更仍落库但不生效 */}
        {prof && !prof.flag_enabled ? (
          <p className="flex items-start gap-1 text-amber-600 text-xs">
            <AlertTriangleIcon className="mt-0.5 size-3.5 shrink-0" />
            L2/L3 的自动能力受 run_profile_l2l3_enabled 控制，当前未开启——选择 L2/L3 仍可落库并留审计，但实际裁决按 L1
            执行。
          </p>
        ) : null}
      </CardContent>
    </Card>
  );
}

const resourceModeOptions = [
  { value: "", label: "跟随难度" },
  { value: "fast", label: "fast（轻快）" },
  { value: "balanced", label: "balanced（均衡）" },
  { value: "super_heavy", label: "super_heavy（重火力）" },
] as const;

function resourceModeLabel(mode: string | undefined): string {
  if (!mode) return "跟随难度";
  return resourceModeOptions.find((option) => option.value === mode)?.label ?? mode;
}

// ResourceModeCard（C-02C2）：资源模式覆盖。与上面的执行档不是同一件事。
function ResourceModeCard({ taskId }: { taskId: string }) {
  const [view, setView] = React.useState<Task | null>(null);
  const [err, setErr] = React.useState("");
  const [saving, setSaving] = React.useState(false);

  const aliveRef = React.useRef(true);
  const taskIdRef = React.useRef(taskId);
  const seqRef = React.useRef(0);
  React.useEffect(() => {
    aliveRef.current = true;
    return () => {
      aliveRef.current = false;
    };
  }, []);
  React.useEffect(() => {
    taskIdRef.current = taskId;
    seqRef.current += 1;
    setView(null);
    setErr("");
  }, [taskId]);

  const load = React.useCallback(() => {
    const id = taskId;
    const seq = ++seqRef.current;
    const fresh = () => aliveRef.current && id === taskIdRef.current && seq === seqRef.current;
    api
      .task(id)
      .then((r) => {
        if (!fresh()) return;
        setView(r);
        setErr("");
      })
      .catch((e) => {
        if (!fresh()) return;
        // 读失败保留上次成功快照并显式留错,不用一次性 toast 替代卡内错误态与重试。
        setErr(formatApiError(e));
        toast.error(`读取资源模式失败：${formatApiError(e)}`);
      });
  }, [taskId]);

  React.useEffect(() => {
    load();
  }, [load]);

  const current = view?.task_execution_mode ?? "";

  return (
    <Card>
      <CardHeader>
        <CardTitle className="text-base">资源模式</CardTitle>
        <CardDescription>跟随任务难度，或手动指定。这不是上方的执行档。</CardDescription>
      </CardHeader>
      <CardContent className="grid gap-3">
        {err && (
          <div className="flex flex-wrap items-center justify-between gap-2 rounded-md border border-destructive/40 bg-destructive/10 px-2 py-1 text-destructive text-xs">
            <span>
              资源模式读取失败：{err}
              {view ? "（以下为上次成功快照）" : "；读取失败，当前模式未知，请重试"}
            </span>
            <Button size="sm" variant="outline" onClick={load}>
              重试
            </Button>
          </div>
        )}
        <label className="grid gap-2 text-sm" htmlFor="resource-mode-edit">
          覆盖
          <select
            id="resource-mode-edit"
            className="h-8 max-w-xs rounded-md border bg-background px-2 text-sm"
            value={current}
            disabled={saving || !view}
            onChange={(e) => {
              const next = e.target.value;
              setSaving(true);
              api
                .patchTaskExecutionMode(taskId, next)
                .then((updated) => {
                  setView(updated);
                  toast.success("资源模式已更新");
                })
                .catch((err) => toast.error(`更新失败：${(err as Error).message}`))
                .finally(() => setSaving(false));
            }}
          >
            {resourceModeOptions.map((option) => (
              <option key={option.value || "follow"} value={option.value}>
                {option.label}
              </option>
            ))}
          </select>
        </label>
        <div className="text-sm">
          <span className="text-muted-foreground">难度 → 默认模式：</span>
          {view?.default_execution_mode ? resourceModeLabel(view.default_execution_mode) : "—"}
        </div>
        <div className="text-sm">
          <span className="text-muted-foreground">当前生效模式：</span>
          {view?.effective_execution_mode ? resourceModeLabel(view.effective_execution_mode) : "—"}
        </div>
        <div className="text-sm">
          <span className="text-muted-foreground">建议复测范围：</span>
          {view?.retest_scope || "—"}
        </div>
        <div className="text-sm">
          <span className="text-muted-foreground">程序化验证：</span>
          {view ? (view.require_oracle ? "需要标注（不阻断人工复测）" : "不要求") : "—"}
        </div>
        {saving ? <Spinner className="size-3.5" /> : null}
      </CardContent>
    </Card>
  );
}
