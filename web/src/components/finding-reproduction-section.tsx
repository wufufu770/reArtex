"use client";

import * as React from "react";

import { HttpCodeBlock } from "@/components/http-code-block";
import { TrafficEvidenceViewer } from "@/components/traffic-evidence-viewer";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { api } from "@/lib/api";
import type { FindingTraffic, FindingTrafficBinding, ReproBindingCheck, ReproRecipe, ReproStep } from "@/lib/types";

// 复现配方类型由 lib/types.ts 统一定义，此处保留再导出以兼容既有调用方。
export type { ReproRecipe, ReproStep };

function checkBadge(c: ReproBindingCheck): { variant: "secondary" | "destructive" | "outline"; text: string } {
  if (c.code === "matched") return { variant: "secondary", text: `一致 · 绑定 #${c.binding_id}` };
  if (c.code === "mismatch") return { variant: "destructive", text: `不一致 · 绑定 #${c.binding_id}` };
  return { variant: "outline", text: "不适用" };
}

export function FindingReproductionSection({
  findingId,
  reproduction,
  contextTask,
}: {
  findingId: string;
  reproduction?: ReproRecipe | null;
  contextTask?: string;
}) {
  const [traffic, setTraffic] = React.useState<FindingTraffic | null>(null);
  const [bindingError, setBindingError] = React.useState("");
  const [reload, setReload] = React.useState(0);
  const [preview, setPreview] = React.useState<string | null>(null);

  // biome-ignore lint/correctness/useExhaustiveDependencies: reload is an explicit retry token.
  React.useEffect(() => {
    if (!reproduction) return;
    let active = true;
    setTraffic(null);
    setBindingError("");
    api
      .findingTraffic(findingId, contextTask)
      .then((value) => {
        if (active) setTraffic(value);
      })
      .catch((e: Error) => {
        if (active) {
          setTraffic(null);
          setBindingError(e.message || "读取失败");
        }
      });
    return () => {
      active = false;
    };
  }, [findingId, contextTask, reproduction, reload]);

  if (!reproduction) return null;
  const prerequisites = reproduction.prerequisites ?? [];
  const steps = reproduction.steps ?? [];
  if (!reproduction.entry_point && prerequisites.length === 0 && steps.length === 0) return null;

  const bindings = traffic?.bindings ?? [];
  const checks = traffic?.repro_binding_checks ?? [];

  function stepBindings(stepNumber: number, stepIdx: number): FindingTrafficBinding[] {
    const mapped = bindings.filter((b) => (b.step_index ?? 0) === stepNumber);
    if (mapped.length > 0) return mapped;
    // 存量 step_index=0 兼容：按只读一致性提示提供打开入口（matched 仅作提示，非验证通过）。
    const suggested = checks.filter((c) => c.step_index === stepIdx && c.code === "matched" && c.binding_id !== "0");
    return bindings.filter((b) => suggested.some((c) => c.binding_id === b.id));
  }

  return (
    <Card>
      <CardHeader>
        <CardTitle className="text-sm">复现过程</CardTitle>
        <CardDescription>
          按入口点、前置条件与步骤逐字展示配方；一致性徽章为只读比对提示，不代表已验证。
        </CardDescription>
      </CardHeader>
      <CardContent className="flex flex-col gap-4">
        {bindingError && (
          <div className="flex flex-wrap items-center justify-between gap-2 rounded-md border border-destructive/40 bg-destructive/5 px-3 py-2 text-xs">
            <span className="text-destructive">读取绑定失败：{bindingError}</span>
            <Button size="sm" variant="outline" className="h-6" onClick={() => setReload((n) => n + 1)}>
              重试
            </Button>
          </div>
        )}
        {reproduction.entry_point ? (
          <div className="flex flex-col gap-1">
            <span className="text-xs text-muted-foreground">入口点</span>
            <code className="break-all font-mono text-xs">{reproduction.entry_point}</code>
          </div>
        ) : null}
        {prerequisites.length > 0 ? (
          <div className="flex flex-col gap-1">
            <span className="text-xs text-muted-foreground">前置条件</span>
            <ul className="list-disc space-y-1 pl-5 text-sm">
              {prerequisites.map((item) => (
                <li key={item} className="whitespace-pre-wrap">
                  {item}
                </li>
              ))}
            </ul>
          </div>
        ) : null}
        {steps.map((step, idx) => {
          const stepNo = idx + 1;
          const stepChecks = checks.filter((c) => c.step_index === idx);
          const bound = stepBindings(stepNo, idx);
          return (
            <div key={stepNo} className="flex flex-col gap-2 rounded-md border p-3">
              <div className="flex flex-wrap items-center gap-2">
                <Badge variant="outline">步骤 {stepNo}</Badge>
                {stepChecks.map((c) => {
                  const badge = checkBadge(c);
                  return (
                    <Badge
                      key={`${c.step_index}-${c.binding_id}-${c.code}`}
                      variant={badge.variant}
                      title={`${c.reason}（只读比对提示，不代表已验证）`}
                    >
                      {badge.text}
                    </Badge>
                  );
                })}
              </div>
              {step.expected ? (
                <p className="text-sm whitespace-pre-wrap">
                  <span className="text-xs text-muted-foreground">预期：</span>
                  {step.expected}
                </p>
              ) : null}
              {step.proves ? (
                <p className="text-sm whitespace-pre-wrap">
                  <span className="text-xs text-muted-foreground">证明：</span>
                  {step.proves}
                </p>
              ) : null}
              {step.request ? <HttpCodeBlock raw={step.request} className="mx-0 my-0 max-h-80" /> : null}
              {step.response ? <HttpCodeBlock raw={step.response} className="mx-0 my-0 max-h-80" /> : null}
              {bound.length > 0 ? (
                <div className="flex flex-wrap items-center gap-2">
                  {bound.map((b) => (
                    <Button key={b.id} variant="outline" size="sm" onClick={() => setPreview(b.id)}>
                      打开已绑定流量 #{b.id} · {b.snapshot.method} {b.snapshot.url}
                    </Button>
                  ))}
                </div>
              ) : null}
            </div>
          );
        })}
      </CardContent>
      <TrafficEvidenceViewer
        findingId={findingId}
        bindingId={preview}
        contextTask={contextTask}
        onClose={() => setPreview(null)}
      />
    </Card>
  );
}
