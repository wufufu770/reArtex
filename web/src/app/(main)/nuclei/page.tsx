"use client";

// K-01（0.15.226）Nuclei POC 库页：模板检索（关键词/严重度/标签/CVE）+ 模板
// 详情（元数据 + 正文摘要，完整正文只读留在仓库）+ 订阅源管理（operator 配置
// 面：增改删/启停/手动同步）+ 同步记录（成功失败都展示——同步器三步制不静默）。

import * as React from "react";

import { Loader2Icon, PlayIcon, PlusIcon, RefreshCwIcon, SearchIcon, Trash2Icon } from "lucide-react";
import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent } from "@/components/ui/card";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { ApiError, http } from "@/lib/api";

// ── 契约类型（与 db/nuclei.go / server/nuclei_api.go 对齐）──────────────────

type NucleiTemplate = {
  id: string;
  name: string;
  severity: string;
  tags: string[];
  cve_ids: string[];
  source_id: number;
  path: string;
};

type NucleiSyncRun = {
  id: number;
  source_id: number;
  started_at: string;
  finished_at?: string | null;
  added: number;
  updated: number;
  removed: number;
  error: string;
};

type NucleiSource = {
  id: number;
  name: string;
  kind: string;
  url: string;
  schedule: string;
  enabled: boolean;
  created_at: string;
  updated_at: string;
  templates?: number;
  last_run?: NucleiSyncRun | null;
};

const SEVERITY_META: Record<string, { label: string; className: string }> = {
  critical: { label: "critical", className: "border-destructive/60 bg-destructive/10 text-destructive" },
  high: { label: "high", className: "border-orange-500/50 bg-orange-500/10 text-orange-600" },
  medium: { label: "medium", className: "border-amber-500/50 bg-amber-500/10 text-amber-600" },
  low: { label: "low", className: "border-sky-500/50 bg-sky-500/10 text-sky-600" },
  info: { label: "info", className: "border-muted-foreground/40 bg-muted/30 text-muted-foreground" },
};

function severityBadge(sev: string) {
  const meta = SEVERITY_META[sev] ?? SEVERITY_META.info;
  return (
    <Badge variant="outline" className={`font-mono text-[11px] ${meta.className}`}>
      {meta.label}
    </Badge>
  );
}

function normalizeTemplate(raw: unknown): NucleiTemplate | null {
  const g = (raw ?? {}) as Partial<NucleiTemplate>;
  if (typeof g.id !== "string" || g.id === "") return null;
  return {
    id: g.id,
    name: typeof g.name === "string" ? g.name : "",
    severity: typeof g.severity === "string" ? g.severity : "info",
    tags: Array.isArray(g.tags) ? g.tags.filter((x): x is string => typeof x === "string") : [],
    cve_ids: Array.isArray(g.cve_ids) ? g.cve_ids.filter((x): x is string => typeof x === "string") : [],
    source_id: typeof g.source_id === "number" ? g.source_id : 0,
    path: typeof g.path === "string" ? g.path : "",
  };
}

function normalizeRun(raw: unknown): NucleiSyncRun | null {
  const g = (raw ?? {}) as Partial<NucleiSyncRun>;
  if (typeof g.id !== "number") return null;
  return {
    id: g.id,
    source_id: typeof g.source_id === "number" ? g.source_id : 0,
    started_at: typeof g.started_at === "string" ? g.started_at : "",
    finished_at: typeof g.finished_at === "string" ? g.finished_at : null,
    added: typeof g.added === "number" ? g.added : 0,
    updated: typeof g.updated === "number" ? g.updated : 0,
    removed: typeof g.removed === "number" ? g.removed : 0,
    error: typeof g.error === "string" ? g.error : "",
  };
}

