"use client";

import * as React from "react";

import { Loader2Icon, RadioIcon } from "lucide-react";
import { toast } from "sonner";

import { DeleteApprovalPanel } from "@/components/delete-approval/DeleteApprovalCard";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogClose,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { api, sseUrl } from "@/lib/api";
import type { ControlCenterDAGNode, ControlCenterExceptionItem, ControlCenterSummary, Task } from "@/lib/types";
import { visibleSetInterval } from "@/lib/visible-interval";

import { BudgetCard } from "./_components/budget-card";
import { ExceptionList } from "./_components/exception-list";
import { PlanDagView } from "./_components/plan-dag-view";
import { SupervisorCard } from "./_components/supervisor-card";
import { WorkerPoolCard } from "./_components/worker-pool-card";

const POLL_INTERVAL_MS = 5000;
const SSE_DEBOUNCE_MS = 1000;
// 异常清单比摘要变化慢：SSE 高频信号下按此间隔节流，避免每次事件都打异常接口刷屏。
const EXCEPTIONS_THROTTLE_MS = 10_000;

export default function ControlCenterPage() {
  const [tasks, setTasks] = React.useState<Task[]>([]);
  const [tasksErr, setTasksErr] = React.useState<string>("");
  const [taskId, setTaskId] = React.useState<string>("");
  const [summary, setSummary] = React.useState<ControlCenterSummary | null>(null);
  const [summaryErr, setSummaryErr] = React.useState<string>("");

  const [dagNodes, setDagNodes] = React.useState<ControlCenterDAGNode[]>([]);
  const [dagTotal, setDagTotal] = React.useState(0);
  const [dagHasMore, setDagHasMore] = React.useState(false);
  const [dagNextBefore, setDagNextBefore] = React.useState<number | undefined>(undefined);
  const [dagStatus, setDagStatus] = React.useState<string>("");
  const [dagErr, setDagErr] = React.useState("");
  const [loadingMore, setLoadingMore] = React.useState(false);
  const [exceptions, setExceptions] = React.useState<ControlCenterExceptionItem[]>([]);
  const [exceptionsErr, setExceptionsErr] = React.useState("");

  const [syncMode, setSyncMode] = React.useState<"sse" | "poll">("poll");

  // 卸载/任务与筛选序号守卫：切任务或切筛选后，迟到的旧响应不得覆盖新任务状态与错误横幅。
  const aliveRef = React.useRef(true);
  const taskIdRef = React.useRef(taskId);
  const summarySeqRef = React.useRef(0);
  const dagSeqRef = React.useRef(0);
  const exceptionsSeqRef = React.useRef(0);
  const profileSeqRef = React.useRef(0);
  React.useEffect(() => {
    aliveRef.current = true;
    return () => {
      aliveRef.current = false;
    };
  }, []);

  // 1. 加载任务列表并默认选中第一个运行中任务（或首条任务）。
  // 独立 tasksErr：任务列表读失败不得被写成摘要错误，也不得让页面变成无重试入口的死页面。
  const loadTasks = React.useCallback(async () => {
    setTasksErr("");
    try {
      const res = await api.tasks();
      if (!aliveRef.current) return;
      const list = Array.isArray(res?.tasks) ? res.tasks : [];
      setTasks(list);
      if (list.length > 0) {
        const preferred = res.active && list.some((t) => t.id === res.active) ? res.active : list[0].id;
        setTaskId((cur) => cur || preferred);
      }
    } catch (err) {
      if (!aliveRef.current) return;
      setTasksErr(err instanceof Error ? err.message : String(err));
    }
  }, []);
  React.useEffect(() => {
    void loadTasks();
  }, [loadTasks]);

  // 2. 拉取当前任务的 summary 与 DAG 首屏。
  const refreshSummary = React.useCallback(async (id: string) => {
    if (!id) return;
    const seq = ++summarySeqRef.current;
    const fresh = () => aliveRef.current && seq === summarySeqRef.current && id === taskIdRef.current;
    try {
      const data = await api.controlCenterSummary(id);
      if (!fresh()) return;
      setSummary(data);
      setSummaryErr("");
    } catch (err) {
      if (!fresh()) return;
      setSummaryErr(err instanceof Error ? err.message : String(err));
    }
  }, []);

  const refreshDAG = React.useCallback(async (id: string, status: string) => {
    if (!id) return;
    const seq = ++dagSeqRef.current;
    const fresh = () => aliveRef.current && seq === dagSeqRef.current && id === taskIdRef.current;
    try {
      const page = await api.controlCenterDAG(id, { limit: 30, status: status || undefined });
      if (!fresh()) return;
      setDagNodes(Array.isArray(page.items) ? page.items : []);
      setDagTotal(page.total ?? 0);
      setDagHasMore(Boolean(page.has_more));
      setDagNextBefore(page.next_before);
      setDagErr("");
    } catch (err) {
      if (!fresh()) return;
      // 读失败保留上次成功快照，不把接口错误伪装成空 DAG
      setDagErr(err instanceof Error ? err.message : String(err));
    } finally {
      // 首屏重拉（含重试/筛选/SSE 触发）会让翻页请求的 dagSeq 失效，
      // 此时翻页的 finally 因 fresh()=false 不会复位 loadingMore，必须在这里兜底解锁。
      if (fresh()) setLoadingMore(false);
    }
  }, []);

  const refreshExceptions = React.useCallback(async (id: string) => {
    if (!id) return;
    const seq = ++exceptionsSeqRef.current;
    const fresh = () => aliveRef.current && seq === exceptionsSeqRef.current && id === taskIdRef.current;
    try {
      const res = await api.controlCenterExceptions(id);
      if (!fresh()) return;
      setExceptions(Array.isArray(res.items) ? res.items : []);
      setExceptionsErr("");
    } catch (err) {
      if (!fresh()) return;
      setExceptionsErr(err instanceof Error ? err.message : String(err));
    }
  }, []);

  // D-10-W3：控制中心写操作（暂停/恢复/人工中止/改运行档），全部带审计回执。
  const [actionBusy, setActionBusy] = React.useState(false);
  const [actionErr, setActionErr] = React.useState("");
  const [abortOpen, setAbortOpen] = React.useState(false);
  const [profileOpen, setProfileOpen] = React.useState(false);
  // 改档弹窗绑定的任务与乐观锁版本：切任务必须整体重置，禁止跨任务复用 version。
  const [profileTaskId, setProfileTaskId] = React.useState("");
  const [profileVersion, setProfileVersion] = React.useState<number | null>(null);
  const [profileLevel, setProfileLevel] = React.useState<"L1" | "L2" | "L3">("L1");
  const [profileLoading, setProfileLoading] = React.useState(false);

  // 切任务：先更新序号守卫并关闭写操作弹窗，避免 A 任务迟到的 openProfileDialog
  // 响应把 A 的乐观锁 version 写进 B 的改档弹窗，或把操作打到上一个任务。
  React.useEffect(() => {
    taskIdRef.current = taskId;
    profileSeqRef.current += 1;
    setProfileOpen(false);
    setAbortOpen(false);
    setProfileVersion(null);
    setProfileTaskId("");
    setProfileLoading(false);
    setActionBusy(false);
    setActionErr("");
  }, [taskId]);

  React.useEffect(() => {
    if (!taskId) return;
    setSummaryErr("");
    setDagErr("");
    setExceptionsErr("");
    setLoadingMore(false);
    void refreshSummary(taskId);
    void refreshDAG(taskId, dagStatus);
    void refreshExceptions(taskId);
  }, [taskId, dagStatus, refreshSummary, refreshDAG, refreshExceptions]);

  // 3. SSE 增量信号（复用 /api/logs/stream），断线自动回退 5s 轮询。
  // 摘要每次信号都刷；异常清单按 EXCEPTIONS_THROTTLE_MS 节流，避免角标涨了行数据却 stale，
  // 同时防止 SSE 高频事件把异常接口打爆。
  React.useEffect(() => {
    if (!taskId) return;
    let pollTimer: (() => void) | null = null;
    let debounceTimer: ReturnType<typeof setTimeout> | null = null;
    let es: EventSource | null = null;
    // 进入任务时刚由 taskId effect 全量拉过一次异常，避免建连瞬间重复拉。
    let lastExceptionsAt = Date.now();

    const maybeRefreshExceptions = () => {
      if (Date.now() - lastExceptionsAt < EXCEPTIONS_THROTTLE_MS) return;
      lastExceptionsAt = Date.now();
      void refreshExceptions(taskId);
    };

    const startPolling = () => {
      setSyncMode("poll");
      if (pollTimer) return;
      pollTimer = visibleSetInterval(() => {
        void refreshSummary(taskId);
        maybeRefreshExceptions();
      }, POLL_INTERVAL_MS);
    };

    if (typeof EventSource !== "undefined") {
      try {
        es = new EventSource(sseUrl("/api/logs/stream?since=0"));
        es.onopen = () => {
          setSyncMode("sse");
          if (pollTimer) {
            pollTimer();
            pollTimer = null;
          }
        };
        es.onmessage = () => {
          if (debounceTimer) return;
          debounceTimer = setTimeout(() => {
            debounceTimer = null;
            void refreshSummary(taskId);
            maybeRefreshExceptions();
          }, SSE_DEBOUNCE_MS);
        };
        es.onerror = () => {
          startPolling();
        };
      } catch {
        startPolling();
      }
    } else {
      startPolling();
    }

    return () => {
      if (es) es.close();
      if (pollTimer) pollTimer();
      if (debounceTimer) clearTimeout(debounceTimer);
    };
  }, [taskId, refreshSummary, refreshExceptions]);

  const handleLoadMoreDAG = React.useCallback(async () => {
    const id = taskId;
    const dagSeq = dagSeqRef.current;
    const fresh = () => aliveRef.current && id === taskIdRef.current && dagSeq === dagSeqRef.current;
    if (!id || !dagHasMore || !dagNextBefore || loadingMore) return;
    setLoadingMore(true);
    try {
      const page = await api.controlCenterDAG(id, {
        before: dagNextBefore,
        limit: 30,
        status: dagStatus || undefined,
      });
      if (!fresh()) return;
      setDagNodes((prev) => [...prev, ...(Array.isArray(page.items) ? page.items : [])]);
      setDagTotal(page.total ?? dagTotal);
      setDagHasMore(Boolean(page.has_more));
      setDagNextBefore(page.next_before);
      setDagErr("");
    } catch (err) {
      if (!fresh()) return;
      // 翻页失败：保留已加载页与分页游标，给出可重试的错误提示
      setDagErr(`加载更多失败：${err instanceof Error ? err.message : String(err)}`);
    } finally {
      if (fresh()) setLoadingMore(false);
    }
  }, [taskId, dagHasMore, dagNextBefore, loadingMore, dagStatus, dagTotal]);

  const runTaskAction = React.useCallback(
    async (action: "pause" | "resume" | "abort") => {
      if (!taskId || actionBusy) return;
      setActionBusy(true);
      setActionErr("");
      try {
        let receipt: import("@/lib/api").ControlCenterActionReceipt;
        let label: string;
        if (action === "pause") {
          receipt = await api.controlCenterTaskPause(taskId);
          label = "已暂停";
        } else if (action === "resume") {
          receipt = await api.controlCenterTaskResume(taskId);
          label = "已恢复";
        } else {
          receipt = await api.controlCenterTaskAbort(taskId);
          label = "已人工中止";
        }
        toast.success(`任务 #${taskId} ${label}` + (receipt.audit_recorded ? "（已记审计）" : ""));
        setAbortOpen(false);
        await refreshSummary(taskId);
      } catch (e) {
        const msg = e instanceof Error ? e.message : String(e);
        setActionErr(msg);
        toast.error(`操作失败：${msg}`);
      } finally {
        setActionBusy(false);
      }
    },
    [taskId, actionBusy, refreshSummary],
  );

  const openProfileDialog = React.useCallback(async () => {
    const id = taskId;
    if (!id) return;
    const seq = ++profileSeqRef.current;
    const fresh = () => aliveRef.current && id === taskIdRef.current && seq === profileSeqRef.current;
    setActionErr("");
    setProfileOpen(true);
    setProfileLoading(true);
    setProfileTaskId(id);
    setProfileVersion(null);
    try {
      const p = await api.runProfile(id);
      if (!fresh()) return;
      setProfileVersion(p.version);
      setProfileLevel(p.level === "L2" || p.level === "L3" ? p.level : "L1");
    } catch (e) {
      if (!fresh()) return;
      setActionErr(e instanceof Error ? e.message : String(e));
    } finally {
      if (fresh()) setProfileLoading(false);
    }
  }, [taskId]);

  const submitProfile = React.useCallback(async () => {
    const id = profileTaskId;
    // 乐观锁版本只属于打开弹窗时的那个任务；切任务或版本未就绪时不得提交。
    if (!id || id !== taskId || profileVersion === null) return;
    const seq = profileSeqRef.current;
    const fresh = () => aliveRef.current && id === taskIdRef.current && seq === profileSeqRef.current;
    setActionBusy(true);
    setActionErr("");
    try {
      const r = await api.controlCenterTaskProfile(id, profileLevel, profileVersion);
      if (!fresh()) return;
      if (r.error) throw new Error(r.error);
      toast.success(`任务 #${id} 运行档位已改为 ${profileLevel}`);
      setProfileOpen(false);
      await refreshSummary(id);
    } catch (e) {
      if (!fresh()) return;
      const msg = e instanceof Error ? e.message : String(e);
      setActionErr(msg);
      toast.error(`改档失败：${msg}`);
    } finally {
      // 切任务时上面的 taskId effect 也会复位 actionBusy，这里只需防止卸载后写状态。
      if (aliveRef.current) setActionBusy(false);
    }
  }, [taskId, profileTaskId, profileVersion, profileLevel, refreshSummary]);

  const errs = summary?.errors ?? {};

  return (
    <div className="space-y-4 p-4 md:p-6">
      {/* 分区 1：顶部状态条与只读入口 */}
      <div className="flex flex-wrap items-center justify-between gap-3 rounded-lg border bg-card p-4">
        <div className="space-y-1">
          <div className="flex items-center gap-2">
            <h1 className="text-lg font-semibold tracking-tight">自治控制中心</h1>
            <Badge variant="outline">只读聚合 · 人工操作</Badge>
            <Badge variant={syncMode === "sse" ? "default" : "secondary"} className="gap-1">
              <RadioIcon className="h-3 w-3" />
              {syncMode === "sse" ? "SSE 实时" : "轮询降级"}
            </Badge>
          </div>
          <p className="text-xs text-muted-foreground">
            {summary?.generated_at ? `最近更新：${new Date(summary.generated_at).toLocaleTimeString()}` : "—"}
          </p>
        </div>

        <div className="flex flex-wrap items-center gap-2">
          <select
            aria-label="选择任务"
            value={taskId}
            onChange={(e) => {
              // 同步更新守卫，覆盖「切换同一帧内点击改档/提交」的竞态。
              taskIdRef.current = e.target.value;
              setTaskId(e.target.value);
            }}
            className="h-8 rounded-md border bg-background px-2 text-xs"
          >
            {tasks.length === 0 ? (
              <option value="">{tasksErr ? "任务列表加载失败" : "暂无任务"}</option>
            ) : (
              tasks.map((t) => (
                <option key={t.id} value={t.id}>
                  #{t.id} {t.name || "未命名任务"} ({t.status})
                </option>
              ))
            )}
          </select>
          {taskId && (
            <>
              <Button size="sm" variant="outline" disabled={actionBusy} onClick={() => void runTaskAction("pause")}>
                {actionBusy && <Loader2Icon className="animate-spin" />}
                暂停
              </Button>
              <Button size="sm" variant="outline" disabled={actionBusy} onClick={() => void runTaskAction("resume")}>
                恢复
              </Button>
              <Button
                size="sm"
                variant="outline"
                disabled={actionBusy || profileLoading}
                onClick={() => void openProfileDialog()}
              >
                改档
              </Button>
              <Button size="sm" variant="destructive" disabled={actionBusy} onClick={() => setAbortOpen(true)}>
                中止
              </Button>
            </>
          )}
        </div>
      </div>

      {tasksErr ? (
        <div className="flex flex-wrap items-center justify-between gap-2 rounded-md border border-destructive/40 bg-destructive/10 px-3 py-2 text-destructive text-xs">
          <span>任务列表加载失败：{tasksErr}</span>
          <Button size="sm" variant="outline" onClick={() => void loadTasks()}>
            重试加载任务列表
          </Button>
        </div>
      ) : null}
      {summaryErr ? (
        <div className="rounded-md border border-destructive/40 bg-destructive/10 px-3 py-2 text-xs text-destructive">
          任务摘要加载失败：{summaryErr}
        </div>
      ) : null}
      {dagErr ? (
        <div className="flex flex-wrap items-center justify-between gap-2 rounded-md border border-destructive/40 bg-destructive/10 px-3 py-2 text-destructive text-xs">
          <span>DAG 加载失败：{dagErr}</span>
          <Button size="sm" variant="outline" disabled={!taskId} onClick={() => void refreshDAG(taskId, dagStatus)}>
            重试
          </Button>
        </div>
      ) : null}
      {exceptionsErr ? (
        <div className="flex flex-wrap items-center justify-between gap-2 rounded-md border border-destructive/40 bg-destructive/10 px-3 py-2 text-destructive text-xs">
          <span>异常清单加载失败：{exceptionsErr}</span>
          <Button size="sm" variant="outline" disabled={!taskId} onClick={() => void refreshExceptions(taskId)}>
            重试
          </Button>
        </div>
      ) : null}
      {actionErr ? (
        <div className="rounded-md border border-destructive/40 bg-destructive/10 px-3 py-2 text-xs text-destructive">
          任务操作失败：{actionErr}
        </div>
      ) : null}

      {/* 分区 2-6：Supervisor / WorkerPool / Budget / ExceptionList / PlanDag */}
      <div className="grid gap-4 md:grid-cols-2 lg:grid-cols-3">
        <SupervisorCard data={summary?.supervisor} error={errs.supervisor} />
        <WorkerPoolCard data={summary?.worker_pool} error={errs.worker_pool} />
        <BudgetCard data={summary?.budget} error={errs.budget} />
        <ExceptionList
          taskId={taskId}
          data={summary?.exceptions}
          items={exceptions}
          error={errs.exceptions}
          onResolved={() => {
            void refreshSummary(taskId);
            void refreshExceptions(taskId);
          }}
        />
        <PlanDagView
          counts={summary?.dag}
          countsError={errs.dag}
          nodes={dagNodes}
          total={dagTotal}
          hasMore={dagHasMore}
          loadingMore={loadingMore}
          statusFilter={dagStatus}
          onStatusFilterChange={setDagStatus}
          onLoadMore={() => void handleLoadMoreDAG()}
        />
        {/* AUTO-26：删除审批一次一议面板（pending 台账自轮询；不并入 summary 轮询） */}
        <div className="md:col-span-2 lg:col-span-3">
          <DeleteApprovalPanel />
        </div>
      </div>

      {/* 人工中止二次确认：走 control_center.task_aborted 审计链，不同步 Supervisor ABORTED */}
      <Dialog
        open={abortOpen}
        onOpenChange={(open) => {
          if (!open && !actionBusy) setAbortOpen(false);
        }}
      >
        <DialogContent className="sm:max-w-md">
          <DialogHeader>
            <DialogTitle>中止任务 #{taskId}？</DialogTitle>
            <DialogDescription>
              将调用人工中止通道停止该任务并写入审计回执（不同步 Supervisor ABORTED 状态）。请确认后再操作。
            </DialogDescription>
          </DialogHeader>
          {actionErr && <p className="text-xs text-destructive">{actionErr}</p>}
          <DialogFooter>
            <DialogClose asChild>
              <Button variant="outline" disabled={actionBusy}>
                取消
              </Button>
            </DialogClose>
            <Button variant="destructive" disabled={actionBusy} onClick={() => void runTaskAction("abort")}>
              {actionBusy && <Loader2Icon className="animate-spin" />}
              确认中止
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* 改运行档位：先读当前乐观锁 version，再提交 L1/L2/L3 */}
      <Dialog
        open={profileOpen}
        onOpenChange={(open) => {
          if (!open && !actionBusy) {
            profileSeqRef.current += 1;
            setProfileOpen(false);
            setProfileLoading(false);
            setProfileVersion(null);
            setProfileTaskId("");
          }
        }}
      >
        <DialogContent className="sm:max-w-md">
          <DialogHeader>
            <DialogTitle>修改任务 #{profileTaskId || taskId} 运行档位</DialogTitle>
            <DialogDescription>
              运行档位由乐观锁保护；提交失败（如并发改档）请关闭后重新打开刷新版本。
            </DialogDescription>
          </DialogHeader>
          {profileLoading && (
            <p className="flex items-center gap-2 text-sm text-muted-foreground">
              <Loader2Icon className="animate-spin" /> 读取当前档位与版本…
            </p>
          )}
          {!profileLoading && profileVersion === null && (
            <p className="text-sm text-destructive">无法读取当前运行档位：{actionErr}</p>
          )}
          {!profileLoading && profileVersion !== null && (
            <div className="grid gap-2">
              <label htmlFor="cc-profile-level" className="text-xs text-muted-foreground">
                目标档位（当前版本 v{profileVersion}）
              </label>
              <select
                id="cc-profile-level"
                value={profileLevel}
                onChange={(e) => setProfileLevel(e.target.value as "L1" | "L2" | "L3")}
                className="h-8 rounded-md border bg-background px-2 text-sm"
              >
                <option value="L1">L1 · 自动</option>
                <option value="L2">L2 · 升级人工</option>
                <option value="L3">L3 · 直接拒绝</option>
              </select>
            </div>
          )}
          {actionErr && <p className="text-xs text-destructive">{actionErr}</p>}
          <DialogFooter>
            <DialogClose asChild>
              <Button variant="outline" disabled={actionBusy}>
                取消
              </Button>
            </DialogClose>
            <Button
              disabled={actionBusy || profileLoading || profileVersion === null}
              onClick={() => void submitProfile()}
            >
              {actionBusy && <Loader2Icon className="animate-spin" />}
              确认改档
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </div>
  );
}
