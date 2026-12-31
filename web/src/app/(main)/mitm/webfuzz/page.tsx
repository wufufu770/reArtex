"use client";

// L-04（0.15.242）WebFuzz 发包工作台：改包重放 + PNG 证据 + 重放历史。
// 入口：MITM 中心流量行「发到 WebFuzz」（带 project/flow 参数）或直接进入。
// 重放永远走项目代理的受控出口——代理没启动时后端 409，这里把话说明白；
// 目标不在项目范围内时后端 403 且不落任何发包记录。

import * as React from "react";

import { ImageDownIcon, Loader2Icon, PlayIcon } from "lucide-react";
import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { Label } from "@/components/ui/label";
import { Textarea } from "@/components/ui/textarea";
import { api, extractBlobHash, replaceTruncatedBody } from "@/lib/api";
import type { ReplayFlow } from "@/lib/types";

import { TrafficNav } from "../../function/traffic/_components/traffic-nav";

function statusTone(code: number): "default" | "destructive" | "secondary" | "outline" {
  if (code >= 500) return "destructive";
  if (code >= 400) return "secondary";
  return "default";
}

export default function WebfuzzPage() {
  const [projects, setProjects] = React.useState<{ id: number; name: string }[]>([]);
  const [projectID, setProjectID] = React.useState<number>(0);
  // 来源流量 id（MITM 行「发到 WebFuzz」的 ?flow=）：重放必须回传，后端据此取来源协议。
  const [flowId, setFlowId] = React.useState<string>("");
  const [request, setRequest] = React.useState("");
  const [replaying, setReplaying] = React.useState(false);
  const [lastResult, setLastResult] = React.useState<{
    id: number;
    status_code: number;
    resp_len: number;
    error?: string;
  } | null>(null);
  const [history, setHistory] = React.useState<ReplayFlow[]>([]);
  const [capturing, setCapturing] = React.useState<number>(0);
  const [captureURL, setCaptureURL] = React.useState<string>("");
  const [captureTitle, setCaptureTitle] = React.useState<string>("");

  const loadProjects = React.useCallback(() => {
    api
      .personalProjects()
      .then((rows) => {
        setProjects(rows);
        const fromQuery = Number(new URLSearchParams(window.location.search).get("project")) || 0;
        setProjectID((cur) => cur || fromQuery || rows[0]?.id || 0);
      })
      .catch((e) => toast.error(`读取项目列表失败：${(e as Error).message}`));
  }, []);

  const loadHistory = React.useCallback((pid: number) => {
    if (!pid) return;
    api
      .webfuzzReplays(pid)
      .then((r) => setHistory(r.items))
      .catch((e) => toast.error(`读取重放历史失败：${(e as Error).message}`));
  }, []);

  // 来源正文若含 @blob 指针，必须从项目 blob 端点取完整正文；
  // 绝不能把 "…[truncated] @blob sha256:..." 当真实请求体发出去。
  const resolveFullRequest = React.useCallback(
    async (pid: number, raw: string, taskId: number): Promise<string | null> => {
      const hash = extractBlobHash(raw);
      if (!hash) return raw;
      try {
        if (!taskId) throw new Error("该流量没有任务归属，禁止下载正文");
        const blob = await api.mitmFlowBlob(pid, hash, taskId);
        const full = replaceTruncatedBody(raw, await blob.text());
        if (extractBlobHash(full)) throw new Error("取回的正文仍含截断指针");
        toast.info("来源请求正文超过内联阈值，已从 blob 取回完整正文");
        return full;
      } catch (e) {
        toast.error(`完整正文取回失败（已阻止发送 @blob 截断标记）：${(e as Error).message}`);
        return null;
      }
    },
    [],
  );

  // 带来源流量进入：拉取该条流量的原文做改包底稿，并记住 flow_id 供重放还原协议。
  React.useEffect(() => {
    const sp = new URLSearchParams(window.location.search);
    const pid = Number(sp.get("project")) || 0;
    const flow = sp.get("flow") ?? "";
    if (!flow) return;
    setFlowId(flow);
    if (!pid) return;
    api
      .mitmFlowDetail(pid, flow)
      .then(async (d) => {
        const full = await resolveFullRequest(pid, d.req, d.task_id);
        if (full !== null) setRequest(full);
      })
      .catch((e) => toast.error(`读取来源流量失败：${(e as Error).message}`));
  }, [resolveFullRequest]);

  React.useEffect(() => {
    loadProjects();
  }, [loadProjects]);

  React.useEffect(() => {
    if (projectID) loadHistory(projectID);
  }, [projectID, loadHistory]);

  async function replay() {
    if (!projectID) {
      toast.error("先选择项目");
      return;
    }
    if (!request.trim()) {
      toast.error("请求原文为空——填入要发的包（方法 + 路径 + Host 头 + 体）");
      return;
    }
    // 禁止把截断预览 / @blob 标记当作真实 payload 发送：先尝试取回完整正文。
    // replay 手上没有来源流量的任务归属：正文若仍含 @blob 指针，resolveFullRequest 会按
    // 既有 fail-closed（!taskId 即抛错）拒绝发送，不会把截断标记当真实 payload 发出去。
    const payload = await resolveFullRequest(projectID, request, 0);
    if (payload === null) return;
    if (extractBlobHash(payload)) {
      toast.error("请求原文仍含 @blob 截断标记，已阻止发送");
      return;
    }
    setRequest(payload);
    setReplaying(true);
    setLastResult(null);
    try {
      const r = await api.webfuzzReplay(projectID, payload, flowId || undefined);
      setLastResult(r);
      if (r.error) {
        toast.error(`发包失败（已记录尝试）：${r.error}`);
      } else {
        toast.success(`重放完成：状态 ${r.status_code}，响应 ${r.resp_len} 字节`);
      }
      loadHistory(projectID);
    } catch (e) {
      toast.error(`重放失败：${(e as Error).message}`);
    } finally {
      setReplaying(false);
    }
  }

  async function capture(row: ReplayFlow) {
    setCapturing(row.id);
    try {
      await api.webfuzzCapture(row.id);
      const url = await api.webfuzzCaptureImage(row.id);
      setCaptureURL(url);
      setCaptureTitle(`重放 #${row.id} · 状态 ${row.status_code}`);
      loadHistory(projectID);
    } catch (e) {
      toast.error(`出图失败：${(e as Error).message}`);
    } finally {
      setCapturing(0);
    }
  }

  return (
    <div className="flex flex-1 flex-col gap-4 md:gap-6">
      <div className="mb-4">
        <TrafficNav current="webfuzz" />
      </div>
      <div className="flex flex-wrap items-start justify-between gap-4">
        <div>
          <h1 className="font-semibold text-xl tracking-tight">WebFuzz 发包工作台</h1>
          <p className="text-muted-foreground text-sm">
            改包重放走项目代理的受控出口 · 目标必须在项目范围内（范围外 403，不落发包记录）
          </p>
        </div>
        <div className="flex items-center gap-2">
          <select
            aria-label="选择项目"
            className="h-9 rounded-md border border-input bg-background px-3 text-sm"
            value={projectID || ""}
            onChange={(e) => {
              setProjectID(Number(e.target.value));
              setFlowId("");
              setRequest("");
              setLastResult(null);
            }}
          >
            {projects.length === 0 && <option value="">（暂无项目）</option>}
            {projects.map((p) => (
              <option key={p.id} value={p.id}>
                {p.name}
              </option>
            ))}
          </select>
          <Button variant="outline" onClick={() => window.location.assign("/mitm")}>
            返回 MITM 中心
          </Button>
        </div>
      </div>

      <Card className="gap-3">
        <CardHeader>
          <CardTitle className="flex flex-wrap items-center gap-2 text-base">
            改包编辑器
            {flowId && (
              <Badge variant="outline" className="font-mono text-[11px]">
                来源流量 {flowId}（按来源协议重放）
              </Badge>
            )}
          </CardTitle>
        </CardHeader>
        <CardContent className="grid gap-3">
          <div className="grid gap-2">
            <Label htmlFor="wf-req">请求原文（HTTP 报文格式）</Label>
            <Textarea
              id="wf-req"
              className="min-h-[220px] font-mono text-xs"
              placeholder={
                "POST /login HTTP/1.1\r\nHost: target.example\r\nContent-Type: application/x-www-form-urlencoded\r\n\r\nuser=admin&pass=guess"
              }
              value={request}
              onChange={(e) => setRequest(e.target.value)}
            />
          </div>
          <div className="flex items-center gap-3">
            <Button onClick={replay} disabled={replaying || !projectID}>
              {replaying ? <Loader2Icon className="animate-spin" /> : <PlayIcon />}
              {replaying ? "重放中…" : "重放"}
            </Button>
            {lastResult && (
              <>
                <Badge variant={lastResult.error ? "destructive" : statusTone(lastResult.status_code)}>
                  {lastResult.error ? "发送失败" : `HTTP ${lastResult.status_code}`}
                </Badge>
                <span className="text-muted-foreground text-xs">
                  重放 #{lastResult.id} · 响应 {lastResult.resp_len} 字节
                </span>
              </>
            )}
          </div>
        </CardContent>
      </Card>

      <Card className="gap-3">
        <CardHeader>
          <CardTitle className="text-base">重放历史（新→旧，最多 200 条）</CardTitle>
        </CardHeader>
        <CardContent>
          <div className="grid gap-1">
            <div className="grid grid-cols-[70px_90px_1fr_90px_110px] gap-2 px-2 text-muted-foreground text-xs">
              <span>时间</span>
              <span>状态</span>
              <span>请求首行</span>
              <span className="text-right">长度</span>
              <span className="text-right">操作</span>
            </div>
            {history.length === 0 && (
              <p className="py-8 text-center text-muted-foreground text-sm">
                还没有重放记录——上面改一个参数发出去试试。
              </p>
            )}
            {history.map((row) => {
              let capLabel = "存 PNG 证据";
              if (capturing === row.id) capLabel = "出图中";
              else if (row.capture_png) capLabel = "看证据";
              return (
                <div
                  key={row.id}
                  className="grid grid-cols-[70px_90px_1fr_90px_110px] items-center gap-2 rounded-md px-2 py-1.5 text-xs"
                >
                  <span className="text-muted-foreground">
                    {row.created_at ? new Date(row.created_at).toLocaleTimeString() : ""}
                  </span>
                  <span>
                    <Badge variant={row.status_code === 0 ? "destructive" : statusTone(row.status_code)}>
                      {row.status_code === 0 ? "失败" : row.status_code}
                    </Badge>
                  </span>
                  <span className="truncate font-mono" title={row.request}>
                    {row.request.split("\n")[0]}
                  </span>
                  <span className="text-right text-muted-foreground">{row.resp_len}</span>
                  <span className="flex justify-end gap-1">
                    <Button
                      size="sm"
                      variant="outline"
                      disabled={capturing === row.id}
                      onClick={() => void capture(row)}
                    >
                      <ImageDownIcon />
                      {capLabel}
                    </Button>
                  </span>
                </div>
              );
            })}
          </div>
        </CardContent>
      </Card>

      {captureURL && (
        <Card className="gap-3">
          <CardHeader>
            <CardTitle className="text-base">{captureTitle}</CardTitle>
          </CardHeader>
          <CardContent>
            {/* biome-ignore lint/performance/noImgElement: 证据图是后端 PNG 的 blob objectURL，next/image 不接受 blob: src */}
            <img src={captureURL} alt={captureTitle} className="max-w-full rounded-md border" />
          </CardContent>
        </Card>
      )}
    </div>
  );
}
