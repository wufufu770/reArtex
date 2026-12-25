"use client";

import * as React from "react";

import { XIcon } from "lucide-react";

import { countMatches, HttpCodeBlock, statusTone } from "@/components/http-code-block";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { cn } from "@/lib/utils";

// 全屏「截图模式」：请求与响应左右同屏、顶部自说明头（方法/状态/时间/host/URL），
// 专为替代 Burp 截图；两侧 HttpCodeBlock 共享同一搜索词，各自显示命中计数。
export interface PacketShotHeader {
  method: string;
  status: number;
  ts?: string;
  host: string;
  url: string;
}

function fmtTime(ts?: string) {
  if (!ts) return "";
  const d = new Date(ts);
  if (Number.isNaN(d.getTime())) return ts;
  return d.toLocaleString("zh-CN", {
    month: "2-digit",
    day: "2-digit",
    hour: "2-digit",
    minute: "2-digit",
    second: "2-digit",
  });
}

export function PacketShotModal({
  header,
  req,
  resp,
  searchTerm = "",
  onSearchTermChange,
  onClose,
}: {
  header: PacketShotHeader;
  req: string;
  resp: string;
  searchTerm?: string;
  onSearchTermChange?: (term: string) => void;
  onClose: () => void;
}) {
  const [internalQuery, setInternalQuery] = React.useState(searchTerm);
  const controlled = onSearchTermChange !== undefined;
  const query = controlled ? searchTerm : internalQuery;
  const setQuery = (next: string) => {
    if (onSearchTermChange) onSearchTermChange(next);
    else setInternalQuery(next);
  };
  const hits = React.useMemo(
    () => countMatches(req, query.trim()) + countMatches(resp, query.trim()),
    [req, resp, query],
  );

  React.useEffect(() => {
    const onKey = (event: KeyboardEvent) => {
      if (event.key === "Escape") onClose();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [onClose]);

  return (
    <div className="fixed inset-0 z-[60] flex flex-col bg-background p-4">
      <div className="mb-3 border-b pb-3">
        <div className="flex items-center gap-3">
          <Badge variant="outline" className="font-mono">
            {header.method || "—"}
          </Badge>
          {header.status > 0 && (
            <span className={cn("font-mono text-sm font-semibold tabular-nums", statusTone(header.status))}>
              {header.status}
            </span>
          )}
          {query.trim() && <span className="text-xs text-muted-foreground tabular-nums">共 {hits} 处命中</span>}
          <span className="ml-auto shrink-0 text-xs text-muted-foreground tabular-nums">{fmtTime(header.ts)}</span>
          <Button variant="outline" size="sm" className="h-8 shrink-0" onClick={onClose}>
            <XIcon className="size-4" /> 关闭
          </Button>
        </div>
        <div className="mt-1.5 truncate font-mono text-base font-semibold" title={header.host}>
          {header.host || "—"}
        </div>
        <div className="truncate font-mono text-xs text-muted-foreground" title={header.url}>
          {header.url || "—"}
        </div>
      </div>
      <div className="grid min-h-0 flex-1 grid-cols-2 gap-3">
        <div className="flex min-h-0 flex-col gap-1.5">
          <span className="text-xs font-semibold text-muted-foreground">请求 Request</span>
          <HttpCodeBlock
            raw={req}
            searchTerm={query}
            onSearchTermChange={setQuery}
            className="m-0 max-h-none min-h-0 flex-1"
          />
        </div>
        <div className="flex min-h-0 flex-col gap-1.5">
          <span className="text-xs font-semibold text-muted-foreground">响应 Response</span>
          <HttpCodeBlock
            raw={resp}
            searchTerm={query}
            onSearchTermChange={setQuery}
            className="m-0 max-h-none min-h-0 flex-1"
          />
        </div>
      </div>
    </div>
  );
}
