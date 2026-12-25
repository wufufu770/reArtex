"use client";

import * as React from "react";

import { Maximize2Icon } from "lucide-react";
import { toast } from "sonner";

import { HttpCodeBlock } from "@/components/http-code-block";
import { type PacketShotHeader, PacketShotModal } from "@/components/packet-shot-modal";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { Skeleton } from "@/components/ui/skeleton";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { api } from "@/lib/api";
import type { FindingTrafficDetail, TrafficDetail, TrafficEvidenceSnapshot } from "@/lib/types";

// 加载更多正文的单侧总量上限（1 MiB）：防止无限追加 8 KiB 块撑爆内存与 DOM。
const BODY_PREVIEW_LIMIT = 1024 * 1024;

function fmtCaptureTime(n: number): string {
  if (!n) return "";
  const ms = n > 1e15 ? n / 1e6 : n > 1e11 ? n : n * 1000;
  const d = new Date(ms);
  return Number.isNaN(d.getTime()) ? "" : d.toISOString();
}

function shotHeaderFromSnapshot(snap: TrafficEvidenceSnapshot): PacketShotHeader {
  let host = "";
  try {
    host = new URL(snap.url).host || snap.url;
  } catch {
    host = snap.url;
  }
  return {
    method: snap.method,
    status: snap.status,
    ts: fmtCaptureTime(snap.captured_at),
    host,
    url: snap.url,
  };
}

// CapturedTrafficViewer 只拿到流量 id 时，从报文起始行解析自说明头。
function shotHeaderFromRaw(id: string, req: string, resp: string): PacketShotHeader {
  const lines = req.replaceAll("\r\n", "\n").split("\n");
  const start = /^([A-Z]+)\s+(\S+)\s+HTTP\/\S+/.exec(lines[0] ?? "");
  const hostLine = /^host\s*:\s*(.+)$/im.exec(req);
  const statusLine = /^HTTP\/\S+\s+(\d{3})/.exec(resp);
  let host = hostLine?.[1]?.trim() ?? "";
  const url = start?.[2] ?? "";
  if (!host && url) {
    try {
      host = new URL(url).host || url;
    } catch {
      host = url;
    }
  }
  return {
    method: start?.[1] ?? "",
    status: Number(statusLine?.[1] ?? 0),
    host: host || `流量 #${id}`,
    url,
  };
}

export function TrafficEvidenceViewer({
  findingId,
  bindingId,
  contextTask,
  onClose,
}: {
  findingId: string;
  bindingId: string | null;
  contextTask?: string;
  onClose: () => void;
}) {
  const [detail, setDetail] = React.useState<FindingTrafficDetail | null>(null);
  const [error, setError] = React.useState("");
  const [busy, setBusy] = React.useState(false);
  const [shotOpen, setShotOpen] = React.useState(false);
  const [packetQuery, setPacketQuery] = React.useState("");
  React.useEffect(() => {
    if (!bindingId) return;
    let active = true;
    setDetail(null);
    setError("");
    setShotOpen(false);
    api
      .findingTrafficDetail(findingId, bindingId, contextTask)
      .then((d) => {
        if (active) setDetail(d);
      })
      .catch((e: Error) => {
        if (active) setError(e.message);
      });
    return () => {
      active = false;
    };
  }, [findingId, bindingId, contextTask]);

  async function more(side: "request" | "response") {
    if (!detail || !bindingId || detail[side].content.length >= BODY_PREVIEW_LIMIT) return;
    setBusy(true);
    try {
      const next = await api.findingTrafficBody(findingId, bindingId, side, detail[side].next_offset, contextTask);
      setDetail((current) => {
        if (current?.binding.id !== bindingId) return current;
        const combined = current[side].content + next.content;
        const content = combined.length > BODY_PREVIEW_LIMIT ? combined.slice(0, BODY_PREVIEW_LIMIT) : combined;
        return { ...current, [side]: { ...next, content } };
      });
    } catch (e) {
      toast.error((e as Error).message);
    } finally {
      setBusy(false);
    }
  }

  function downloadSide(side: "request" | "response") {
    if (!detail) return;
    void api
      .downloadFindingTrafficBody(findingId, detail.binding.id, side, contextTask)
      .catch((e: Error) => toast.error(e.message));
  }

  const rawOf = (side: "request" | "response") =>
    !detail
      ? ""
      : `${(side === "request" ? detail.binding.snapshot.req_head : detail.binding.snapshot.resp_head)?.trimEnd() ?? ""}\n\n${detail[side].content}`;

  return (
    <>
      <Dialog
        open={bindingId !== null}
        onOpenChange={(open) => {
          if (!open) onClose();
        }}
      >
        <DialogContent className="max-h-[90vh] overflow-y-auto sm:max-w-4xl">
          <DialogHeader>
            <DialogTitle>流量证据 #{bindingId}</DialogTitle>
            <DialogDescription className="break-all">
              {detail?.binding.snapshot.url ?? "查看绑定时保存的请求与响应"}
            </DialogDescription>
          </DialogHeader>
          {error ? (
            <Alert variant="destructive">
              <AlertDescription>{error}</AlertDescription>
            </Alert>
          ) : detail ? (
            <Tabs defaultValue="request">
              <TabsList>
                <TabsTrigger value="request">请求 Request</TabsTrigger>
                <TabsTrigger value="response">响应 Response</TabsTrigger>
              </TabsList>
              {(["request", "response"] as const).map((side) => (
                <TabsContent key={side} value={side}>
                  <div className="flex flex-wrap items-center justify-between gap-2">
                    <span className="text-xs text-muted-foreground">
                      正文 {detail[side].total.toLocaleString()} 字节{detail[side].truncated ? " · 当前为预览" : ""}
                    </span>
                    <div className="flex items-center gap-2">
                      <Button variant="outline" size="sm" onClick={() => setShotOpen(true)}>
                        <Maximize2Icon className="size-3.5" /> 全屏截图模式
                      </Button>
                      <Button variant="outline" size="sm" onClick={() => downloadSide(side)}>
                        下载完整{side === "request" ? "请求" : "响应"}正文
                      </Button>
                    </div>
                  </div>
                  <HttpCodeBlock
                    raw={rawOf(side)}
                    searchTerm={packetQuery}
                    onSearchTermChange={setPacketQuery}
                    onDownload={() => downloadSide(side)}
                  />
                  {detail[side].truncated &&
                    !detail[side].binary &&
                    detail[side].content.length >= BODY_PREVIEW_LIMIT && (
                      <span className="text-amber-600 text-xs dark:text-amber-400">
                        正文预览已达 1 MiB 上限，请点击「下载完整{side === "request" ? "请求" : "响应"}
                        正文」获取全部内容
                      </span>
                    )}
                  {detail[side].truncated &&
                    !detail[side].binary &&
                    detail[side].content.length < BODY_PREVIEW_LIMIT && (
                      <Button variant="outline" size="sm" disabled={busy} onClick={() => void more(side)}>
                        加载更多正文
                      </Button>
                    )}
                </TabsContent>
              ))}
            </Tabs>
          ) : (
            <Skeleton className="h-56 w-full" />
          )}
        </DialogContent>
      </Dialog>
      {detail && shotOpen && (
        <PacketShotModal
          header={shotHeaderFromSnapshot(detail.binding.snapshot)}
          req={rawOf("request")}
          resp={rawOf("response")}
          searchTerm={packetQuery}
          onSearchTermChange={setPacketQuery}
          onClose={() => setShotOpen(false)}
        />
      )}
    </>
  );
}

