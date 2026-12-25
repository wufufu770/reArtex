"use client";

// PA-DUET-3 Owner 例行巡检（并入今日视图，不新增侧边栏/导航项）。
// 五个受控端点：GET/POST /personal/routines、PATCH /personal/routines/{id}
//（含 enabled 启停）、POST /personal/routines/{id}/pause、DELETE /personal/routines/{id}。
// 巡检只产 events 与待审草稿，绝不自动创建或启动渗透任务、绝不直写任务状态。

import * as React from "react";

import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { Input } from "@/components/ui/input";
import { NativeSelect, NativeSelectOption } from "@/components/ui/native-select";
import { ApiError, http } from "@/lib/api";

type RoutineRow = {
  id: number;
  owner_id: number;
  name: string;
  action: string;
  interval_hours: number;
  enabled: boolean;
  created_at: string;
  updated_at: string;
};

const ACTION_LABELS: Record<string, string> = {
  check_blocked: "阻塞委派巡检",
  digest_findings: "待复核发现摘要",
  remind_objective_criterion: "目标判定标准待补提醒",
  scan_token_budget: "Token 预算巡检",
};

const ACTIONS = Object.keys(ACTION_LABELS);
const INTERVALS = [1, 4, 8, 12, 24, 72, 168];

function errText(e: unknown): string {
  return e instanceof ApiError ? `HTTP ${e.status}：${e.message}` : (e as Error).message;
}

function normalizeRoutine(raw: unknown): RoutineRow | null {
  const r = (raw ?? {}) as Partial<RoutineRow>;
  if (typeof r.id !== "number" || typeof r.action !== "string") return null;
  return {
    id: r.id,
    owner_id: typeof r.owner_id === "number" ? r.owner_id : 0,
    name: typeof r.name === "string" ? r.name : "",
    action: r.action,
    interval_hours: typeof r.interval_hours === "number" ? r.interval_hours : 24,
    enabled: Boolean(r.enabled),
    created_at: typeof r.created_at === "string" ? r.created_at : "",
    updated_at: typeof r.updated_at === "string" ? r.updated_at : "",
  };
}

