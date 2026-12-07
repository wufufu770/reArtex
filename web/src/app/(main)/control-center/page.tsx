"use client";

import * as React from "react";

import Link from "next/link";

import { ArrowUpRightIcon, RadioIcon } from "lucide-react";

import { DeleteApprovalPanel } from "@/components/delete-approval/DeleteApprovalCard";
import { Badge } from "@/components/ui/badge";
import { api, sseUrl } from "@/lib/api";
import type { ControlCenterDAGNode, ControlCenterExceptionItem, ControlCenterSummary, Task } from "@/lib/types";

import { BudgetCard } from "./_components/budget-card";
import { ExceptionList } from "./_components/exception-list";
import { PlanDagView } from "./_components/plan-dag-view";
import { SupervisorCard } from "./_components/supervisor-card";
import { WorkerPoolCard } from "./_components/worker-pool-card";

const POLL_INTERVAL_MS = 5000;
const SSE_DEBOUNCE_MS = 1000;

export default function ControlCenterPage() {
  const [tasks, setTasks] = React.useState<Task[]>([]);
  const [taskId, setTaskId] = React.useState<string>("");
  const [summary, setSummary] = React.useState<ControlCenterSummary | null>(null);
  const [summaryErr, setSummaryErr] = React.useState<string>("");

  const [dagNodes, setDagNodes] = React.useState<ControlCenterDAGNode[]>([]);
  const [dagTotal, setDagTotal] = React.useState(0);
  const [dagHasMore, setDagHasMore] = React.useState(false);
  const [dagNextBefore, setDagNextBefore] = React.useState<number | undefined>(undefined);
  const [dagStatus, setDagStatus] = React.useState<string>("");
  const [loadingMore, setLoadingMore] = React.useState(false);
  const [exceptions, setExceptions] = React.useState<ControlCenterExceptionItem[]>([]);

  const [syncMode, setSyncMode] = React.useState<"sse" | "poll">("poll");

  // 1. 加载任务列表并默认选中第一个运行中任务（或首条任务）。
  React.useEffect(() => {
    let active = true;
    api
      .tasks()
      .then((res) => {
        if (!active) return;
        const list = Array.isArray(res?.tasks) ? res.tasks : [];
        setTasks(list);
        if (list.length > 0) {
          const preferred = res.active && list.some((t) => t.id === res.active) ? res.active : list[0].id;
          setTaskId((cur) => cur || preferred);
        }
      })
      .catch((err) => {
        if (!active) return;
        setSummaryErr(err instanceof Error ? err.message : String(err));
      });
    return () => {
      active = false;
    };
  }, []);

  // 2. 拉取当前任务的 summary 与 DAG 首屏。
  const refreshSummary = React.useCallback(async (id: string) => {
    if (!id) return;
    try {
      const data = await api.controlCenterSummary(id);
      setSummary(data);
      setSummaryErr("");
    } catch (err) {
      setSummaryErr(err instanceof Error ? err.message : String(err));
    }
  }, []);

  const refreshDAG = React.useCallback(async (id: string, status: string) => {
    if (!id) return;
    try {
      const page = await api.controlCenterDAG(id, { limit: 30, status: status || undefined });
      setDagNodes(Array.isArray(page.items) ? page.items : []);
      setDagTotal(page.total ?? 0);
      setDagHasMore(Boolean(page.has_more));
      setDagNextBefore(page.next_before);
    } catch {
      setDagNodes([]);
      setDagTotal(0);
      setDagHasMore(false);
      setDagNextBefore(undefined);
    }
  }, []);

  const refreshExceptions = React.useCallback(async (id: string) => {
    if (!id) return;
    try {
      const res = await api.controlCenterExceptions(id);
      setExceptions(Array.isArray(res.items) ? res.items : []);
    } catch {
      setExceptions([]);
    }
  }, []);

  React.useEffect(() => {
    if (!taskId) return;
    void refreshSummary(taskId);
    void refreshDAG(taskId, dagStatus);
    void refreshExceptions(taskId);
  }, [taskId, dagStatus, refreshSummary, refreshDAG, refreshExceptions]);

  // 3. SSE 增量信号（复用 /api/logs/stream），断线自动回退 5s 轮询。
  React.useEffect(() => {
    if (!taskId) return;
    let pollTimer: ReturnType<typeof setInterval> | null = null;
    let debounceTimer: ReturnType<typeof setTimeout> | null = null;
    let es: EventSource | null = null;

    const startPolling = () => {
      setSyncMode("poll");
      if (pollTimer) return;
      pollTimer = setInterval(() => {
        void refreshSummary(taskId);
      }, POLL_INTERVAL_MS);
    };

    if (typeof EventSource !== "undefined") {
      try {
        es = new EventSource(sseUrl("/api/logs/stream?since=0"));
        es.onopen = () => {
          setSyncMode("sse");
          if (pollTimer) {
            clearInterval(pollTimer);
            pollTimer = null;
          }
        };
        es.onmessage = () => {
          if (debounceTimer) return;
          debounceTimer = setTimeout(() => {
            debounceTimer = null;
            void refreshSummary(taskId);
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
      if (pollTimer) clearInterval(pollTimer);
      if (debounceTimer) clearTimeout(debounceTimer);
    };
  }, [taskId, refreshSummary]);

  const handleLoadMoreDAG = React.useCallback(async () => {
    if (!taskId || !dagHasMore || !dagNextBefore || loadingMore) return;
    setLoadingMore(true);
    try {
      const page = await api.controlCenterDAG(taskId, {
        before: dagNextBefore,
        limit: 30,
        status: dagStatus || undefined,
      });
      setDagNodes((prev) => [...prev, ...(Array.isArray(page.items) ? page.items : [])]);
      setDagTotal(page.total ?? dagTotal);
      setDagHasMore(Boolean(page.has_more));
      setDagNextBefore(page.next_before);
    } finally {
      setLoadingMore(false);
    }
  }, [taskId, dagHasMore, dagNextBefore, loadingMore, dagStatus, dagTotal]);

  const errs = summary?.errors ?? {};

  return (
    <div className="space-y-4 p-4 md:p-6">
      {/* 分区 1：顶部状态条与只读入口 */}
      <div className="flex flex-wrap items-center justify-between gap-3 rounded-lg border bg-card p-4">
        <div className="space-y-1">
          <div className="flex items-center gap-2">
            <h1 className="text-lg font-semibold tracking-tight">自治控制中心</h1>
            <Badge variant="outline">只读视图</Badge>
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
            onChange={(e) => setTaskId(e.target.value)}
            className="h-8 rounded-md border bg-background px-2 text-xs"
          >
            {tasks.length === 0 ? (
              <option value="">暂无任务</option>
            ) : (
              tasks.map((t) => (
                <option key={t.id} value={t.id}>
                  #{t.id} {t.name || "未命名任务"} ({t.status})
                </option>
              ))
            )}
          </select>
          <Link
            href="/task-hall"
            className="inline-flex h-8 items-center gap-1 rounded-md border px-2.5 text-xs text-muted-foreground hover:text-foreground"
          >
            任务大厅
            <ArrowUpRightIcon className="h-3.5 w-3.5" />
          </Link>
        </div>
      </div>

      {summaryErr ? (
        <div className="rounded-md border border-destructive/40 bg-destructive/10 px-3 py-2 text-xs text-destructive">
          摘要拉取失败：{summaryErr}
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
    </div>
  );
}
