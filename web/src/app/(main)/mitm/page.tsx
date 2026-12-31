"use client";

// L-04（0.15.242）MITM 中心：为渗透项目一键启停专属显式代理 + CA 安装指引 +
// 实时流量表。选中一条流量可看完整请求/响应原文，或一键发到 WebFuzz 工作台改包
// 重放（/mitm/webfuzz）。范围口径：代理只放行项目委派任务 scope 内的目标
// （未归属流量走项目范围通道，范围外一律 403 并留痕）。

import * as React from "react";

import {
  CheckIcon,
  CopyIcon,
  DownloadIcon,
  PlayIcon,
  RefreshCwIcon,
  SendIcon,
  SquareIcon,
  WaypointsIcon,
} from "lucide-react";
import { toast } from "sonner";

import { HttpCodeBlock } from "@/components/http-code-block";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { Input } from "@/components/ui/input";
import { Sheet, SheetContent, SheetDescription, SheetHeader, SheetTitle } from "@/components/ui/sheet";
import { ApiError, api, sseUrl } from "@/lib/api";
import type { MitmFlow, MitmStatus } from "@/lib/types";
import { copyText } from "@/lib/utils";
import { visibleSetInterval } from "@/lib/visible-interval";

import { TrafficNav } from "../function/traffic/_components/traffic-nav";

type ProjectRow = { id: number; name: string; status: string };

// /flows 分页 size 与 SSE 实时追加上限统一，避免 10s 轮询只取 50 条截断 SSE 累积。
const MITM_FLOW_LIMIT = 50;

function fmtTime(unix?: number): string {
  if (!unix) return "";
  return new Date(unix * 1000).toLocaleTimeString();
}

function maskToken(token: string): string {
  if (!token) return "";
  if (token.length <= 8) return `${token.slice(0, 2)}••••`;
  return `${token.slice(0, 6)}••••${token.slice(-4)}`;
}

