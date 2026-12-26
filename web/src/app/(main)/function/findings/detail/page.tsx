"use client";

import * as React from "react";

import Link from "next/link";
import { useSearchParams } from "next/navigation";

import { ArrowLeftIcon, ArrowUpRightIcon, FileUpIcon, ImageIcon, ShieldAlertIcon, Trash2Icon } from "lucide-react";
import { toast } from "sonner";

import { CopyButton } from "@/components/copy-button";
import { FindingLevelBadges } from "@/components/finding-level-badge";
import { FindingReproductionSection, type ReproRecipe } from "@/components/finding-reproduction-section";
import { FindingRetestPanel } from "@/components/finding-retest-panel";
import { FindingTrafficPanel } from "@/components/finding-traffic-panel";
import { Markdown } from "@/components/markdown";
import { StatusBadge } from "@/components/status-badge";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { Select, SelectContent, SelectGroup, SelectItem, SelectTrigger } from "@/components/ui/select";
import { Separator } from "@/components/ui/separator";
import { SidebarTrigger } from "@/components/ui/sidebar";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { api, type FindingAttachmentItem, type FindingRenderImage } from "@/lib/api";
import { statusMeta } from "@/lib/status";
import type { Finding, FindingStatus, FindingTrafficBinding, Severity } from "@/lib/types";

import { FindingLineageView } from "./lineage";

const SEVERITIES: Severity[] = ["critical", "high", "medium", "low", "info"];
const FINDING_STATUSES: FindingStatus[] = [
  "pending",
  "in_progress",
  "confirmed",
  "resolved",
  "fixed",
  "false_positive",
  "ignored",
  "duplicate",
  "risk_accepted",
];

function fmtTime(ts: string) {
  return new Date(ts).toLocaleString("zh-CN");
}

// FieldRow is one label/value line in the right-hand status panel.
function FieldRow({ label, children }: { label: string; children: React.ReactNode }) {
  return (
    <div className="flex items-start justify-between gap-3 py-2.5">
      <span className="shrink-0 pt-0.5 text-xs text-muted-foreground">{label}</span>
      <div className="flex min-w-0 flex-col items-end gap-1 text-right text-sm">{children}</div>
    </div>
  );
}

function attachmentStatusLabel(att: FindingAttachmentItem): string {
  if (att.convert_error) return `转换失败：${att.convert_error}`;
  return att.converted ? "已转页图" : "转换中";
}