export function PersonalRoutines() {
  const [rows, setRows] = React.useState<RoutineRow[]>([]);
  const [error, setError] = React.useState("");
  const [loading, setLoading] = React.useState(false);
  const [busy, setBusy] = React.useState(false);
  const [name, setName] = React.useState("");
  const [action, setAction] = React.useState(ACTIONS[0]);
  const [intervalHours, setIntervalHours] = React.useState("24");
  const loadSeqRef = React.useRef(0);
  const mountedRef = React.useRef(true);
  const busyRef = React.useRef(false);
  React.useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

  const load = React.useCallback(async () => {
    const seq = ++loadSeqRef.current;
    setLoading(true);
    try {
      const r = await http<{ routines: unknown[] }>("/personal/routines");
      if (!mountedRef.current || seq !== loadSeqRef.current) return;
      setRows(r.routines.map(normalizeRoutine).filter((x): x is RoutineRow => x !== null));
      setError("");
    } catch (e) {
      if (!mountedRef.current || seq !== loadSeqRef.current) return;
      setRows([]);
      setError(errText(e));
    } finally {
      if (mountedRef.current && seq === loadSeqRef.current) setLoading(false);
    }
  }, []);

  React.useEffect(() => {
    void load();
  }, [load]);

  // 写操作串行化，避免并发写/刷新互相覆盖；读取失败由 load 内联展示。
  const runMutation = React.useCallback(
    async (action: () => Promise<void>, failPrefix: string) => {
      if (busyRef.current) return;
      busyRef.current = true;
      setBusy(true);
      try {
        await action();
        await load();
      } catch (e) {
        toast.error(`${failPrefix}：${errText(e)}`);
      } finally {
        busyRef.current = false;
        if (mountedRef.current) setBusy(false);
      }
    },
    [load],
  );

  const create = () =>
    void runMutation(async () => {
      await http("/personal/routines", {
        method: "POST",
        body: JSON.stringify({ name: name.trim(), action, interval_hours: Number(intervalHours) }),
      });
      setName("");
      toast.success("例行巡检已创建（仅产待审草稿）");
    }, "创建失败");

  const patchEnabled = (id: number, enabled: boolean) =>
    void runMutation(async () => {
      await http(`/personal/routines/${id}`, {
        method: "PATCH",
        body: JSON.stringify({ enabled }),
      });
      toast.success(enabled ? "已恢复巡检" : "已暂停巡检");
    }, "启停失败");

  const pause = (id: number) =>
    void runMutation(async () => {
      await http(`/personal/routines/${id}/pause`, { method: "POST", body: "{}" });
      toast.success("已暂停巡检（即时生效）");
    }, "暂停失败");

  const remove = (id: number) =>
    void runMutation(async () => {
      await http(`/personal/routines/${id}`, { method: "DELETE" });
      toast.success("已删除巡检（即时生效）");
    }, "删除失败");

  return (
    <Card className="mt-4">
      <CardHeader className="flex flex-row flex-wrap items-center justify-between gap-2 pb-2">
        <div>
          <CardTitle className="text-base">例行巡检（Routines）</CardTitle>
          <p className="text-muted-foreground text-xs">
            挂既有调度器 tick，零 LLM；同 (routine, window) 幂等，只产 events
            与待审草稿，不创建/启动任务、不写任务状态。
          </p>
        </div>
        <Button size="sm" variant="outline" onClick={() => void load()} disabled={loading}>
          {loading ? "读取中…" : "重新读取"}
        </Button>
      </CardHeader>
      <CardContent className="flex flex-col gap-3 text-sm">
        {error && (
          <div className="flex flex-wrap items-center gap-2 text-destructive">
            <span>读取失败：{error}</span>
            <Button size="sm" variant="outline" disabled={loading} onClick={() => void load()}>
              重试
            </Button>
          </div>
        )}
        {!error && loading && <div className="text-muted-foreground">加载中…</div>}
        {!error && !loading && rows.length === 0 && <div className="text-muted-foreground">暂无例行巡检配置</div>}
        {!error &&
          rows.map((r) => (
            <div key={r.id} className="flex flex-wrap items-center justify-between gap-2 rounded-md border px-3 py-2">
              <div className="min-w-0">
                <div className="flex flex-wrap items-center gap-2">
                  <span className="font-medium">{r.name || `巡检 #${r.id}`}</span>
                  <Badge variant="outline">{ACTION_LABELS[r.action] ?? r.action}</Badge>
                  <Badge variant={r.enabled ? "default" : "secondary"}>{r.enabled ? "启用" : "暂停"}</Badge>
                </div>
                <div className="text-muted-foreground text-xs">
                  每 {r.interval_hours} 小时 · 动作枚举 {r.action} · 只产待审草稿
                </div>
              </div>
              <div className="flex flex-wrap items-center gap-1">
                {r.enabled ? (
                  <Button size="sm" variant="outline" disabled={busy} onClick={() => void pause(r.id)}>
                    暂停
                  </Button>
                ) : (
                  <Button size="sm" variant="outline" disabled={busy} onClick={() => void patchEnabled(r.id, true)}>
                    恢复
                  </Button>
                )}
                <Button size="sm" variant="destructive" disabled={busy} onClick={() => void remove(r.id)}>
                  删除
                </Button>
              </div>
            </div>
          ))}

        <div className="flex flex-wrap items-center gap-2 rounded-md border bg-muted/20 px-3 py-2">
          <span className="font-medium">新增巡检</span>
          <Input
            className="h-8 w-48 text-sm"
            placeholder="巡检名称（不含凭据）"
            value={name}
            onChange={(e) => setName(e.target.value)}
            aria-label="巡检名称"
          />
          <NativeSelect size="sm" value={action} onChange={(e) => setAction(e.target.value)} aria-label="巡检动作">
            {ACTIONS.map((a) => (
              <NativeSelectOption key={a} value={a}>
                {ACTION_LABELS[a]}
              </NativeSelectOption>
            ))}
          </NativeSelect>
          <NativeSelect
            size="sm"
            value={intervalHours}
            onChange={(e) => setIntervalHours(e.target.value)}
            aria-label="巡检间隔"
          >
            {INTERVALS.map((h) => (
              <NativeSelectOption key={h} value={String(h)}>
                每 {h} 小时
              </NativeSelectOption>
            ))}
          </NativeSelect>
          <Button size="sm" disabled={busy || !name.trim()} onClick={() => void create()}>
            创建
          </Button>
        </div>
      </CardContent>
    </Card>
  );
}
