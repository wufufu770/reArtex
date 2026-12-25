"use client";

import * as React from "react";

// biome-ignore lint/correctness/noUndeclaredDependencies: @radix-ui/react-dialog 1.1.17 已随 radix-ui 安装，package.json 不在本任务允许清单内
import * as DialogPrimitive from "@radix-ui/react-dialog";
import { XIcon } from "lucide-react";

import { countMatches, HttpCodeBlock, statusTone } from "@/components/http-code-block";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { cn } from "@/lib/utils";

// 全屏「截图模式」：请求与响应左右同屏、顶部自说明头（方法/状态/时间/host/URL），
// 专为替代 Burp 截图；两侧 HttpCodeBlock 共享同一搜索词，各自显示命中计数。
// 必须是 Radix 模态：下层 Sheet/Dialog 会把 body.pointerEvents 置为 none 并在 document
// capture 阶段抢 ESC；裸 fixed div 会点不动、Tab 困在下层、一次 ESC 连关两层。
// 交给 Radix 后由最高层 DismissableLayer 接管焦点陷阱与单层 ESC 关闭。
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
  open = true,
  className,
}: {
  header: PacketShotHeader;
  req: string;
  resp: string;
  searchTerm?: string;
  onSearchTermChange?: (term: string) => void;
  onClose: () => void;
  open?: boolean;
  className?: string;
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

  return (
    <DialogPrimitive.Root
      open={open}
      onOpenChange={(nextOpen) => {
        if (!nextOpen) onClose();
      }}
    >
      <DialogPrimitive.Portal>
        <DialogPrimitive.Overlay className="fixed inset-0 z-[60] bg-background" />
        <DialogPrimitive.Content
          role="dialog"
          aria-modal="true"
          aria-label="全屏截图模式"
          className={cn(
            "pointer-events-auto fixed inset-0 z-[60] flex flex-col bg-background p-4 outline-none",
            className,
          )}
        >
          <div className="mb-3 border-b pb-3">
            <div className="flex items-center gap-3">
              <Badge variant="outline" className="font-mono">
                {header.method || "—"}
              </Badge>
              {header.status > 0 && (
                <span className={cn("font-mono font-semibold text-sm tabular-nums", statusTone(header.status))}>
                  {header.status}
                </span>
              )}
              {query.trim() && <span className="text-muted-foreground text-xs tabular-nums">共 {hits} 处命中</span>}
              <span className="ml-auto shrink-0 text-muted-foreground text-xs tabular-nums">{fmtTime(header.ts)}</span>
              <Button variant="outline" size="sm" className="h-8 shrink-0" onClick={onClose}>
                <XIcon className="size-4" /> 关闭
              </Button>
            </div>
            <div className="mt-1.5 truncate font-mono font-semibold text-base" title={header.host}>
              {header.host || "—"}
            </div>
            <div className="truncate font-mono text-muted-foreground text-xs" title={header.url}>
              {header.url || "—"}
            </div>
          </div>
          <div className="grid min-h-0 flex-1 grid-cols-2 gap-3">
            <div className="flex min-h-0 flex-col gap-1.5">
              <span className="font-semibold text-muted-foreground text-xs">请求 Request</span>
              <HttpCodeBlock
                raw={req}
                searchTerm={query}
                onSearchTermChange={setQuery}
                className="m-0 max-h-none min-h-0 flex-1"
              />
            </div>
            <div className="flex min-h-0 flex-col gap-1.5">
              <span className="font-semibold text-muted-foreground text-xs">响应 Response</span>
              <HttpCodeBlock
                raw={resp}
                searchTerm={query}
                onSearchTermChange={setQuery}
                className="m-0 max-h-none min-h-0 flex-1"
              />
            </div>
          </div>
        </DialogPrimitive.Content>
      </DialogPrimitive.Portal>
    </DialogPrimitive.Root>
  );
}
