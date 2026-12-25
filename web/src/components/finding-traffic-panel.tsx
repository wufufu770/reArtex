"use client";

import * as React from "react";

import { ArrowDownIcon, ArrowUpIcon, PlusIcon } from "lucide-react";
import { toast } from "sonner";

import type { ReproRecipe } from "@/components/finding-reproduction-section";
import { TrafficEvidenceViewer } from "@/components/traffic-evidence-viewer";
import { TrafficPickerDialog } from "@/components/traffic-picker-dialog";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Empty, EmptyDescription, EmptyHeader, EmptyTitle } from "@/components/ui/empty";
import { Field, FieldGroup, FieldLabel } from "@/components/ui/field";
import { Select, SelectContent, SelectGroup, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Skeleton } from "@/components/ui/skeleton";
import { Textarea } from "@/components/ui/textarea";
import { api } from "@/lib/api";
import type { Finding, FindingTraffic, FindingTrafficBinding, TrafficEvidenceRole } from "@/lib/types";

const ROLES: Record<TrafficEvidenceRole, string> = {
  baseline: "正常对照",
  proof: "漏洞证明",
  verification: "补充验证",
  supporting: "辅助证据",
};

// 本地线协议扩展：step_index 由后端 GET/PATCH 返回与接受，不改 lib/types.ts。
type StepIndexedBinding = FindingTrafficBinding & { step_index?: number };
type StepIndexedTraffic = Omit<FindingTraffic, "bindings"> & { bindings: StepIndexedBinding[] };
type StepTrafficRef = { traffic_id: string; role?: TrafficEvidenceRole; note?: string; step_index?: number };

const NO_STEP = "0";

