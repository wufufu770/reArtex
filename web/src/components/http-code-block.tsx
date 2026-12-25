"use client";
import * as React from "react";

import { CheckIcon, CopyIcon, SearchIcon, WrapTextIcon } from "lucide-react";
import { toast } from "sonner";

import { Button } from "@/components/ui/button";
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip";
import { api, extractBlobHash, replaceTruncatedBody } from "@/lib/api";
import { cn, copyText } from "@/lib/utils";

// 超过 512 KiB 的正文默认不自动叠加 <mark>（避免生成上万个高亮节点卡死渲染），
// 仍可计数，并给「仍要高亮」手动开关。
const HIGHLIGHT_LIMIT = 512 * 1024;
// 单行超过 8 KiB 跳过语法 token 化，直接纯文本/<Hl> 渲染，防止长行回溯与节点风暴。
const SYNTAX_LINE_LIMIT = 8 * 1024;
// 单块最多渲染 2000 行 DOM，其余通过「展开全部行 / 下载完整正文」访问。
const MAX_RENDER_LINES = 2000;

export function statusTone(status: number) {
  if (status >= 500) return "text-red-500";
  if (status >= 400) return "text-amber-500";
  if (status >= 300) return "text-blue-500";
  if (status >= 200) return "text-emerald-500";
  return "text-muted-foreground";
}

// net/http 把 Host 放在 Header 之外，旧录制可能缺 Host 头；展示时补上。
export function requestWithHost(raw: string, host: string, url: string): string {
  if (!raw.trim() || /^host\s*:/im.test(raw)) return raw;
  let h = host;
  try {
    h = new URL(url).host || host;
  } catch {
    // 相对/旧 URL 回退到索引的 host
  }
  const nl = raw.includes("\r\n") ? "\r\n" : "\n";
  const end = raw.indexOf(nl);
  if (end < 0) return `${raw}${nl}Host: ${h}`;
  return `${raw.slice(0, end + nl.length)}Host: ${h}${nl}${raw.slice(end + nl.length)}`;
}

// 当前高亮词一次注入，所有语法 token 渲染器共享，不逐层透传 props。
// 语法色保留，命中片段在其之上叠加黄色 <mark>。
const HlCtx = React.createContext("");

function Hl({ text, className }: { text: string; className?: string }) {
  const term = React.useContext(HlCtx);
  if (!term || !text) return <span className={className}>{text}</span>;
  const hay = text.toLowerCase();
  const needle = term.toLowerCase();
  const parts: React.ReactNode[] = [];
  let i = 0;
  for (;;) {
    const idx = hay.indexOf(needle, i);
    if (idx < 0) {
      parts.push(text.slice(i));
      break;
    }
    if (idx > i) parts.push(text.slice(i, idx));
    parts.push(
      <mark key={`${idx}-${i}`} className="rounded-[2px] bg-yellow-300 text-black">
        {text.slice(idx, idx + needle.length)}
      </mark>,
    );
    i = idx + needle.length;
  }
  return <span className={className}>{parts}</span>;
}

// countMatches 统计大小写不敏感的字面子串命中次数（非重叠），与 <mark> 口径一致。
export function countMatches(hayRaw: string, termRaw: string): number {
  if (!termRaw) return 0;
  const hay = hayRaw.toLowerCase();
  const needle = termRaw.toLowerCase();
  let n = 0;
  let i = 0;
  for (;;) {
    const idx = hay.indexOf(needle, i);
    if (idx < 0) break;
    n++;
    i = idx + needle.length;
  }
  return n;
}

function StartLine({ line }: { line: string }) {
  const response = /^(HTTP\/\S+)(\s+)(\d{3})(.*)$/.exec(line);
  if (response) {
    return (
      <>
        <Hl text={response[1]} className="text-muted-foreground" />
        {response[2]}
        <Hl text={response[3]} className={statusTone(Number(response[3]))} />
        <Hl text={response[4]} />
      </>
    );
  }

  const request = /^([A-Z]+)(\s+)(\S+)(\s+)(HTTP\/\S+)$/.exec(line);
  if (request) {
    return (
      <>
        <Hl text={request[1]} className="font-semibold text-primary" />
        {request[2]}
        <Hl text={request[3]} className="text-chart-2" />
        {request[4]}
        <Hl text={request[5]} className="text-muted-foreground" />
      </>
    );
  }

  return <Hl text={line} />;
}

