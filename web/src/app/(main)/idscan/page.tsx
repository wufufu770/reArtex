"use client";

// K-05（0.15.231）离线身份扫描页：指纹库（增改删——来源必填，来源不明不入库）
// + 一键离线扫描（只比对资产库与指纹库、读流量录制覆盖率，不发包不出网）
// + 候选清单（无流量覆盖优先）与人工复核（确认/误报——复核不自动产生 finding，
// 转 finding 仍走 agent 的 report_finding 审批）。

import * as React from "react";

import { Loader2Icon, PencilIcon, PlayIcon, PlusIcon, Trash2Icon } from "lucide-react";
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

// 字段名对齐服务端 db.IDScanSignature / db.IDScanCandidate 的 JSON 标签。
type Signature = {
  id: number;
  product: string;
  field: string;
  pattern: string;
  confidence: string;
  source: string;
};

type AssetInfo = {
  id: number;
  type: string;
  domain: string;
  ip: string;
  url: string;
  page_title: string;
};

type Candidate = {
  id: number;
  asset_id: number;
  product: string;
  confidence: string;
  has_traffic: boolean;
  status: string;
  matched_on?: string;
  signature_id?: number;
  created_at: string;
  updated_at: string;
  reviewed_at?: string;
  asset?: AssetInfo | null;
};

type Counts = { pending: number; confirmed: number; false_positive: number; no_traffic: number };

type Summary = {
  assets_scanned: number;
  signatures: number;
  candidates: number;
  with_traffic: number;
  no_traffic: number;
  traffic_store: boolean;
  covered_hosts: number;
  hint?: string;
};

const FIELD_OPTIONS: { value: string; label: string }[] = [
  { value: "page_title", label: "页面标题（子串）" },
  { value: "favicon_mmh3", label: "favicon 哈希（等值）" },
  { value: "build_path", label: "构建路径（URL 子串）" },
  { value: "technologies", label: "技术栈（任一元素等值）" },
];

const FIELD_LABELS: Record<string, string> = Object.fromEntries(FIELD_OPTIONS.map((o) => [o.value, o.label]));

const CONFIDENCE_OPTIONS: { value: string; label: string }[] = [
  { value: "high", label: "高" },
  { value: "medium", label: "中" },
  { value: "low", label: "低" },
];

const STATUS_LABELS: Record<string, string> = {
  pending: "待复核",
  confirmed: "已确认",
  false_positive: "误报",
};

const EMPTY_FORM = { id: 0, product: "", field: "page_title", pattern: "", confidence: "medium", source: "" };

function errMsg(e: unknown): string {
  return e instanceof ApiError ? `HTTP ${e.status}：${e.message}` : (e as Error).message;
}