export function FindingTrafficPanel({
  findingId,
  contextTask,
  readOnly,
  onChanged,
}: {
  findingId: string;
  contextTask?: string;
  readOnly?: boolean;
  onChanged: () => void;
}) {
  const [data, setData] = React.useState<StepIndexedTraffic | null>(null);
  const [loading, setLoading] = React.useState(true);
  const [stepCount, setStepCount] = React.useState<number | null>(null);
  const [stepError, setStepError] = React.useState("");
  const [error, setError] = React.useState("");
  const [adding, setAdding] = React.useState(false);
  const [preview, setPreview] = React.useState<string | null>(null);
  const [editing, setEditing] = React.useState<StepIndexedBinding | null>(null);
  const [role, setRole] = React.useState<TrafficEvidenceRole>("supporting");
  const [note, setNote] = React.useState("");
  const [step, setStep] = React.useState(NO_STEP);
  const [busy, setBusy] = React.useState(false);
  const [reload, setReload] = React.useState(0);
  const busyRef = React.useRef(false);
  // biome-ignore lint/correctness/useExhaustiveDependencies: retry token intentionally refreshes this request.
  React.useEffect(() => {
    let active = true;
    setData(null);
    setLoading(true);
    setError("");
    setStepCount(null);
    setStepError("");
    api
      .findingTraffic(findingId, contextTask)
      .then((value) => {
        if (active) setData(value as StepIndexedTraffic);
      })
      .catch((e: Error) => {
        if (active) setError(e.message || "读取关联流量失败");
      })
      .finally(() => {
        if (active) setLoading(false);
      });
    api
      .getFinding(findingId, contextTask)
      .then((f) => {
        const repro = (f as Finding & { reproduction?: ReproRecipe | null }).reproduction;
        if (active) {
          setStepCount(Math.max(0, repro?.steps?.length ?? 0));
          setStepError("");
        }
      })
      .catch((e: Error) => {
        if (active) {
          // 步骤数读取失败不得伪装成「0 步」：显式报错，编辑弹窗显示「未知」。
          setStepCount(null);
          setStepError(e.message || "读取复现步骤失败");
        }
      });
    return () => {
      active = false;
    };
  }, [findingId, contextTask, reload]);

  async function mutate(action: () => Promise<FindingTraffic>) {
    if (busyRef.current) return;
    busyRef.current = true;
    setBusy(true);
    try {
      setData((await action()) as StepIndexedTraffic);
      setEditing(null);
      onChanged();
      toast.success("流量证据已更新");
    } catch (e) {
      toast.error((e as Error).message);
      setReload((n) => n + 1);
    } finally {
      busyRef.current = false;
      setBusy(false);
    }
  }

  function move(index: number, delta: number) {
    if (!data) return;
    const ids = data.bindings.map((b) => b.id);
    [ids[index], ids[index + delta]] = [ids[index + delta], ids[index]];
    void mutate(() => api.orderFindingTraffic(findingId, ids, data.version, contextTask));
  }

  function renderBody(): React.ReactNode {
    if (loading && !data && !error) return <Skeleton className="h-28 w-full" />;
    if (!data) return null;
    if (data.bindings.length === 0) {
      return (
        <Empty>
          <EmptyHeader>
            <EmptyTitle>暂无关联流量</EmptyTitle>
            <EmptyDescription>可绑定正常对照、漏洞证明和补充验证请求。</EmptyDescription>
          </EmptyHeader>
        </Empty>
      );
    }
    return data.bindings.map((b, index) => (
      <div key={b.id} className="flex min-w-0 flex-col gap-2 rounded-md border p-3">
        <div className="flex flex-wrap items-center gap-2">
          <Badge variant="outline">
            {index + 1}. {ROLES[b.role]}
          </Badge>
          <Badge variant="outline" title="该绑定对应的复现步骤号；0 表示未映射（存量兼容）">
            {b.step_index && b.step_index > 0 ? `步骤 ${b.step_index}` : "未映射步骤"}
          </Badge>
          <Badge variant="secondary">
            {b.snapshot.method} · {b.snapshot.status}
          </Badge>
          <span className="text-xs text-muted-foreground">证据 #{b.id}</span>
        </div>
        <Button
          variant="link"
          className="h-auto justify-start p-0 text-left whitespace-normal"
          onClick={() => setPreview(b.id)}
        >
          <span className="break-all font-mono text-xs">{b.snapshot.url}</span>
        </Button>
        {b.note ? <p className="text-sm whitespace-pre-wrap">{b.note}</p> : null}
        <div className="flex flex-wrap items-center justify-between gap-2">
          <span className="text-xs text-muted-foreground">
            {new Date(b.snapshot.captured_at * 1000).toLocaleString("zh-CN")}
          </span>
          <div className="flex flex-wrap gap-1">
            <Button variant="outline" size="sm" onClick={() => setPreview(b.id)}>
              查看报文
            </Button>
            {!readOnly ? (
              <>
                <Button
                  variant="ghost"
                  size="sm"
                  disabled={busy}
                  onClick={() => {
                    setEditing(b);
                    setRole(b.role);
                    setNote(b.note);
                    setStep(String(b.step_index ?? 0));
                  }}
                >
                  编辑说明
                </Button>
                <Button
                  variant="ghost"
                  size="icon-sm"
                  aria-label={`上移证据 ${b.id}`}
                  disabled={busy || index === 0}
                  onClick={() => move(index, -1)}
                >
                  <ArrowUpIcon />
                </Button>
                <Button
                  variant="ghost"
                  size="icon-sm"
                  aria-label={`下移证据 ${b.id}`}
                  disabled={busy || index === data.bindings.length - 1}
                  onClick={() => move(index, 1)}
                >
                  <ArrowDownIcon />
                </Button>
                <Button
                  variant="ghost"
                  size="sm"
                  disabled={busy}
                  onClick={() =>
                    void mutate(() => api.removeFindingTraffic(findingId, b.id, data.version, contextTask))
                  }
                >
                  解除绑定
                </Button>
              </>
            ) : null}
          </div>
        </div>
      </div>
    ));
  }

  return (
    <>
      <Card>
        <CardHeader>
          <div className="flex flex-wrap items-center justify-between gap-2">
            <CardTitle>关联流量 {data ? `(${data.bindings.length})` : ""}</CardTitle>
            {!readOnly ? (
              <Button variant="outline" size="sm" disabled={!data || busy} onClick={() => setAdding(true)}>
                <PlusIcon data-icon="inline-start" />
                绑定流量
              </Button>
            ) : (
              <Badge variant="outline">继承证据 · 只读</Badge>
            )}
          </div>
          <CardDescription>按复现顺序组织请求与响应。清理原始流量后，已绑定证据仍然保留。</CardDescription>
        </CardHeader>
        <CardContent className="flex flex-col gap-3">
          {error ? (
            <Alert variant="destructive">
              <AlertDescription>
                关联流量读取失败：{error}
                <Button variant="link" onClick={() => setReload((n) => n + 1)}>
                  重试
                </Button>
              </AlertDescription>
            </Alert>
          ) : null}
          {stepError ? (
            <Alert variant="destructive">
              <AlertDescription>
                复现步骤数读取失败（未知）：{stepError}
                <Button variant="link" onClick={() => setReload((n) => n + 1)}>
                  重试
                </Button>
              </AlertDescription>
            </Alert>
          ) : null}
          {renderBody()}
        </CardContent>
      </Card>
      {adding && data ? (
        <TrafficPickerDialog
          findingId={findingId}
          contextTask={contextTask}
          bound={data.bindings}
          stepCount={stepCount ?? 0}
          onClose={() => setAdding(false)}
          onBound={() => {
            setReload((n) => n + 1);
            onChanged();
          }}
        />
      ) : null}
      <TrafficEvidenceViewer
        findingId={findingId}
        bindingId={preview}
        contextTask={contextTask}
        onClose={() => setPreview(null)}
      />
      <Dialog
        open={editing !== null}
        onOpenChange={(open) => {
          if (!open && !busy) setEditing(null);
        }}
      >
        <DialogContent>
          <DialogHeader>
            <DialogTitle>编辑流量证据</DialogTitle>
            <DialogDescription>说明这组请求/响应如何支持漏洞结论。</DialogDescription>
          </DialogHeader>
          <FieldGroup>
            <Field>
              <FieldLabel htmlFor="evidence-step">
                复现步骤{stepCount === null ? "（未知：读取失败，暂不可选步骤号）" : ""}
              </FieldLabel>
              <Select value={step} onValueChange={setStep} disabled={stepCount === null}>
                <SelectTrigger id="evidence-step">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectGroup>
                    <SelectItem value={NO_STEP}>不映射步骤（存量兼容）</SelectItem>
                    {Array.from({ length: stepCount ?? 0 }, (_, i) => String(i + 1)).map((value) => (
                      <SelectItem key={value} value={value}>
                        步骤 {value}
                      </SelectItem>
                    ))}
                  </SelectGroup>
                </SelectContent>
              </Select>
            </Field>
            <Field>
              <FieldLabel htmlFor="evidence-role">用途</FieldLabel>
              <Select value={role} onValueChange={(v) => setRole(v as TrafficEvidenceRole)}>
                <SelectTrigger id="evidence-role">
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
              <FieldLabel htmlFor="evidence-note">证据说明</FieldLabel>
              <Textarea id="evidence-note" value={note} onChange={(e) => setNote(e.target.value)} />
            </Field>
          </FieldGroup>
          <DialogFooter>
            <Button variant="outline" disabled={busy} onClick={() => setEditing(null)}>
              取消
            </Button>
            <Button
              disabled={busy || !editing || !data}
              onClick={() => {
                if (editing && data) {
                  const fields = { role, note, step_index: Number(step) || 0 };
                  void mutate(() => api.editFindingTraffic(findingId, editing.id, data.version, fields, contextTask));
                }
              }}
            >
              保存说明
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </>
  );
}
