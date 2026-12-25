"use client";

// J-03（0.15.221）委派与监控页：委派列表（状态筛选 + 阻塞高亮）+ 详情抽屉
//（生命周期时间线 + 四路监控：engine 状态 / finding 进展 / 复测结论 / 事件）
// + 人工干预（暂停/恢复/取消/标记异常——engine 动作走现有控制通道，委派状态
// 由确定性迁移表把关）。数据由前端轮询，不搞常驻 LLM 轮询。

import * as React from "react";

import Link from "next/link";

import { GitBranchIcon, Loader2Icon, RefreshCwIcon } from "lucide-react";
import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent } from "@/components/ui/card";
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { ApiError, api, http } from "@/lib/api";
import { cn } from "@/lib/utils";

import { PersonalNav } from "../personal/_components/personal-nav";

// ── 契约类型（与 server/personal_api.go / personal_delegation.go 对齐）────────

type DelegationRow = {
  id: number;
  project_id: number | null;
  task_id: number | null;
  state: string;
  created_at: string;
  updated_at: string;
  task: { id: number; name: string; status: string };
};

type TimelineRow = {
  at: string;
  kind: string;
  state?: string;
  from?: string;
  to?: string;
  reason?: string;
};

type FindingBrief = { id: number; summary: string; severity: string; status: string };
type RetestBrief = { id: number; finding_id: number; status: string; verdict: string; summary: string };
type EventBrief = { id: number; event_type: string; handled: boolean; created_at: string };

// PA-DUET-4：确定性推荐投影（只读；不触碰状态机）。
type DelegationRecommendation = {
  action: string;
  label: string;
  reason: string;
  deep_link: string;
  evidence_ids: number[];
  alternatives?: string[];
  blocked_hours?: number;
};

type DelegationDetail = {
  delegation: DelegationRow;
  findings?: FindingBrief[];
  retests?: RetestBrief[];
  events?: EventBrief[];
  recommendation?: DelegationRecommendation | null;
  evidence_ids?: number[];
};

const DELEG_STATE_META: Record<string, { label: string; className: string }> = {
  created: { label: "已创建", className: "border-muted-foreground/40 bg-muted/30 text-muted-foreground" },
  planned: { label: "已规划", className: "border-sky-500/50 bg-sky-500/10 text-sky-600" },
  queued: { label: "排队中", className: "border-sky-500/50 bg-sky-500/10 text-sky-600" },
  running: { label: "执行中", className: "border-emerald-500/50 bg-emerald-500/10 text-emerald-600" },
  blocked: { label: "阻塞", className: "border-amber-500/50 bg-amber-500/10 text-amber-600" },
  completed: { label: "已完成", className: "border-sky-500/50 bg-sky-500/10 text-sky-600" },
  verified: { label: "复测通过", className: "border-emerald-500/50 bg-emerald-500/10 text-emerald-600" },
  reported: { label: "已进报告", className: "border-emerald-500/50 bg-emerald-500/10 text-emerald-600" },
  failed: { label: "异常", className: "border-destructive/50 bg-destructive/10 text-destructive" },
};

const STATE_FILTERS = ["", "running", "blocked", "completed", "failed", "reported"];

function normalizeDelegation(raw: unknown): DelegationRow | null {
  const g = (raw ?? {}) as Partial<DelegationRow>;
  if (typeof g.id !== "number" || typeof g.state !== "string") return null;
  const tk = (g.task ?? {}) as Partial<DelegationRow["task"]>;
  return {
    id: g.id,
    project_id: typeof g.project_id === "number" ? g.project_id : null,
    task_id: typeof g.task_id === "number" ? g.task_id : null,
    state: g.state,
    created_at: typeof g.created_at === "string" ? g.created_at : "",
    updated_at: typeof g.updated_at === "string" ? g.updated_at : "",
    task: {
      id: typeof tk.id === "number" ? tk.id : 0,
      name: typeof tk.name === "string" ? tk.name : "",
      status: typeof tk.status === "string" ? tk.status : "",
    },
  };
}