function normalizeSource(raw: unknown): NucleiSource | null {
  const g = (raw ?? {}) as Partial<NucleiSource>;
  if (typeof g.id !== "number") return null;
  return {
    id: g.id,
    name: typeof g.name === "string" ? g.name : "",
    kind: typeof g.kind === "string" ? g.kind : "custom",
    url: typeof g.url === "string" ? g.url : "",
    schedule: typeof g.schedule === "string" ? g.schedule : "",
    enabled: g.enabled === true,
    created_at: typeof g.created_at === "string" ? g.created_at : "",
    updated_at: typeof g.updated_at === "string" ? g.updated_at : "",
    templates: typeof g.templates === "number" ? g.templates : 0,
    last_run: g.last_run ? normalizeRun(g.last_run) : null,
  };
}

function errMsg(e: unknown): string {
  return e instanceof ApiError ? `HTTP ${e.status}：${e.message}` : (e as Error).message;
}

// LastRunBadge 展示某源最近一次同步的结论（失败徽标或 ±计数）。
function LastRunBadge({ run }: { run: NucleiSyncRun }) {
  if (run.error !== "") {
    return (
      <Badge variant="outline" className="border-destructive/50 bg-destructive/10 text-destructive">
        最近同步失败
      </Badge>
    );
  }
  return (
    <span className="text-muted-foreground text-xs">
      最近 +{run.added} ~{run.updated} -{run.removed}
    </span>
  );
}

