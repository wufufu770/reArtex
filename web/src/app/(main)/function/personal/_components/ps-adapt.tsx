"use client";

// PA-DUET-8「我的 PS」编译校验器前端（并入今日视图，不新增导航项）。
// 粘贴 → POST /personal/ps/validate 只读预览三段（可映射 / 不可映射 / 需人工确认）
// → 人工逐条确认后写既有受控端点（preferences / objectives / routines）；
// 无自由文本 system prompt 输入框，原文不落库、不喂 planner/worker、不调 LLM。

import * as React from "react";

import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { NativeSelect, NativeSelectOption } from "@/components/ui/native-select";
import { ApiError, http } from "@/lib/api";

type PSAdaptItem = {
  bucket: string;
  kind: string;
  target: string;
  label: string;
  reason: string;
  evidence?: string;
  endpoint?: string;
  payload?: Record<string, unknown>;
  deep_link?: string;
};

type PSAdaptReport = {
  mappable: PSAdaptItem[];
  unmappable: PSAdaptItem[];
  needs_manual_review: PSAdaptItem[];
  buckets: Record<string, number>;
  requires_manual: boolean;
  raw_text_stored: boolean;
  writes_performed: number;
  llm_used: boolean;
  notes: string;
};

type ProjectOption = { id: number; name: string };

function errText(e: unknown): string {
  return e instanceof ApiError ? `HTTP ${e.status}：${e.message}` : (e as Error).message;
}

