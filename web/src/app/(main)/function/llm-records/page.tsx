"use client";

import * as React from "react";

import {
  CheckIcon,
  ChevronLeftIcon,
  ChevronRightIcon,
  CopyIcon,
  Loader2Icon,
  RadioIcon,
  RefreshCwIcon,
  SearchIcon,
  Trash2Icon,
  XIcon,
} from "lucide-react";
import { toast } from "sonner";

import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "@/components/ui/alert-dialog";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card } from "@/components/ui/card";
import { Input } from "@/components/ui/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Switch } from "@/components/ui/switch";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { ApiError, api } from "@/lib/api";
import type { LLMRecordDetail, LLMRecordItem, LLMTask } from "@/lib/types";
import { cn } from "@/lib/utils";

function errText(e: unknown): string {
  return e instanceof ApiError ? `HTTP ${e.status}：${e.message}` : (e as Error)?.message || String(e);
}

function fmtTime(ts: string) {
  return new Date(ts).toLocaleString("zh-CN", {
    month: "2-digit",
    day: "2-digit",
    hour: "2-digit",
    minute: "2-digit",
    second: "2-digit",
  });
}

function fmtLatency(ms: number) {
  if (ms < 1000) return `${ms}ms`;
  return `${(ms / 1000).toFixed(1)}s`;
}

function fmtTokens(n: number) {
  if (n >= 1000) return `${(n / 1000).toFixed(1)}k`;
  return String(n);
}

function tryFormatJSON(s: string): string {
  try {
    return JSON.stringify(JSON.parse(s), null, 2);
  } catch {
    return s;
  }
}

// 复制当前框内文本的小按钮。复制成功后短暂显示对勾。text 为空/仅占位符时禁用。
function CopyButton({ text }: { text: string }) {
  const [copied, setCopied] = React.useState(false);
  const timer = React.useRef<ReturnType<typeof setTimeout> | null>(null);
  React.useEffect(
    () => () => {
      if (timer.current) clearTimeout(timer.current);
    },
    [],
  );

  const disabled = !text;
  const copy = async () => {
    if (disabled) return;
    try {
      await navigator.clipboard.writeText(text);
    } catch {
      // navigator.clipboard 在非安全上下文(如 http 局域网)不可用，回退到 execCommand。
      const ta = document.createElement("textarea");
      ta.value = text;
      ta.style.position = "fixed";
      ta.style.opacity = "0";
      document.body.appendChild(ta);
      ta.select();
      try {
        document.execCommand("copy");
      } catch {
        /* 忽略：不支持则静默 */
      }
      document.body.removeChild(ta);
    }
    setCopied(true);
    if (timer.current) clearTimeout(timer.current);
    timer.current = setTimeout(() => setCopied(false), 1500);
  };

  return (
    <Button
      variant="ghost"
      size="icon"
      className="size-5 shrink-0"
      disabled={disabled}
      title={copied ? "已复制" : "复制内容"}
      onClick={copy}
    >
      {copied ? <CheckIcon className="size-3 text-emerald-600" /> : <CopyIcon className="size-3" />}
    </Button>
  );
}

const PAGE_SIZES = [25, 50, 100];