export default function NucleiPage() {
  // 检索面
  const [q, setQ] = React.useState("");
  const [severity, setSeverity] = React.useState("");
  const [tag, setTag] = React.useState("");
  const [cve, setCve] = React.useState("");
  const [templates, setTemplates] = React.useState<NucleiTemplate[]>([]);
  const [total, setTotal] = React.useState(0);
  const [searching, setSearching] = React.useState(false);
  const [searchError, setSearchError] = React.useState("");
  const [detail, setDetail] = React.useState<{ tpl: NucleiTemplate; body: string } | null>(null);
  const [detailLoading, setDetailLoading] = React.useState(false);

  // 订阅源管理面
  const [sources, setSources] = React.useState<NucleiSource[]>([]);
  const [sourceLoading, setSourceLoading] = React.useState(true);
  const [sourceError, setSourceError] = React.useState("");
  const [syncing, setSyncing] = React.useState(0); // 正在手动同步的 source id
  const [addOpen, setAddOpen] = React.useState(false);
  const [form, setForm] = React.useState({ name: "", kind: "official", url: "", schedule: "" });
  const [saving, setSaving] = React.useState(false);
  const [deleteTarget, setDeleteTarget] = React.useState<NucleiSource | null>(null);

  // 同步记录面
  const [runs, setRuns] = React.useState<NucleiSyncRun[]>([]);
  const [runsError, setRunsError] = React.useState("");

  // 卸载与四路异步请求序号守卫：迟到响应不得覆盖新快照，也不得在关闭详情后重新弹出弹窗。
  const aliveRef = React.useRef(true);
  const sourcesSeqRef = React.useRef(0);
  const runsSeqRef = React.useRef(0);
  const searchSeqRef = React.useRef(0);
  const detailSeqRef = React.useRef(0);
  React.useEffect(() => {
    aliveRef.current = true;
    return () => {
      aliveRef.current = false;
    };
  }, []);

  type SearchFilters = { q: string; severity: string; tag: string; cve: string };
  const currentFilters = (): SearchFilters => ({
    q: q.trim(),
    severity,
    tag: tag.trim(),
    cve: cve.trim(),
  });
  // 输入防抖：敲检索框不再每键触发订阅源/同步记录/模板三路重拉。
  const [filters, setFilters] = React.useState<SearchFilters>(currentFilters);
  const searchTimerRef = React.useRef<ReturnType<typeof setTimeout> | null>(null);
  React.useEffect(() => {
    const next: SearchFilters = { q: q.trim(), severity, tag: tag.trim(), cve: cve.trim() };
    searchTimerRef.current = setTimeout(() => {
      searchTimerRef.current = null;
      setFilters((prev) =>
        prev.q === next.q && prev.severity === next.severity && prev.tag === next.tag && prev.cve === next.cve
          ? prev
          : next,
      );
    }, 300);
    return () => {
      if (searchTimerRef.current) clearTimeout(searchTimerRef.current);
    };
  }, [q, severity, tag, cve]);

  const loadSources = React.useCallback(async () => {
    const seq = ++sourcesSeqRef.current;
    const fresh = () => aliveRef.current && seq === sourcesSeqRef.current;
    setSourceLoading(true);
    setSourceError("");
    try {
      const r = await http<{ subscriptions: unknown[] }>("/nuclei/subscriptions");
      if (fresh()) setSources(r.subscriptions.map(normalizeSource).filter((x): x is NucleiSource => x !== null));
    } catch (e) {
      if (fresh()) {
        const msg = errMsg(e);
        setSourceError(msg);
        toast.error(`订阅源加载失败：${msg}`);
      }
    } finally {
      if (fresh()) setSourceLoading(false);
    }
  }, []);

  const loadRuns = React.useCallback(async () => {
    const seq = ++runsSeqRef.current;
    const fresh = () => aliveRef.current && seq === runsSeqRef.current;
    setRunsError("");
    try {
      const r = await http<{ runs: unknown[] }>("/nuclei/sync-runs");
      if (fresh()) {
        setRuns(
          r.runs
            .map(normalizeRun)
            .filter((x): x is NucleiSyncRun => x !== null)
            .slice(0, 20),
        );
      }
    } catch (e) {
      if (fresh()) {
        const msg = errMsg(e);
        setRunsError(msg);
        toast.error(`同步记录加载失败：${msg}`);
      }
    }
  }, []);

  const search = React.useCallback(async (f: SearchFilters) => {
    const seq = ++searchSeqRef.current;
    const fresh = () => aliveRef.current && seq === searchSeqRef.current;
    setSearching(true);
    setSearchError("");
    try {
      const params = new URLSearchParams();
      if (f.q !== "") params.set("q", f.q);
      if (f.severity !== "") params.set("severity", f.severity);
      if (f.tag !== "") params.set("tag", f.tag);
      if (f.cve !== "") params.set("cve", f.cve);
      params.set("limit", "50");
      const r = await http<{ templates: unknown[]; total: number }>(`/nuclei/templates?${params.toString()}`);
      if (!fresh()) return;
      setTemplates(r.templates.map(normalizeTemplate).filter((x): x is NucleiTemplate => x !== null));
      setTotal(typeof r.total === "number" ? r.total : 0);
    } catch (e) {
      if (fresh()) {
        const msg = errMsg(e);
        setSearchError(msg);
        toast.error(`模板检索失败：${msg}`);
      }
    } finally {
      if (fresh()) setSearching(false);
    }
  }, []);

  // Enter / 检索按钮立即检索并取消在途防抖，避免 300ms 后再发一次相同请求。
  const triggerSearch = () => {
    if (searchTimerRef.current) {
      clearTimeout(searchTimerRef.current);
      searchTimerRef.current = null;
    }
    void search(currentFilters());
  };

  // 订阅源 / 同步记录仅挂载时拉一次；模板检索随防抖后的筛选条件单独触发。
  React.useEffect(() => {
    void loadSources();
    void loadRuns();
  }, [loadSources, loadRuns]);

  React.useEffect(() => {
    void search(filters); // 首屏给全量前 50 条
  }, [filters, search]);

  const openDetail = async (tpl: NucleiTemplate) => {
    const seq = ++detailSeqRef.current;
    const fresh = () => aliveRef.current && seq === detailSeqRef.current;
    setDetailLoading(true);
    setDetail(null);
    try {
      const r = await http<{ template: unknown; body: string }>(`/nuclei/templates/${encodeURIComponent(tpl.id)}`);
      if (!fresh()) return;
      const t = normalizeTemplate(r.template) ?? tpl;
      setDetail({ tpl: t, body: typeof r.body === "string" ? r.body : "" });
    } catch (e) {
      if (fresh()) toast.error(`模板详情加载失败：${errMsg(e)}`);
    } finally {
      if (fresh()) setDetailLoading(false);
    }
  };

  // 加载中也可关闭弹窗；作废旧详情请求，避免迟到响应把弹窗重新打开或串入别的模板数据。
  const closeDetail = () => {
    detailSeqRef.current += 1;
    setDetail(null);
    setDetailLoading(false);
  };

  const saveSource = async () => {
    if (form.name.trim() === "" || form.url.trim() === "") {
      toast.error("name 与 url 必填");
      return;
    }
    setSaving(true);
    try {
      await http("/nuclei/subscriptions", {
        method: "POST",
        body: JSON.stringify({
          name: form.name.trim(),
          kind: form.kind,
          url: form.url.trim(),
          schedule: form.schedule.trim(),
          enabled: true,
        }),
      });
      toast.success("订阅源已保存");
      setAddOpen(false);
      setForm({ name: "", kind: "official", url: "", schedule: "" });
      await Promise.all([loadSources(), loadRuns()]);
    } catch (e) {
      toast.error(`保存失败：${errMsg(e)}`);
    } finally {
      setSaving(false);
    }
  };

  const toggleSource = async (s: NucleiSource) => {
    try {
      await http(`/nuclei/subscriptions/${s.id}`, {
        method: "PATCH",
        body: JSON.stringify({ enabled: !s.enabled }),
      });
      await Promise.all([loadSources(), loadRuns()]);
    } catch (e) {
      toast.error(`启停失败：${errMsg(e)}`);
    }
  };

  const syncSource = async (s: NucleiSource) => {
    setSyncing(s.id);
    try {
      const r = await http<{ ok: boolean; run?: unknown }>(`/nuclei/subscriptions/${s.id}/sync`, {
        method: "POST",
      });
      const run = r.run ? normalizeRun(r.run) : null;
      if (run !== null && run.error !== "") {
        toast.error(`同步失败：${run.error}`);
      } else if (run !== null) {
        toast.success(`同步完成：+${run.added} ~${run.updated} -${run.removed}`);
      } else {
        toast.success("同步已触发");
      }
      await Promise.all([loadSources(), loadRuns()]);
    } catch (e) {
      toast.error(`同步失败：${errMsg(e)}`);
    } finally {
      setSyncing(0);
    }
  };

  const deleteSource = async () => {
    if (deleteTarget === null) return;
    try {
      await http(`/nuclei/subscriptions/${deleteTarget.id}`, { method: "DELETE" });
      toast.success(`订阅源「${deleteTarget.name}」已删除（模板随源清除，同步历史保留）`);
      setDeleteTarget(null);
      await Promise.all([loadSources(), loadRuns()]);
    } catch (e) {
      toast.error(`删除失败：${errMsg(e)}`);
    }
  };

  return (
    <div className="space-y-6 p-4 md:p-6">
      <header>
        <h1 className="font-semibold text-xl">Nuclei POC 库</h1>
        <p className="text-muted-foreground text-sm">
          模板只读引用——检索与摘录不落审批；模板执行仍走现有渗透工具与审批分层；模板本身不可被 agent 改写。
        </p>
      </header>

      {/* 订阅源管理（operator 配置面） */}
      <Card>
        <CardContent className="pt-4">
          <div className="mb-3 flex items-center justify-between">
            <h2 className="font-semibold text-base">订阅源</h2>
            <Button size="sm" variant="outline" onClick={() => setAddOpen(true)}>
              <PlusIcon className="mr-1 size-4" />
              添加订阅源
            </Button>
          </div>
          {sourceError && (
            <div
              role="alert"
              className="mb-3 flex flex-wrap items-center gap-2 rounded-md border border-destructive/40 bg-destructive/10 px-3 py-2 text-destructive text-sm"
            >
              <span>订阅源读取失败，状态未知：{sourceError}（保留上次快照）</span>
              <Button
                size="sm"
                variant="outline"
                className="h-7 text-xs"
                disabled={sourceLoading}
                onClick={() => void loadSources()}
              >
                {sourceLoading ? "重试中…" : "重试"}
              </Button>
            </div>
          )}
          {sourceLoading && (
            <div className="flex items-center gap-2 py-6 text-muted-foreground text-sm">
              <Loader2Icon className="size-4 animate-spin" /> 加载中…
            </div>
          )}
          {!sourceLoading && !sourceError && sources.length === 0 && (
            <p className="py-6 text-muted-foreground text-sm">
              还没有订阅源。添加官方源（https://github.com/projectdiscovery/nuclei-templates）或本地镜像目录后同步。
            </p>
          )}
          {!sourceLoading && sources.length > 0 && (
            <div className="space-y-2">
              {sources.map((s) => (
                <div
                  key={s.id}
                  className="flex flex-wrap items-center gap-x-4 gap-y-1 rounded-md border px-3 py-2 text-sm"
                >
                  <span className="font-medium">{s.name}</span>
                  <Badge variant="outline" className="text-[11px]">
                    {s.kind}
                  </Badge>
                  {s.enabled ? (
                    <Badge variant="outline" className="border-emerald-500/50 bg-emerald-500/10 text-emerald-600">
                      启用
                    </Badge>
                  ) : (
                    <Badge variant="outline" className="border-muted-foreground/40 bg-muted/30 text-muted-foreground">
                      停用
                    </Badge>
                  )}
                  <span className="text-muted-foreground">{s.templates ?? 0} 条模板</span>
                  <span className="font-mono text-muted-foreground text-xs">
                    {s.schedule === "" ? "仅手动" : `cron ${s.schedule}`}
                  </span>
                  {s.last_run !== null && s.last_run !== undefined ? <LastRunBadge run={s.last_run} /> : null}
                  <div className="ml-auto flex items-center gap-1">
                    <Button size="sm" variant="ghost" onClick={() => void toggleSource(s)}>
                      {s.enabled ? "停用" : "启用"}
                    </Button>
                    <Button size="sm" variant="outline" disabled={syncing !== 0} onClick={() => void syncSource(s)}>
                      {syncing === s.id ? (
                        <Loader2Icon className="mr-1 size-3 animate-spin" />
                      ) : (
                        <PlayIcon className="mr-1 size-3" />
                      )}
                      同步
                    </Button>
                    <Button size="sm" variant="ghost" className="text-destructive" onClick={() => setDeleteTarget(s)}>
                      <Trash2Icon className="size-3" />
                    </Button>
                  </div>
                </div>
              ))}
            </div>
          )}
        </CardContent>
      </Card>

      {/* 模板检索（只读，不走审批） */}
      <Card>
        <CardContent className="pt-4">
          <h2 className="mb-3 font-semibold text-base">
            {searchError ? "模板检索（读取失败，状态未知）" : `模板检索（共 ${total} 条）`}
          </h2>
          <div className="mb-3 flex flex-wrap items-center gap-2">
            <Input
              value={q}
              onChange={(e) => setQ(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === "Enter") triggerSearch();
              }}
              placeholder="关键词（模板 id 或名称，全文检索）"
              className="w-64"
            />
            <select
              value={severity}
              onChange={(e) => setSeverity(e.target.value)}
              className="h-9 rounded-md border bg-background px-2 text-sm"
              aria-label="严重度过滤"
            >
              <option value="">全部严重度</option>
              <option value="critical">critical</option>
              <option value="high">high</option>
              <option value="medium">medium</option>
              <option value="low">low</option>
              <option value="info">info</option>
            </select>
            <Input
              value={tag}
              onChange={(e) => setTag(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === "Enter") triggerSearch();
              }}
              placeholder="标签（精确）"
              className="w-36"
            />
            <Input
              value={cve}
              onChange={(e) => setCve(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === "Enter") triggerSearch();
              }}
              placeholder="CVE 前缀（如 CVE-2024）"
              className="w-44 font-mono"
            />
            <Button size="sm" disabled={searching} onClick={triggerSearch}>
              {searching ? (
                <Loader2Icon className="mr-1 size-4 animate-spin" />
              ) : (
                <SearchIcon className="mr-1 size-4" />
              )}
              检索
            </Button>
          </div>
          {searchError && (
            <div
              role="alert"
              className="mb-3 flex flex-wrap items-center gap-2 rounded-md border border-destructive/40 bg-destructive/10 px-3 py-2 text-destructive text-sm"
            >
              <span>模板读取失败，状态未知：{searchError}（保留上次快照）</span>
              <Button size="sm" variant="outline" className="h-7 text-xs" disabled={searching} onClick={triggerSearch}>
                {searching ? "重试中…" : "重试"}
              </Button>
            </div>
          )}
          {!searchError && templates.length === 0 ? (
            <p className="py-4 text-muted-foreground text-sm">没有命中的模板——换个关键词，或先同步订阅源。</p>
          ) : templates.length > 0 ? (
            <div className="max-h-[420px] overflow-y-auto rounded-md border">
              {templates.map((t) => (
                <button
                  key={t.id}
                  type="button"
                  onClick={() => void openDetail(t)}
                  className="flex w-full flex-wrap items-center gap-x-3 gap-y-1 px-3 py-2 text-left text-sm hover:bg-muted/40"
                >
                  {severityBadge(t.severity)}
                  <span className="font-mono text-xs">{t.id}</span>
                  {t.name !== "" && <span className="text-muted-foreground">{t.name}</span>}
                  {t.cve_ids.length > 0 && (
                    <span className="font-mono text-orange-600 text-xs">{t.cve_ids.join(", ")}</span>
                  )}
                  {t.tags.length > 0 && (
                    <span className="ml-auto truncate font-mono text-[11px] text-muted-foreground">
                      {t.tags.slice(0, 6).join(", ")}
                    </span>
                  )}
                </button>
              ))}
            </div>
          ) : null}
        </CardContent>
      </Card>

      {/* 同步记录（成功失败都留、都展示） */}
      <Card>
        <CardContent className="pt-4">
          <h2 className="mb-3 flex items-center gap-2 font-semibold text-base">
            同步记录
            <Button size="sm" variant="ghost" onClick={() => void loadRuns()}>
              <RefreshCwIcon className="size-3" />
            </Button>
          </h2>
          {runsError && (
            <div
              role="alert"
              className="mb-3 flex flex-wrap items-center gap-2 rounded-md border border-destructive/40 bg-destructive/10 px-3 py-2 text-destructive text-sm"
            >
              <span>同步记录读取失败，状态未知：{runsError}（保留上次快照）</span>
              <Button size="sm" variant="outline" className="h-7 text-xs" onClick={() => void loadRuns()}>
                重试
              </Button>
            </div>
          )}
          {!runsError && runs.length === 0 ? (
            <p className="py-4 text-muted-foreground text-sm">还没有同步记录。</p>
          ) : runs.length > 0 ? (
            <div className="space-y-1">
              {runs.map((r) => (
                <div
                  key={r.id}
                  className="flex flex-wrap items-center gap-x-3 gap-y-1 rounded border px-3 py-1.5 font-mono text-xs"
                >
                  <span className="text-muted-foreground">#{r.id}</span>
                  <span>源 {r.source_id}</span>
                  <span className="text-muted-foreground">{new Date(r.started_at).toLocaleString()}</span>
                  {r.error !== "" ? (
                    <span className="text-destructive" title={r.error}>
                      失败：{r.error.length > 80 ? `${r.error.slice(0, 80)}…` : r.error}
                    </span>
                  ) : (
                    <span className="text-emerald-600">
                      +{r.added} ~{r.updated} -{r.removed}
                    </span>
                  )}
                </div>
              ))}
            </div>
          ) : null}
        </CardContent>
      </Card>

      {/* 添加订阅源 */}
      <Dialog open={addOpen} onOpenChange={setAddOpen}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>添加订阅源</DialogTitle>
            <DialogDescription>
              URL 只允许 https:// 或本地已存在的绝对路径目录（测试夹具/内网镜像）。schedule 为 5 字段 cron 表达式，留空
              = 仅手动同步。凭据不进 URL。
            </DialogDescription>
          </DialogHeader>
          <div className="space-y-3">
            <div className="space-y-1">
              <label className="font-medium text-sm" htmlFor="nuclei-src-name">
                名称
              </label>
              <Input
                id="nuclei-src-name"
                value={form.name}
                onChange={(e) => setForm({ ...form, name: e.target.value })}
                placeholder="官方模板库"
              />
            </div>
            <div className="space-y-1">
              <label className="font-medium text-sm" htmlFor="nuclei-src-kind">
                类型
              </label>
              <select
                id="nuclei-src-kind"
                value={form.kind}
                onChange={(e) => setForm({ ...form, kind: e.target.value })}
                className="h-9 w-full rounded-md border bg-background px-2 text-sm"
              >
                <option value="official">official（官方）</option>
                <option value="custom">custom（自建/镜像）</option>
              </select>
            </div>
            <div className="space-y-1">
              <label className="font-medium text-sm" htmlFor="nuclei-src-url">
                URL
              </label>
              <Input
                id="nuclei-src-url"
                value={form.url}
                onChange={(e) => setForm({ ...form, url: e.target.value })}
                placeholder="https://github.com/projectdiscovery/nuclei-templates"
                className="font-mono text-xs"
              />
            </div>
            <div className="space-y-1">
              <label className="font-medium text-sm" htmlFor="nuclei-src-cron">
                同步计划（cron，可空）
              </label>
              <Input
                id="nuclei-src-cron"
                value={form.schedule}
                onChange={(e) => setForm({ ...form, schedule: e.target.value })}
                placeholder="0 4 * * *（每天 04:00，留空 = 仅手动）"
                className="font-mono"
              />
            </div>
          </div>
          <DialogFooter>
            <Button variant="outline" onClick={() => setAddOpen(false)}>
              取消
            </Button>
            <Button disabled={saving} onClick={() => void saveSource()}>
              {saving ? <Loader2Icon className="mr-1 size-4 animate-spin" /> : null}
              保存
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* 删除确认 */}
      <Dialog open={deleteTarget !== null} onOpenChange={(v) => !v && setDeleteTarget(null)}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>删除订阅源「{deleteTarget?.name}」？</DialogTitle>
            <DialogDescription>该源的模板将一并清除；同步历史保留。本地 git 源的克隆目录不受影响。</DialogDescription>
          </DialogHeader>
          <DialogFooter>
            <Button variant="outline" onClick={() => setDeleteTarget(null)}>
              取消
            </Button>
            <Button variant="destructive" onClick={() => void deleteSource()}>
              删除
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* 模板详情（元数据 + 正文摘要；完整正文只读留在仓库） */}
      <Dialog open={detail !== null || detailLoading} onOpenChange={(v) => !v && closeDetail()}>
        <DialogContent className="max-w-2xl">
          <DialogHeader>
            <DialogTitle className="flex items-center gap-2 font-mono text-sm">
              {detail !== null && severityBadge(detail.tpl.severity)}
              {detailLoading ? "加载中…" : (detail?.tpl.id ?? "")}
            </DialogTitle>
            {detail !== null && detail.tpl.name !== "" && <DialogDescription>{detail.tpl.name}</DialogDescription>}
          </DialogHeader>
          {detail !== null && (
            <div className="space-y-3">
              <div className="flex flex-wrap gap-x-6 gap-y-1 text-sm">
                <span>
                  CVE：<span className="font-mono">{detail.tpl.cve_ids.join(", ") || "—"}</span>
                </span>
                <span>
                  标签：<span className="font-mono">{detail.tpl.tags.join(", ") || "—"}</span>
                </span>
                <span>
                  仓库路径：<span className="font-mono">{detail.tpl.path || "—"}</span>
                </span>
              </div>
              <pre className="max-h-80 overflow-auto whitespace-pre-wrap rounded-md border bg-muted/30 p-3 font-mono text-xs">
                {detail.body === "" ? "（正文不可读或源目录不可达——仅元数据）" : detail.body}
              </pre>
              <p className="text-muted-foreground text-xs">
                正文为摘要截断，完整正文只读保留在订阅源仓库内；执行模板请走现有渗透工具与审批分层。
              </p>
            </div>
          )}
        </DialogContent>
      </Dialog>
    </div>
  );
}
