"use client";

import * as React from "react";

import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { sseUrl } from "@/lib/api";
import { MOCK } from "@/lib/mock/enabled";
import type { LogLine } from "@/lib/types";
import { cn } from "@/lib/utils";

// Mock demo：无后端 SSE，塞几行示例日志。
const MOCK_LOGS: LogLine[] = [
  {
    seq: 1,
    ts: "2026-07-26T03:55:00Z",
    level: "info",
    tag: "engine",
    text: "ARTEX v0.1.0 backend listening on :8787 (workers=3)",
  },
  {
    seq: 2,
    ts: "2026-07-26T03:55:01Z",
    level: "info",
    tag: "config",
    text: "LLM configured from DB: anthropic / claude-opus-4-8",
  },
  {
    seq: 3,
    ts: "2026-07-26T03:56:10Z",
    level: "info",
    tag: "planner",
    text: "task t-acme-web: 第 3 轮规划，生成意图 i-4",
  },
  {
    seq: 4,
    ts: "2026-07-26T03:57:00Z",
    level: "warn",
    tag: "guard",
    text: "block bash: 目标越界 out.evil.example 不在 scope 内",
  },
  {
    seq: 5,
    ts: "2026-07-26T03:57:30Z",
    level: "info",
    tag: "work#1",
    text: "report_finding: Default Credentials (high) 已落库",
  },
  {
    seq: 6,
    ts: "2026-07-26T03:58:20Z",
    level: "error",
    tag: "work#3",
    text: "intercept: mysqldump 命中破坏性规则，等待人工审批",
  },
];

// 长会话护栏：SSE 去重走 Set（O(1)），内存缓冲、DOM 渲染行数均有上限，
// 并提供「加载更多 / 下载完整日志」入口，避免一次挂载 3000/5000 行卡死渲染。
const MAX_BUFFER_LINES = 5000;
const MAX_RENDER_LINES = 500;
const RENDER_STEP = 500;

const levelTone: Record<LogLine["level"], string> = {
  info: "text-foreground/80",
  warn: "text-amber-600 dark:text-amber-400",
  error: "text-red-600 dark:text-red-400",
};
const levelDot: Record<LogLine["level"], string> = {
  info: "bg-muted-foreground/40",
  warn: "bg-amber-500",
  error: "bg-red-500",
};

