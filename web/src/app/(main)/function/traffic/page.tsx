"use client";

import * as React from "react";

import {
  ArrowDownWideNarrowIcon,
  ArrowUpNarrowWideIcon,
  ChevronLeftIcon,
  ChevronRightIcon,
  DatabaseBackupIcon,
  EraserIcon,
  FilterXIcon,
  ListChecksIcon,
  Loader2Icon,
  Maximize2Icon,
  RadioTowerIcon,
  SearchIcon,
  Trash2Icon,
} from "lucide-react";
import { toast } from "sonner";

import { HttpCodeBlock, requestWithHost as requestWithHostRaw } from "@/components/http-code-block";
import { LinkTrafficDialog } from "@/components/link-traffic-dialog";
import { PacketShotModal } from "@/components/packet-shot-modal";
import { SnippetText } from "@/components/snippet-text";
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
import { Checkbox } from "@/components/ui/checkbox";
import { Input } from "@/components/ui/input";
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Sheet, SheetContent, SheetDescription, SheetHeader, SheetTitle } from "@/components/ui/sheet";
import { SortableHead } from "@/components/ui/sortable-head";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip";
import { ApiError, api, http } from "@/lib/api";
import { useStoredSortPreference } from "@/lib/sort-preference";
import type { Task, TrafficDetail, TrafficExchange, TrafficHost, TrafficResp, TrafficStorageStatus } from "@/lib/types";
import { cn } from "@/lib/utils";
import { visibleSetInterval } from "@/lib/visible-interval";

import { TrafficNav } from "./_components/traffic-nav";

function fmtTime(ts: string) {
  return new Date(ts).toLocaleString("zh-CN", {
    month: "2-digit",
    day: "2-digit",
    hour: "2-digit",
    minute: "2-digit",
    second: "2-digit",
  });
}

function fmtBytes(n: number) {
  if (n <= 0) return "0 B";
  // GB matters for the reclaimed-space figure a full purge reports; a capture-heavy
  // instance can hand back several.
  const units = ["B", "KB", "MB", "GB"];
  const i = Math.min(Math.floor(Math.log(n) / Math.log(1024)), units.length - 1);
  const v = n / 1024 ** i;
  return `${i === 0 ? v : v.toFixed(1)} ${units[i]}`;
}

function statusTone(status: number) {
  if (status >= 500) return "text-red-500";
  if (status >= 400) return "text-amber-500";
  if (status >= 300) return "text-blue-500";
  if (status >= 200) return "text-emerald-500";
  return "text-muted-foreground";
}

// Last background reclaim timestamp arrives as unix nanoseconds.
function fmtNano(ns: number) {
  return new Date(ns / 1e6).toLocaleString("zh-CN", {
    month: "2-digit",
    day: "2-digit",
    hour: "2-digit",
    minute: "2-digit",
    second: "2-digit",
  });
}

function MethodBadge({ method }: { method: string }) {
  return <Badge className="shrink-0 font-mono">{method}</Badge>;
}

// Keep the old call signature while reusing the shared Host-header repair.
function requestWithHost(raw: string, exchange: TrafficExchange): string {
  return requestWithHostRaw(raw, exchange.host, exchange.url);
}

// TF-2 / TF-4 extend the traffic list response without changing lib/types.ts
// (shared with other views): highlighted body hit + full-store status buckets.
interface TrafficRow extends TrafficExchange {
  match_snippet?: string;
}
interface TrafficListResp extends TrafficResp {
  exchanges?: TrafficRow[];
  status_buckets?: Record<string, number>;
}

// Fixed method set (server filters exact-match); avoids deriving options from a
// single page, which would only ever list the methods on that page.
const METHODS = ["GET", "POST", "PUT", "DELETE", "PATCH", "HEAD", "OPTIONS"];
const PAGE_SIZES = [25, 50, 100, 200];
type HostCountSortDirection = "asc" | "desc";

// Server-sortable columns. The list is sent to the backend verbatim as `sort`,
// which whitelists these same names, so keep them in sync with traffic.Page.
const SORT_FIELDS = ["ts", "status", "resp_len"] as const;
type SortField = (typeof SORT_FIELDS)[number];
const SORT_STORAGE_KEY = "traffic-sort";

// Status-class buckets for the filter dropdown; the value is sent as `status`,
// which the backend reads as either an exact code or an "Nxx" class band.
const STATUS_BUCKETS = ["2xx", "3xx", "4xx", "5xx"];

// 目标选择器收敛：/api/traffic/hosts 返回全量 host（可达数千），
// 只渲染搜索命中后的前 HOST_PICKER_LIMIT 项，勾选态用 Set 做 O(1) 查找，
// 避免全选后的 selectedHosts.includes O(N²) 与大列表渲染卡死。
const HOST_PICKER_LIMIT = 200;