// 来源串形如「https://…（备注）」：只把开头的 http(s) URL 拿出来做链接（其余原样展示）。
function sourceURL(source: string): string | null {
  const m = /^(https?:\/\/[^\s（(]+)/.exec(source.trim());
  return m === null ? null : m[1];
}

function fmtTime(iso: string | undefined): string {
  if (!iso) return "";
  const d = new Date(iso);
  return Number.isNaN(d.getTime()) ? iso : d.toLocaleString("zh-CN", { hour12: false });
}

function ConfidenceBadge({ confidence }: { confidence: string }) {
  const label = CONFIDENCE_OPTIONS.find((o) => o.value === confidence)?.label ?? confidence;
  return (
    <Badge variant="outline" className="text-[11px]">
      置信度 {label}
    </Badge>
  );
}

function StatusBadge({ status }: { status: string }) {
  if (status === "confirmed") {
    return (
      <Badge variant="outline" className="border-emerald-500/50 bg-emerald-500/10 text-emerald-600">
        {STATUS_LABELS.confirmed}
      </Badge>
    );
  }
  if (status === "false_positive") {
    return (
      <Badge variant="outline" className="border-muted-foreground/40 bg-muted/30 text-muted-foreground">
        {STATUS_LABELS.false_positive}
      </Badge>
    );
  }
  return (
    <Badge variant="outline" className="border-amber-500/50 bg-amber-500/10 text-amber-600">
      {STATUS_LABELS.pending}
    </Badge>
  );
}

function TrafficBadge({ has }: { has: boolean }) {
  return has ? (
    <Badge variant="outline" className="border-sky-500/50 bg-sky-500/10 text-sky-600">
      有流量录制
    </Badge>
  ) : (
    <Badge variant="outline" className="border-destructive/40 bg-destructive/10 text-destructive">
      无流量覆盖
    </Badge>
  );
}

function assetLabel(c: Candidate): string {
  const a = c.asset;
  if (!a) return `资产 #${c.asset_id}（已不存在）`;
  return a.domain || a.ip || a.url || `资产 #${a.id}`;
}

export default function IDScanPage() {
  const [signatures, setSignatures] = React.useState<Signature[]>([]);
  const [candidates, setCandidates] = React.useState<Candidate[]>([]);
  const [counts, setCounts] = React.useState<Counts>({ pending: 0, confirmed: 0, false_positive: 0, no_traffic: 0 });
  const [summary, setSummary] = React.useState<Summary | null>(null);
  const [loading, setLoading] = React.useState(true);
  const [scanning, setScanning] = React.useState(false);
  const [reviewing, setReviewing] = React.useState(0);
  const [statusFilter, setStatusFilter] = React.useState("");
  const [onlyNoTraffic, setOnlyNoTraffic] = React.useState(false);
  const [sigOpen, setSigOpen] = React.useState(false);
  const [form, setForm] = React.useState(EMPTY_FORM);
  const [saving, setSaving] = React.useState(false);
  const [deleteTarget, setDeleteTarget] = React.useState<Signature | null>(null);

  const loadSignatures = React.useCallback(async () => {
    try {
      const r = await http<{ signatures: Signature[] }>("/idscan/signatures");
      setSignatures(Array.isArray(r.signatures) ? r.signatures : []);
    } catch (e) {
      toast.error(`指纹库加载失败：${errMsg(e)}`);
    }
  }, []);

  // 请求序号 + 筛选/扫描代次归属守卫（P2-7）：归属在渲染期同步当前筛选与扫描代次
  // （业务图/Worklink 同口径），不由 loadCandidates 写入；切筛选或扫描后，迟到响应
  // 不得用旧筛选的候选与 counts 覆盖新视图，复核在途切筛选也不劫持归属。
  const candidateSeqRef = React.useRef(0);
  const [scanEpoch, setScanEpoch] = React.useState(0);
  const candidateOwnerRef = React.useRef({ statusFilter, onlyNoTraffic, epoch: scanEpoch });
  candidateOwnerRef.current = { statusFilter, onlyNoTraffic, epoch: scanEpoch };

  const loadCandidates = React.useCallback(async () => {
    const owner = candidateOwnerRef.current;
    if (statusFilter !== owner.statusFilter || onlyNoTraffic !== owner.onlyNoTraffic || scanEpoch !== owner.epoch) {
      return; // 旧筛选/旧代次闭包：不改写归属，也不作废当前视图的请求
    }
    const seq = ++candidateSeqRef.current;
    const fresh = () =>
      seq === candidateSeqRef.current &&
      statusFilter === candidateOwnerRef.current.statusFilter &&
      onlyNoTraffic === candidateOwnerRef.current.onlyNoTraffic &&
      scanEpoch === candidateOwnerRef.current.epoch;
    const q = new URLSearchParams({ limit: "500" });
    if (statusFilter !== "") q.set("status", statusFilter);
    if (onlyNoTraffic) q.set("no_traffic", "1");
    try {
      const r = await http<{ candidates: Candidate[]; counts: Counts }>(`/idscan/candidates?${q.toString()}`);
      if (!fresh()) return;
      setCandidates(Array.isArray(r.candidates) ? r.candidates : []);
      setCounts(r.counts ?? { pending: 0, confirmed: 0, false_positive: 0, no_traffic: 0 });
    } catch (e) {
      if (!fresh()) return;
      toast.error(`候选加载失败：${errMsg(e)}`);
    }
  }, [statusFilter, onlyNoTraffic, scanEpoch]);
  // 复核后始终按当前筛选/代次刷新，不调用触发复核时捕获的旧闭包。
  const loadCandidatesRef = React.useRef(loadCandidates);
  loadCandidatesRef.current = loadCandidates;

  // 候选随筛选变化重拉；指纹库只在首屏拉一次（扫描不改指纹）。
  React.useEffect(() => {
    void loadCandidates();
  }, [loadCandidates]);

  React.useEffect(() => {
    void (async () => {
      await loadSignatures();
      setLoading(false);
    })();
  }, [loadSignatures]);

  const scan = async () => {
    setScanning(true);
    try {
      const r = await http<Summary>("/idscan/scan", { method: "POST" });
      setSummary(r);
      toast.success(`扫描完成：${r.candidates} 个候选（无流量覆盖 ${r.no_traffic} 个）`);
      setScanEpoch((e) => e + 1); // 渲染期同步新代次并触发按当前筛选重拉
    } catch (e) {
      toast.error(`扫描失败：${errMsg(e)}`);
    } finally {
      setScanning(false);
    }
  };

  const review = async (c: Candidate, status: "confirmed" | "false_positive") => {
    setReviewing(c.id);
    try {
      await http(`/idscan/candidates/${c.id}/review`, { method: "POST", body: JSON.stringify({ status }) });
      toast.success(
        status === "confirmed" ? `已确认「${c.product}」（未产生 finding）` : `已标记「${c.product}」为误报`,
      );
      await loadCandidatesRef.current();
    } catch (e) {
      toast.error(`复核失败：${errMsg(e)}`);
      await loadCandidatesRef.current(); // 多半是被别人先复核了：刷新到最新状态
    } finally {
      setReviewing(0);
    }
  };

  const openNew = () => {
    setForm(EMPTY_FORM);
    setSigOpen(true);
  };

  const openEdit = (s: Signature) => {
    setForm({
      id: s.id,
      product: s.product,
      field: s.field,
      pattern: s.pattern,
      confidence: s.confidence,
      source: s.source,
    });
    setSigOpen(true);
  };

  const saveSignature = async () => {
    const f = { ...form, product: form.product.trim(), pattern: form.pattern.trim(), source: form.source.trim() };
    if (f.product === "") {
      toast.error("产品名必填");
      return;
    }
    if (f.pattern === "") {
      toast.error("匹配值必填");
      return;
    }
    if (f.source === "") {
      toast.error("来源必填——来源不明的指纹不入库");
      return;
    }
    setSaving(true);
    try {
      await http("/idscan/signatures", { method: "POST", body: JSON.stringify(f) });
      toast.success(f.id > 0 ? "指纹已更新" : "指纹已入库");
      setSigOpen(false);
      await loadSignatures();
    } catch (e) {
      toast.error(`保存失败：${errMsg(e)}`);
    } finally {
      setSaving(false);
    }
  };

  const deleteSignature = async () => {
    if (deleteTarget === null) return;
    try {
      await http(`/idscan/signatures/${deleteTarget.id}`, { method: "DELETE" });
      toast.success(`指纹「${deleteTarget.product}」已删除`);
      setDeleteTarget(null);
      await loadSignatures();
    } catch (e) {
      toast.error(`删除失败：${errMsg(e)}`);
    }
  };

  const pending = counts.pending;

  return (
    /* 视口绑定（0.17.88）：页面不再被长列表拉长，两列表卡各占剩余高度内滚；
       外层 wrapper 已有 padding，页面级 p-* 系重复双内缩，随本收口一并去掉。 */
    <div className="flex h-[calc(100vh-6rem)] min-h-0 flex-col gap-6">
      <header>
        <h1 className="font-semibold text-xl">离线身份扫描</h1>
        <p className="text-muted-foreground text-sm">
          用指纹（构建路径 / 控制台标题 / favicon 哈希 / 技术栈）比对资产库里已有的资产，结合流量录制的覆盖率，
          找出没有流量覆盖的控制台 / 管理后台。扫描全程离线：只读资产库、指纹库与流量录制索引，不向任何目标发包。
        </p>
      </header>

      {loading && (
        <div className="flex items-center gap-2 py-6 text-muted-foreground text-sm">
          <Loader2Icon className="size-4 animate-spin" /> 加载中…
        </div>
      )}

      {!loading && (
        <>
          <Card>
            <CardContent className="space-y-3 pt-4">
              <div className="flex flex-wrap items-center gap-3">
                <Button disabled={scanning} onClick={() => void scan()}>
                  {scanning ? (
                    <Loader2Icon className="mr-1 size-4 animate-spin" />
                  ) : (
                    <PlayIcon className="mr-1 size-4" />
                  )}
                  开始扫描（离线）
                </Button>
                <span className="text-muted-foreground text-sm">
                  指纹 {signatures.length} 条 · 待复核 {pending} · 已确认 {counts.confirmed} · 误报{" "}
                  {counts.false_positive} · 无流量覆盖待复核 {counts.no_traffic}
                </span>
              </div>
              {summary !== null && (
                <div className="rounded-md border bg-muted/20 px-3 py-2 text-sm">
                  上次扫描：比对 {summary.assets_scanned} 个资产 × {summary.signatures} 条指纹，命中{" "}
                  {summary.candidates} 个候选（有流量录制 {summary.with_traffic} / 无流量覆盖 {summary.no_traffic}
                  ）；录制库里 {summary.covered_hosts} 个 host 有记录。
                  {summary.hint && <div className="mt-1 text-amber-600 text-xs">{summary.hint}</div>}
                </div>
              )}
              <p className="text-muted-foreground text-xs">
                「确认」只记录人工复核结论，<span className="font-medium">不自动产生 finding</span>
                ；要转成 finding，仍由 agent 经 report_finding 审批。重扫会保留已复核的结论。
              </p>
            </CardContent>
          </Card>

          <Card className="flex min-h-0 flex-1 flex-col overflow-hidden">
            <CardContent className="flex min-h-0 flex-1 flex-col pt-4">
              <div className="mb-3 flex flex-wrap items-center gap-3">
                <h2 className="font-semibold text-base">候选（{candidates.length}）</h2>
                <select
                  aria-label="候选状态"
                  value={statusFilter}
                  onChange={(e) => setStatusFilter(e.target.value)}
                  className="h-9 rounded-md border bg-background px-2 text-sm"
                >
                  <option value="">全部状态</option>
                  <option value="pending">待复核</option>
                  <option value="confirmed">已确认</option>
                  <option value="false_positive">误报</option>
                </select>
                <label className="flex items-center gap-1.5 text-sm">
                  <input
                    type="checkbox"
                    checked={onlyNoTraffic}
                    onChange={(e) => setOnlyNoTraffic(e.target.checked)}
                    className="size-4"
                  />
                  只看无流量覆盖
                </label>
              </div>
              {candidates.length === 0 && (
                <p className="py-4 text-muted-foreground text-sm">
                  当前筛选下没有候选——点「开始扫描」用现有指纹比对资产库。
                </p>
              )}
              {/* 列表区视口内滚动（0.17.88） */}
              <div className="min-h-0 flex-1 space-y-2 overflow-y-auto pr-1">
                {candidates.map((c) => (
                  <div key={c.id} className="rounded-md border px-3 py-2 text-sm">
                    <div className="flex flex-wrap items-center gap-x-3 gap-y-1">
                      <span className="font-medium">{c.product}</span>
                      <ConfidenceBadge confidence={c.confidence} />
                      <TrafficBadge has={c.has_traffic} />
                      <StatusBadge status={c.status} />
                      <span className="text-muted-foreground text-xs">资产：{assetLabel(c)}</span>
                      <div className="ml-auto flex items-center gap-1">
                        {c.status === "pending" && (
                          <>
                            <Button
                              size="sm"
                              variant="outline"
                              disabled={reviewing !== 0}
                              onClick={() => void review(c, "confirmed")}
                            >
                              {reviewing === c.id && <Loader2Icon className="mr-1 size-3 animate-spin" />}
                              确认
                            </Button>
                            <Button
                              size="sm"
                              variant="ghost"
                              disabled={reviewing !== 0}
                              onClick={() => void review(c, "false_positive")}
                            >
                              误报
                            </Button>
                          </>
                        )}
                      </div>
                    </div>
                    <div className="mt-1 flex flex-wrap gap-x-4 gap-y-0.5 text-muted-foreground text-xs">
                      {c.matched_on && <span className="font-mono">命中依据：{c.matched_on}</span>}
                      {c.asset?.url && <span className="font-mono">{c.asset.url}</span>}
                      {c.asset?.page_title && <span className="max-w-md truncate">标题：{c.asset.page_title}</span>}
                      <span>首次命中 {fmtTime(c.created_at)}</span>
                      {c.reviewed_at && <span>复核于 {fmtTime(c.reviewed_at)}</span>}
                    </div>
                  </div>
                ))}
              </div>
            </CardContent>
          </Card>

          <Card className="flex min-h-0 flex-1 flex-col overflow-hidden">
            <CardContent className="flex min-h-0 flex-1 flex-col pt-4">
              <div className="mb-3 flex items-center justify-between">
                <h2 className="font-semibold text-base">指纹库（{signatures.length}）</h2>
                <Button size="sm" variant="outline" onClick={openNew}>
                  <PlusIcon className="mr-1 size-4" />
                  新增指纹
                </Button>
              </div>
              {/* 列表区视口内滚动（0.17.88） */}
              <div className="min-h-0 flex-1 space-y-2 overflow-y-auto pr-1">
                {signatures.map((s) => {
                  const url = sourceURL(s.source);
                  return (
                    <div key={s.id} className="rounded-md border px-3 py-2 text-sm">
                      <div className="flex flex-wrap items-center gap-x-3 gap-y-1">
                        <span className="font-medium">{s.product}</span>
                        <Badge variant="outline" className="text-[11px]">
                          {FIELD_LABELS[s.field] ?? s.field}
                        </Badge>
                        <span className="font-mono text-xs">{s.pattern}</span>
                        <ConfidenceBadge confidence={s.confidence} />
                        <div className="ml-auto flex items-center gap-1">
                          <Button size="sm" variant="ghost" onClick={() => openEdit(s)}>
                            <PencilIcon className="mr-1 size-3" />
                            编辑
                          </Button>
                          <Button
                            size="sm"
                            variant="ghost"
                            className="text-destructive"
                            onClick={() => setDeleteTarget(s)}
                          >
                            <Trash2Icon className="size-3" />
                          </Button>
                        </div>
                      </div>
                      <div className="mt-1 text-muted-foreground text-xs">
                        来源：
                        {url !== null ? (
                          <a href={url} target="_blank" rel="noreferrer" className="underline">
                            {s.source}
                          </a>
                        ) : (
                          s.source
                        )}
                      </div>
                    </div>
                  );
                })}
              </div>
            </CardContent>
          </Card>
        </>
      )}

      <Dialog open={sigOpen} onOpenChange={setSigOpen}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>{form.id > 0 ? "编辑指纹" : "新增指纹"}</DialogTitle>
            <DialogDescription>
              指纹条目必须带来源（官方文档 / 源码出处等可核实链接）——来源不明的条目不入库。匹配一律不区分大小写。
            </DialogDescription>
          </DialogHeader>
          <div className="space-y-3">
            <div className="space-y-1">
              <label className="font-medium text-sm" htmlFor="idscan-sig-product">
                产品名
              </label>
              <Input
                id="idscan-sig-product"
                value={form.product}
                onChange={(e) => setForm({ ...form, product: e.target.value })}
                placeholder="Kubernetes Dashboard"
              />
            </div>
            <div className="space-y-1">
              <label className="font-medium text-sm" htmlFor="idscan-sig-field">
                匹配字段
              </label>
              <select
                id="idscan-sig-field"
                value={form.field}
                onChange={(e) => setForm({ ...form, field: e.target.value })}
                className="h-9 w-full rounded-md border bg-background px-2 text-sm"
              >
                {FIELD_OPTIONS.map((o) => (
                  <option key={o.value} value={o.value}>
                    {o.label}
                  </option>
                ))}
              </select>
            </div>
            <div className="space-y-1">
              <label className="font-medium text-sm" htmlFor="idscan-sig-pattern">
                匹配值
              </label>
              <Input
                id="idscan-sig-pattern"
                value={form.pattern}
                onChange={(e) => setForm({ ...form, pattern: e.target.value })}
                placeholder="Kubernetes Dashboard"
                className="font-mono text-xs"
              />
            </div>
            <div className="space-y-1">
              <label className="font-medium text-sm" htmlFor="idscan-sig-confidence">
                置信度
              </label>
              <select
                id="idscan-sig-confidence"
                value={form.confidence}
                onChange={(e) => setForm({ ...form, confidence: e.target.value })}
                className="h-9 w-full rounded-md border bg-background px-2 text-sm"
              >
                {CONFIDENCE_OPTIONS.map((o) => (
                  <option key={o.value} value={o.value}>
                    {o.label}
                  </option>
                ))}
              </select>
            </div>
            <div className="space-y-1">
              <label className="font-medium text-sm" htmlFor="idscan-sig-source">
                来源（必填）
              </label>
              <Input
                id="idscan-sig-source"
                value={form.source}
                onChange={(e) => setForm({ ...form, source: e.target.value })}
                placeholder="https://github.com/…（官方文档 / 源码出处）"
                className="font-mono text-xs"
              />
            </div>
          </div>
          <DialogFooter>
            <Button variant="outline" onClick={() => setSigOpen(false)}>
              取消
            </Button>
            <Button disabled={saving} onClick={() => void saveSignature()}>
              {saving && <Loader2Icon className="mr-1 size-4 animate-spin" />}
              保存
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <Dialog open={deleteTarget !== null} onOpenChange={(v) => !v && setDeleteTarget(null)}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>删除指纹「{deleteTarget?.product}」？</DialogTitle>
            <DialogDescription>
              只删指纹条目；它产生的未复核候选会在下一次扫描时因不再命中被清理，已复核的候选保留。
            </DialogDescription>
          </DialogHeader>
          <DialogFooter>
            <Button variant="outline" onClick={() => setDeleteTarget(null)}>
              取消
            </Button>
            <Button variant="destructive" onClick={() => void deleteSignature()}>
              删除
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </div>
  );
}
