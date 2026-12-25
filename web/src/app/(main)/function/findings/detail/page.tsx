"use client";

import * as React from "react";

import Link from "next/link";
import { useSearchParams } from "next/navigation";

import { ArrowLeftIcon, ArrowUpRightIcon, ShieldAlertIcon } from "lucide-react";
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
import { api } from "@/lib/api";
import { statusMeta } from "@/lib/status";
import type { Finding, FindingStatus, Severity } from "@/lib/types";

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