export default function MitmPage() {
  const [projects, setProjects] = React.useState<ProjectRow[]>([]);
  const [projectID, setProjectID] = React.useState<number>(0);
  const [status, setStatus] = React.useState<MitmStatus | null>(null);
  const [flows, setFlows] = React.useState<MitmFlow[]>([]);
  const [hostFilter, setHostFilter] = React.useState("");
  // 输入框值（每键更新）与已应用的 host 过滤（点「应用」或回车才更新）分离，
  // 避免打字触发 SSE 重连。
  const [appliedHost, setAppliedHost] = React.useState("");
  const [busy, setBusy] = React.useState(false);
  const [copiedTaskID, setCopiedTaskID] = React.useState<number | null>(null);
  const [detail, setDetail] = React.useState<{ flow: MitmFlow; req: string; resp: string; task_id: number } | null>(
    null,
  );
  const statusSeqRef = React.useRef(0);
  const flowsSeqRef = React.useRef(0);
  const detailSeqRef = React.useRef(0);
  const projectIDRef = React.useRef(projectID);
  const appliedHostRef = React.useRef("");
  React.useEffect(() => {
    projectIDRef.current = projectID;
  }, [projectID]);

  const loadProjects = React.useCallback(() => {
    api
      .personalProjects()
      .then((rows) => {
        setProjects(rows);
        setProjectID((cur) => cur || rows[0]?.id || 0);
      })
      .catch((e) => toast.error(`读取项目列表失败：${(e as Error).message}`));
  }, []);

  const loadFlows = React.useCallback((pid: number, host: string) => {
    if (!pid) return;
    const seq = ++flowsSeqRef.current;
    api
      .mitmFlows(pid, host, 0, MITM_FLOW_LIMIT)
      .then((r) => {
        if (seq === flowsSeqRef.current) setFlows(r.items);
      })
      .catch((e) => {
        if (seq !== flowsSeqRef.current) return;
        // 代理停止时 /flows 返回 404 是预期时序事实，不弹报错与「启动代理后…」空态矛盾。
        if (e instanceof ApiError && e.status === 404) {
          setFlows([]);
          setStatus((s) => (s ? { ...s, running: false } : s));
          return;
        }
        toast.error(`读取流量失败：${(e as Error).message}`);
      });
  }, []);

  const loadStatus = React.useCallback(
    (pid: number) => {
      if (!pid) return;
      const seq = ++statusSeqRef.current;
      api
        .mitmStatus(pid)
        .then((s) => {
          if (seq !== statusSeqRef.current || pid !== projectIDRef.current) return;
          setStatus(s);
          // 只有代理在跑才读 /flows；未运行时维持空态，不触发 404 toast。
          if (s.running) loadFlows(pid, appliedHostRef.current);
          else setFlows([]);
        })
        .catch((e) => {
          if (seq === statusSeqRef.current) toast.error(`读取代理状态失败：${(e as Error).message}`);
        });
    },
    [loadFlows],
  );

  React.useEffect(() => {
    loadProjects();
  }, [loadProjects]);

  React.useEffect(() => {
    // 切项目时立即作废旧序号并清空上一个项目的状态：否则 A 的迟到状态会覆盖 B，
    // 甚至据 A 的 running 给 B 建错 SSE；host 过滤与令牌复制态也一并复位。
    statusSeqRef.current += 1;
    flowsSeqRef.current += 1;
    detailSeqRef.current += 1;
    setStatus(null);
    setFlows([]);
    setDetail(null);
    setCopiedTaskID(null);
    setHostFilter("");
    setAppliedHost("");
    appliedHostRef.current = "";
    if (!projectID) return;
    loadStatus(projectID);
  }, [projectID, loadStatus]);

  // 代理运行中：SSE 实时追加新流量 + 10s 兜底轮询（SSE 断链也不丢列表）。
  // 只依赖 appliedHost：输入框逐键变化不会重连 SSE。
  const running = !!status?.running;
  React.useEffect(() => {
    if (!projectID || !running) return;
    const es = new EventSource(sseUrl(`/api/mitm/projects/${projectID}/flows/stream`));
    es.onmessage = (ev) => {
      try {
        const m = JSON.parse(ev.data) as MitmFlow;
        // 与后端 /flows?host= 的精确匹配口径一致：过滤后不追加其它 host 的实时流量。
        const host = appliedHost.trim();
        if (host && m.host !== host) return;
        setFlows((rows) => (rows.some((r) => r.id === m.id) ? rows : [m, ...rows].slice(0, MITM_FLOW_LIMIT)));
      } catch {
        /* 心跳/半行忽略 */
      }
    };
    // 不在 onerror 里 close()：保留 EventSource 自带退避重连，另有 10s 轮询兜底。
    es.onerror = () => undefined;
    loadFlows(projectID, appliedHost);
    const timer = visibleSetInterval(() => loadFlows(projectID, appliedHost), 10_000);
    return () => {
      es.close();
      timer();
    };
  }, [projectID, running, appliedHost, loadFlows]);

  const applyHostFilter = () => {
    const host = hostFilter.trim();
    setHostFilter(host);
    setAppliedHost(host);
    appliedHostRef.current = host;
    if (projectID) loadFlows(projectID, host);
  };

  async function copyTaskToken(taskID: number, token: string) {
    if (!(await copyText(token))) {
      toast.error("复制失败，请手动选择令牌");
      return;
    }
    setCopiedTaskID(taskID);
    toast.success(`已复制任务 ${taskID} 令牌`);
    window.setTimeout(() => setCopiedTaskID((cur) => (cur === taskID ? null : cur)), 1500);
  }

  async function toggleProxy() {
    if (!projectID) return;
    const pid = projectID;
    setBusy(true);
    try {
      if (running) {
        await api.mitmStop(pid);
        if (pid !== projectIDRef.current) return;
        setStatus((s) => (s ? { ...s, running: false } : s));
        setFlows([]);
        toast.success("代理已停止");
      } else {
        const st = await api.mitmStart(pid);
        if (pid !== projectIDRef.current) return;
        setStatus(st);
        toast.success(`代理已启动：${st.proxy_addr}`);
      }
    } catch (e) {
      if (pid === projectIDRef.current) toast.error(`操作失败：${(e as Error).message}`);
    } finally {
      setBusy(false);
    }
  }

  async function openDetail(flow: MitmFlow) {
    if (!projectID) return;
    const pid = projectID;
    const seq = ++detailSeqRef.current;
    try {
      const d = await api.mitmFlowDetail(pid, flow.id);
      if (seq === detailSeqRef.current && pid === projectIDRef.current) {
        setDetail({ flow, req: d.req, resp: d.resp, task_id: d.task_id });
      }
    } catch (e) {
      if (seq === detailSeqRef.current) toast.error(`读取流量详情失败：${(e as Error).message}`);
    }
  }

  const cur = projects.find((p) => p.id === projectID);

  return (
    <div className="flex flex-1 flex-col gap-4 md:gap-6">
      <div className="mb-4">
        <TrafficNav current="mitm" />
      </div>
      <div className="flex flex-wrap items-start justify-between gap-4">
        <div>
          <h1 className="font-semibold text-xl tracking-tight">MITM 中心</h1>
          <p className="text-muted-foreground text-sm">
            为项目启动专属抓包代理 · 只放行项目范围内目标 · 改包重放去 WebFuzz 工作台
          </p>
        </div>
        <div className="flex items-center gap-2">
          <select
            aria-label="选择项目"
            className="h-9 rounded-md border border-input bg-background px-3 text-sm"
            value={projectID || ""}
            onChange={(e) => setProjectID(Number(e.target.value))}
          >
            {projects.length === 0 && <option value="">（暂无项目）</option>}
            {projects.map((p) => (
              <option key={p.id} value={p.id}>
                {p.name}
              </option>
            ))}
          </select>
          <Button
            variant="outline"
            size="icon"
            aria-label="刷新"
            onClick={() => {
              loadProjects();
              if (projectID) {
                loadStatus(projectID);
                if (running) loadFlows(projectID, appliedHostRef.current);
              }
            }}
          >
            <RefreshCwIcon />
          </Button>
          <Button onClick={toggleProxy} disabled={!projectID || busy} variant={running ? "destructive" : "default"}>
            {running ? <SquareIcon /> : <PlayIcon />}
            {running ? "停止代理" : "启动代理"}
          </Button>
        </div>
      </div>

      {projectID === 0 && (
        <Card>
          <CardContent className="py-10 text-center text-muted-foreground text-sm">
            还没有渗透项目——先到「渗透项目」页创建一个，再回到这里启动代理。
          </CardContent>
        </Card>
      )}

      {projectID > 0 && status?.running && (
        <Card className="gap-3">
          <CardHeader>
            <CardTitle className="flex flex-wrap items-center gap-2 text-base">
              <WaypointsIcon className="size-4 text-primary" />
              代理运行中
              <Badge variant="outline" className="font-mono">
                {status.proxy_addr}
              </Badge>
              <Badge variant="outline">启动于 {fmtTime(status.started_at)}</Badge>
            </CardTitle>
          </CardHeader>
          <CardContent className="grid gap-3 text-sm">
            <div className="flex flex-wrap items-center gap-3">
              <Button
                variant="outline"
                size="sm"
                onClick={() => void api.mitmDownloadCA(projectID).catch((e) => toast.error((e as Error).message))}
              >
                <DownloadIcon /> 下载 CA 证书
              </Button>
              <span className="text-muted-foreground">
                把浏览器/工具的 HTTP 代理指到 <span className="font-mono">{status.proxy_addr}</span>
                ，再安装上面的证书即可解密 HTTPS。 私钥永不下发——只有这张公钥证书。
              </span>
            </div>
            <div className="text-muted-foreground text-xs">
              出网口径：带任务身份的请求按该任务 scope
              放行（任务令牌见下）；不带身份的浏览器流量只在目标属于项目委派任务范围时放行， 范围外一律 403
              并留痕。当前委派任务：
              {(status.tasks ?? []).length === 0
                ? " 无（先到项目里委派任务，否则抓包只能看、走不出去）"
                : (status.tasks ?? []).map((t) => (
                    <span key={t.task_id} className="mr-2 inline-flex items-center gap-1 align-middle">
                      <Badge variant="outline" className="font-mono">
                        task {t.task_id} · token {maskToken(t.token)}
                      </Badge>
                      <Button
                        size="sm"
                        variant="ghost"
                        className="h-6 px-1.5 text-xs"
                        aria-label={`复制任务 ${t.task_id} 令牌`}
                        onClick={() => void copyTaskToken(t.task_id, t.token)}
                      >
                        {copiedTaskID === t.task_id ? (
                          <CheckIcon className="size-3" />
                        ) : (
                          <CopyIcon className="size-3" />
                        )}
                        {copiedTaskID === t.task_id ? "已复制" : "复制"}
                      </Button>
                    </span>
                  ))}
            </div>
          </CardContent>
        </Card>
      )}

      <Card className="gap-3">
        <CardHeader>
          <CardTitle className="flex flex-wrap items-center gap-3 text-base">
            实时流量
            {running ? (
              <Badge variant="outline">live</Badge>
            ) : (
              <Badge variant="outline">{projectID > 0 && status ? "代理未运行" : "未选择项目"}</Badge>
            )}
            <div className="flex items-center gap-1.5">
              <Input
                aria-label="按 host 过滤"
                placeholder="按 host 过滤（回车或点应用）"
                className="h-8 w-56"
                value={hostFilter}
                onChange={(e) => setHostFilter(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === "Enter") applyHostFilter();
                }}
              />
              <Button size="sm" variant="outline" className="h-8 text-xs" onClick={applyHostFilter}>
                应用
              </Button>
              {appliedHost && (
                <Button
                  size="sm"
                  variant="ghost"
                  className="h-8 text-xs"
                  onClick={() => {
                    setHostFilter("");
                    setAppliedHost("");
                    appliedHostRef.current = "";
                    if (projectID) loadFlows(projectID, "");
                  }}
                >
                  清除
                </Button>
              )}
            </div>
          </CardTitle>
        </CardHeader>
        <CardContent>
          <div className="grid gap-1">
            <div className="grid grid-cols-[70px_60px_1fr_70px_90px_150px] gap-2 px-2 text-muted-foreground text-xs">
              <span>时间</span>
              <span>方法</span>
              <span>URL</span>
              <span className="text-right">状态</span>
              <span className="text-right">长度</span>
              <span className="text-right">操作</span>
            </div>
            {flows.length === 0 && (
              <p className="py-8 text-center text-muted-foreground text-sm">
                {running
                  ? "还没有流量——把浏览器代理指到上面的地址访问目标，或在工作台重放一条。"
                  : "代理未运行；启动代理后这里会实时出现流经的请求。"}
              </p>
            )}
            {flows.map((f) => (
              /* biome-ignore lint/a11y/useSemanticElements: 行内还有「发到 WebFuzz」按钮，button 嵌 button 是无效 HTML；行级点击用 role=button + 键盘支持表达 */
              <div
                key={f.id}
                role="button"
                tabIndex={0}
                className="grid cursor-pointer grid-cols-[70px_60px_1fr_70px_90px_150px] items-center gap-2 rounded-md px-2 py-1.5 text-xs hover:bg-muted/60"
                onClick={() => void openDetail(f)}
                onKeyDown={(e) => {
                  if (e.key === "Enter" || e.key === " ") void openDetail(f);
                }}
              >
                <span className="text-muted-foreground">{fmtTime(f.ts)}</span>
                <span className="font-mono">{f.method}</span>
                <span className="truncate font-mono" title={f.url}>
                  {f.url}
                </span>
                <span className="text-right font-mono">{f.status}</span>
                <span className="text-right text-muted-foreground">{f.resp_len}</span>
                <span className="text-right">
                  <Button
                    size="sm"
                    variant="outline"
                    onClick={(e) => {
                      e.stopPropagation();
                      window.location.assign(`/mitm/webfuzz?project=${projectID}&flow=${encodeURIComponent(f.id)}`);
                    }}
                  >
                    <SendIcon /> 发到 WebFuzz
                  </Button>
                </span>
              </div>
            ))}
          </div>
          {cur && <p className="mt-3 text-muted-foreground text-xs">当前项目：{cur.name}</p>}
        </CardContent>
      </Card>

      <Sheet open={!!detail} onOpenChange={(o) => !o && setDetail(null)}>
        <SheetContent side="right" className="w-full data-[side=right]:sm:max-w-2xl">
          <SheetHeader>
            <SheetTitle className="truncate font-mono text-sm">{detail?.flow.url}</SheetTitle>
            <SheetDescription>
              {detail?.flow.method} · 状态 {detail?.flow.status} · {detail?.flow.resp_len} 字节
            </SheetDescription>
          </SheetHeader>
          <div className="flex min-h-0 flex-1 flex-col gap-4 overflow-y-auto px-4 pb-6">
            <div className="grid gap-1">
              <p className="font-medium text-sm">请求原文</p>
              <HttpCodeBlock
                raw={detail?.req ?? ""}
                className="mx-0 my-1"
                onFetchBlob={(hash) => {
                  if (!detail?.task_id) return Promise.reject(new Error("该流量没有任务归属，禁止下载正文"));
                  return api.mitmFlowBlob(projectID, hash, detail.task_id);
                }}
              />
            </div>
            <div className="grid gap-1">
              <p className="font-medium text-sm">响应原文</p>
              <HttpCodeBlock
                raw={detail?.resp ?? ""}
                className="mx-0 my-1"
                onFetchBlob={(hash) => {
                  if (!detail?.task_id) return Promise.reject(new Error("该流量没有任务归属，禁止下载正文"));
                  return api.mitmFlowBlob(projectID, hash, detail.task_id);
                }}
              />
              <p className="text-muted-foreground text-xs">
                超长正文以「…[truncated] @blob」预览，可点「取回完整正文」走本项目 blob 端点读取。
              </p>
            </div>
            {detail && (
              <Button
                onClick={() =>
                  window.location.assign(
                    `/mitm/webfuzz?project=${projectID}&flow=${encodeURIComponent(detail.flow.id)}`,
                  )
                }
              >
                <SendIcon /> 发到 WebFuzz 工作台改包重放
              </Button>
            )}
          </div>
        </SheetContent>
      </Sheet>
    </div>
  );
}