function fmtTime(ts: string) {
  const d = new Date(ts);
  if (isNaN(d.getTime())) return "";
  const p = (n: number) => String(n).padStart(2, "0");
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}`;
}

export default function LogsPage() {
  const [lines, setLines] = React.useState<LogLine[]>([]);
  const [q, setQ] = React.useState("");
  const [level, setLevel] = React.useState<"all" | LogLine["level"]>("all");
  const [paused, setPaused] = React.useState(false);
  const [loadingHistory, setLoadingHistory] = React.useState(false);
  const [historyError, setHistoryError] = React.useState("");
  const [hasMore, setHasMore] = React.useState(false);
  const [visibleCount, setVisibleCount] = React.useState(MAX_RENDER_LINES);
  const bottom = React.useRef<HTMLDivElement>(null);
  const stick = React.useRef(true);
  const pausedRef = React.useRef(false);
  const seenSeqRef = React.useRef<Set<number>>(new Set());
  // 服务端显式返回 has_more:false 后，不允许 minDbId > 1 的本地 cursor 推断再把按钮翻回 true
  // （否则「加载更早日志」永不解锁）；仅在首次挂载 / 清空重开会话时做推断。
  const historyExhaustedRef = React.useRef(false);
  pausedRef.current = paused;

  // Minimum db_id seen — used as the cursor for loading older history.
  const minDbId = React.useMemo(() => {
    let min = 0;
    for (const l of lines) {
      if (l.db_id && (min === 0 || l.db_id < min)) min = l.db_id;
    }
    return min;
  }, [lines]);

  // Live tail via SSE. on connect, replays whatever is in the ring (includes
  // DB-restored history from the last 100 rows written before restart).
  React.useEffect(() => {
    if (MOCK) {
      setLines(MOCK_LOGS);
      return;
    }
    const es = new EventSource(sseUrl("/api/logs/stream?since=0"));
    es.onmessage = (e) => {
      if (pausedRef.current) return;
      try {
        const l = JSON.parse(e.data) as LogLine;
        if (l.seq == null || seenSeqRef.current.has(l.seq)) return;
        seenSeqRef.current.add(l.seq);
        setLines((prev) => {
          const trim = prev.length - MAX_BUFFER_LINES + 1;
          if (trim > 0) {
            for (const dropped of prev.slice(0, trim)) seenSeqRef.current.delete(dropped.seq);
          }
          return [...prev, l].slice(-MAX_BUFFER_LINES);
        });
      } catch {
        /* ignore malformed frame */
      }
    };
    return () => es.close();
  }, []);

  // 仅在尚未收到服务端显式 has_more 结论时，按首个 db_id 推断可能还有更早日志。
  React.useEffect(() => {
    if (historyExhaustedRef.current) return;
    if (minDbId > 1) setHasMore(true);
  }, [minDbId]);

  async function loadOlderHistory() {
    if (loadingHistory) return;
    setLoadingHistory(true);
    setHistoryError("");
    try {
      const params = minDbId > 0 ? `?before=${minDbId}&limit=200` : `?limit=200`;
      const res = await fetch(`/api/logs/history${params}`);
      if (!res.ok) {
        setHistoryError(`加载更早日志失败（HTTP ${res.status}）`);
        return;
      }
      const data = (await res.json()) as { items: LogLine[]; has_more: boolean };
      if (data.items?.length) {
        // Assign synthetic seq numbers below current minimum to keep dedup working.
        setLines((prev) => {
          const minSeq = prev.reduce((m, l) => Math.min(m, l.seq ?? 0), 0);
          const older = data.items.map((l, i) => ({
            ...l,
            seq: minSeq - data.items.length + i,
          }));
          // Prepend, dedup by seq + db_id via Set, cap at MAX_BUFFER_LINES.
          const merged = [...older, ...prev];
          const seenSeq = new Set<number>();
          const seenDbId = new Set<number>();
          const deduped = merged
            .filter((l) => {
              if (seenSeq.has(l.seq)) return false;
              seenSeq.add(l.seq);
              if (!l.db_id) return true;
              if (seenDbId.has(l.db_id)) return false;
              seenDbId.add(l.db_id);
              return true;
            })
            .slice(-MAX_BUFFER_LINES);
          seenSeqRef.current = new Set(deduped.map((l) => l.seq));
          return deduped;
        });
      }
      const more = data.has_more ?? false;
      historyExhaustedRef.current = !more;
      setHasMore(more);
    } catch (e) {
      setHistoryError(`加载更早日志失败：${(e as Error).message || "网络错误"}`);
    } finally {
      setLoadingHistory(false);
    }
  }

  const filtered = React.useMemo(() => {
    const needle = q.trim().toLowerCase();
    return lines.filter(
      (l) =>
        (level === "all" || l.level === level) &&
        (!needle || l.text.toLowerCase().includes(needle) || l.tag.toLowerCase().includes(needle)),
    );
  }, [lines, q, level]);

  // 只渲染末尾 MAX_RENDER_LINES 行；点「加载更多」分批放大窗口。
  const visibleLines = React.useMemo(() => filtered.slice(-visibleCount), [filtered, visibleCount]);

  function downloadLogs() {
    const text = filtered.map((l) => `${fmtTime(l.ts)}\t${l.level}\t${l.tag ?? ""}\t${l.text}`).join("\n");
    const url = URL.createObjectURL(new Blob([text], { type: "text/plain;charset=utf-8" }));
    const a = document.createElement("a");
    a.href = url;
    a.download = "artex-logs.txt";
    a.click();
    URL.revokeObjectURL(url);
  }

  // biome-ignore lint/correctness/useExhaustiveDependencies: filtered 变化即滚底，故意列在依赖里。
  React.useEffect(() => {
    if (stick.current && !paused) bottom.current?.scrollIntoView();
  }, [filtered, paused]);

  const counts = React.useMemo(() => {
    let warn = 0,
      error = 0;
    for (const l of lines) {
      if (l.level === "warn") warn++;
      else if (l.level === "error") error++;
    }
    return { warn, error, total: lines.length };
  }, [lines]);

  return (
    <div className="flex flex-1 flex-col gap-3">
      <div>
        <h1 className="text-xl font-semibold tracking-tight">系统日志</h1>
        <p className="text-muted-foreground text-sm">后端实时日志流(planner / worker / 数据库 / 流量 …)</p>
      </div>
      <div className="flex flex-1 flex-col gap-3">
        <div className="flex flex-wrap items-center gap-2">
          <Input
            placeholder="过滤(文本 / tag)…"
            value={q}
            onChange={(e) => {
              setQ(e.target.value);
              setVisibleCount(MAX_RENDER_LINES);
            }}
            className="h-8 max-w-xs"
          />
          <div className="flex gap-1">
            {(["all", "info", "warn", "error"] as const).map((lv) => (
              <Button
                key={lv}
                size="sm"
                variant={level === lv ? "default" : "outline"}
                className="h-8"
                onClick={() => {
                  setLevel(lv);
                  setVisibleCount(MAX_RENDER_LINES);
                }}
              >
                {lv === "all" ? "全部" : lv}
              </Button>
            ))}
          </div>
          <Button
            size="sm"
            variant={paused ? "default" : "outline"}
            className="h-8"
            onClick={() => setPaused((p) => !p)}
          >
            {paused ? "已暂停" : "暂停"}
          </Button>
          <Button size="sm" variant="outline" className="h-8" onClick={downloadLogs}>
            下载完整日志
          </Button>
          <Button
            size="sm"
            variant="outline"
            className="h-8"
            onClick={() => {
              seenSeqRef.current.clear();
              historyExhaustedRef.current = false;
              setHasMore(false);
              setHistoryError("");
              setVisibleCount(MAX_RENDER_LINES);
              setLines([]);
            }}
          >
            清空
          </Button>
          <span className="ml-auto text-xs text-muted-foreground">
            {counts.total} 行 · <span className="text-amber-600 dark:text-amber-400">{counts.warn} 警告</span> ·{" "}
            <span className="text-red-600 dark:text-red-400">{counts.error} 错误</span>
          </span>
        </div>

        <div
          onScroll={(e) => {
            const el = e.currentTarget;
            stick.current = el.scrollHeight - el.scrollTop - el.clientHeight < 40;
          }}
          className="h-[calc(100vh-14rem)] overflow-auto rounded-lg border bg-card p-2 font-mono text-xs leading-relaxed"
        >
          {(hasMore || historyError) && (
            <div className="flex flex-wrap items-center justify-center gap-2 py-2">
              {hasMore && (
                <Button
                  size="sm"
                  variant="outline"
                  className="h-7 text-xs"
                  disabled={loadingHistory}
                  onClick={loadOlderHistory}
                >
                  {loadingHistory ? "加载中…" : "加载更早日志"}
                </Button>
              )}
              {historyError && (
                <span role="alert" className="text-red-600 text-xs dark:text-red-400">
                  {historyError}
                </span>
              )}
            </div>
          )}
          {visibleLines.length === 0 ? (
            <p className="py-10 text-center text-muted-foreground">暂无日志。</p>
          ) : (
            visibleLines.map((l) => {
              const body =
                l.tag && l.text.startsWith("[" + l.tag + "]") ? l.text.slice(l.tag.length + 2).trimStart() : l.text;
              return (
                <div key={l.seq} className="flex items-start gap-2 px-1 py-0.5 hover:bg-muted/40">
                  <span className={cn("mt-1.5 size-1.5 shrink-0 rounded-full", levelDot[l.level])} />
                  <span className="shrink-0 tabular-nums text-muted-foreground">{fmtTime(l.ts)}</span>
                  {l.tag && (
                    <span className="shrink-0 rounded bg-muted px-1 text-[10px] text-foreground/70">{l.tag}</span>
                  )}
                  <span className={cn("min-w-0 whitespace-pre-wrap break-words", levelTone[l.level])}>{body}</span>
                </div>
              );
            })
          )}
          {filtered.length > visibleCount && (
            <div className="flex justify-center py-2">
              <Button
                size="sm"
                variant="outline"
                className="h-7 text-xs"
                onClick={() => setVisibleCount((n) => n + RENDER_STEP)}
              >
                加载更多（已显示 {visibleLines.length} / {filtered.length} 行）
              </Button>
            </div>
          )}
          <div ref={bottom} />
        </div>
      </div>
    </div>
  );
}