export function CapturedTrafficViewer({ id, onClose }: { id: string | null; onClose: () => void }) {
  const [detail, setDetail] = React.useState<TrafficDetail | null>(null);
  const [error, setError] = React.useState("");
  const [shotOpen, setShotOpen] = React.useState(false);
  const [packetQuery, setPacketQuery] = React.useState("");
  React.useEffect(() => {
    if (!id) return;
    let active = true;
    setDetail(null);
    setError("");
    setShotOpen(false);
    api
      .trafficExchange(id)
      .then((d) => {
        if (active) setDetail(d);
      })
      .catch((e: Error) => {
        if (active) setError(e.message);
      });
    return () => {
      active = false;
    };
  }, [id]);
  return (
    <>
      <Dialog
        open={id !== null}
        onOpenChange={(open) => {
          if (!open) onClose();
        }}
      >
        <DialogContent className="max-h-[90vh] overflow-y-auto sm:max-w-4xl">
          <DialogHeader>
            <DialogTitle>预览流量</DialogTitle>
            <DialogDescription className="flex flex-wrap items-center gap-2">
              <span>流量 ID：{id}。绑定时会保存完整正文。</span>
              {detail && (
                <Button variant="outline" size="sm" className="h-7" onClick={() => setShotOpen(true)}>
                  <Maximize2Icon className="size-3.5" /> 全屏截图模式
                </Button>
              )}
            </DialogDescription>
          </DialogHeader>
          {error ? (
            <Alert variant="destructive">
              <AlertDescription>{error}</AlertDescription>
            </Alert>
          ) : detail ? (
            <Tabs defaultValue="request">
              <TabsList>
                <TabsTrigger value="request">请求 Request</TabsTrigger>
                <TabsTrigger value="response">响应 Response</TabsTrigger>
              </TabsList>
              <TabsContent value="request">
                <HttpCodeBlock raw={detail.req} searchTerm={packetQuery} onSearchTermChange={setPacketQuery} />
              </TabsContent>
              <TabsContent value="response">
                <HttpCodeBlock raw={detail.resp} searchTerm={packetQuery} onSearchTermChange={setPacketQuery} />
              </TabsContent>
            </Tabs>
          ) : (
            <Skeleton className="h-56 w-full" />
          )}
        </DialogContent>
      </Dialog>
      {id && detail && shotOpen && (
        <PacketShotModal
          header={shotHeaderFromRaw(id, detail.req, detail.resp)}
          req={detail.req}
          resp={detail.resp}
          searchTerm={packetQuery}
          onSearchTermChange={setPacketQuery}
          onClose={() => setShotOpen(false)}
        />
      )}
    </>
  );
}