export function PSAdapt() {
  const [text, setText] = React.useState("");
  const [report, setReport] = React.useState<PSAdaptReport | null>(null);
  const [error, setError] = React.useState("");
  const [validating, setValidating] = React.useState(false);
  const [confirmed, setConfirmed] = React.useState<Record<number, boolean>>({});
  const [confirming, setConfirming] = React.useState<Record<number, boolean>>({});
  const confirmingRef = React.useRef<Record<number, boolean>>({});
  const [projects, setProjects] = React.useState<ProjectOption[]>([]);
  const [projectsError, setProjectsError] = React.useState("");
  const [projectId, setProjectId] = React.useState("");
  const mountedRef = React.useRef(true);
  const projectsSeqRef = React.useRef(0);
  const validateSeqRef = React.useRef(0);
  const validatingRef = React.useRef(false);
  React.useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

  const loadProjects = React.useCallback(async () => {
    const seq = ++projectsSeqRef.current;
    try {
      const r = await http<{ projects: unknown[] }>("/personal/projects");
      if (!mountedRef.current || seq !== projectsSeqRef.current) return;
      const out: ProjectOption[] = [];
      for (const raw of r.projects ?? []) {
        const p = (raw ?? {}) as Partial<ProjectOption>;
        if (typeof p.id === "number" && typeof p.name === "string") {
          out.push({ id: p.id, name: p.name });
        }
      }
      setProjects(out);
      setProjectId((cur) => {
        if (cur && out.some((p) => String(p.id) === cur)) return cur;
        return out[0] ? String(out[0].id) : "";
      });
      setProjectsError("");
    } catch (e) {
      if (!mountedRef.current || seq !== projectsSeqRef.current) return;
      setProjects([]);
      setProjectsError(errText(e));
    }
  }, []);

  React.useEffect(() => {
    void loadProjects();
  }, [loadProjects]);

  const validate = async () => {
    if (validatingRef.current) return;
    validatingRef.current = true;
    const seq = ++validateSeqRef.current;
    setValidating(true);
    setError("");
    try {
      const r = await http<PSAdaptReport>("/personal/ps/validate", {
        method: "POST",
        body: JSON.stringify({ text }),
      });
      if (!mountedRef.current || seq !== validateSeqRef.current) return;
      setReport(r);
      setConfirmed({});
      setConfirming({});
      confirmingRef.current = {};
    } catch (e) {
      if (!mountedRef.current || seq !== validateSeqRef.current) return;
      setReport(null);
      setError(errText(e));
    } finally {
      validatingRef.current = false;
      if (mountedRef.current && seq === validateSeqRef.current) setValidating(false);
    }
  };

  const confirmItem = async (idx: number, item: PSAdaptItem) => {
    if (confirming[idx] || confirmed[idx]) return;
    if (confirmingRef.current[idx]) return;
    if (!item.endpoint || !item.payload) return;
    if (item.kind === "objective_criterion" && !projectId) {
      toast.error("请先选择要挂靠的渗透测试项目");
      return;
    }
    const seq = validateSeqRef.current;
    setConfirming((prev) => ({ ...prev, [idx]: true }));
    confirmingRef.current = { ...confirmingRef.current, [idx]: true };
    try {
      if (item.endpoint === "/api/personal/preferences") {
        await http("/personal/preferences", {
          method: "PUT",
          body: JSON.stringify(item.payload),
        });
      } else if (item.endpoint === "/api/personal/routines") {
        await http("/personal/routines", {
          method: "POST",
          body: JSON.stringify(item.payload),
        });
      } else if (item.endpoint === "/api/personal/objectives") {
        await http("/personal/objectives", {
          method: "POST",
          body: JSON.stringify({
            project_id: Number(projectId),
            title: item.payload.title ?? "人工确认的目标",
            criterion: item.payload.criterion ?? "",
          }),
        });
      } else {
        toast.error("该建议不支持直接确认，请到对应受控页面人工处理");
        return;
      }
      if (!mountedRef.current || seq !== validateSeqRef.current) return;
      setConfirmed((prev) => ({ ...prev, [idx]: true }));
      toast.success("已通过既有受控端点写入并落审计链");
    } catch (e) {
      if (mountedRef.current && seq === validateSeqRef.current) toast.error(`写入失败：${errText(e)}`);
    } finally {
      const next = { ...confirmingRef.current };
      delete next[idx];
      confirmingRef.current = next;
      if (mountedRef.current && seq === validateSeqRef.current) {
        setConfirming((prev) => ({ ...prev, [idx]: false }));
      }
    }
  };

  return (
    <Card className="mt-4">
      <CardHeader className="pb-2">
        <CardTitle className="text-base">我的 PS · 编译校验（只读预览）</CardTitle>
        <p className="text-muted-foreground text-xs">
          粘贴个人偏好/工作习惯描述做确定性编译校验；原文不落库、不喂 planner/worker、不调 LLM，
          确认后逐条走既有白名单端点与审计链。不提供自由文本指令框。
        </p>
      </CardHeader>
      <CardContent className="flex flex-col gap-3 text-sm">
        <textarea
          className="min-h-24 w-full rounded-md border bg-background px-3 py-2 text-sm"
          placeholder="例如：报告语言=zh。优先复测严重度设为 high。每天检查阻塞委派。"
          value={text}
          onChange={(e) => setText(e.target.value)}
          aria-label="我的 PS 文本（只读校验）"
        />
        <div className="flex flex-wrap items-center gap-2">
          <Button size="sm" disabled={validating || !text.trim()} onClick={() => void validate()}>
            {validating ? "校验中…" : "确定性校验"}
          </Button>
          {projects.length > 0 && (
            <div className="flex items-center gap-1 text-muted-foreground text-xs">
              目标标准挂靠项目：
              <NativeSelect
                size="sm"
                value={projectId}
                onChange={(e) => setProjectId(e.target.value)}
                aria-label="目标标准挂靠项目"
              >
                {projects.map((p) => (
                  <NativeSelectOption key={p.id} value={String(p.id)}>
                    {p.name}
                  </NativeSelectOption>
                ))}
              </NativeSelect>
            </div>
          )}
        </div>

        {projectsError && (
          <div className="flex flex-wrap items-center gap-2 text-destructive">
            <span>项目列表读取失败：{projectsError}</span>
            <Button size="sm" variant="outline" onClick={() => void loadProjects()}>
              重试
            </Button>
          </div>
        )}

        {error && <div className="text-destructive">校验失败：{error}</div>}

        {report && (
          <div className="flex flex-col gap-3">
            <div className="flex flex-wrap items-center gap-2 text-muted-foreground text-xs">
              <Badge variant="outline">可映射 {report.buckets.mappable ?? 0}</Badge>
              <Badge variant="outline">不可映射 {report.buckets.unmappable ?? 0}</Badge>
              <Badge variant={report.requires_manual ? "destructive" : "secondary"}>
                需人工确认 {report.buckets.needs_manual_review ?? 0}
              </Badge>
              <span>原文落库：否 · LLM 调用：否 · 自动写入：0</span>
            </div>

            <div>
              <div className="mb-1 font-medium">可映射（逐条人工确认后写既有受控端点）</div>
              <div className="flex flex-col gap-1">
                {report.mappable.length === 0 && <div className="text-muted-foreground text-xs">（无）</div>}
                {report.mappable.map((item, idx) => (
                  <div
                    key={`${item.kind}|${item.target}|${item.evidence ?? ""}|${item.reason}`}
                    className="flex flex-wrap items-center justify-between gap-2 rounded-md border px-3 py-2"
                  >
                    <div className="min-w-0">
                      <div className="flex flex-wrap items-center gap-2">
                        <span className="font-medium">{item.label}</span>
                        <Badge variant="outline" className="font-mono text-[11px]">
                          {item.target}
                        </Badge>
                        {confirming[idx] && <Badge variant="outline">写入中…</Badge>}
                        {confirmed[idx] && <Badge>已确认写入</Badge>}
                      </div>
                      <div className="text-muted-foreground text-xs">{item.reason}</div>
                      {item.evidence && (
                        <div className="truncate text-muted-foreground text-xs" title={item.evidence}>
                          片段：{item.evidence}
                        </div>
                      )}
                    </div>
                    <Button
                      size="sm"
                      variant="outline"
                      disabled={confirming[idx] || confirmed[idx] || !item.endpoint}
                      onClick={() => void confirmItem(idx, item)}
                    >
                      {confirming[idx] ? "写入中…" : "确认写入"}
                    </Button>
                  </div>
                ))}
              </div>
            </div>

            <div>
              <div className="mb-1 font-medium">不可映射</div>
              <div className="flex flex-col gap-1 rounded-md border p-2 text-xs">
                {report.unmappable.length === 0 && <div className="text-muted-foreground">（无）</div>}
                {report.unmappable.map((item) => (
                  <div key={`unmappable|${item.evidence ?? ""}|${item.reason}`} className="text-muted-foreground">
                    {item.label}：{item.evidence || item.reason}
                  </div>
                ))}
              </div>
            </div>

            <div>
              <div className="mb-1 font-medium">需人工确认 / 禁止项</div>
              <div className="flex flex-col gap-1 rounded-md border border-amber-500/40 p-2 text-xs">
                {report.needs_manual_review.length === 0 && <div className="text-muted-foreground">（无）</div>}
                {report.needs_manual_review.map((item) => (
                  <div
                    key={`manual|${item.evidence ?? ""}|${item.reason}`}
                    className="flex flex-wrap items-center gap-2"
                  >
                    <Badge variant={item.kind === "prohibited" ? "destructive" : "outline"}>{item.label}</Badge>
                    <span>{item.reason}</span>
                    {item.evidence && <span className="truncate text-muted-foreground">片段：{item.evidence}</span>}
                  </div>
                ))}
              </div>
            </div>
            <div className="text-muted-foreground text-xs">{report.notes}</div>
          </div>
        )}
      </CardContent>
    </Card>
  );
}