export default function LLMRecordsPage() {
  const [page, setPage] = React.useState(0);
  const [size, setSize] = React.useState(50);
  const [session, setSession] = React.useState("");
  const [sessionQ, setSessionQ] = React.useState("");
  const [model, setModel] = React.useState("");

  const [records, setRecords] = React.useState<LLMRecordItem[]>([]);
  const [total, setTotal] = React.useState(0);
  const [loading, setLoading] = React.useState(false);
  const [listError, setListError] = React.useState("");
  // M3（方案 v10 §6 二期）：缓存命中率与分位延迟聚合。
  const [stats, setStats] = React.useState<Awaited<ReturnType<typeof api.llmStats>> | null>(null);
  // 模型单价表（0.15.14 暴露）：行内编辑草稿（key=profile_name），保存逐行 PUT。
  const [prices, setPrices] = React.useState<Awaited<ReturnType<typeof api.profilePrices>>>([]);
  const [priceDraft, setPriceDraft] = React.useState<Record<string, string[]>>({});
  const [priceSaving, setPriceSaving] = React.useState<string | null>(null);

  // Recording on/off toggle (settings.llm_record; default off). When off the
  // backend records nothing.
  const [recEnabled, setRecEnabled] = React.useState(false);
  const [recBusy, setRecBusy] = React.useState(false);

  // Inline detail panel (Burp-style split, not a dialog)
  const [selected, setSelected] = React.useState<LLMRecordItem | null>(null);
  const [detail, setDetail] = React.useState<LLMRecordDetail | null>(null);
  const [detailLoading, setDetailLoading] = React.useState(false);
  const [detailError, setDetailError] = React.useState("");
  const [detailReloadTick, setDetailReloadTick] = React.useState(0);
  // 归一化视图 / HTTP 原文视图。原文是排查 provider 侧问题的唯一依据：归一化视图
  // 不含工具 schema，响应里也没有 tool_use 块。
  const [rawView, setRawView] = React.useState(false);

  const hasRaw = !!(detail?.raw_request || detail?.raw_response);
  // 开关保持用户选择，但切到一条无原文的旧记录时自动落回解析视图，而不是显示空白。
  const showRaw = rawView && hasRaw;
  // 原文请求体是 JSON，pretty-print 只改排版不改语义，便于阅读；原文响应是 SSE
  // 帧，tryFormatJSON 解析失败会原样返回，故两边共用一个函数即可。
  const reqText = showRaw
    ? detail?.raw_request && tryFormatJSON(detail.raw_request)
    : detail?.request_body && tryFormatJSON(detail.request_body);
  const respText = showRaw ? detail?.raw_response : detail?.response_body && tryFormatJSON(detail.response_body);

  // Per-task delete (task picker + confirm dialog)
  const [tasks, setTasks] = React.useState<LLMTask[]>([]);
  const [tasksError, setTasksError] = React.useState("");
  const [tasksReloadTick, setTasksReloadTick] = React.useState(0); // 任务下拉重试触发器
  const [pickedTask, setPickedTask] = React.useState("");
  const [deleteOpen, setDeleteOpen] = React.useState(false);
  const [deleting, setDeleting] = React.useState(false);
  const [deleteError, setDeleteError] = React.useState("");
  const [reloadTick, setReloadTick] = React.useState(0); // manual refetch trigger
  // 统计卡与任务下拉的异步刷新序号：删除成功后重拉两者，旧响应不得回写新快照。
  const statsSeqRef = React.useRef(0);
  React.useEffect(
    () => () => {
      statsSeqRef.current += 1;
    },
    [],
  );

  // Load recording toggle state on mount.
  React.useEffect(() => {
    let alive = true;
    api
      .settings()
      .then((s) => {
        if (alive) setRecEnabled(!!s.llm_record);
      })
      .catch(() => {
        /* 失败忽略：保留现值 */
      });
    return () => {
      alive = false;
    };
  }, []);

  const toggleRecording = async (on: boolean) => {
    setRecBusy(true);
    setRecEnabled(on); // optimistic
    try {
      const s = await api.setSettings({ llm_record: on });
      setRecEnabled(!!s.llm_record);
    } catch (e) {
      setRecEnabled(!on); // revert on failure
      toast.error(`录制开关切换失败：${errText(e)}`);
    } finally {
      setRecBusy(false);
    }
  };

  // Debounce session filter.
  React.useEffect(() => {
    const t = setTimeout(() => setSessionQ(session.trim()), 300);
    return () => clearTimeout(t);
  }, [session]);

  React.useEffect(() => {
    let alive = true;
    const seq = ++statsSeqRef.current;
    api
      .llmStats()
      .then((r) => {
        if (alive && seq === statsSeqRef.current) setStats(r);
      })
      .catch(() => {
        /* 统计失败不打扰主列表 */
      });
    api
      .profilePrices()
      .then((p) => {
        if (alive) setPrices(p);
      })
      .catch(() => {
        /* 单价表失败不打扰主列表 */
      });
    return () => {
      alive = false;
    };
  }, []);

  // 任务下拉单独加载：不随列表筛选/翻页重复请求，避免筛选失败时重复 toast；
  // 仅挂载与显式重试（tasksReloadTick）触发，重试时重拉并清 tasksError。
  // biome-ignore lint/correctness/useExhaustiveDependencies: tasksReloadTick 是任务下拉重试触发器，故意列在依赖里。
  React.useEffect(() => {
    let alive = true;
    setTasksError("");
    api
      .llmTasks()
      .then((r) => {
        if (alive) {
          setTasks(r.tasks ?? []);
          setTasksError("");
        }
      })
      .catch((e) => {
        if (alive) {
          const msg = errText(e);
          setTasksError(msg);
          toast.error(`加载任务列表失败：${msg}`);
        }
      });
    return () => {
      alive = false;
    };
  }, [tasksReloadTick]);

  // Reset page on filter change.
  // biome-ignore lint/correctness/useExhaustiveDependencies: 故意多列过滤条件以重置页码。
  React.useEffect(() => {
    setPage(0);
  }, [sessionQ, model, size, pickedTask]);

  // Load list.
  // biome-ignore lint/correctness/useExhaustiveDependencies: reloadTick 是手动刷新触发器，故意列在依赖里。
  React.useEffect(() => {
    let alive = true;
    setLoading(true);
    setListError("");
    api
      .llmRecords({
        model: model || undefined,
        session: sessionQ || undefined,
        task: pickedTask || undefined,
        page,
        size,
      })
      .then((r) => {
        if (!alive) return;
        setRecords(r.records ?? []);
        setTotal(r.total ?? 0);
        setListError("");
      })
      .catch((e) => {
        if (!alive) return;
        // 失败不是空列表：清空旧快照并显示错误态 + 重试，避免伪装成「暂无 LLM 调用记录」。
        const msg = errText(e);
        setListError(msg);
        setRecords([]);
        setTotal(0);
        toast.error(`加载 LLM 调用记录失败：${msg}`);
      })
      .finally(() => alive && setLoading(false));
    return () => {
      alive = false;
    };
  }, [page, size, sessionQ, model, pickedTask, reloadTick]);

  // Delete every LLM record for the picked task, then refetch.
  const confirmDelete = () => {
    setDeleting(true);
    setDeleteError("");
    api
      .llmRecordsDeleteTask(pickedTask)
      .then(() => {
        setDeleteOpen(false);
        setDeleteError("");
        setSelected(null);
        setDetail(null);
        setPickedTask("");
        setPage(0);
        setReloadTick((t) => t + 1);
        // 删除后同步刷新任务下拉与统计卡：否则统计数停留旧值、已删任务仍可重复选中删除。
        setTasksReloadTick((t) => t + 1);
        const seq = ++statsSeqRef.current;
        api
          .llmStats()
          .then((r) => {
            if (seq === statsSeqRef.current) setStats(r);
          })
          .catch(() => {
            /* 统计失败不打扰删除结果 */
          });
      })
      .catch((e) => {
        // 失败保留弹窗与所选任务，直接展示原因供重试。
        const msg = errText(e);
        setDeleteError(`删除失败：${msg}`);
        toast.error(`删除失败：${msg}`);
      })
      .finally(() => setDeleting(false));
  };

  // Lazy-load full request/response when a row is selected.
  // biome-ignore lint/correctness/useExhaustiveDependencies: detailReloadTick 是详情重试触发器，故意列在依赖里。
  React.useEffect(() => {
    if (!selected) {
      setDetail(null);
      setDetailError("");
      return;
    }
    let alive = true;
    setDetailLoading(true);
    setDetail(null);
    setDetailError("");
    api
      .llmRecordDetail(selected.id)
      .then((d) => {
        if (alive) setDetail(d);
      })
      .catch((e) => {
        if (alive) {
          const msg = errText(e);
          setDetailError(msg);
          toast.error(`加载记录详情失败：${msg}`);
        }
      })
      .finally(() => {
        if (alive) setDetailLoading(false);
      });
    return () => {
      alive = false;
    };
  }, [selected, detailReloadTick]);

  const totalPages = Math.max(1, Math.ceil(total / size));
  const rangeStart = total === 0 ? 0 : page * size + 1;
  const rangeEnd = page * size + records.length;

  const renderTaskOptions = (): React.ReactNode => {
    if (tasksError) {
      return (
        <>
          <SelectItem value="__error__" disabled>
            任务列表加载失败
          </SelectItem>
          {/* SelectContent 内的重试入口：不随筛选重拉，仅在用户显式点击时触发。 */}
          <div className="flex justify-center px-2 py-1">
            <Button
              type="button"
              variant="outline"
              size="sm"
              className="h-6 px-2 text-xs"
              onPointerDown={(e) => e.stopPropagation()}
              onClick={(e) => {
                e.stopPropagation();
                setTasksReloadTick((t) => t + 1);
              }}
            >
              <RefreshCwIcon className="size-3.5" />
              重试
            </Button>
          </div>
        </>
      );
    }
    if (tasks.length === 0) {
      return (
        <SelectItem value="__none__" disabled>
          暂无任务记录
        </SelectItem>
      );
    }
    return tasks.map((t) => (
      <SelectItem key={t.task_id} value={t.task_id}>
        <span className="font-mono">#{t.task_id}</span>
        <span className="ml-2 text-muted-foreground">（{t.count}）</span>
      </SelectItem>
    ));
  };

  // 失败 / 加载 / 真空列表 / 数据各自独立分支，绝不用空态文案掩盖读取失败。
  const renderTableBody = (): React.ReactNode => {
    if (listError) {
      return (
        <TableRow>
          <TableCell colSpan={8} className="py-12 text-center text-sm">
            <span className="text-destructive">加载 LLM 调用记录失败：{listError}</span>
            <Button
              variant="outline"
              size="sm"
              className="ml-2"
              onClick={() => {
                setReloadTick((t) => t + 1);
                // 手动重试同步重拉任务下拉，恢复 0.18.303 之前「一次重试两处都刷新」的语义。
                setTasksReloadTick((t) => t + 1);
              }}
            >
              <RefreshCwIcon className="size-3.5" />
              重试
            </Button>
          </TableCell>
        </TableRow>
      );
    }
    if (loading && records.length === 0) {
      return (
        <TableRow>
          <TableCell colSpan={8} className="py-12 text-center">
            <Loader2Icon className="mx-auto h-5 w-5 animate-spin text-muted-foreground" />
          </TableCell>
        </TableRow>
      );
    }
    if (records.length === 0) {
      return (
        <TableRow>
          <TableCell colSpan={8} className="py-12 text-center text-sm text-muted-foreground">
            暂无 LLM 调用记录
          </TableCell>
        </TableRow>
      );
    }
    return (
      <>
        {records.map((rec) => (
          <TableRow
            key={rec.id}
            role="button"
            tabIndex={0}
            className={cn("cursor-pointer", selected?.id === rec.id && "bg-accent hover:bg-accent")}
            onClick={() => setSelected(rec)}
            onKeyDown={(e) => {
              if (e.target !== e.currentTarget || (e.key !== "Enter" && e.key !== " ")) return;
              e.preventDefault();
              setSelected(rec);
            }}
          >
            <TableCell className="text-xs text-muted-foreground tabular-nums">{fmtTime(rec.ts)}</TableCell>
            <TableCell className="text-xs font-mono text-muted-foreground">
              {rec.task_id ? `#${rec.task_id}` : "-"}
            </TableCell>
            <TableCell>
              <Badge variant="outline" className="text-xs font-mono">
                {rec.worker || "-"}
              </Badge>
            </TableCell>
            <TableCell>
              <span className="text-xs">{rec.profile_name || "-"}</span>
            </TableCell>
            <TableCell>
              <span className="text-xs font-mono">{rec.model || "-"}</span>
            </TableCell>
            <TableCell>
              <span className={cn("text-xs", rec.latency_ms > 30000 && "text-amber-500")}>
                {fmtLatency(rec.latency_ms)}
              </span>
            </TableCell>
            <TableCell>
              <span className="text-xs">
                {fmtTokens(rec.input_tokens)} / {fmtTokens(rec.output_tokens)}
              </span>
            </TableCell>
            <TableCell>
              {rec.status === "ok" ? (
                <Badge variant="secondary" className="text-xs text-emerald-600">
                  OK
                </Badge>
              ) : (
                <Badge variant="destructive" className="text-xs">
                  Error
                </Badge>
              )}
            </TableCell>
          </TableRow>
        ))}
      </>
    );
  };

  return (
    <div className="flex min-h-0 flex-1 flex-col gap-4">
      {/* Header */}
      <div className="flex items-center justify-between gap-4">
        <div className="flex items-center gap-2">
          <RadioIcon className="h-5 w-5 text-muted-foreground" />
          <h1 className="text-xl font-semibold tracking-tight">LLM 录制</h1>
          <Badge variant="secondary">{total}</Badge>
        </div>
      </div>

      {/* M3（方案 v10 §6 二期）：缓存命中率与分位延迟卡 */}
      {stats && (
        <div className="grid grid-cols-2 gap-2 sm:grid-cols-3 lg:grid-cols-6">
          {[
            { label: "调用", value: String(stats.total_calls) },
            { label: "缓存命中率", value: `${(stats.cache_hit_rate * 100).toFixed(1)}%` },
            { label: "p50 延迟", value: `${stats.latency_p50_ms}ms` },
            { label: "p95 延迟", value: `${stats.latency_p95_ms}ms` },
            { label: "输入 token", value: String(stats.input_tokens) },
            { label: "错误", value: String(stats.errors) },
          ].map((c) => (
            <Card key={c.label} className="gap-1 p-3">
              <p className="text-muted-foreground text-xs">{c.label}</p>
              <p className="font-semibold tabular-nums">{c.value}</p>
            </Card>
          ))}
        </div>
      )}

      {/* 0.15.12：分 worker 命中率——「哪里在漏」从猜测变成可见（口径同全局：cache_read/input） */}
      {stats && stats.by_worker.length > 0 && (
        <div className="flex flex-wrap gap-1.5">
          {stats.by_worker.map((w) => (
            <Badge key={w.worker} variant="outline" className="gap-1.5 text-[11px]">
              <span className="font-mono">{w.worker || "—"}</span>
              <span className="tabular-nums">{(w.cache_hit_rate * 100).toFixed(1)}%</span>
              <span className="text-muted-foreground">{w.calls} 次</span>
            </Badge>
          ))}
        </div>
      )}

      {/* 0.15.14：模型单价表——用量核算基准（每百万 token 单价），行内编辑保存 */}
      {prices.length > 0 && (
        <Card className="gap-2 p-3">
          <div className="flex items-center gap-2">
            <p className="font-medium text-sm">模型单价（每百万 token）</p>
            <Badge variant="outline" className="text-[10px]">
              用量核算基准，可编辑
            </Badge>
          </div>
          <div className="space-y-1">
            {prices.map((p) => {
              const draft = priceDraft[p.profile_name] ?? [
                p.currency,
                String(p.per_m_input),
                String(p.per_m_output),
                String(p.per_m_cache_read),
                String(p.per_m_cache_write ?? 0),
              ];
              const dirty = priceDraft[p.profile_name] !== undefined;
              const set = (i: number, v: string) =>
                setPriceDraft((prev) => {
                  const cur = prev[p.profile_name] ?? draft;
                  const next = [...cur];
                  next[i] = v;
                  return { ...prev, [p.profile_name]: next };
                });
              const save = async () => {
                const [currency, inP, outP, cacheP, cacheWP] = priceDraft[p.profile_name] ?? draft;
                const nums = [Number(inP), Number(outP), Number(cacheP), Number(cacheWP)];
                if (nums.some((n) => !Number.isFinite(n) || n < 0)) {
                  toast.error("单价必须是非负数字");
                  return;
                }
                setPriceSaving(p.profile_name);
                try {
                  await api.saveProfilePrice({
                    profile_name: p.profile_name,
                    currency: currency.trim() || "CNY",
                    per_m_input: nums[0],
                    per_m_output: nums[1],
                    per_m_cache_read: nums[2],
                    per_m_cache_write: nums[3],
                  });
                  const fresh = await api.profilePrices();
                  setPrices(fresh);
                  setPriceDraft((prev) => {
                    const next = { ...prev };
                    delete next[p.profile_name];
                    return next;
                  });
                  toast.success(`${p.profile_name} 单价已保存`);
                } catch (e) {
                  toast.error(`保存失败：${(e as Error).message}`);
                } finally {
                  setPriceSaving(null);
                }
              };
              const cell = "h-6 w-20 px-1 text-center text-[11px]";
              return (
                <div key={p.profile_name} className="flex flex-wrap items-center gap-1.5 rounded-md border px-2 py-1">
                  <span className="min-w-28 truncate font-mono text-[11px]" title={p.profile_name}>
                    {p.profile_name}
                  </span>
                  <Input
                    className={cn(cell, "w-16")}
                    value={draft[0]}
                    onChange={(e) => set(0, e.target.value)}
                    title="币种"
                  />
                  <Input className={cell} value={draft[1]} onChange={(e) => set(1, e.target.value)} title="输入单价" />
                  <Input className={cell} value={draft[2]} onChange={(e) => set(2, e.target.value)} title="输出单价" />
                  <Input
                    className={cell}
                    value={draft[3]}
                    onChange={(e) => set(3, e.target.value)}
                    title="缓存读单价"
                  />
                  <Input
                    className={cell}
                    value={draft[4]}
                    onChange={(e) => set(4, e.target.value)}
                    title="缓存写单价"
                  />
                  {dirty && (
                    <Button
                      size="sm"
                      className="h-6 text-[10px]"
                      disabled={priceSaving === p.profile_name}
                      onClick={() => void save()}
                    >
                      {priceSaving === p.profile_name ? "保存中…" : "保存"}
                    </Button>
                  )}
                </div>
              );
            })}
          </div>
        </Card>
      )}

      {/* Toolbar */}
      <div className="flex flex-wrap items-center gap-2">
        <div className="relative max-w-sm flex-1">
          <SearchIcon className="absolute top-1/2 left-2.5 size-4 -translate-y-1/2 text-muted-foreground" />
          <Input
            placeholder="搜索 Session ID..."
            value={session}
            onChange={(e) => setSession(e.target.value)}
            className="h-8 pl-8"
          />
        </div>
        <Input placeholder="Model" className="h-8 w-48" value={model} onChange={(e) => setModel(e.target.value)} />
        <Select value={pickedTask} onValueChange={setPickedTask}>
          <SelectTrigger size="sm" className="w-56">
            <SelectValue placeholder="选择任务…" />
          </SelectTrigger>
          <SelectContent>{renderTaskOptions()}</SelectContent>
        </Select>
        <Button
          variant="destructive"
          size="sm"
          className="h-8"
          disabled={!pickedTask || deleting}
          title={pickedTask ? undefined : "先在上方选择任务"}
          onClick={() => setDeleteOpen(true)}
        >
          <Trash2Icon className="size-3.5" />
          删除任务对话
        </Button>
        <Select value={String(size)} onValueChange={(v) => setSize(Number(v))}>
          <SelectTrigger size="sm" className="w-28">
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            {PAGE_SIZES.map((n) => (
              <SelectItem key={n} value={String(n)}>
                {n} / 页
              </SelectItem>
            ))}
          </SelectContent>
        </Select>

        {/* Recording on/off — off means no LLM calls are recorded */}
        <div className="flex items-center gap-2 rounded-md border px-2.5 py-1">
          <Switch
            id="llm-rec-toggle"
            size="sm"
            checked={recEnabled}
            onCheckedChange={toggleRecording}
            disabled={recBusy}
          />
          <label
            htmlFor="llm-rec-toggle"
            className={cn(
              "cursor-pointer text-xs font-medium select-none",
              recEnabled ? "text-foreground" : "text-muted-foreground",
            )}
          >
            {recEnabled ? "录制中" : "已关闭"}
          </label>
        </div>

        <div className="ml-auto flex items-center gap-2 text-xs text-muted-foreground">
          <span className="tabular-nums">
            {rangeStart}–{rangeEnd} / {total}
          </span>
          <Button
            variant="outline"
            size="icon"
            aria-label="上一页"
            title="上一页"
            className="size-8"
            disabled={page <= 0}
            onClick={() => setPage((p) => Math.max(0, p - 1))}
          >
            <ChevronLeftIcon />
          </Button>
          <span className="tabular-nums">
            {page + 1} / {totalPages}
          </span>
          <Button
            variant="outline"
            size="icon"
            aria-label="下一页"
            title="下一页"
            className="size-8"
            disabled={page + 1 >= totalPages}
            onClick={() => setPage((p) => Math.min(totalPages - 1, p + 1))}
          >
            <ChevronRightIcon />
          </Button>
        </div>
      </div>

      {/* History table + inline detail (Burp-style split) */}
      <div className="flex h-[calc(100vh-13rem)] min-h-0 flex-col gap-3">
        <Card className="flex min-h-0 flex-1 flex-col overflow-hidden py-0">
          <div className="min-h-0 flex-1 overflow-auto">
            <Table>
              <TableHeader className="sticky top-0 z-10 bg-card">
                <TableRow>
                  <TableHead className="w-[130px]">时间</TableHead>
                  <TableHead className="w-[60px]">任务</TableHead>
                  <TableHead className="w-[90px]">Worker</TableHead>
                  <TableHead className="w-[100px]">Profile</TableHead>
                  <TableHead className="w-[140px]">Model</TableHead>
                  <TableHead className="w-[70px]">延迟</TableHead>
                  <TableHead className="w-[90px]">Tokens</TableHead>
                  <TableHead className="w-[60px]">状态</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>{renderTableBody()}</TableBody>
            </Table>
          </div>
        </Card>

        {/* Inline detail panel */}
        {selected && (
          <Card className="flex h-[42%] min-h-0 flex-col overflow-hidden py-0">
            {/* Detail header */}
            <div className="flex items-center gap-2 border-b px-3 py-2">
              <Badge variant="outline" className="text-xs font-mono">
                #{selected.id}
              </Badge>
              <Badge variant="outline" className="text-xs font-mono">
                {selected.profile_name || "-"}
              </Badge>
              <Badge variant="outline" className="text-xs font-mono">
                {selected.model || "-"}
              </Badge>
              {selected.task_id && (
                <Badge variant="outline" className="text-xs font-mono">
                  任务 #{selected.task_id}
                </Badge>
              )}
              <span className="text-xs text-muted-foreground">{fmtTime(selected.ts)}</span>
              <span className={cn("text-xs", selected.latency_ms > 30000 && "text-amber-500")}>
                {fmtLatency(selected.latency_ms)}
              </span>
              {selected.status === "ok" ? (
                <Badge variant="secondary" className="text-xs text-emerald-600">
                  OK
                </Badge>
              ) : (
                <Badge variant="destructive" className="text-xs">
                  Error
                </Badge>
              )}
              {/* 原文视图开关。旧记录没有原文，此时禁用而非静默回退，避免看着像
                  「原文与解析一致」。 */}
              <Button
                variant={showRaw ? "secondary" : "ghost"}
                size="sm"
                className="ml-auto h-7 shrink-0 text-xs"
                disabled={!hasRaw}
                title={hasRaw ? "查看与 provider 实际收发的 HTTP 原文" : "该记录录制于此功能上线前，无原文"}
                onClick={() => setRawView((v) => !v)}
              >
                原文
              </Button>
              <Button
                variant="ghost"
                size="icon"
                aria-label="关闭详情"
                title="关闭详情"
                className="size-7 shrink-0"
                onClick={() => setSelected(null)}
              >
                <XIcon />
              </Button>
            </div>
            {/* 详情读取失败必须显式呈现，不可退化成「（空）」 */}
            {detailError ? (
              <div
                className="flex flex-wrap items-center justify-center gap-2 p-4 text-destructive text-sm"
                role="alert"
              >
                <span>加载记录详情失败：{detailError}</span>
                <Button variant="outline" size="sm" onClick={() => setDetailReloadTick((t) => t + 1)}>
                  <RefreshCwIcon className="size-3.5" />
                  重试
                </Button>
              </div>
            ) : (
              <div className="grid min-h-0 flex-1 grid-cols-2 divide-x">
                <div className="flex min-h-0 min-w-0 flex-col">
                  <div className="flex items-center gap-2 border-b py-0.5 pr-1.5 pl-3 text-[11px] font-medium text-muted-foreground">
                    <span>Request{showRaw && " · 原文"}</span>
                    <CopyButton text={reqText || ""} />
                  </div>
                  <div className="min-h-0 flex-1 overflow-auto">
                    {detailLoading ? (
                      <div className="flex items-center gap-2 p-3 text-xs text-muted-foreground">
                        <Loader2Icon className="size-3.5 animate-spin" />
                        加载…
                      </div>
                    ) : (
                      <pre className="p-3 font-mono text-xs break-all whitespace-pre-wrap">{reqText || "（空）"}</pre>
                    )}
                  </div>
                </div>
                <div className="flex min-h-0 min-w-0 flex-col">
                  <div className="flex items-center gap-2 border-b py-0.5 pr-1.5 pl-3 text-[11px] font-medium text-muted-foreground">
                    <span>Response{showRaw && " · 原文（SSE）"}</span>
                    <CopyButton text={respText || ""} />
                  </div>
                  <div className="min-h-0 flex-1 overflow-auto">
                    {detailLoading ? (
                      <div className="flex items-center gap-2 p-3 text-xs text-muted-foreground">
                        <Loader2Icon className="size-3.5 animate-spin" />
                        加载…
                      </div>
                    ) : (
                      <pre
                        className={cn(
                          "p-3 font-mono text-xs break-all whitespace-pre-wrap",
                          selected.status !== "ok" && "text-red-600 dark:text-red-400",
                        )}
                      >
                        {respText || "（空）"}
                      </pre>
                    )}
                  </div>
                </div>
              </div>
            )}
          </Card>
        )}
      </div>

      <AlertDialog
        open={deleteOpen}
        onOpenChange={(o) => {
          setDeleteOpen(o);
          if (!o) setDeleteError("");
        }}
      >
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>删除任务「{pickedTask}」的全部 LLM 对话？</AlertDialogTitle>
            <AlertDialogDescription>
              将永久删除该任务的所有 LLM 调用记录（含请求/响应原文），此操作不可撤销。
            </AlertDialogDescription>
          </AlertDialogHeader>
          {deleteError && (
            <p className="text-destructive text-sm" role="alert">
              {deleteError}
            </p>
          )}
          <AlertDialogFooter>
            <AlertDialogCancel disabled={deleting}>取消</AlertDialogCancel>
            <AlertDialogAction
              onClick={(e) => {
                e.preventDefault();
                confirmDelete();
              }}
              disabled={deleting}
              className="bg-destructive text-destructive-foreground hover:bg-destructive/90"
            >
              {deleting ? "删除中…" : "确认删除"}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  );
}