// FindingEvidenceExtras：证据附件（上传/列表/下载/删除/页图）与红框标注（出图/列表/查看）。
// 端点均在 /api/exploration/findings/{id}/attachments 与 /annotations 下，绑定与继承口径由后端把关。
function FindingEvidenceExtras({
  findingId,
  contextTask,
  readOnly,
}: {
  findingId: string;
  contextTask?: string;
  readOnly: boolean;
}) {
  const [attachments, setAttachments] = React.useState<FindingAttachmentItem[]>([]);
  const [annotations, setAnnotations] = React.useState<FindingRenderImage[]>([]);
  const [bindings, setBindings] = React.useState<FindingTrafficBinding[]>([]);
  const [loading, setLoading] = React.useState(true);
  const [loadErr, setLoadErr] = React.useState("");
  const [trafficErr, setTrafficErr] = React.useState("");
  const [busy, setBusy] = React.useState(false);

  const [uploadFile, setUploadFile] = React.useState<File | null>(null);
  const [uploadCaption, setUploadCaption] = React.useState("");
  const [uploadStep, setUploadStep] = React.useState("");
  const [snapshotId, setSnapshotId] = React.useState("");
  const [side, setSide] = React.useState<"request" | "response">("request");
  const [annSummary, setAnnSummary] = React.useState("");
  const [annText, setAnnText] = React.useState("");
  const [annFrom, setAnnFrom] = React.useState("");
  const [annTo, setAnnTo] = React.useState("");

  const load = React.useCallback(async () => {
    setLoading(true);
    setLoadErr("");
    setTrafficErr("");
    try {
      // allSettled：流量绑定读失败不静默隐藏、也不拖累附件/标注展示；分别留错供重试。
      const [attsRes, annsRes, trafficRes] = await Promise.allSettled([
        api.findingAttachments(findingId),
        api.findingAnnotations(findingId),
        api.findingTraffic(findingId, contextTask),
      ]);
      const errs: string[] = [];
      if (attsRes.status === "fulfilled") setAttachments(attsRes.value);
      else errs.push(`附件：${(attsRes.reason as Error).message || "未知错误"}`);
      if (annsRes.status === "fulfilled") setAnnotations(annsRes.value);
      else errs.push(`标注：${(annsRes.reason as Error).message || "未知错误"}`);
      setLoadErr(errs.join("；"));
      if (trafficRes.status === "fulfilled") {
        const list = trafficRes.value?.bindings ?? [];
        setBindings(list);
        setSnapshotId((cur) => cur || list[0]?.snapshot_id || "");
        setTrafficErr("");
      } else {
        setBindings([]);
        setTrafficErr((trafficRes.reason as Error).message || "未知错误");
      }
    } finally {
      setLoading(false);
    }
  }, [findingId, contextTask]);

  React.useEffect(() => {
    void load();
  }, [load]);

  // 鉴权后的二进制响应（原附件 / 页图 PNG / 标注图 PNG）经 blob URL 打开或下载。
  const openResponse = async (res: Promise<Response>, downloadName?: string) => {
    const r = await res;
    const blob = await r.blob();
    const url = URL.createObjectURL(blob);
    const a = document.createElement("a");
    a.href = url;
    if (downloadName) a.download = downloadName;
    else {
      a.target = "_blank";
      a.rel = "noreferrer";
    }
    a.click();
    window.setTimeout(() => URL.revokeObjectURL(url), 60_000);
  };

  const upload = async () => {
    if (!uploadFile || busy || readOnly) return;
    setBusy(true);
    try {
      const step = Number(uploadStep);
      const att = await api.uploadFindingAttachment(findingId, uploadFile, {
        caption: uploadCaption.trim() || undefined,
        step_index: Number.isInteger(step) && step > 0 ? step : undefined,
      });
      toast.success(`已上传附件「${att.name}」，页图异步转换中`);
      setUploadFile(null);
      setUploadCaption("");
      setUploadStep("");
      await load();
    } catch (e) {
      toast.error(`附件上传失败：${(e as Error).message}`);
    } finally {
      setBusy(false);
    }
  };

  const removeAttachment = async (att: FindingAttachmentItem) => {
    if (busy || readOnly) return;
    if (!window.confirm(`删除附件「${att.name}」？页图与证据链保留。`)) return;
    setBusy(true);
    try {
      await api.deleteFindingAttachment(findingId, att.id);
      toast.success(`已删除附件「${att.name}」`);
      await load();
    } catch (e) {
      toast.error(`删除失败：${(e as Error).message}`);
    } finally {
      setBusy(false);
    }
  };

  const annotate = async () => {
    if (!snapshotId || busy || readOnly) return;
    const text = annText.trim();
    if (!text && !annFrom && !annTo) {
      toast.error("至少填写标注文本或行号区间");
      return;
    }
    const items = [
      {
        ...(annFrom ? { from: Number(annFrom) } : {}),
        ...(annTo ? { to: Number(annTo) } : {}),
        ...(text ? { text } : {}),
      },
    ];
    setBusy(true);
    try {
      const selected = bindings.find((b) => b.snapshot_id === snapshotId);
      await api.annotateFinding(findingId, {
        snapshot_id: snapshotId,
        side,
        summary: annSummary.trim() || undefined,
        step_index: selected?.step_index ?? 0,
        annotations: items,
      });
      toast.success("红框标注图已生成并入库");
      setAnnText("");
      setAnnFrom("");
      setAnnTo("");
      await load();
    } catch (e) {
      toast.error(`标注失败：${(e as Error).message}`);
    } finally {
      setBusy(false);
    }
  };

  let annotationEmpty: React.ReactNode = null;
  if (trafficErr) {
    annotationEmpty = (
      <p className="text-destructive text-xs">
        流量快照状态未知（读取失败：{trafficErr}），暂不提供标注入口；请先重试读取，不代表无绑定。
      </p>
    );
  } else if (bindings.length === 0 || readOnly) {
    annotationEmpty = (
      <p className="text-muted-foreground text-xs">
        {readOnly ? "来源任务继承的发现为只读，不提供标注入口。" : "暂无已绑定流量快照，请先在流量证据区绑定。"}
      </p>
    );
  }

  return (
    <Card>
      <CardHeader>
        <CardTitle className="text-sm">证据附件与红框标注</CardTitle>
      </CardHeader>
      <CardContent className="flex flex-col gap-4">
        {(loadErr || trafficErr) && (
          <div
            role="alert"
            className="flex flex-wrap items-center gap-2 rounded-md border border-destructive/40 bg-destructive/10 px-2.5 py-1.5 text-destructive text-xs"
          >
            <span>
              {loadErr && `加载失败：${loadErr}`}
              {loadErr && trafficErr && "；"}
              {trafficErr && `流量绑定读取失败：${trafficErr}（非「无绑定」）`}
            </span>
            <Button size="sm" variant="outline" className="h-6 px-2 text-xs" onClick={() => void load()}>
              重试
            </Button>
          </div>
        )}
        {loading && <p className="text-xs text-muted-foreground">加载中…</p>}

        {/* 附件上传：图注可由人工给出，或留空由复现步骤派生 */}
        {!readOnly && (
          <div className="flex flex-wrap items-center gap-2">
            <input
              type="file"
              aria-label="选择证据附件"
              onChange={(e) => setUploadFile(e.target.files?.[0] ?? null)}
              disabled={busy}
              className="text-xs"
            />
            <input
              className="h-7 w-48 rounded-md border bg-background px-2 text-xs"
              placeholder="图注（可选）"
              value={uploadCaption}
              onChange={(e) => setUploadCaption(e.target.value)}
              disabled={busy}
            />
            <input
              className="h-7 w-24 rounded-md border bg-background px-2 text-xs"
              type="number"
              min={0}
              placeholder="步骤号"
              value={uploadStep}
              onChange={(e) => setUploadStep(e.target.value)}
              disabled={busy}
            />
            <Button size="sm" variant="outline" disabled={busy || !uploadFile} onClick={() => void upload()}>
              <FileUpIcon /> 上传附件
            </Button>
          </div>
        )}

        <div className="space-y-1.5">
          <p className="text-xs font-medium text-muted-foreground">附件（{attachments.length}）</p>
          {attachments.length === 0 ? (
            <p className="text-xs text-muted-foreground">（无附件）</p>
          ) : (
            attachments.map((att) => (
              <div key={att.id} className="flex flex-wrap items-center gap-2 rounded-md border px-2.5 py-2 text-xs">
                <span className="min-w-0 flex-1 truncate font-mono" title={att.name}>
                  {att.name}
                </span>
                <span className="text-muted-foreground">{att.kind}</span>
                <span className="text-muted-foreground">{attachmentStatusLabel(att)}</span>
                <Button
                  size="sm"
                  variant="ghost"
                  className="h-6 px-2 text-xs"
                  disabled={busy}
                  onClick={() =>
                    void openResponse(api.findingAttachmentFile(findingId, att.id), att.name).catch((e: Error) =>
                      toast.error(`下载附件失败：${e.message}`),
                    )
                  }
                >
                  下载原件
                </Button>
                {!readOnly && (
                  <Button
                    size="sm"
                    variant="ghost"
                    className="h-6 px-1.5 text-destructive"
                    disabled={busy}
                    onClick={() => void removeAttachment(att)}
                    aria-label={`删除附件 ${att.name}`}
                  >
                    <Trash2Icon className="size-3.5" />
                  </Button>
                )}
                {att.pages && att.pages.length > 0 && (
                  <div className="flex w-full flex-wrap items-center gap-1.5 pl-2">
                    {att.pages.map((page) => (
                      <Button
                        key={page.id}
                        size="sm"
                        variant="outline"
                        className="h-6 px-2 text-xs"
                        disabled={busy}
                        title={page.summary || `第 ${page.page} 页`}
                        onClick={() =>
                          void openResponse(api.findingAttachmentPage(findingId, page.id)).catch((e: Error) =>
                            toast.error(`打开页图失败：${e.message}`),
                          )
                        }
                      >
                        <ImageIcon className="size-3" />第 {page.page} 页{page.summary ? `：${page.summary}` : ""}
                      </Button>
                    ))}
                  </div>
                )}
              </div>
            ))
          )}
        </div>

        {/* 红框标注：仅可对已绑定快照出图 */}
        <div className="space-y-2 rounded-md border p-3">
          <p className="text-xs font-medium text-muted-foreground">红框标注（基于已绑定流量快照）</p>
          {annotationEmpty ?? (
            <>
              <div className="flex flex-wrap items-center gap-2">
                <label className="flex items-center gap-1 text-xs">
                  快照
                  <select
                    value={snapshotId}
                    onChange={(e) => setSnapshotId(e.target.value)}
                    className="h-7 max-w-56 rounded-md border bg-background px-2 text-xs"
                    disabled={busy}
                  >
                    {bindings.map((b) => (
                      <option key={b.id} value={b.snapshot_id}>
                        {b.snapshot_id.slice(0, 24)}
                        {b.step_index ? ` · 步骤${b.step_index}` : ""}
                      </option>
                    ))}
                  </select>
                </label>
                <label className="flex items-center gap-1 text-xs">
                  报文面
                  <select
                    value={side}
                    onChange={(e) => setSide(e.target.value as "request" | "response")}
                    className="h-7 rounded-md border bg-background px-2 text-xs"
                    disabled={busy}
                  >
                    <option value="request">request</option>
                    <option value="response">response</option>
                  </select>
                </label>
                <input
                  className="h-7 w-48 rounded-md border bg-background px-2 text-xs"
                  placeholder="图注（可选，空则派生）"
                  value={annSummary}
                  onChange={(e) => setAnnSummary(e.target.value)}
                  disabled={busy}
                />
                <input
                  className="h-7 w-36 rounded-md border bg-background px-2 text-xs"
                  placeholder="高亮文本"
                  value={annText}
                  onChange={(e) => setAnnText(e.target.value)}
                  disabled={busy}
                />
                <input
                  className="h-7 w-16 rounded-md border bg-background px-2 text-xs"
                  type="number"
                  min={1}
                  placeholder="起行"
                  value={annFrom}
                  onChange={(e) => setAnnFrom(e.target.value)}
                  disabled={busy}
                />
                <input
                  className="h-7 w-16 rounded-md border bg-background px-2 text-xs"
                  type="number"
                  min={1}
                  placeholder="止行"
                  value={annTo}
                  onChange={(e) => setAnnTo(e.target.value)}
                  disabled={busy}
                />
                <Button size="sm" variant="outline" disabled={busy || !snapshotId} onClick={() => void annotate()}>
                  生成标注图
                </Button>
              </div>
              <div className="space-y-1">
                <p className="text-xs text-muted-foreground">已入库标注图（{annotations.length}）</p>
                {annotations.length === 0 ? (
                  <p className="text-xs text-muted-foreground">（暂无标注图）</p>
                ) : (
                  annotations.map((img) => (
                    <div key={img.id} className="flex flex-wrap items-center gap-2 text-xs">
                      <span className="font-mono text-muted-foreground">
                        #{img.id} · {img.side}
                      </span>
                      <span className="min-w-0 flex-1 truncate">{img.summary || "（无图注）"}</span>
                      <Button
                        size="sm"
                        variant="ghost"
                        className="h-6 px-2 text-xs"
                        disabled={busy}
                        onClick={() =>
                          void openResponse(api.findingAnnotationImage(findingId, img.id)).catch((e: Error) =>
                            toast.error(`打开标注图失败：${e.message}`),
                          )
                        }
                      >
                        <ImageIcon className="size-3" /> 查看 PNG
                      </Button>
                    </div>
                  ))
                )}
              </div>
            </>
          )}
        </div>
      </CardContent>
    </Card>
  );
}

