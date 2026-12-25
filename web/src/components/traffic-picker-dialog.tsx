"use client";

import * as React from "react";

import { toast } from "sonner";

import { CapturedTrafficViewer } from "@/components/traffic-evidence-viewer";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Checkbox } from "@/components/ui/checkbox";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Field, FieldGroup, FieldLabel } from "@/components/ui/field";
import { Input } from "@/components/ui/input";
import { Select, SelectContent, SelectGroup, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { api, http } from "@/lib/api";
import type { FindingTrafficBinding, TrafficEvidenceRole, TrafficResp } from "@/lib/types";

type TrafficSuggestion = { exchange_id: string; reason: string; score: number };

const METHODS = ["GET", "POST", "PUT", "DELETE", "PATCH", "HEAD", "OPTIONS"];
const ROLES: Record<TrafficEvidenceRole, string> = {
  baseline: "正常对照",
  proof: "漏洞证明",
  verification: "补充验证",
  supporting: "辅助证据",
};
const NO_STEP = "0";
type StepTrafficRef = { traffic_id: string; role?: TrafficEvidenceRole; note?: string; step_index?: number };

export function TrafficPickerDialog({
  findingId,
  contextTask,
  bound,
  stepCount = 0,
  onClose,
  onBound,
}: {
  findingId: string;
  contextTask?: string;
  bound: FindingTrafficBinding[];
  stepCount?: number;
  onClose: () => void;
  onBound: () => void;
}) {
  const [host, setHost] = React.useState("");
  const [method, setMethod] = React.useState("all");
  const [query, setQuery] = React.useState("");
  const [page, setPage] = React.useState(0);
  const [data, setData] = React.useState<TrafficResp | null>(null);
  const [selected, setSelected] = React.useState<Set<string>>(() => new Set());
  const [preview, setPreview] = React.useState<string | null>(null);
  const [loading, setLoading] = React.useState(true);
  const [busy, setBusy] = React.useState(false);
  const [error, setError] = React.useState("");
  const [step, setStep] = React.useState(NO_STEP);
  const [role, setRole] = React.useState<TrafficEvidenceRole>("supporting");
  const [note, setNote] = React.useState("");
  // TF-5：只读候选建议（仅元数据），仅在有候选时显示；点选后仍走下方显式绑定流程。
  const [suggestions, setSuggestions] = React.useState<TrafficSuggestion[]>([]);
  const alreadyBound = new Set(bound.map((b) => b.snapshot.source_traffic_id));
  React.useEffect(() => {
    let active = true;
    const qs = contextTask ? `?context_task=${encodeURIComponent(contextTask)}` : "";
    http<{ suggestions?: TrafficSuggestion[] }>(
      `/exploration/findings/${encodeURIComponent(findingId)}/traffic/suggest${qs}`,
    )
      .then((r) => {
        if (active) setSuggestions(Array.isArray(r.suggestions) ? r.suggestions : []);
      })
      .catch(() => {
        if (active) setSuggestions([]);
      });
    return () => {
      active = false;
    };
  }, [findingId, contextTask]);
  React.useEffect(() => {
    let active = true;
    setLoading(true);
    setError("");
    const timer = setTimeout(() => {
      api
        .traffic(page, 25, host, method === "all" ? "" : method, query)
        .then((d) => {
          if (active) setData(d);
        })
        .catch((e: Error) => {
          if (active) setError(e.message);
        })
        .finally(() => {
          if (active) setLoading(false);
        });
    }, 250);
    return () => {
      active = false;
      clearTimeout(timer);
    };
  }, [page, host, method, query]);

  const rows = data?.exchanges ?? [];
  const selectable = rows.filter((e) => !alreadyBound.has(e.id));
  function toggle(id: string, checked: boolean) {
    setSelected((previous) => {
      const next = new Set(previous);
      if (checked) next.add(id);
      else next.delete(id);
      return next;
    });
  }
  async function save() {
    setBusy(true);
    setError("");
    try {
      const refs: StepTrafficRef[] = [...selected].map((traffic_id) => ({
        traffic_id,
        role,
        note,
        step_index: selected.size === 1 ? Number(step) || 0 : 0,
      }));
      await api.bindFindingTraffic(findingId, refs, contextTask);
      toast.success(`已绑定 ${selected.size} 条流量`);
      onBound();
      onClose();
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setBusy(false);
    }
  }

  return (
    <>
      <Dialog
        open
        onOpenChange={(open) => {
          if (!open && !busy) onClose();
        }}
      >
        <DialogContent className="max-h-[90vh] overflow-y-auto sm:max-w-5xl">
          <DialogHeader>
            <DialogTitle>绑定流量</DialogTitle>
            <DialogDescription>
              筛选并多选请求/响应，已选记录会跨页保留。可指定步骤号（仅单选一条时生效）、用途与说明，绑定后仍可编辑。
            </DialogDescription>
          </DialogHeader>
          <FieldGroup className="flex flex-col gap-3 sm:flex-row">
            <Field>
              <FieldLabel htmlFor="evidence-host">目标 host</FieldLabel>
              <Input
                id="evidence-host"
                value={host}
                placeholder="域名或 IP"
                onChange={(e) => {
                  setHost(e.target.value);
                  setPage(0);
                }}
              />
            </Field>
            <Field>
              <FieldLabel htmlFor="evidence-method">请求方法</FieldLabel>
              <Select
                value={method}
                onValueChange={(v) => {
                  setMethod(v);
                  setPage(0);
                }}
              >
                <SelectTrigger id="evidence-method">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectGroup>
                    <SelectItem value="all">全部方法</SelectItem>
                    {METHODS.map((m) => (
                      <SelectItem key={m} value={m}>
                        {m}
                      </SelectItem>
                    ))}
                  </SelectGroup>
                </SelectContent>
              </Select>
            </Field>
            <Field>
              <FieldLabel htmlFor="evidence-query">关键词</FieldLabel>
              <Input
                id="evidence-query"
                value={query}
                placeholder="URL / 正文关键词"
                onChange={(e) => {
                  setQuery(e.target.value);
                  setPage(0);
                }}
              />
            </Field>
          </FieldGroup>
          <FieldGroup className="flex flex-col gap-3 sm:flex-row">
            <Field>
              <FieldLabel htmlFor="bind-step">复现步骤</FieldLabel>
              <Select value={step} onValueChange={setStep} disabled={selected.size > 1}>
                <SelectTrigger id="bind-step">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectGroup>
                    <SelectItem value={NO_STEP}>不映射步骤（存量兼容）</SelectItem>
                    {Array.from({ length: stepCount }, (_, i) => String(i + 1)).map((value) => (
                      <SelectItem key={value} value={value}>
                        步骤 {value}
                      </SelectItem>
                    ))}
                  </SelectGroup>
                </SelectContent>
              </Select>
            </Field>
            <Field>
              <FieldLabel htmlFor="bind-role">用途</FieldLabel>
              <Select value={role} onValueChange={(v) => setRole(v as TrafficEvidenceRole)}>
                <SelectTrigger id="bind-role">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectGroup>
                    {Object.entries(ROLES).map(([value, label]) => (
                      <SelectItem key={value} value={value}>
                        {label}
                      </SelectItem>
                    ))}
                  </SelectGroup>
                </SelectContent>
              </Select>
            </Field>
            <Field>
              <FieldLabel htmlFor="bind-note">说明</FieldLabel>
              <Input
                id="bind-note"
                value={note}
                placeholder="说明这组流量如何支持漏洞结论"
                onChange={(e) => setNote(e.target.value)}
              />
            </Field>
          </FieldGroup>
          {selected.size > 1 ? (
            <p className="text-xs text-muted-foreground">同时绑定多条流量时不指定步骤号；绑定后可逐条编辑步骤映射。</p>
          ) : null}
          {error ? (
            <Alert variant="destructive">
              <AlertDescription>{error}</AlertDescription>
            </Alert>
          ) : null}
          {suggestions.length > 0 ? (
            <div className="rounded-md border bg-muted/30 p-3">
              <div className="mb-2 flex items-center justify-between gap-2">
                <span className="font-medium text-sm">只读候选（需人工点选）</span>
                <span className="text-muted-foreground text-xs">仅元数据建议，不会自动绑定</span>
              </div>
              <div className="flex flex-col gap-1.5">
                {suggestions.map((s) => {
                  const picked = selected.has(s.exchange_id);
                  const boundAlready = alreadyBound.has(s.exchange_id);
                  let actionLabel = "点选待绑定";
                  if (boundAlready) actionLabel = "已绑定";
                  else if (picked) actionLabel = "取消点选";
                  return (
                    <div key={s.exchange_id} className="flex flex-wrap items-center justify-between gap-2 text-xs">
                      <span className="text-muted-foreground">
                        {s.reason}
                        <span className="ml-2 font-mono">#{s.score}</span>
                      </span>
                      <Button
                        variant="outline"
                        size="sm"
                        disabled={busy || boundAlready}
                        onClick={() => {
                          if (!boundAlready) toggle(s.exchange_id, !picked);
                        }}
                      >
                        {actionLabel}
                      </Button>
                    </div>
                  );
                })}
              </div>
              <p className="mt-2 text-muted-foreground text-xs">
                点选后仍需在下方确认并点击「绑定流量」，不会自动写入绑定。
              </p>
            </div>
          ) : null}
          <div className="max-h-[45vh] overflow-auto rounded-md border" aria-busy={loading}>
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>
                    <Checkbox
                      aria-label="选择本页未绑定流量"
                      disabled={loading || busy || selectable.length === 0}
                      checked={selectable.length > 0 && selectable.every((e) => selected.has(e.id))}
                      onCheckedChange={(checked) =>
                        setSelected((previous) => {
                          const next = new Set(previous);
                          for (const e of selectable) {
                            if (checked === true) next.add(e.id);
                            else next.delete(e.id);
                          }
                          return next;
                        })
                      }
                    />
                  </TableHead>
                  <TableHead>方法 / URL</TableHead>
                  <TableHead>时间</TableHead>
                  <TableHead>状态码</TableHead>
                  <TableHead>操作</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {rows.map((e) => (
                  <TableRow key={e.id}>
                    <TableCell>
                      <Checkbox
                        aria-label={`选择流量 ${e.id}`}
                        checked={selected.has(e.id) || alreadyBound.has(e.id)}
                        disabled={busy || loading || alreadyBound.has(e.id)}
                        onCheckedChange={(checked) => toggle(e.id, checked === true)}
                      />
                    </TableCell>
                    <TableCell>
                      <span className="font-mono text-xs">
                        {e.method} {e.url}
                      </span>
                      {alreadyBound.has(e.id) ? <Badge variant="secondary">已绑定</Badge> : null}
                    </TableCell>
                    <TableCell className="whitespace-nowrap text-xs">
                      {new Date(e.ts).toLocaleString("zh-CN")}
                    </TableCell>
                    <TableCell>{e.status}</TableCell>
                    <TableCell>
                      <Button variant="ghost" size="sm" onClick={() => setPreview(e.id)}>
                        预览
                      </Button>
                    </TableCell>
                  </TableRow>
                ))}
                {!rows.length ? (
                  <TableRow>
                    <TableCell colSpan={5} className="py-8 text-center">
                      {loading ? "加载中…" : "没有匹配的流量"}
                    </TableCell>
                  </TableRow>
                ) : null}
              </TableBody>
            </Table>
          </div>
          <div className="flex flex-wrap items-center justify-between gap-2">
            <span className="text-sm">
              已选 {selected.size} 条 · 共 {data?.total ?? 0} 条
            </span>
            <div className="flex items-center gap-2">
              <Button
                variant="outline"
                size="sm"
                disabled={loading || page === 0}
                onClick={() => setPage((p) => p - 1)}
              >
                上一页
              </Button>
              <span className="text-xs">第 {page + 1} 页</span>
              <Button
                variant="outline"
                size="sm"
                disabled={loading || (page + 1) * 25 >= (data?.total ?? 0)}
                onClick={() => setPage((p) => p + 1)}
              >
                下一页
              </Button>
            </div>
          </div>
          <DialogFooter>
            <Button variant="outline" disabled={busy} onClick={onClose}>
              取消
            </Button>
            <Button disabled={busy || selected.size === 0} onClick={() => void save()}>
              {busy ? "保存中…" : `绑定 ${selected.size} 条流量`}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
      <CapturedTrafficViewer id={preview} onClose={() => setPreview(null)} />
    </>
  );
}