export default function DelegationsPage() {
  const [rows, setRows] = React.useState<DelegationRow[]>([]);
  const [loading, setLoading] = React.useState(true);
  const [error, setError] = React.useState("");
  // 深链 /function/delegations?state=blocked：客户端按白名单读取状态筛选，避免 SSR 水合不一致。
  const [stateFilter, setStateFilter] = React.useState("");
  const [detail, setDetail] = React.useState<DelegationDetail | null>(null);
  const [timeline, setTimeline] = React.useState<TimelineRow[]>([]);
  const [busy, setBusy] = React.useState(false);
  const detailSeqRef = React.useRef(0);
  const [flagReason, setFlagReason] = React.useState("");
  // J-05（0.15.223）：任务总结 headline（与任务详情页同源 /tasks/{id}/summary）。
  const [taskHeadline, setTaskHeadline] = React.useState<{ text: string; edited: boolean } | null>(null);
  // 扩范围审批记录面（POST /personal/delegations/approve-scope）：审批后落审计链，
  // 才允许创建公司范围超出项目锚的委派。
  const [scopeProjectId, setScopeProjectId] = React.useState("");
  const [scopeTaskId, setScopeTaskId] = React.useState("");
  const [scopeReason, setScopeReason] = React.useState("");
  const [approvingScope, setApprovingScope] = React.useState(false);

  const load = React.useCallback(async () => {
    setLoading(true);
    setError("");
    try {
      const r = await http<{ delegations: unknown[] }>("/personal/delegations");
      setRows(r.delegations.map(normalizeDelegation).filter((g): g is DelegationRow => g !== null));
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

  // 客户端从 URL 恢复 ?state= 白名单值；不在 useState 初始化时读 window。
  React.useEffect(() => {
    const s = new URLSearchParams(window.location.search).get("state");
    if (s && STATE_FILTERS.includes(s)) setStateFilter(s);
  }, []);

  const selectStateFilter = React.useCallback((v: string) => {
    setStateFilter(v);
    const url = new URL(window.location.href);
    if (v) url.searchParams.set("state", v);
    else url.searchParams.delete("state");
    window.history.replaceState(null, "", `${url.pathname}${url.search}${url.hash}`);
  }, []);

  const openDetail = React.useCallback(async (id: number) => {
    const seq = ++detailSeqRef.current;
    setBusy(true);
    try {
      const [d, tl] = await Promise.all([
        http<DelegationDetail>(`/personal/delegations/${id}`),
        http<{ timeline: TimelineRow[] }>(`/personal/delegations/${id}/timeline`),
      ]);
      if (seq !== detailSeqRef.current) return;
      setDetail(d);
      setTimeline(Array.isArray(tl.timeline) ? tl.timeline : []);
      setFlagReason("");
      setTaskHeadline(null);
      if (typeof d.delegation.project_id === "number" && d.delegation.project_id > 0)
        setScopeProjectId(String(d.delegation.project_id));
      if (typeof d.delegation.task_id === "number" && d.delegation.task_id > 0)
        setScopeTaskId(String(d.delegation.task_id));
      // 同一份总结（J-05）：任务详情页顶部卡片与这里读同一端点；读失败不拦抽屉。
      const tid = d.delegation.task_id;
      if (typeof tid === "number" && tid > 0) {
        try {
          const s = await http<{ headline: string; edited_by: string }>(`/tasks/${tid}/summary`);
          if (seq === detailSeqRef.current)
            setTaskHeadline({ text: s.headline || "", edited: s.edited_by === "owner" });
        } catch {
          if (seq === detailSeqRef.current) setTaskHeadline(null);
        }
      }
    } catch (e) {
      const msg =
        e instanceof ApiError
          ? `详情加载失败（HTTP ${e.status}）：${e.message}`
          : `详情加载失败：${(e as Error).message}`;
      if (seq === detailSeqRef.current) toast.error(msg);
    } finally {
      if (seq === detailSeqRef.current) setBusy(false);
    }
  }, []);

  // PA-DUET-4：推荐卡/Brief 深链 /function/delegations?id=<id> 自动打开抽屉。
  React.useEffect(() => {
    const raw = new URLSearchParams(window.location.search).get("id");
    const id = Number(raw);
    if (raw && Number.isInteger(id) && id > 0) void openDetail(id);
  }, [openDetail]);

  const act = async (id: number, action: string, body?: Record<string, unknown>) => {
    setBusy(true);
    try {
      await http(`/personal/delegations/${id}/${action}`, {
        method: "POST",
        body: JSON.stringify(body ?? {}),
      });
      toast.success("已执行");
      await Promise.all([load(), openDetail(id)]);
    } catch (e) {
      const msg =
        e instanceof ApiError ? `执行失败（HTTP ${e.status}）：${e.message}` : `执行失败：${(e as Error).message}`;
      toast.error(msg);
    } finally {
      setBusy(false);
    }
  };

  // 确定性推荐中的推进/报告动作：走 PATCH /personal/delegations/{id} 的确定性迁移表
  // （completed→verified 受 reproduced=true 复测证据门约束；verified→reported）。
  const patchState = async (id: number, state: string, reason: string) => {
    setBusy(true);
    try {
      await http(`/personal/delegations/${id}`, {
        method: "PATCH",
        body: JSON.stringify({ state, reason }),
      });
      toast.success(`已推进至 ${DELEG_STATE_META[state]?.label ?? state}`);
      await Promise.all([load(), openDetail(id)]);
    } catch (e) {
      const msg =
        e instanceof ApiError ? `推进失败（HTTP ${e.status}）：${e.message}` : `推进失败：${(e as Error).message}`;
      toast.error(msg);
    } finally {
      setBusy(false);
    }
  };

  const approveScope = async () => {
    const projectId = Number(scopeProjectId);
    const taskId = Number(scopeTaskId);
    if (!Number.isInteger(projectId) || projectId <= 0 || !Number.isInteger(taskId) || taskId <= 0) {
      toast.error("项目 ID 与任务 ID 必填");
      return;
    }
    if (!scopeReason.trim()) {
      toast.error("审批理由必填（写入审计链）");
      return;
    }
    setApprovingScope(true);
    try {
      await api.approveDelegationScope({ project_id: projectId, task_id: taskId, reason: scopeReason.trim() });
      toast.success("扩范围审批已记录审计链，可重新创建委派");
      setScopeReason("");
    } catch (e) {
      const msg =
        e instanceof ApiError ? `审批失败（HTTP ${e.status}）：${e.message}` : `审批失败：${(e as Error).message}`;
      toast.error(msg);
    } finally {
      setApprovingScope(false);
    }
  };

  const filtered = rows.filter((g) => !stateFilter || g.state === stateFilter);
  const firstLoad = loading && !error && rows.length === 0;
  const state = detail?.delegation.state ?? "";

  return (
    <div className="p-4 md:p-6">
      <div className="mb-4">
        <PersonalNav current="delegations" />
      </div>
      <div className="mb-4 flex flex-wrap items-start justify-between gap-3">
        <div>
          <h1 className="font-semibold text-xl">委派与监控</h1>
          <p className="text-muted-foreground text-sm">
            委派的完整生命周期：在哪个阶段、卡在哪里、最终结论是什么。状态迁移由确定性代码触发， completed ≠
            verified（复测未通过到不了 verified）。
          </p>
        </div>
        <Button size="sm" variant="outline" onClick={() => void load()} disabled={loading}>
          {loading ? <Loader2Icon className="animate-spin" /> : <RefreshCwIcon />}
          刷新
        </Button>
      </div>

      <div className="mb-4 flex flex-wrap items-center gap-2">
        {STATE_FILTERS.map((v) => (
          <Button
            key={v || "all"}
            size="sm"
            variant={stateFilter === v ? "default" : "outline"}
            onClick={() => selectStateFilter(v)}
          >
            {v === "" ? "全部" : (DELEG_STATE_META[v]?.label ?? v)}
          </Button>
        ))}
      </div>

      <Card>
        <CardContent className="flex flex-wrap items-center gap-2 py-3">
          <div className="mr-1">
            <div className="font-medium text-sm">扩范围审批</div>
            <div className="text-muted-foreground text-xs">任务公司范围超出项目锚时，先审批落审计链再建委派</div>
          </div>
          <Input
            className="h-8 w-28 text-sm"
            type="number"
            min={1}
            placeholder="项目 ID"
            value={scopeProjectId}
            onChange={(e) => setScopeProjectId(e.target.value)}
          />
          <Input
            className="h-8 w-28 text-sm"
            type="number"
            min={1}
            placeholder="任务 ID"
            value={scopeTaskId}
            onChange={(e) => setScopeTaskId(e.target.value)}
          />
          <Input
            className="h-8 min-w-48 flex-1 text-sm"
            placeholder="审批理由（必填，落审计）"
            value={scopeReason}
            onChange={(e) => setScopeReason(e.target.value)}
          />
          <Button size="sm" disabled={approvingScope} onClick={() => void approveScope()}>
            {approvingScope && <Loader2Icon className="animate-spin" />}
            批准扩范围
          </Button>
        </CardContent>
      </Card>

      {firstLoad && (
        <Card>
          <CardContent className="flex items-center justify-center gap-2 py-12 text-muted-foreground text-sm">
            <Loader2Icon className="animate-spin" />
            加载中…
          </CardContent>
        </Card>
      )}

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

      {!firstLoad && !error && filtered.length === 0 && (
        <Card>
          <CardContent className="flex flex-col items-center gap-2 py-12 text-muted-foreground text-sm">
            <GitBranchIcon className="size-6" />
            没有符合条件的委派
          </CardContent>
        </Card>
      )}

      <div className="flex flex-col gap-2">
        {filtered.map((g) => {
          const meta = DELEG_STATE_META[g.state] ?? DELEG_STATE_META.created;
          const hot = g.state === "blocked" || g.state === "failed";
          return (
            <Card
              key={g.id}
              role="button"
              tabIndex={0}
              className={cn("cursor-pointer", hot && "border-amber-500/50")}
              onClick={() => void openDetail(g.id)}
              onKeyDown={(e) => {
                if (e.target !== e.currentTarget || (e.key !== "Enter" && e.key !== " ")) return;
                e.preventDefault();
                void openDetail(g.id);
              }}
            >
              <CardContent className="flex flex-wrap items-center justify-between gap-3 py-3">
                <div className="min-w-0">
                  <div className="flex items-center gap-2">
                    <span className="truncate font-medium">{g.task.name || `任务 ${g.task_id ?? "?"}`}</span>
                    <Badge className={hot ? "border-amber-500/60 bg-amber-500/15 text-amber-700" : meta.className}>
                      {meta.label}
                    </Badge>
                  </div>
                  <div className="text-muted-foreground text-xs">
                    委派 #{g.id} · 载体任务状态：{g.task.status || "已收尾"} · 更新于{" "}
                    {g.updated_at.slice(0, 19).replace("T", " ")}
                  </div>
                </div>
                <Button
                  size="sm"
                  variant="outline"
                  onClick={(e) => {
                    e.stopPropagation();
                    void openDetail(g.id);
                  }}
                >
                  详情
                </Button>
              </CardContent>
            </Card>
          );
        })}
      </div>

      <Dialog
        open={detail !== null}
        onOpenChange={(open) => {
          if (!open) {
            detailSeqRef.current++;
            setDetail(null);
          }
        }}
      >
        <DialogContent className="max-h-[85vh] max-w-2xl overflow-y-auto">
          <DialogHeader>
            <DialogTitle>
              委派 #{detail?.delegation.id} ·{" "}
              {detail?.delegation.task.name || `任务 ${detail?.delegation.task_id ?? "?"}`}
            </DialogTitle>
            <DialogDescription>
              生命周期时间线 + 四路监控。人工干预走现有 engine 控制通道；取消按任务取消路径收尾。
            </DialogDescription>
          </DialogHeader>

          {detail && (
            <div className="flex flex-col gap-4">
              <div className="flex flex-wrap items-center gap-2">
                <Button
                  size="sm"
                  variant="outline"
                  disabled={busy || state !== "running"}
                  onClick={() => detail.delegation.id && void act(detail.delegation.id, "pause")}
                >
                  暂停
                </Button>
                <Button
                  size="sm"
                  variant="outline"
                  disabled={busy || state !== "blocked"}
                  onClick={() => detail.delegation.id && void act(detail.delegation.id, "resume")}
                >
                  恢复
                </Button>
                <Button
                  size="sm"
                  variant="outline"
                  disabled={busy || state === "reported" || state === "failed"}
                  onClick={() => detail.delegation.id && void act(detail.delegation.id, "cancel")}
                >
                  取消
                </Button>
                <div className="flex items-center gap-1">
                  <Input
                    className="h-8 w-48 text-sm"
                    placeholder="标记异常原因（必填）"
                    value={flagReason}
                    onChange={(e) => setFlagReason(e.target.value)}
                  />
                  <Button
                    size="sm"
                    variant="destructive"
                    disabled={busy || !flagReason.trim() || state === "reported" || state === "failed"}
                    onClick={() => {
                      if (detail.delegation.id) void act(detail.delegation.id, "flag", { reason: flagReason.trim() });
                    }}
                  >
                    标记异常
                  </Button>
                </div>
              </div>

              {/* PA-DUET-4：确定性推荐卡与证据深链；按钮仍走既有人工干预端点。 */}
              {detail.recommendation && (
                <div className="rounded-md border p-3 text-sm">
                  <div className="mb-1 flex flex-wrap items-center gap-2">
                    <Badge variant="outline">确定性推荐</Badge>
                    <span className="font-medium">{detail.recommendation.label}</span>
                    <Badge variant="secondary" className="font-mono text-[11px]">
                      {detail.recommendation.action}
                    </Badge>
                  </div>
                  <div className="text-muted-foreground text-xs">{detail.recommendation.reason}</div>
                  <div className="mt-1 text-muted-foreground text-xs">
                    证据 ID：{(detail.recommendation.evidence_ids ?? []).join("、") || "无"}
                    {detail.recommendation.alternatives && detail.recommendation.alternatives.length > 0
                      ? ` · 备选动作：${detail.recommendation.alternatives.join(" / ")}`
                      : ""}
                    {detail.recommendation.deep_link && (
                      <>
                        {" · "}
                        <Link className="underline" href={detail.recommendation.deep_link}>
                          查看证据深链
                        </Link>
                      </>
                    )}
                  </div>
                  <div className="mt-2 flex flex-wrap items-center gap-2">
                    {detail.recommendation.action === "advance_verified" && (
                      <Button
                        size="sm"
                        disabled={busy || state !== "completed"}
                        onClick={() =>
                          detail.delegation.id &&
                          void patchState(
                            detail.delegation.id,
                            "verified",
                            detail.recommendation?.reason || "按确定性推荐人工确认推进 verified",
                          )
                        }
                      >
                        推进 verified
                      </Button>
                    )}
                    {detail.recommendation.action === "report" && (
                      <Button
                        size="sm"
                        disabled={busy || state !== "verified"}
                        onClick={() =>
                          detail.delegation.id &&
                          void patchState(
                            detail.delegation.id,
                            "reported",
                            detail.recommendation?.reason || "按确定性推荐人工确认进入报告",
                          )
                        }
                      >
                        确认进入报告
                      </Button>
                    )}
                    {detail.recommendation.action === "resume" && (
                      <Button
                        size="sm"
                        variant="outline"
                        disabled={busy || state !== "blocked"}
                        onClick={() => detail.delegation.id && void act(detail.delegation.id, "resume")}
                      >
                        按推荐恢复
                      </Button>
                    )}
                    {detail.recommendation.action === "flag" && (
                      <Button
                        size="sm"
                        variant="destructive"
                        disabled={busy || state === "reported" || state === "failed"}
                        onClick={() =>
                          detail.delegation.id &&
                          void act(detail.delegation.id, "flag", {
                            reason: flagReason.trim() || detail.recommendation?.reason || "按推荐标记异常",
                          })
                        }
                      >
                        按推荐标记异常
                      </Button>
                    )}
                    <span className="text-muted-foreground text-xs">
                      不自动执行；人工点击后由后端状态机与证据门把关（PATCH /personal/delegations/id）。
                    </span>
                  </div>
                </div>
              )}

              {/* J-05：同一份总结——headline 与任务详情页顶部卡片同源展示。 */}
              {taskHeadline?.text && (
                <div className="rounded-md border p-2 text-sm">
                  <div className="mb-0.5 flex items-center gap-2 font-medium text-muted-foreground text-xs">
                    任务总结
                    {taskHeadline.edited && <Badge variant="outline">人工编辑</Badge>}
                  </div>
                  {taskHeadline.text}
                </div>
              )}

              <div>
                <div className="mb-1 font-medium text-sm">生命周期时间线</div>
                <div className="flex flex-col gap-1 rounded-md border p-2">
                  {timeline.length === 0 && <div className="text-muted-foreground text-xs">（无记录）</div>}
                  {timeline.map((t) => (
                    <div
                      key={`${t.at}-${t.kind}-${t.from ?? ""}-${t.to ?? t.state ?? ""}`}
                      className="flex flex-wrap items-center gap-2 text-xs"
                    >
                      <span className="text-muted-foreground">{t.at.slice(0, 19).replace("T", " ")}</span>
                      {t.kind === "state" ? (
                        <span>
                          状态：<span className="font-medium">{DELEG_STATE_META[t.state ?? ""]?.label ?? t.state}</span>
                        </span>
                      ) : (
                        <span>
                          {DELEG_STATE_META[t.from ?? ""]?.label ?? t.from} →{" "}
                          <span className="font-medium">{DELEG_STATE_META[t.to ?? ""]?.label ?? t.to}</span>
                          {t.reason ? <span className="text-muted-foreground">（{t.reason}）</span> : null}
                        </span>
                      )}
                    </div>
                  ))}
                </div>
              </div>

              <div className="grid gap-3 md:grid-cols-2">
                <div>
                  <div className="mb-1 font-medium text-sm">发现进展（{detail.findings?.length ?? 0}）</div>
                  <div className="flex flex-col gap-1 rounded-md border p-2">
                    {(detail.findings ?? []).length === 0 && (
                      <div className="text-muted-foreground text-xs">（无发现——与发现页同源同数）</div>
                    )}
                    {(detail.findings ?? []).map((f) => (
                      <div key={f.id} className="truncate text-xs" title={f.summary}>
                        [{f.severity || "?"}] {f.summary}（{f.status}）
                      </div>
                    ))}
                  </div>
                </div>
                <div>
                  <div className="mb-1 font-medium text-sm">复测结论（{detail.retests?.length ?? 0}）</div>
                  <div className="flex flex-col gap-1 rounded-md border p-2">
                    {(detail.retests ?? []).length === 0 && (
                      <div className="text-muted-foreground text-xs">（无复测——verified 需 reproduced=true 证据）</div>
                    )}
                    {(detail.retests ?? []).map((t) => (
                      <div key={t.id} className="truncate text-xs" title={t.summary}>
                        发现#{t.finding_id} {t.status}
                        {t.verdict ? ` · ${t.verdict}` : ""}
                      </div>
                    ))}
                  </div>
                </div>
              </div>

              <div>
                <div className="mb-1 font-medium text-sm">事件流（{detail.events?.length ?? 0}）</div>
                <div className="flex flex-col gap-1 rounded-md border p-2">
                  {(detail.events ?? []).length === 0 && (
                    <div className="text-muted-foreground text-xs">（无事件）</div>
                  )}
                  {(detail.events ?? []).slice(0, 20).map((e) => (
                    <div key={e.id} className="flex items-center gap-2 text-xs">
                      <span className="text-muted-foreground">{e.created_at.slice(0, 19).replace("T", " ")}</span>
                      <span>{e.event_type}</span>
                      {!e.handled && <Badge variant="outline">未处理</Badge>}
                    </div>
                  ))}
                </div>
              </div>
            </div>
          )}
        </DialogContent>
      </Dialog>
    </div>
  );
}