function FindingDetailInner() {
  const searchParams = useSearchParams();
  const id = searchParams.get("id") ?? "";
  const contextTaskId = searchParams.get("context_task") ?? "";
  const [finding, setFinding] = React.useState<Finding | null>(null);
  // FINDING-ID-CONSISTENCY-1：URL 可能是任务内列表的 exploration_nodes.id，
  // 而所有子端点只认 findings.id；加载后一律用规范化行 id 发写操作与子请求。
  const detailId = finding?.finding_id || finding?.id || id;
  const [loaded, setLoaded] = React.useState(false);
  const [error, setError] = React.useState("");
  const [tab, setTab] = React.useState("overview");
  // getFinding 序号：id/context_task 变化或多次刷新时丢弃迟到的旧响应。
  const detailSeqRef = React.useRef(0);
  // 逐字段在途锁与令牌：同一字段同时只允许一个写请求，过期失败不得回滚更新的成功状态。
  const fieldPendingRef = React.useRef({ severity: false, status: false });
  const fieldTokenRef = React.useRef({ severity: 0, status: 0 });
  const detailKey = `${id}|${contextTaskId}`;
  const activeKeyRef = React.useRef(detailKey);

  const load = React.useCallback(() => {
    const seq = ++detailSeqRef.current;
    setError("");
    if (!id) {
      setFinding(null);
      setLoaded(true);
      return;
    }
    api
      .getFinding(id, contextTaskId || undefined)
      .then((f) => {
        if (seq !== detailSeqRef.current) return;
        setFinding(f);
      })
      .catch((e: Error) => {
        if (seq !== detailSeqRef.current) return;
        setFinding(null);
        setError(e.message || "读取发现详情失败");
      })
      .finally(() => {
        if (seq === detailSeqRef.current) setLoaded(true);
      });
  }, [contextTaskId, id]);
  React.useEffect(() => {
    if (activeKeyRef.current !== detailKey) {
      activeKeyRef.current = detailKey;
      // 切换发现时使旧详情读与旧写操作全部过期。
      detailSeqRef.current += 1;
      fieldTokenRef.current.severity += 1;
      fieldTokenRef.current.status += 1;
      fieldPendingRef.current = { severity: false, status: false };
      setFinding(null);
      setLoaded(false);
      setError("");
    }
    load();
  }, [detailKey, load]);

  const changeSeverity = React.useCallback(
    async (next: Severity) => {
      if (fieldPendingRef.current.severity) return;
      if (!finding || finding.inherited || next === finding.severity) return;
      const prev = finding.severity;
      const token = ++fieldTokenRef.current.severity;
      fieldPendingRef.current.severity = true;
      setFinding((cur) => (cur ? { ...cur, severity: next } : cur));
      const isCurrent = () => token === fieldTokenRef.current.severity && activeKeyRef.current === detailKey;
      try {
        const updated = await api.setFindingSeverity(detailId, next);
        if (!isCurrent()) return;
        setFinding((cur) => (cur ? { ...cur, severity: updated.severity } : cur));
        toast.success(`严重等级已改为「${statusMeta("severity", next).label}」`);
      } catch (e) {
        if (!isCurrent()) return;
        setFinding((cur) => (cur && cur.severity === next ? { ...cur, severity: prev } : cur));
        toast.error(`更新失败：${(e as Error).message}`);
      } finally {
        if (token === fieldTokenRef.current.severity) fieldPendingRef.current.severity = false;
      }
    },
    [detailId, detailKey, finding],
  );

  const changeStatus = React.useCallback(
    async (next: FindingStatus) => {
      if (fieldPendingRef.current.status) return;
      if (!finding || finding.inherited || next === finding.status) return;
      const prev = finding.status;
      const token = ++fieldTokenRef.current.status;
      fieldPendingRef.current.status = true;
      setFinding((cur) => (cur ? { ...cur, status: next } : cur));
      const isCurrent = () => token === fieldTokenRef.current.status && activeKeyRef.current === detailKey;
      try {
        const updated = await api.setFindingStatus(detailId, next);
        if (!isCurrent()) return;
        setFinding((cur) => (cur ? { ...cur, status: updated.status } : cur));
        toast.success(`处理状态已改为「${statusMeta("finding", next).label}」`);
      } catch (e) {
        if (!isCurrent()) return;
        setFinding((cur) => (cur && cur.status === next ? { ...cur, status: prev } : cur));
        toast.error(`更新失败：${(e as Error).message}`);
      } finally {
        if (token === fieldTokenRef.current.status) fieldPendingRef.current.status = false;
      }
    },
    [detailId, detailKey, finding],
  );

  if (!finding) {
    let emptyText = "加载中…";
    if (loaded) emptyText = error ? `读取发现失败：${error}` : `未找到发现 ${id}`;
    return (
      <div className="flex flex-1 flex-col items-center justify-center gap-3 p-10 text-center">
        <p className="text-muted-foreground">{emptyText}</p>
        {loaded && error && (
          <Button variant="outline" onClick={load}>
            重试
          </Button>
        )}
        {loaded && (
          <Button asChild variant="outline">
            <Link href="/function/findings">
              <ArrowLeftIcon /> 返回发现列表
            </Link>
          </Button>
        )}
      </div>
    );
  }

  const title = finding.name || finding.vulnclass || "未分类";

  return (
    <Tabs value={tab} onValueChange={setTab} className="flex flex-1 flex-col gap-0">
      {/* Sticky header */}
      <header className="sticky top-0 z-10 flex flex-col gap-2 border-b bg-background/95 px-4 py-2.5 backdrop-blur lg:px-6">
        <div className="flex flex-wrap items-center gap-2">
          <SidebarTrigger className="-ml-1" />
          <Button asChild variant="ghost" size="icon" className="size-7">
            <Link href="/function/findings">
              <ArrowLeftIcon />
            </Link>
          </Button>
          <ShieldAlertIcon className="size-4 text-muted-foreground" />
          <h1 className="max-w-md truncate text-sm font-semibold" title={title}>
            {title}
          </h1>
          <code className="rounded bg-muted px-1.5 py-0.5 font-mono text-xs text-muted-foreground">#{finding.id}</code>
          <Separator orientation="vertical" className="mx-1 h-4" />
          <StatusBadge domain="severity" value={finding.severity} dot />
          <StatusBadge domain="finding" value={finding.status} dot />
          <FindingLevelBadges finding={finding} />
          {finding.inherited && finding.source_task_id && (
            <Badge variant="outline">来源任务 #{finding.source_task_id} · 只读</Badge>
          )}
        </div>
        <TabsList>
          <TabsTrigger value="overview">概览</TabsTrigger>
          <TabsTrigger value="lineage">链路图</TabsTrigger>
        </TabsList>
      </header>

      {/* Tab content */}
      <div className="flex-1 p-4 lg:p-6">
        {/* 概览：左（摘要 + 证据）/ 右（状态区） */}
        <TabsContent value="overview" className="mt-0">
          <div className="grid gap-4 lg:grid-cols-3">
            {/* 左栏 */}
            <div className="flex flex-col gap-4 lg:col-span-2">
              <Card>
                <CardHeader>
                  <CardTitle className="text-sm">摘要</CardTitle>
                </CardHeader>
                <CardContent>
                  <p className="text-sm leading-relaxed whitespace-pre-wrap">{finding.summary || "（无摘要）"}</p>
                </CardContent>
              </Card>
              <FindingRetestPanel key={detailId} findingId={detailId} readOnly={finding.inherited} onCompleted={load} />
              <FindingReproductionSection
                key={detailId}
                findingId={detailId}
                reproduction={(finding as Finding & { reproduction?: ReproRecipe | null }).reproduction}
                contextTask={contextTaskId || undefined}
              />
              <Card>
                <CardHeader>
                  <CardTitle className="text-sm">证据 / PoC</CardTitle>
                </CardHeader>
                <CardContent>
                  {finding.evidence ? (
                    <pre className="max-h-[46vh] overflow-auto rounded-md bg-muted px-3 py-2 font-mono text-xs whitespace-pre-wrap">
                      {finding.evidence}
                    </pre>
                  ) : (
                    <p className="text-sm text-muted-foreground">（无证据）</p>
                  )}
                </CardContent>
              </Card>
              <FindingTrafficPanel
                key={detailId}
                findingId={detailId}
                contextTask={contextTaskId || undefined}
                readOnly={finding.inherited}
                onChanged={load}
              />
              <FindingEvidenceExtras
                key={`extras-${detailId}`}
                findingId={detailId}
                contextTask={contextTaskId || undefined}
                readOnly={finding.inherited === true}
              />
              {/* 证据下方：详细报告(Markdown 渲染) */}
              <Card>
                <CardHeader className="flex-row items-center justify-between">
                  <CardTitle className="text-sm">详细报告</CardTitle>
                  {finding.report && <CopyButton text={finding.report} successMessage="已复制详细报告" />}
                </CardHeader>
                <CardContent>
                  {finding.report_stale ? (
                    <Alert>
                      <AlertDescription>流量证据已变更，详细报告待更新。</AlertDescription>
                    </Alert>
                  ) : null}
                  {finding.report ? (
                    <Markdown text={finding.report} />
                  ) : (
                    <p className="text-sm text-muted-foreground">暂无详细报告。</p>
                  )}
                </CardContent>
              </Card>
            </div>

            {/* 右栏：状态区 */}
            <Card className="h-fit lg:sticky lg:top-24">
              <CardHeader>
                <CardTitle className="text-sm">状态</CardTitle>
              </CardHeader>
              <CardContent className="divide-y">
                {/* 漏洞 ID */}
                <FieldRow label="漏洞 ID">
                  <code className="rounded bg-muted px-1.5 py-0.5 font-mono text-xs text-muted-foreground">
                    #{finding.id}
                  </code>
                </FieldRow>

                <FieldRow label="影响层级">
                  <span>{finding.impact_level ? `L${finding.impact_level}` : "—"}</span>
                </FieldRow>
                <FieldRow label="证据等级">
                  <span className="flex flex-col items-end gap-1">
                    <span>{finding.evidence_level ? `L${finding.evidence_level}` : "—"}</span>
                    {finding.evidence_insufficient && (
                      <Badge
                        variant="outline"
                        className="text-[10px] text-amber-700"
                        title={finding.evidence_level_reason}
                      >
                        证据不足
                      </Badge>
                    )}
                    {finding.evidence_level_reason && (
                      <span className="max-w-56 text-xs text-muted-foreground">{finding.evidence_level_reason}</span>
                    )}
                  </span>
                </FieldRow>

                {/* 严重等级 */}
                <FieldRow label="严重等级">
                  {finding.inherited ? (
                    <StatusBadge domain="severity" value={finding.severity} dot />
                  ) : (
                    <Select value={finding.severity} onValueChange={(v) => changeSeverity(v as Severity)}>
                      <SelectTrigger size="sm" className="h-7 w-auto border-none px-1 shadow-none focus-visible:ring-0">
                        <StatusBadge domain="severity" value={finding.severity} dot />
                      </SelectTrigger>
                      <SelectContent position="popper" align="end">
                        <SelectGroup>
                          {SEVERITIES.map((sv) => (
                            <SelectItem key={sv} value={sv}>
                              {statusMeta("severity", sv).label}
                            </SelectItem>
                          ))}
                        </SelectGroup>
                      </SelectContent>
                    </Select>
                  )}
                </FieldRow>

                {/* 处理状态 */}
                <FieldRow label="处理状态">
                  {finding.inherited ? (
                    <StatusBadge domain="finding" value={finding.status} dot />
                  ) : (
                    <Select value={finding.status} onValueChange={(v) => changeStatus(v as FindingStatus)}>
                      <SelectTrigger size="sm" className="h-7 w-auto border-none px-1 shadow-none focus-visible:ring-0">
                        <StatusBadge domain="finding" value={finding.status} dot />
                      </SelectTrigger>
                      <SelectContent position="popper" align="end">
                        <SelectGroup>
                          {FINDING_STATUSES.map((st) => (
                            <SelectItem key={st} value={st}>
                              {statusMeta("finding", st).label}
                            </SelectItem>
                          ))}
                        </SelectGroup>
                      </SelectContent>
                    </Select>
                  )}
                </FieldRow>

                {/* 漏洞类型 */}
                <FieldRow label="漏洞类型">
                  {finding.vulnclass ? (
                    <code className="rounded bg-muted px-1.5 py-0.5 font-mono text-xs">{finding.vulnclass}</code>
                  ) : (
                    <span className="text-muted-foreground">—</span>
                  )}
                </FieldRow>

                {/* 涉及资产 */}
                <FieldRow label="涉及资产">
                  {finding.assets && finding.assets.length > 0 ? (
                    <div className="flex flex-wrap justify-end gap-1">
                      {finding.assets.map((a) => (
                        <code
                          key={a.id}
                          className="max-w-[16rem] truncate rounded bg-muted px-1.5 py-0.5 font-mono text-xs"
                          title={`${a.type} · ${a.label}`}
                        >
                          {a.label}
                        </code>
                      ))}
                    </div>
                  ) : (
                    <span className="text-muted-foreground">—</span>
                  )}
                </FieldRow>

                {/* 所属任务 */}
                <FieldRow label="所属任务">
                  {finding.task_id ? (
                    <Link
                      href={`/function/tasks/detail?id=${finding.task_id}`}
                      className="inline-flex max-w-[16rem] items-center gap-1 text-primary hover:underline"
                      title={finding.task_description}
                    >
                      <span className="truncate">{finding.task_description || `#${finding.task_id}`}</span>
                      <ArrowUpRightIcon className="size-3 shrink-0" />
                    </Link>
                  ) : (
                    <span className="text-muted-foreground">—（任务已删除）</span>
                  )}
                </FieldRow>

                {/* 发现时间 */}
                <FieldRow label="发现时间">
                  <span className="tabular-nums">{fmtTime(finding.ts)}</span>
                </FieldRow>
              </CardContent>
            </Card>
          </div>
        </TabsContent>

        {/* 链路图：从任务初始节点回溯到本漏洞节点的攻击链路 */}
        <TabsContent value="lineage" className="mt-0">
          <FindingLineageView findingId={finding.id} />
        </TabsContent>
      </div>
    </Tabs>
  );
}

// useSearchParams must sit under a Suspense boundary for static export.
export default function FindingDetailPage() {
  return (
    <React.Suspense fallback={null}>
      <FindingDetailInner />
    </React.Suspense>
  );
}