export default function TrafficPage() {
  const [selectedFlows, setSelectedFlows] = React.useState<Set<string>>(() => new Set());
  const [linking, setLinking] = React.useState(false);
  const [page, setPage] = React.useState(0);
  const [size, setSize] = React.useState(50);
  const [host, setHost] = React.useState(""); // raw host input
  const [hostQ, setHostQ] = React.useState(""); // debounced → server
  const [query, setQuery] = React.useState(""); // raw free-text input
  const [queryQ, setQueryQ] = React.useState(""); // debounced → server
  const [method, setMethod] = React.useState("all");

  // Advanced filters (issue #177): response-body content, path, status class and
  // response-size range. Text inputs are debounced like host/query; the status
  // select applies immediately.
  const [body, setBody] = React.useState("");
  const [bodyQ, setBodyQ] = React.useState("");
  const [path, setPath] = React.useState("");
  const [pathQ, setPathQ] = React.useState("");
  const [statusFilter, setStatusFilter] = React.useState("all");
  const [respMin, setRespMin] = React.useState("");
  const [respMinQ, setRespMinQ] = React.useState("");
  const [respMax, setRespMax] = React.useState("");
  const [respMaxQ, setRespMaxQ] = React.useState("");
  const [sort, setSort] = useStoredSortPreference<SortField>(SORT_STORAGE_KEY, SORT_FIELDS, "ts", "desc");
  // TF-4：按任务维度过滤（operator 视图；agent 侧 ScopeGate 口径不变）。
  const [taskFilter, setTaskFilter] = React.useState("all");
  const [tasks, setTasks] = React.useState<Task[]>([]);

  const [traffic, setTraffic] = React.useState<TrafficListResp | null>(null);
  const [selected, setSelected] = React.useState<TrafficExchange | null>(null);
  // 超过 256 KiB 的正文只有 8 KiB 内联预览；经 /api/traffic/blob 取回的完整正文在此缓存。
  const [fullBodies, setFullBodies] = React.useState<{ id: string; req: string; resp: string } | null>(null);
  const [detail, setDetail] = React.useState<TrafficDetail | null>(null);
  const [detailLoading, setDetailLoading] = React.useState(false);
  const [detailError, setDetailError] = React.useState("");
  const [detailTick, setDetailTick] = React.useState(0); // 报文读取失败重试触发
  const [shotOpen, setShotOpen] = React.useState(false);
  const [packetQuery, setPacketQuery] = React.useState("");

  const [hosts, setHosts] = React.useState<TrafficHost[]>([]); // target picker
  const [selectedHosts, setSelectedHosts] = React.useState<string[]>([]); // checked in picker
  const [hostPickerQuery, setHostPickerQuery] = React.useState(""); // narrows picker list
  const [pickerOpen, setPickerOpen] = React.useState(false);
  const [hostCountSortDirection, setHostCountSortDirection] = React.useState<HostCountSortDirection>("desc");

  const [deleteMode, setDeleteMode] = React.useState<"filter" | "selected" | "all" | null>(null); // null = dialog closed
  const [deleting, setDeleting] = React.useState(false);
  const [reloadTick, setReloadTick] = React.useState(0); // manual refetch trigger
  const [refreshError, setRefreshError] = React.useState("");
  const reqSeqRef = React.useRef(0);

  // K-08 索引库回收状态（流量停用 404 视作空、整条状态栏隐藏；500 等失败显式报错）。
  const [storage, setStorage] = React.useState<TrafficStorageStatus | null>(null);
  const [storageError, setStorageError] = React.useState("");
  const [compacting, setCompacting] = React.useState(false);

  // Debounce both filters so we don't refetch on every keystroke.
  React.useEffect(() => {
    const t = setTimeout(() => setHostQ(host.trim()), 300);
    return () => clearTimeout(t);
  }, [host]);
  React.useEffect(() => {
    const t = setTimeout(() => setQueryQ(query.trim()), 300);
    return () => clearTimeout(t);
  }, [query]);
  React.useEffect(() => {
    const t = setTimeout(() => setBodyQ(body.trim()), 300);
    return () => clearTimeout(t);
  }, [body]);
  React.useEffect(() => {
    const t = setTimeout(() => setPathQ(path.trim()), 300);
    return () => clearTimeout(t);
  }, [path]);
  React.useEffect(() => {
    const t = setTimeout(() => setRespMinQ(respMin.trim()), 300);
    return () => clearTimeout(t);
  }, [respMin]);
  React.useEffect(() => {
    const t = setTimeout(() => setRespMaxQ(respMax.trim()), 300);
    return () => clearTimeout(t);
  }, [respMax]);

  const hasAdvancedFilter =
    Boolean(bodyQ || pathQ || respMinQ || respMaxQ) || statusFilter !== "all" || taskFilter !== "all";
  const resetAdvancedFilters = () => {
    setBody("");
    setBodyQ("");
    setPath("");
    setPathQ("");
    setStatusFilter("all");
    setRespMin("");
    setRespMinQ("");
    setRespMax("");
    setRespMaxQ("");
    setTaskFilter("all");
  };

  // Task picker options (operator view). Refreshed on manual reload so newly
  // created tasks become selectable without a full page reload.
  // biome-ignore lint/correctness/useExhaustiveDependencies: reloadTick is an explicit manual-refetch trigger.
  React.useEffect(() => {
    let alive = true;
    api
      .tasks()
      .then((r) => {
        if (alive) setTasks(r.tasks ?? []);
      })
      .catch(() => {
        // Keep the previous task list if the tasks API is momentarily unavailable.
      });
    return () => {
      alive = false;
    };
  }, [reloadTick]);

  // Deep link: ?exchange=<id> opens that exact packet's detail even when it is
  // not on the current page, then strips the param so refresh doesn't re-open it.
  React.useEffect(() => {
    if (typeof window === "undefined") return;
    const url = new URL(window.location.href);
    const id = url.searchParams.get("exchange");
    if (!id) return;
    url.searchParams.delete("exchange");
    window.history.replaceState(window.history.state, "", url.pathname + url.search + url.hash);
    http<TrafficRow>(`/traffic/meta?id=${encodeURIComponent(id)}`)
      .then((meta) => setSelected(meta))
      .catch(() => toast.error(`未找到深链指定的流量：${id}`));
  }, []);

  // Any filter/size/sort change resets to the first page.
  // biome-ignore lint/correctness/useExhaustiveDependencies: these values intentionally trigger a page reset.
  React.useEffect(() => {
    setPage(0);
  }, [hostQ, queryQ, method, size, bodyQ, pathQ, statusFilter, respMinQ, respMaxQ, sort, taskFilter]);

  // Load the current page. Auto-refresh only on page 0 (newest) so paging back
  // through history isn't yanked out from under the user.
  // biome-ignore lint/correctness/useExhaustiveDependencies: reloadTick is an explicit manual-refetch trigger.
  React.useEffect(() => {
    let alive = true;
    const load = () => {
      const seq = ++reqSeqRef.current;
      const params = new URLSearchParams();
      params.set("page", String(page));
      params.set("size", String(size));
      if (hostQ) params.set("host", hostQ);
      if (method && method !== "all") params.set("method", method);
      if (queryQ) params.set("q", queryQ);
      if (bodyQ) params.set("body", bodyQ);
      if (pathQ) params.set("path", pathQ);
      if (statusFilter !== "all") params.set("status", statusFilter);
      if (respMinQ) params.set("resp_min", respMinQ);
      if (respMaxQ) params.set("resp_max", respMaxQ);
      params.set("sort", sort.field);
      params.set("order", sort.direction);
      if (taskFilter !== "all") params.set("task", taskFilter);
      http<TrafficListResp>(`/traffic?${params.toString()}`)
        .then((r) => {
          // Only the newest request may paint the list/header; stale 5s polls are dropped.
          if (alive && seq === reqSeqRef.current) {
            setTraffic(r);
            setRefreshError("");
          }
        })
        .catch((e: Error) => {
          // Keep the last successful snapshot for the table, but surface the failed
          // refresh explicitly (never show a stale "录制中" status as healthy).
          if (alive && seq === reqSeqRef.current) setRefreshError(e.message || "请求失败");
        });
      api
        .trafficHosts()
        .then((r) => {
          if (alive && seq === reqSeqRef.current) setHosts(r.hosts ?? []);
        })
        .catch(() => {
          // Keep the last successful host list during transient refresh failures.
        });
    };
    load();
    const t = visibleSetInterval(() => {
      if (page !== 0) return; // only auto-refresh the newest page
      load();
    }, 5000);
    return () => {
      alive = false;
      t();
    };
  }, [page, size, hostQ, method, queryQ, bodyQ, pathQ, statusFilter, respMinQ, respMaxQ, sort, taskFilter, reloadTick]);

  // 索引库回收状态：随手动刷新（reloadTick）与压实后的结果更新；不进 5 秒轮询
  // ——它是库级 PRAGMA+文件 stat，删除后的后台回收计数晚几秒出现没有观察价值。
  // biome-ignore lint/correctness/useExhaustiveDependencies: reloadTick is an explicit manual-refetch trigger.
  React.useEffect(() => {
    let alive = true;
    api
      .trafficStorage()
      .then((s) => {
        if (alive) {
          setStorage(s);
          setStorageError("");
        }
      })
      .catch((e: unknown) => {
        if (!alive) return;
        setStorage(null);
        // 404 = traffic 停用（视作空状态，隐藏状态栏）；其它状态码是读取失败，必须报错。
        if (e instanceof ApiError && e.status === 404) {
          setStorageError("");
        } else {
          setStorageError((e as Error).message || "未知错误");
        }
      });
    return () => {
      alive = false;
    };
  }, [reloadTick]);

  // 人工压实（K-08）：重写索引文件把空闲页还给文件系统，老库借此转为增量回收。
  // 不删任何业务数据，只是压实期间录制排队等待——不需要确认弹窗。
  const compactStorage = () => {
    setCompacting(true);
    api
      .trafficCompact()
      .then((r) => {
        setStorage(r.after);
        const freed = r.before.index_file_bytes - r.after.index_file_bytes;
        toast.success(freed > 0 ? `压实完成，释放 ${fmtBytes(freed)} 存储` : "压实完成，索引已处于最佳状态");
        setReloadTick((t) => t + 1);
      })
      .catch((e) => toast.error(`压实失败：${(e as Error).message}`))
      .finally(() => setCompacting(false));
  };

  // Delete traffic for the current host filter (substring) or the checked
  // hosts (exact batch), then refetch.
  // 勾选态用 Set 查重（全选/渲染均 O(1) 命中），并按搜索关键字收敛到有限列表。
  const selectedHostSet = React.useMemo(() => new Set(selectedHosts), [selectedHosts]);
  const matchedHosts = React.useMemo(() => {
    const needle = hostPickerQuery.trim().toLowerCase();
    return needle ? hosts.filter((h) => h.host.toLowerCase().includes(needle)) : hosts;
  }, [hosts, hostPickerQuery]);
  const visibleHosts = React.useMemo(
    () =>
      matchedHosts.slice(0, HOST_PICKER_LIMIT).sort((a, b) => {
        const countOrder = hostCountSortDirection === "asc" ? a.count - b.count : b.count - a.count;
        return countOrder || a.host.localeCompare(b.host);
      }),
    [matchedHosts, hostCountSortDirection],
  );
  const allVisibleSelected = visibleHosts.length > 0 && visibleHosts.every((h) => selectedHostSet.has(h.host));

  const toggleHost = (hostName: string) => {
    if (selectedHostSet.has(hostName)) {
      setSelectedHosts((prev) => prev.filter((x) => x !== hostName));
      return;
    }
    if (selectedHosts.length >= HOST_PICKER_LIMIT) {
      toast.warning(`最多同时选择 ${HOST_PICKER_LIMIT} 个目标，请先用搜索缩小范围`);
      return;
    }
    setSelectedHosts((prev) => (prev.includes(hostName) ? prev : [...prev, hostName]));
  };

  const toggleSelectVisibleHosts = () => {
    if (allVisibleSelected) {
      const visible = new Set(visibleHosts.map((h) => h.host));
      setSelectedHosts((prev) => prev.filter((x) => !visible.has(x)));
      return;
    }
    const next = new Set(selectedHosts);
    for (const h of visibleHosts) {
      if (next.size >= HOST_PICKER_LIMIT) break;
      next.add(h.host);
    }
    if (visibleHosts.some((h) => !next.has(h.host))) {
      toast.warning(`最多同时选择 ${HOST_PICKER_LIMIT} 个目标，请先用搜索缩小范围`);
    }
    setSelectedHosts([...next]);
  };

  // "清空" for the unfiltered purge, "删除" for the host-scoped ones — the dialog's
  // title and its confirm button both follow from which is in play.
  const deleteVerb = deleteMode === "all" ? "清空" : "删除";
  const deleteTitle = deleteMode
    ? {
        all: "清空全部流量记录？",
        selected: `删除选中的 ${selectedHosts.length} 个目标的全部流量？`,
        filter: "删除该目标的全部流量？",
      }[deleteMode]
    : "";

  // `reclaimed` only comes back from the full purge; the host-scoped deletions
  // report the row count alone.
  const requestDelete = (mode: "filter" | "selected" | "all"): Promise<{ deleted: number; reclaimed?: number }> => {
    if (mode === "all") return api.trafficDeleteAll();
    if (mode === "selected") return api.trafficDeleteHosts(selectedHosts);
    return api.trafficDeleteHost(hostQ);
  };

  const confirmDelete = () => {
    if (!deleteMode) return;
    setDeleting(true);
    const mode = deleteMode;
    requestDelete(mode)
      .then((r) => {
        setDeleteMode(null);
        setSelected(null);
        setDetail(null);
        setSelectedFlows(new Set());
        if (mode !== "filter") {
          setSelectedHosts([]);
          setPickerOpen(false);
        }
        // Reclaimed space is the whole point of compacting an emptied index, so report it on full purge.
        const reclaimed = mode === "all" ? (r.reclaimed ?? 0) : 0;
        const freed = reclaimed > 0 ? `，释放 ${fmtBytes(reclaimed)} 存储` : "";
        toast.success(`已${deleteVerb} ${r.deleted} 条流量${freed}`);
        setPage(0);
        setReloadTick((t) => t + 1);
      })
      .catch((e) => {
        // Keep the confirmation open so the user can retry a failed deletion,
        // and surface failures for every mode (not just full purge).
        toast.error(`${deleteVerb}失败：${(e as Error).message}`);
      })
      .finally(() => setDeleting(false));
  };

  // Lazy-load the raw request/response for the selected exchange.
  // 读失败留显式错误态与重试，绝不塞假报文内容（P2-13）。
  // biome-ignore lint/correctness/useExhaustiveDependencies: detailTick is an explicit retry trigger.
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
    setFullBodies(null);
    api
      .trafficExchange(selected.id)
      .then((d) => {
        if (alive) setDetail(d);
      })
      .catch((e: Error) => {
        if (alive) {
          setDetail(null);
          setDetailError(e.message || "未知错误");
        }
      })
      .finally(() => {
        if (alive) setDetailLoading(false);
      });
    return () => {
      alive = false;
    };
  }, [selected, detailTick]);

  const onFullBody = React.useCallback(
    (side: "request" | "response", fullRaw: string) => {
      const id = selected?.id;
      if (!id) return;
      setFullBodies((cur) => {
        const base = cur?.id === id ? cur : { id, req: "", resp: "" };
        return side === "request" ? { ...base, req: fullRaw } : { ...base, resp: fullRaw };
      });
    },
    [selected?.id],
  );

  // Toggle direction when re-clicking the active column, else sort the new column
  // newest/largest-first.
  const toggleSort = (field: SortField) =>
    setSort((prev) =>
      prev.field === field
        ? { field, direction: prev.direction === "asc" ? "desc" : "asc" }
        : { field, direction: "desc" },
    );

  const exchanges = React.useMemo(() => traffic?.exchanges ?? [], [traffic]);
  const total = traffic?.total ?? exchanges.length;
  const pageCount = Math.max(1, Math.ceil(total / size));
  const rangeStart = total === 0 ? 0 : page * size + 1;
  const rangeEnd = page * size + exchanges.length;

  return (
    <div className="flex min-h-0 flex-1 flex-col gap-4">
      <div className="mb-4">
        <TrafficNav current="traffic" />
      </div>
      <div className="flex items-center justify-between gap-4">
        <div>
          <h1 className="font-semibold text-xl tracking-tight">流量</h1>
          <p className="text-muted-foreground text-sm">全局录制代理 · 所有 HTTP 往来</p>
        </div>
        <div className="flex items-center gap-4 text-sm">
          {refreshError ? (
            <>
              <span className="inline-flex items-center gap-1.5 rounded-md border border-destructive/40 bg-destructive/10 px-2 py-0.5 font-medium text-destructive text-xs">
                刷新失败
              </span>
              <span className="text-destructive text-xs" title={refreshError}>
                {refreshError}
              </span>
              <Button
                size="sm"
                variant="outline"
                className="h-6 px-2 text-xs"
                onClick={() => setReloadTick((t) => t + 1)}
              >
                重试
              </Button>
            </>
          ) : (
            <span
              className={cn(
                "inline-flex items-center gap-1.5 rounded-md border px-2 py-0.5 font-medium text-xs",
                traffic?.enabled
                  ? "border-emerald-500/20 bg-emerald-500/15 text-emerald-600 dark:text-emerald-400"
                  : "border-transparent bg-muted text-muted-foreground",
              )}
            >
              <RadioTowerIcon className="size-3.5" />
              {traffic?.enabled ? "录制中" : "已停用"}
            </span>
          )}
          {traffic?.proxy && !refreshError && (
            <span className="font-mono text-muted-foreground text-xs">{traffic.proxy}</span>
          )}
          <span className="text-muted-foreground text-xs">
            共 <span className="tabular-nums">{traffic?.count ?? 0}</span> 条
          </span>
        </div>
      </div>

      {storageError && (
        <div
          role="alert"
          className="flex flex-wrap items-center gap-2 rounded-md border border-destructive/40 bg-destructive/10 px-3 py-1.5 text-destructive text-xs"
        >
          <span>读取索引库状态失败：{storageError}（状态未知，并非 traffic 停用）</span>
          <Button variant="outline" size="sm" className="h-6 px-2 text-xs" onClick={() => setReloadTick((t) => t + 1)}>
            重试
          </Button>
        </div>
      )}

      {/* K-08 索引库空间回收状态栏：占用/待回收页/回收模式/上次后台回收 + 人工压实。
          traffic 停用（storage=null）时整条隐藏。 */}
      {storage && (
        <div className="flex flex-wrap items-center gap-x-4 gap-y-1 rounded-md border bg-muted/30 px-2 py-1.5 text-muted-foreground text-xs">
          <span className="inline-flex items-center gap-1.5 pl-1 font-medium">
            <DatabaseBackupIcon className="size-3.5" />
            索引库
          </span>
          <span>
            占用 <span className="font-mono text-foreground tabular-nums">{fmtBytes(storage.index_file_bytes)}</span>
          </span>
          <span>
            待回收页 <span className="font-mono text-foreground tabular-nums">{storage.freelist_pages}</span>
          </span>
          {storage.incremental_vacuum ? (
            <span className="text-emerald-600 dark:text-emerald-400">删除自动回收空间</span>
          ) : (
            <span className="text-amber-600 dark:text-amber-400">
              旧库未启用增量回收——删除不会缩小文件，建议压实转换
            </span>
          )}
          {storage.last_reclaim_at && storage.last_reclaim_at > 0 && (
            <span>
              上次后台回收 {fmtNano(storage.last_reclaim_at)}（释放 {storage.last_reclaimed_pages} 页）
            </span>
          )}
          <Button
            variant="outline"
            size="sm"
            className="ml-auto h-6 px-2 text-xs"
            disabled={compacting}
            title="重写索引文件，把空闲页还给文件系统；不删任何流量，压实期间录制短暂排队"
            onClick={compactStorage}
          >
            {compacting ? <Loader2Icon className="size-3 animate-spin" /> : <DatabaseBackupIcon className="size-3.5" />}
            {compacting ? "压实中…" : "压实存储"}
          </Button>
        </div>
      )}

      {/* Toolbar */}
      <div className="flex flex-wrap items-center gap-2">
        <Popover open={pickerOpen} onOpenChange={setPickerOpen}>
          <PopoverTrigger asChild>
            <Button variant="outline" size="sm" className="h-8">
              <ListChecksIcon className="size-3.5" />
              {selectedHosts.length > 0 ? `选择目标（${selectedHosts.length}）` : "选择目标…"}
            </Button>
          </PopoverTrigger>
          <PopoverContent
            className="w-[calc(100vw-2rem)] p-0 data-closed:animate-none data-open:animate-none sm:w-80"
            align="start"
            collisionPadding={16}
          >
            <div className="flex items-center justify-between border-b px-3 py-2">
              <span className="font-medium text-muted-foreground text-xs">按目标批量删除</span>
              <div className="flex items-center gap-1">
                {visibleHosts.length > 0 && (
                  <Tooltip>
                    <TooltipTrigger asChild>
                      <Button
                        variant="ghost"
                        size="icon-xs"
                        onClick={() => setHostCountSortDirection((current) => (current === "desc" ? "asc" : "desc"))}
                        aria-label={
                          hostCountSortDirection === "desc"
                            ? "数据包数量当前倒序，点击切换为正序"
                            : "数据包数量当前正序，点击切换为倒序"
                        }
                      >
                        {hostCountSortDirection === "desc" ? <ArrowDownWideNarrowIcon /> : <ArrowUpNarrowWideIcon />}
                      </Button>
                    </TooltipTrigger>
                    <TooltipContent>按数据包数量{hostCountSortDirection === "desc" ? "倒序" : "正序"}</TooltipContent>
                  </Tooltip>
                )}
                {visibleHosts.length > 0 && (
                  <Button variant="ghost" size="sm" className="h-6 px-2 text-xs" onClick={toggleSelectVisibleHosts}>
                    {allVisibleSelected ? "取消全选" : "全选"}
                  </Button>
                )}
              </div>
            </div>
            <div className="border-b px-2 py-1.5">
              <Input
                aria-label="搜索目标"
                placeholder="搜索目标…"
                value={hostPickerQuery}
                onChange={(e) => setHostPickerQuery(e.target.value)}
                className="h-7 text-xs"
              />
            </div>
            <div className="max-h-64 overflow-y-auto">
              {visibleHosts.length === 0 ? (
                <div className="px-3 py-6 text-center text-muted-foreground text-xs">
                  {hosts.length === 0 ? "暂无流量记录" : "无匹配目标"}
                </div>
              ) : (
                visibleHosts.map((h, index) => (
                  <label
                    key={h.host}
                    htmlFor={`traffic-host-${index}`}
                    className="flex cursor-pointer items-center gap-2 px-3 py-1.5 text-xs hover:bg-accent"
                  >
                    <Checkbox
                      id={`traffic-host-${index}`}
                      checked={selectedHostSet.has(h.host)}
                      onCheckedChange={() => toggleHost(h.host)}
                    />
                    <span className="truncate font-mono">{h.host}</span>
                    <span className="ml-auto shrink-0 text-muted-foreground tabular-nums">{h.count}</span>
                  </label>
                ))
              )}
            </div>
            {matchedHosts.length > visibleHosts.length && (
              <div className="border-t px-3 py-1.5 text-[11px] text-muted-foreground">
                仅显示前 {HOST_PICKER_LIMIT} / {matchedHosts.length} 个目标，输入关键字缩小范围
              </div>
            )}
            <div className="border-t p-2">
              <Button
                variant="destructive"
                size="sm"
                className="w-full"
                disabled={selectedHosts.length === 0}
                onClick={() => {
                  setDeleteMode("selected");
                  setPickerOpen(false);
                }}
              >
                删除选中（{selectedHosts.length}）
              </Button>
            </div>
          </PopoverContent>
        </Popover>
        <div className="relative w-48">
          <Input
            aria-label="按 host 过滤"
            placeholder="host…"
            value={host}
            onChange={(e) => setHost(e.target.value)}
            className="h-8"
          />
        </div>
        <Button
          variant="destructive"
          size="sm"
          className="h-8"
          disabled={!hostQ || deleting}
          title={hostQ ? undefined : "先在左侧选择目标或输入 host"}
          onClick={() => setDeleteMode("filter")}
        >
          <Trash2Icon className="size-3.5" />
          删除该目标
        </Button>
        {/* Outline rather than a second destructive button: this one ignores every
            filter, so it must not look one mis-click away from "删除该目标". */}
        <Button
          variant="outline"
          size="sm"
          className="h-8 text-destructive hover:bg-destructive/10 hover:text-destructive"
          disabled={!traffic?.count || deleting}
          title={traffic?.count ? "删除全部流量并压实存储" : "当前没有流量记录"}
          onClick={() => setDeleteMode("all")}
        >
          <EraserIcon className="size-3.5" />
          清空全部
        </Button>
        <div className="relative max-w-sm flex-1">
          <SearchIcon className="absolute top-1/2 left-2.5 size-4 -translate-y-1/2 text-muted-foreground" />
          <Input
            aria-label="搜索全部流量"
            placeholder="搜索全部（URL / 方法 / 类型 / 状态码…）"
            value={query}
            onChange={(e) => setQuery(e.target.value)}
            className="h-8 pl-8"
          />
        </div>
        <Select value={method} onValueChange={setMethod}>
          <SelectTrigger size="sm" className="w-32" aria-label="筛选请求方法">
            <SelectValue placeholder="方法" />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="all">全部方法</SelectItem>
            {METHODS.map((m) => (
              <SelectItem key={m} value={m}>
                {m}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
        <Select value={String(size)} onValueChange={(v) => setSize(Number(v))}>
          <SelectTrigger size="sm" className="w-28" aria-label="每页条数">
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

        <div className="ml-auto flex items-center gap-2 text-muted-foreground text-xs">
          <span className="tabular-nums">
            {rangeStart}–{rangeEnd} / {total}
          </span>
          <Button
            variant="outline"
            size="icon"
            className="size-8"
            disabled={page <= 0}
            onClick={() => setPage((p) => Math.max(0, p - 1))}
          >
            <ChevronLeftIcon />
          </Button>
          <span className="tabular-nums">
            {page + 1} / {pageCount}
          </span>
          <Button
            variant="outline"
            size="icon"
            className="size-8"
            disabled={page + 1 >= pageCount}
            onClick={() => setPage((p) => Math.min(pageCount - 1, p + 1))}
          >
            <ChevronRightIcon />
          </Button>
        </div>
      </div>

      {/* Advanced filters (issue #177): narrow 660k+ exchanges down to the one packet. */}
      <div className="flex flex-wrap items-center gap-2 rounded-md border bg-muted/30 px-2 py-1.5">
        <span className="pl-1 font-medium text-muted-foreground text-xs">高级筛选</span>
        <Select value={taskFilter} onValueChange={setTaskFilter}>
          <SelectTrigger size="sm" className="w-44" aria-label="按任务筛选流量">
            <SelectValue placeholder="按任务筛选" />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="all">全部任务（全局）</SelectItem>
            {tasks.map((t) => (
              <SelectItem key={t.id} value={t.id}>
                #{t.id} {(t.name || t.description).slice(0, 28)}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
        <div className="relative w-56">
          <Input
            aria-label="按响应内容筛选"
            placeholder="响应内容（正文关键词，≥3字）"
            value={body}
            onChange={(e) => setBody(e.target.value)}
            className="h-8"
          />
        </div>
        <div className="relative w-52">
          <Input
            aria-label="按路径筛选"
            placeholder="路径（如 /api/user/…）"
            value={path}
            onChange={(e) => setPath(e.target.value)}
            className="h-8"
          />
        </div>
        <Select value={statusFilter} onValueChange={setStatusFilter}>
          <SelectTrigger size="sm" className="w-28" aria-label="按状态码筛选">
            <SelectValue placeholder="状态码" />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="all">全部状态码</SelectItem>
            {STATUS_BUCKETS.map((s) => (
              <SelectItem key={s} value={s}>
                {s}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
        <div className="flex items-center gap-1 text-muted-foreground text-xs">
          <span>响应长度</span>
          <Input
            aria-label="响应长度最小值（字节）"
            type="number"
            min={0}
            placeholder="最小(B)"
            value={respMin}
            onChange={(e) => setRespMin(e.target.value)}
            className="h-8 w-24"
          />
          <span>–</span>
          <Input
            aria-label="响应长度最大值（字节）"
            type="number"
            min={0}
            placeholder="最大(B)"
            value={respMax}
            onChange={(e) => setRespMax(e.target.value)}
            className="h-8 w-24"
          />
        </div>
        {hasAdvancedFilter ? (
          <Button variant="ghost" size="sm" className="h-8" onClick={resetAdvancedFilters}>
            <FilterXIcon className="size-3.5" />
            清除筛选
          </Button>
        ) : null}
      </div>

      {/* 状态码分布提示：后端 status_buckets 为全量（任务视图内）聚合，不随当前页采样变化；
          点击桶即可切换状态筛选。 */}
      <div className="flex flex-wrap items-center gap-2 text-muted-foreground text-xs">
        <span className="pl-1">{taskFilter === "all" ? "全量状态分布" : "该任务状态分布"}（非当前页）：</span>
        {STATUS_BUCKETS.map((s) => (
          <button
            key={s}
            type="button"
            onClick={() => setStatusFilter((cur) => (cur === s ? "all" : s))}
            className={cn(
              "rounded-md border px-2 py-0.5 font-mono tabular-nums hover:bg-accent",
              statusFilter === s && "border-foreground/40 bg-accent text-foreground",
            )}
          >
            {s} <span className="font-semibold">{traffic?.status_buckets?.[s[0]] ?? 0}</span>
          </button>
        ))}
      </div>

      <div className="flex flex-wrap items-center gap-2">
        <span className="text-muted-foreground text-sm">已选 {selectedFlows.size} 条流量</span>
        <Button variant="outline" size="sm" disabled={selectedFlows.size === 0} onClick={() => setLinking(true)}>
          关联到漏洞
        </Button>
        {selectedFlows.size > 0 ? (
          <Button variant="ghost" size="sm" onClick={() => setSelectedFlows(new Set())}>
            清空选择
          </Button>
        ) : null}
      </div>
      {/* History table */}
      <div className="flex h-[calc(100vh-15rem)] min-h-0 flex-col">
        <Card className="flex min-h-0 flex-1 flex-col overflow-hidden py-0">
          <div className="min-h-0 flex-1 overflow-auto">
            <Table>
              <TableHeader className="sticky top-0 z-10 bg-card">
                <TableRow>
                  <TableHead className="w-10">
                    <Checkbox
                      aria-label="选择本页流量"
                      checked={exchanges.length > 0 && exchanges.every((e) => selectedFlows.has(e.id))}
                      onCheckedChange={(checked) =>
                        setSelectedFlows((previous) => {
                          const next = new Set(previous);
                          for (const e of exchanges) {
                            if (checked === true) next.add(e.id);
                            else next.delete(e.id);
                          }
                          return next;
                        })
                      }
                    />
                  </TableHead>
                  <SortableHead
                    field="ts"
                    label="时间"
                    activeField={sort.field}
                    direction={sort.direction}
                    onSort={toggleSort}
                    className="w-36"
                  />
                  <TableHead className="w-44">host</TableHead>
                  <TableHead className="w-20">方法</TableHead>
                  <TableHead>URL</TableHead>
                  <SortableHead
                    field="status"
                    label="状态码"
                    activeField={sort.field}
                    direction={sort.direction}
                    onSort={toggleSort}
                    className="w-20"
                  />
                  <TableHead className="w-36">content-type</TableHead>
                  <SortableHead
                    field="resp_len"
                    label="响应长度"
                    activeField={sort.field}
                    direction={sort.direction}
                    onSort={toggleSort}
                    align="right"
                    className="w-24 text-right"
                  />
                </TableRow>
              </TableHeader>
              <TableBody>
                {exchanges.map((e) => (
                  <TableRow
                    key={e.id}
                    role="button"
                    tabIndex={0}
                    className={cn("cursor-pointer", selected?.id === e.id && "bg-accent hover:bg-accent")}
                    onClick={() => setSelected(e)}
                    onKeyDown={(event) => {
                      // 勾选框自身的空格/回车不应顺带打开详情。
                      if (event.target !== event.currentTarget) return;
                      if (event.key === "Enter" || event.key === " ") {
                        event.preventDefault();
                        setSelected(e);
                      }
                    }}
                  >
                    <TableCell>
                      <Checkbox
                        aria-label={`选择流量 ${e.id}`}
                        checked={selectedFlows.has(e.id)}
                        onClick={(event) => event.stopPropagation()}
                        onCheckedChange={(checked) =>
                          setSelectedFlows((previous) => {
                            const next = new Set(previous);
                            if (checked === true) next.add(e.id);
                            else next.delete(e.id);
                            return next;
                          })
                        }
                      />
                    </TableCell>
                    <TableCell className="text-muted-foreground text-xs tabular-nums">{fmtTime(e.ts)}</TableCell>
                    <TableCell className="font-mono text-xs">{e.host}</TableCell>
                    <TableCell>
                      <MethodBadge method={e.method} />
                    </TableCell>
                    <TableCell className="max-w-0">
                      <span className="block truncate font-mono text-xs">{e.url}</span>
                      {e.match_snippet ? (
                        <SnippetText
                          snippet={e.match_snippet}
                          className="mt-0.5 block truncate rounded bg-muted/60 px-1 py-0.5 font-mono text-[11px]"
                        />
                      ) : null}
                    </TableCell>
                    <TableCell>
                      <span className={cn("font-mono font-semibold text-xs tabular-nums", statusTone(e.status))}>
                        {e.status}
                      </span>
                    </TableCell>
                    <TableCell className="text-muted-foreground text-xs">{e.content_type}</TableCell>
                    <TableCell className="text-right text-xs tabular-nums">{fmtBytes(e.resp_len)}</TableCell>
                  </TableRow>
                ))}
                {exchanges.length === 0 && (
                  <TableRow>
                    <TableCell colSpan={8} className="py-12 text-center text-muted-foreground text-sm">
                      {traffic === null ? "加载中…" : "没有匹配的流量。"}
                    </TableCell>
                  </TableRow>
                )}
              </TableBody>
            </Table>
          </div>
        </Card>
      </div>

      {linking ? (
        <LinkTrafficDialog
          trafficIds={[...selectedFlows]}
          onClose={() => setLinking(false)}
          onBound={() => setSelectedFlows(new Set())}
        />
      ) : null}
      <Sheet
        open={selected !== null}
        onOpenChange={(open) => {
          if (!open) {
            setSelected(null);
            setShotOpen(false);
          }
        }}
      >
        <SheetContent className="w-full! max-w-none! gap-0 p-0 sm:w-[92rem]! sm:max-w-[92rem]!">
          {selected && (
            <>
              <SheetHeader className="border-b px-5 py-4">
                <div className="flex items-center gap-2 pr-12">
                  <MethodBadge method={selected.method} />
                  <Badge variant="secondary" className={cn("font-mono tabular-nums", statusTone(selected.status))}>
                    {selected.status}
                  </Badge>
                  <span className="text-muted-foreground text-xs tabular-nums">{fmtTime(selected.ts)}</span>
                  <Button
                    variant="outline"
                    size="sm"
                    className="ml-auto h-7"
                    disabled={!detail}
                    title={detail ? "请求与响应左右同屏，便于截图取证" : "等待报文加载完成"}
                    onClick={() => setShotOpen(true)}
                  >
                    <Maximize2Icon className="size-3.5" /> 全屏截图模式
                  </Button>
                </div>
                <SheetTitle className="break-all font-mono">{selected.host}</SheetTitle>
                <SheetDescription className="break-all font-mono">{selected.url}</SheetDescription>
              </SheetHeader>
              {detailError && (
                <div
                  role="alert"
                  className="flex flex-wrap items-center gap-2 border-b border-destructive/40 bg-destructive/10 px-5 py-2 text-destructive text-xs"
                >
                  <span>读取报文失败：{detailError}（不以空/占位报文展示）</span>
                  <Button
                    variant="outline"
                    size="sm"
                    className="h-6 px-2 text-xs"
                    onClick={() => setDetailTick((t) => t + 1)}
                  >
                    重试
                  </Button>
                </div>
              )}
              {/* 请求/响应双栏同屏：两侧共享报文搜索词，截图模式复用 PacketShotModal。 */}
              <div className="grid min-h-0 flex-1 grid-cols-1 divide-y md:grid-cols-2 md:divide-x md:divide-y-0">
                <div className="flex min-h-0 flex-col">
                  <div className="border-b px-5 py-2 font-medium text-muted-foreground text-xs">请求 Request</div>
                  <div className="min-h-0 flex-1">
                    {detailLoading ? (
                      <div className="flex items-center gap-2 p-5 text-muted-foreground text-xs">
                        <Loader2Icon className="size-3.5 animate-spin" />
                        加载报文…
                      </div>
                    ) : detailError ? (
                      <div role="alert" className="p-5 text-destructive text-xs">
                        请求报文读取失败：{detailError}
                      </div>
                    ) : (
                      <HttpCodeBlock
                        raw={
                          fullBodies?.id === selected.id && fullBodies.req
                            ? fullBodies.req
                            : requestWithHost(detail?.req ?? "", selected)
                        }
                        searchTerm={packetQuery}
                        onSearchTermChange={setPacketQuery}
                        blobSource={{ id: selected.id, side: "request" }}
                        onFullBody={onFullBody}
                        className="mx-0 my-0 h-full max-h-none rounded-none border-0 shadow-none"
                      />
                    )}
                  </div>
                </div>
                <div className="flex min-h-0 flex-col">
                  <div className="border-b px-5 py-2 font-medium text-muted-foreground text-xs">响应 Response</div>
                  <div className="min-h-0 flex-1">
                    {detailLoading ? (
                      <div className="flex items-center gap-2 p-5 text-muted-foreground text-xs">
                        <Loader2Icon className="size-3.5 animate-spin" />
                        加载报文…
                      </div>
                    ) : detailError ? (
                      <div role="alert" className="p-5 text-destructive text-xs">
                        响应报文读取失败：{detailError}
                      </div>
                    ) : (
                      <HttpCodeBlock
                        raw={fullBodies?.id === selected.id && fullBodies.resp ? fullBodies.resp : (detail?.resp ?? "")}
                        searchTerm={packetQuery}
                        onSearchTermChange={setPacketQuery}
                        blobSource={{ id: selected.id, side: "response" }}
                        onFullBody={onFullBody}
                        className="mx-0 my-0 h-full max-h-none rounded-none border-0 shadow-none"
                      />
                    )}
                  </div>
                </div>
              </div>
            </>
          )}
        </SheetContent>
      </Sheet>
      {selected && detail && shotOpen && (
        <PacketShotModal
          header={{
            method: selected.method,
            status: selected.status,
            ts: selected.ts,
            host: selected.host,
            url: selected.url,
          }}
          req={
            fullBodies?.id === selected.id && fullBodies.req ? fullBodies.req : requestWithHost(detail.req, selected)
          }
          resp={fullBodies?.id === selected.id && fullBodies.resp ? fullBodies.resp : detail.resp}
          searchTerm={packetQuery}
          onSearchTermChange={setPacketQuery}
          onClose={() => setShotOpen(false)}
        />
      )}

      <AlertDialog
        open={deleteMode !== null}
        onOpenChange={(o) => {
          if (!o) setDeleteMode(null);
        }}
      >
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>{deleteTitle}</AlertDialogTitle>
            <AlertDialogDescription>
              {deleteMode === "all" && (
                <>
                  将永久删除全部 <span className="font-semibold tabular-nums">{traffic?.count ?? 0}</span>{" "}
                  条流量记录（含请求/响应原文），忽略当前的筛选条件，此操作不可撤销。已绑定到漏洞的流量证据保存在独立的证据库中，不受影响。
                  <br />
                  <span className="text-muted-foreground">
                    清空后会顺带压实存储，把索引占用的磁盘空间还给系统；这期间流量录制会短暂暂停。
                  </span>
                </>
              )}
              {deleteMode === "selected" && (
                <>
                  将永久删除 <span className="font-semibold tabular-nums">{selectedHosts.length}</span> 个目标（
                  <span className="font-mono">
                    {selectedHosts.slice(0, 3).join("、")}
                    {selectedHosts.length > 3 ? "…" : ""}
                  </span>
                  ）的所有流量记录（含请求/响应原文），此操作不可撤销。
                </>
              )}
              {deleteMode === "filter" && (
                <>
                  将永久删除 host 包含 <span className="font-mono font-semibold">{hostQ}</span>{" "}
                  的所有流量记录（含请求/响应原文），此操作不可撤销。
                </>
              )}
            </AlertDialogDescription>
          </AlertDialogHeader>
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
              {deleting ? `${deleteVerb}中…` : `确认${deleteVerb}`}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  );
}