function HeaderLine({ line }: { line: string }) {
  const separator = line.indexOf(":");
  if (separator <= 0) return <Hl text={line} />;
  return (
    <>
      <Hl text={line.slice(0, separator)} className="text-primary" />
      <span className="text-muted-foreground">:</span>
      <Hl text={line.slice(separator + 1)} className="text-chart-2" />
    </>
  );
}

function JsonBody({ body }: { body: string }) {
  const parts: React.ReactNode[] = [];
  const tokens = /("(?:\\.|[^"\\])*")(\s*:)?|\b(true|false|null)\b|-?\d+(?:\.\d+)?(?:[eE][+-]?\d+)?/g;
  let cursor = 0;
  for (const match of body.matchAll(tokens)) {
    const index = match.index ?? 0;
    if (index > cursor) parts.push(<Hl key={`t${cursor}`} text={body.slice(cursor, index)} />);
    let className = "text-chart-4";
    if (match[1]) className = match[2] ? "text-primary" : "text-chart-2";
    else if (match[3]) className = "text-chart-3";
    parts.push(<Hl key={`${index}-${match[0].length}`} text={match[0]} className={className} />);
    cursor = index + match[0].length;
  }
  if (cursor < body.length) parts.push(<Hl key={`e${cursor}`} text={body.slice(cursor)} />);
  return <>{parts}</>;
}

export interface MarkupToken {
  text: string;
  isTag: boolean;
}

// 线性扫描 <...> 与 <!--...-->，替代 /<\/?[A-Za-z][^>]*>|<!--[\s\S]*?-->/g：
// 对 200 KB 连续 '<a'（无 '>'）旧正则会平方级回溯并卡死主线程；
// indexOf 单趟推进，未闭合标签/注释直接把余下全文作为纯文本，绝不回溯。
export function tokenizeMarkup(body: string): MarkupToken[] {
  if (body.length > SYNTAX_LINE_LIMIT) return [{ text: body, isTag: false }];
  const tokens: MarkupToken[] = [];
  const pushText = (text: string) => {
    if (!text) return;
    const last = tokens[tokens.length - 1];
    if (last && !last.isTag) last.text += text;
    else tokens.push({ text, isTag: false });
  };
  let cursor = 0;
  while (cursor < body.length) {
    const open = body.indexOf("<", cursor);
    if (open < 0) break;
    if (body.startsWith("<!--", open)) {
      const close = body.indexOf("-->", open + 4);
      if (close < 0) break;
      const end = close + 3;
      pushText(body.slice(cursor, open));
      tokens.push({ text: body.slice(open, end), isTag: true });
      cursor = end;
      continue;
    }
    let p = open + 1;
    if (body[p] === "/") p++;
    const first = body[p];
    if (!first || !/[A-Za-z]/.test(first)) {
      // 非标签的 '<'（如 "a < b"）：把至此的纯文本输出后继续线性扫描。
      pushText(body.slice(cursor, open + 1));
      cursor = open + 1;
      continue;
    }
    const close = body.indexOf(">", p + 1);
    if (close < 0) break;
    const end = close + 1;
    pushText(body.slice(cursor, open));
    tokens.push({ text: body.slice(open, end), isTag: true });
    cursor = end;
  }
  pushText(body.slice(cursor));
  return tokens;
}

function MarkupBody({ body }: { body: string }) {
  if (body.length > SYNTAX_LINE_LIMIT) return <Hl text={body} />;
  const tokens = tokenizeMarkup(body);
  let offset = 0;
  return (
    <>
      {tokens.map((tok) => {
        const key = `${tok.isTag ? "t" : "x"}-${offset}`;
        offset += tok.text.length;
        return <Hl key={key} text={tok.text} className={tok.isTag ? "text-primary" : undefined} />;
      })}
    </>
  );
}

type BodyFormat = "json" | "markup" | "plain";

function detectBodyFormat(body: string): BodyFormat {
  const trimmed = body.trimStart();
  if (trimmed.startsWith("{") || trimmed.startsWith("[")) return "json";
  if (trimmed.startsWith("<")) return "markup";
  return "plain";
}

function HighlightedBody({ body, format }: { body: string; format: BodyFormat }) {
  if (format === "json") return <JsonBody body={body} />;
  if (format === "markup") return <MarkupBody body={body} />;
  return <Hl text={body} />;
}

