"use client";
import * as React from "react";

import { X } from "lucide-react";

import { api } from "@/lib/api";
import type { Finding, Task } from "@/lib/types";

// FindingsDrawer —— 会话右上角抽屉（M-03）：展示 findings（severity 着色、
// 资产、摘要、证据摘录）。上下文绑定（0.17.84）：会话绑了任务（boundTaskId）时
// 抽屉默认跟随绑定任务出数据，不必每次手动选；无绑定会话保留手动任务选择器
// （api.tasks() 现拉）兜底——选定任务后 api.findingsPage 按 task 过滤。
// 卡面骨架假设的 file:line 与 recommended_patch 在平台 finding 模型里不存在
// （Finding 类型无此字段）：有结构化对应物的是 assets 的 label，如实展示；
// 证据摘录展示 evidence 原文截断。不编造字段（与徽章「缺失显示 —」同一纪律）。
// 纯只读：抽屉不改任何 finding 状态。

const SEVERITY_CLASS: Record<string, string> = {
  critical: "text-red-600 dark:text-red-400",
  high: "text-orange-600 dark:text-orange-400",
  medium: "text-amber-600 dark:text-amber-400",
  low: "text-sky-600 dark:text-sky-400",
  info: "text-muted-foreground",
};

export function FindingsDrawer({
  open,
  onClose,
  boundTaskId,
}: {
  open: boolean;
  onClose: () => void;
  // 会话绑定的任务（sessions.task_id）：给了就默认跟随它看发现；手动另选后不再自动跟随。
  boundTaskId?: number | null;
}) {
  const [tasks, setTasks] = React.useState<Task[] | null>(null);
  const [taskId, setTaskId] = React.useState<string>("");
  const [manual, setManual] = React.useState(false);
  const [items, setItems] = React.useState<Finding[]>([]);
  const [loading, setLoading] = React.useState(false);
  const [error, setError] = React.useState<string | null>(null);
  const reqRef = React.useRef(0);
  const prevOpenRef = React.useRef(open);
  const prevBoundRef = React.useRef(boundTaskId);

  // 关闭抽屉或会话绑定任务变化时复位手动选择与列表，并作废在途请求，避免跨会话串数据。
  React.useEffect(() => {
    if (prevOpenRef.current === open && prevBoundRef.current === boundTaskId) return;
    prevOpenRef.current = open;
    prevBoundRef.current = boundTaskId;
    reqRef.current += 1;
    setManual(false);
    setTaskId("");
    setItems([]);
    setLoading(false);
    setError(null);
  }, [open, boundTaskId]);

  React.useEffect(() => {
    if (!open) return;
    api
      .tasks()
      .then((r) => setTasks(r.tasks))
      .catch((e) => setError((e as Error).message));
  }, [open]);

  // 跟随绑定：用户没手动选过任务时，抽屉默认出绑定任务的发现。
  React.useEffect(() => {
    if (!open || manual) return;
    if (boundTaskId != null && boundTaskId > 0) {
      setTaskId(String(boundTaskId));
    }
  }, [open, manual, boundTaskId]);

  React.useEffect(() => {
    const seq = ++reqRef.current;
    // 绑定跟随模式下尚未把 taskId 同步到新绑定任务时，不向旧任务发请求。
    if (!open || !taskId || (!manual && boundTaskId != null && taskId !== String(boundTaskId))) {
      setItems([]);
      setLoading(false);
      return;
    }
    setLoading(true);
    setError(null);
    api
      .findingsPage({ page: 1, pageSize: 50, task: taskId, sort: "severity" })
      .then((p) => {
        if (seq !== reqRef.current) return;
        setItems(p.items);
      })
      .catch((e) => {
        if (seq !== reqRef.current) return;
        setItems([]);
        setError((e as Error).message);
      })
      .finally(() => {
        if (seq === reqRef.current) setLoading(false);
      });
  }, [open, taskId, manual, boundTaskId]);

  if (!open) return null;
  return (
    <aside className="fixed inset-y-0 right-0 z-50 w-[420px] max-w-full overflow-y-auto border-l bg-background p-4 shadow-lg">
      <div className="mb-3 flex items-center justify-between">
        <h2 className="font-medium text-sm">Findings</h2>
        <button
          type="button"
          onClick={onClose}
          className="inline-flex size-7 items-center justify-center rounded-md text-muted-foreground transition-colors hover:text-foreground"
          aria-label="关闭 findings 抽屉"
        >
          <X className="size-4" />
        </button>
      </div>

      <label className="mb-3 block space-y-1">
        <span className="text-muted-foreground text-xs">
          {!manual && boundTaskId != null && taskId === String(boundTaskId)
            ? `跟随会话绑定的任务 #${boundTaskId}（可另选）`
            : "选择任务查看其发现"}
        </span>
        <select
          className="w-full rounded-md border bg-transparent px-2 py-1.5 text-sm"
          value={taskId}
          onChange={(e) => {
            setManual(true);
            setTaskId(e.target.value);
          }}
        >
          <option value="">— 选择任务 —</option>
          {(tasks ?? []).map((t) => (
            <option key={t.id} value={t.id}>
              {(t.name || t.description || `任务 ${t.id}`).slice(0, 60)}
            </option>
          ))}
        </select>
      </label>

      {error && <div className="py-2 text-destructive text-sm">加载失败：{error}</div>}
      {loading && <div className="py-2 text-muted-foreground text-sm">加载中…</div>}
      {!loading && taskId && items.length === 0 && !error && (
        <div className="py-2 text-muted-foreground text-sm">该任务暂无发现。</div>
      )}
      <div className="space-y-3">
        {items.map((f) => (
          <article key={f.id} className="rounded-md border p-2.5">
            <div className="flex items-center gap-2">
              <span
                className={`font-medium text-xs uppercase ${SEVERITY_CLASS[f.severity] ?? "text-muted-foreground"}`}
              >
                {f.severity}
              </span>
              <span className="truncate text-xs">{f.name || f.vulnclass}</span>
            </div>
            <p className="mt-1 line-clamp-3 text-muted-foreground text-xs">{f.summary}</p>
            {f.assets && f.assets.length > 0 && (
              <div className="mt-1 flex flex-wrap gap-1">
                {f.assets.map((a) => (
                  <span key={a.id} className="rounded border px-1 py-0 font-mono text-[10px] text-muted-foreground">
                    {a.label}
                  </span>
                ))}
              </div>
            )}
            {f.evidence && (
              <pre className="mt-1.5 max-h-24 overflow-hidden whitespace-pre-wrap rounded bg-muted p-1.5 font-mono text-[10px] text-muted-foreground">
                {f.evidence.length > 400 ? `${f.evidence.slice(0, 400)}…` : f.evidence}
              </pre>
            )}
          </article>
        ))}
      </div>
    </aside>
  );
}