export function HttpCodeBlock({
  raw,
  searchTerm = "",
  onSearchTermChange,
  onDownload,
  blobSource,
  onFetchBlob,
  onFullBody,
  className,
}: {
  raw: string;
  searchTerm?: string;
  onSearchTermChange?: (term: string) => void;
  onDownload?: () => void;
  // 超限正文的 blob 句柄：仅内联 8 KiB 预览时据此取回完整正文。
  blobSource?: { id: string; side: "request" | "response" };
  // 非流量页（如 MITM 项目详情）改由调用方提供按 side 取全文的实现。
  onFetchBlob?: (side: "request" | "response", hash: string) => Promise<Blob>;
  onFullBody?: (side: "request" | "response", fullRaw: string) => void;
  className?: string;
}) {
  const [wrapLines, setWrapLines] = React.useState(true);
  const [copied, setCopied] = React.useState(false);
  const [internalQuery, setInternalQuery] = React.useState(searchTerm);
  // 手动高亮/展开开关与当前报文绑定：切到另一条报文时自动恢复默认状态。
  const [forceFor, setForceFor] = React.useState<string | null>(null);
  const [expandedFor, setExpandedFor] = React.useState<string | null>(null);
  const [fullRawFor, setFullRawFor] = React.useState<{ raw: string; full: string } | null>(null);
  const [blobBusy, setBlobBusy] = React.useState(false);
  const [blobErrorFor, setBlobErrorFor] = React.useState<{ raw: string; message: string } | null>(null);
  const controlled = onSearchTermChange !== undefined;
  const query = controlled ? searchTerm : internalQuery;

  React.useEffect(() => {
    if (!controlled) setInternalQuery(searchTerm);
  }, [searchTerm, controlled]);

  const truncatedHash = React.useMemo(() => extractBlobHash(raw), [raw]);
  const blobError = blobErrorFor?.raw === raw ? blobErrorFor.message : "";
  const fullRaw = fullRawFor?.raw === raw ? fullRawFor.full : null;
  const value = fullRaw ?? (raw || "（空）");
  const forceHighlight = forceFor === raw;
  const showAllLines = expandedFor === raw;
  const lines = value.replaceAll("\r\n", "\n").split("\n");
  const visibleLines = showAllLines ? lines : lines.slice(0, MAX_RENDER_LINES);
  const hiddenLines = lines.length - visibleLines.length;
  const separator = lines.indexOf("");
  const body = separator >= 0 ? lines.slice(separator + 1).join("\n") : "";
  const bodyFormat = detectBodyFormat(body);
  const largeBody = body.length > HIGHLIGHT_LIMIT;
  const term = query.trim();
  const activeTerm = largeBody && !forceHighlight ? "" : term;
  const matches = React.useMemo(() => countMatches(value, term), [value, term]);

  React.useEffect(() => {
    if (!copied) return;
    const timer = window.setTimeout(() => setCopied(false), 1500);
    return () => window.clearTimeout(timer);
  }, [copied]);

  const copyPacket = async () => {
    const ok = await copyText(value);
    if (ok) {
      setCopied(true);
      return;
    }
    toast.error("复制失败，请使用 Ctrl/Cmd+A 后复制");
  };

  // 有 @blob 指针时从 blob 端点取回完整正文；取回失败/超限明确报错，不落截断预览。
  const loadFullBody = React.useCallback(async (): Promise<string | null> => {
    const side = blobSource?.side ?? (onFetchBlob ? ("request" as const) : null);
    if ((!blobSource && !onFetchBlob) || !truncatedHash || !side) {
      const msg = "正文含 @blob 截断标记但缺少流量来源，无法取回完整正文";
      setBlobErrorFor({ raw, message: msg });
      toast.error(msg);
      return null;
    }
    setBlobBusy(true);
    setBlobErrorFor(null);
    try {
      const blob = onFetchBlob
        ? await onFetchBlob(side, truncatedHash)
        : (await api.trafficBlob(blobSource!.id, side)).blob;
      const full = replaceTruncatedBody(raw, await blob.text());
      if (extractBlobHash(full)) throw new Error("取回的正文仍含截断标记");
      setFullRawFor({ raw, full });
      onFullBody?.(side, full);
      toast.success(`已取回完整正文（${(blob.size / 1024).toFixed(1)} KiB）`);
      return full;
    } catch (e) {
      const msg = `完整正文取回失败：${(e as Error).message || "未知错误"}`;
      setBlobErrorFor({ raw, message: msg });
      toast.error(msg);
      return null;
    } finally {
      setBlobBusy(false);
    }
  }, [blobSource, onFetchBlob, truncatedHash, raw, onFullBody]);

  const downloadPacket = async () => {
    if (onDownload) {
      onDownload();
      return;
    }
    let content = fullRaw ?? value;
    if (truncatedHash) {
      const full = fullRaw ?? (await loadFullBody());
      if (full === null) return;
      content = full;
    }
    const url = URL.createObjectURL(new Blob([content], { type: "text/plain;charset=utf-8" }));
    const a = document.createElement("a");
    a.href = url;
    a.download = "packet.txt";
    a.click();
    URL.revokeObjectURL(url);
  };

  const renderLine = (line: string, index: number) => {
    // 超长单行跳过所有语法正则/token 化，避免平方回溯与海量 React 节点。
    if (line.length > SYNTAX_LINE_LIMIT) return <Hl text={line} />;
    if (index === 0) return <StartLine line={line} />;
    if (separator < 0 || index < separator) return <HeaderLine line={line} />;
    if (index === separator) return null;
    return <HighlightedBody body={line} format={bodyFormat} />;
  };

  return (
    <div
      className={cn(
        "relative mx-3 my-4 flex max-h-[calc(100vh-15rem)] min-h-0 flex-col overflow-hidden rounded-md border bg-background shadow-xs",
        className,
      )}
    >
      <div className="absolute top-2 right-2 z-10 flex items-center gap-0.5 rounded-md border bg-background/95 p-0.5 shadow-xs">
        <Tooltip>
          <TooltipTrigger asChild>
            <Button
              type="button"
              variant="ghost"
              size="icon-xs"
              aria-label={wrapLines ? "关闭自动换行" : "开启自动换行"}
              aria-pressed={wrapLines}
              onClick={() => setWrapLines((current) => !current)}
            >
              <WrapTextIcon />
            </Button>
          </TooltipTrigger>
          <TooltipContent side="bottom">{wrapLines ? "关闭自动换行" : "开启自动换行"}</TooltipContent>
        </Tooltip>
        <Tooltip>
          <TooltipTrigger asChild>
            <Button
              type="button"
              variant="ghost"
              size="icon-xs"
              aria-label={copied ? "已复制报文" : "复制报文"}
              onClick={() => void copyPacket()}
            >
              {copied ? <CheckIcon /> : <CopyIcon />}
            </Button>
          </TooltipTrigger>
          <TooltipContent side="bottom">{copied ? "已复制" : "复制报文"}</TooltipContent>
        </Tooltip>
      </div>
      {/* biome-ignore lint/a11y/useSemanticElements: textarea cannot preserve line numbers and syntax-highlighting markup. */}
      <div
        role="textbox"
        aria-label="HTTP 报文代码"
        aria-multiline="true"
        aria-readonly="true"
        tabIndex={0}
        className="min-h-0 flex-1 overflow-auto bg-background py-3 font-mono text-xs outline-none focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-ring"
        onKeyDown={(event) => {
          if (!(event.ctrlKey || event.metaKey) || event.key.toLowerCase() !== "a") return;
          event.preventDefault();
          const selection = window.getSelection();
          if (!selection) return;
          const range = document.createRange();
          range.selectNodeContents(event.currentTarget);
          selection.removeAllRanges();
          selection.addRange(range);
        }}
      >
        <HlCtx.Provider value={activeTerm}>
          {visibleLines.map((line, index) => (
            <div
              key={index}
              data-line={index + 1}
              className="grid min-w-0 grid-cols-[1.5rem_minmax(0,1fr)] leading-relaxed before:sticky before:left-0 before:self-stretch before:border-r before:bg-muted/20 before:px-1 before:text-right before:text-muted-foreground/60 before:content-[attr(data-line)]"
            >
              <code
                className={cn(
                  "min-h-[1lh] min-w-0 pr-16 pl-1.5 [tab-size:4]",
                  wrapLines ? "break-words whitespace-pre-wrap" : "whitespace-pre",
                )}
              >
                {renderLine(line, index)}
              </code>
            </div>
          ))}
        </HlCtx.Provider>
      </div>
      <div className="flex items-center gap-2 border-t bg-muted/20 px-2 py-1">
        <SearchIcon className="size-3.5 shrink-0 text-muted-foreground" />
        <input
          value={query}
          onChange={(e) => {
            if (onSearchTermChange) onSearchTermChange(e.target.value);
            else setInternalQuery(e.target.value);
          }}
          placeholder="在报文中搜索（高亮全部命中）"
          aria-label="在报文中搜索"
          className="min-w-0 flex-1 bg-transparent font-mono text-xs outline-none placeholder:text-muted-foreground/60"
        />
        {term && (
          <span
            className={cn(
              "shrink-0 text-xs tabular-nums",
              matches ? "font-medium text-foreground" : "text-muted-foreground",
            )}
          >
            {matches} 处命中{largeBody && !forceHighlight ? "（未高亮）" : ""}
          </span>
        )}
        {largeBody && term && (
          <Button
            type="button"
            variant="ghost"
            size="sm"
            className="h-6 shrink-0 px-2 text-xs"
            onClick={() => setForceFor(forceHighlight ? null : raw)}
          >
            {forceHighlight ? "关闭高亮" : "仍要高亮"}
          </Button>
        )}
      </div>
      {largeBody && term && !forceHighlight && (
        <div className="border-t bg-amber-500/10 px-2 py-1 text-xs text-amber-700 dark:text-amber-400">
          正文超过 512 KiB，为避免渲染卡顿默认不自动高亮；仍可查看命中计数或手动开启高亮。
        </div>
      )}
      {truncatedHash && !fullRaw && (
        <div className="flex flex-wrap items-center gap-2 border-t bg-amber-500/10 px-2 py-1 text-amber-700 text-xs dark:text-amber-400">
          <span className="font-mono">
            正文仅内联前 8 KiB 预览（@blob sha256:{truncatedHash.slice(0, 12)}…），完整正文需从 blob 取回。
          </span>
          <Button
            type="button"
            variant="ghost"
            size="sm"
            className="h-6 shrink-0 px-2 text-xs"
            disabled={blobBusy || (!blobSource && !onFetchBlob)}
            onClick={() => void loadFullBody()}
          >
            {blobBusy ? "取回中…" : "取回完整正文"}
          </Button>
          <Button
            type="button"
            variant="ghost"
            size="sm"
            className="h-6 shrink-0 px-2 text-xs"
            disabled={blobBusy || (!blobSource && !onFetchBlob)}
            onClick={() => void downloadPacket()}
          >
            下载完整正文
          </Button>
        </div>
      )}
      {fullRaw && truncatedHash && (
        <div className="flex flex-wrap items-center gap-2 border-t bg-emerald-500/10 px-2 py-1 text-emerald-700 text-xs dark:text-emerald-400">
          <span>已取回完整正文（sha256:{truncatedHash.slice(0, 12)}…）。</span>
          <Button
            type="button"
            variant="ghost"
            size="sm"
            className="h-6 shrink-0 px-2 text-xs"
            onClick={() => void downloadPacket()}
          >
            下载完整正文
          </Button>
        </div>
      )}
      {blobError && (
        <div className="border-t bg-destructive/10 px-2 py-1 text-destructive text-xs" role="alert">
          {blobError}
        </div>
      )}
      {hiddenLines > 0 && (
        <div className="flex flex-wrap items-center gap-2 border-t bg-amber-500/10 px-2 py-1 text-amber-700 text-xs dark:text-amber-400">
          <span>
            为避免 DOM 过大仅渲染前 {MAX_RENDER_LINES} 行（共 {lines.length} 行，余 {hiddenLines} 行未显示）。
          </span>
          <Button
            type="button"
            variant="ghost"
            size="sm"
            className="h-6 shrink-0 px-2 text-xs"
            onClick={() => setExpandedFor(raw)}
          >
            展开全部行
          </Button>
          <Button
            type="button"
            variant="ghost"
            size="sm"
            className="h-6 shrink-0 px-2 text-xs"
            onClick={() => void downloadPacket()}
          >
            下载完整正文
          </Button>
        </div>
      )}
      {showAllLines && lines.length > MAX_RENDER_LINES && (
        <div className="flex flex-wrap items-center gap-2 border-t bg-amber-500/10 px-2 py-1 text-amber-700 text-xs dark:text-amber-400">
          <span>已展开全部 {lines.length} 行，大量行可能影响渲染性能。</span>
          <Button
            type="button"
            variant="ghost"
            size="sm"
            className="h-6 shrink-0 px-2 text-xs"
            onClick={() => setExpandedFor(null)}
          >
            收起至前 {MAX_RENDER_LINES} 行
          </Button>
        </div>
      )}
    </div>
  );
}
