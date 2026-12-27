"use client";

import * as React from "react";

import { RefreshCwIcon, RotateCcwIcon } from "lucide-react";
import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card } from "@/components/ui/card";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { api } from "@/lib/api";
import { statusMeta, toneClasses } from "@/lib/status";
import type { NotificationChannel, NotificationDelivery } from "@/lib/types";

// DeliveryList 是投递记录表：可按渠道与状态筛选，失败项可手动重发。
export function DeliveryList({ channels }: { channels: NotificationChannel[] }) {
  const [rows, setRows] = React.useState<NotificationDelivery[]>([]);
  const [total, setTotal] = React.useState(0);
  const [page, setPage] = React.useState(1);
  const [channelID, setChannelID] = React.useState<number | undefined>(undefined);
  const [state, setState] = React.useState<string | undefined>(undefined);
  const [loading, setLoading] = React.useState(false);
  const [error, setError] = React.useState("");
  const pageSize = 50;

  // 请求序号 + (channelID, state, page) 归属守卫：切筛选/翻页或重发后的并发响应不得串数据。
  const fetchSeq = React.useRef(0);
  const filtersRef = React.useRef({ channelID, state, page });
  React.useEffect(() => {
    filtersRef.current = { channelID, state, page };
  }, [channelID, state, page]);

  const load = React.useCallback(() => {
    const seq = ++fetchSeq.current;
    const expected = { channelID, state, page };
    const owned = () => {
      const cur = filtersRef.current;
      return (
        seq === fetchSeq.current &&
        cur.channelID === expected.channelID &&
        cur.state === expected.state &&
        cur.page === expected.page
      );
    };
    setLoading(true);
    setError("");
    api
      .notifyDeliveries({ channelId: expected.channelID, state: expected.state, page: expected.page, pageSize })
      .then((r) => {
        if (!owned()) return;
        setRows(r.deliveries);
        setTotal(r.total);
      })
      .catch((e) => {
        if (!owned()) return;
        // 失败时清空旧渠道行，不把上一筛选条件的结果当成当前结果。
        setRows([]);
        setTotal(0);
        const msg = (e as Error).message || "读取投递记录失败";
        setError(msg);
        toast.error("读取投递记录失败：" + msg);
      })
      .finally(() => {
        if (seq === fetchSeq.current) setLoading(false);
      });
  }, [channelID, state, page]);
  React.useEffect(() => {
    load();
    return () => {
      fetchSeq.current++;
    };
  }, [load]);

  async function retry(id: number) {
    try {
      await api.notifyRetryDelivery(id);
      toast.success("已重新入队");
      load();
    } catch (e) {
      toast.error("重发失败：" + (e as Error).message);
    }
  }

  const maxPage = Math.max(1, Math.ceil(total / pageSize));

  return (
    <div className="flex flex-col gap-3">
      <div className="flex flex-wrap items-center gap-2">
        <Select
          value={channelID ? String(channelID) : "all"}
          onValueChange={(v) => {
            setPage(1);
            setChannelID(v === "all" ? undefined : Number(v));
          }}
        >
          <SelectTrigger size="sm" className="w-44">
            <SelectValue placeholder="全部渠道" />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="all">全部渠道</SelectItem>
            {channels.map((c) => (
              <SelectItem key={c.id} value={String(c.id)}>
                {c.name}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
        <Select
          value={state ?? "all"}
          onValueChange={(v) => {
            setPage(1);
            setState(v === "all" ? undefined : v);
          }}
        >
          <SelectTrigger size="sm" className="w-32">
            <SelectValue placeholder="全部状态" />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="all">全部状态</SelectItem>
            {["pending", "sending", "sent", "failed", "skipped", "uncertain"].map((s) => (
              <SelectItem key={s} value={s}>
                {statusMeta("delivery", s).label}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
        <Button size="sm" variant="outline" onClick={load} disabled={loading}>
          <RefreshCwIcon className={loading ? "animate-spin" : ""} /> 刷新
        </Button>
        {error && (
          <Button size="sm" variant="outline" onClick={load} disabled={loading}>
            重试
          </Button>
        )}
        <span className="text-muted-foreground ml-auto text-xs">共 {total} 条</span>
      </div>

      <Card className="py-0">
        {/* 列表限高滚动：页面不被拉长（0.17.88），分页器在卡片外不动 */}
        <div className="max-h-[36rem] overflow-y-auto">
          <Table>
            <TableHeader className="sticky top-0 z-10 bg-card">
              <TableRow>
                <TableHead className="w-40">时间</TableHead>
                <TableHead>漏洞</TableHead>
                <TableHead className="w-40">渠道</TableHead>
                <TableHead className="w-24">状态</TableHead>
                <TableHead className="w-16">尝试</TableHead>
                <TableHead>错误</TableHead>
                <TableHead className="w-20" />
              </TableRow>
            </TableHeader>
            <TableBody>
              {error ? (
                <TableRow>
                  <TableCell colSpan={7} className="text-destructive py-8 text-center">
                    读取投递记录失败：{error}
                  </TableCell>
                </TableRow>
              ) : rows.length === 0 ? (
                <TableRow>
                  <TableCell colSpan={7} className="text-muted-foreground py-8 text-center">
                    {loading ? "加载中…" : "暂无投递记录"}
                  </TableCell>
                </TableRow>
              ) : (
                rows.map((d) => (
                  <TableRow key={d.id}>
                    <TableCell className="text-muted-foreground text-xs whitespace-nowrap">
                      {formatTime(d.created_at)}
                    </TableCell>
                    <TableCell>
                      <div className="flex items-center gap-2">
                        <Badge variant="outline" className={toneClasses[statusMeta("severity", d.severity).tone]}>
                          {statusMeta("severity", d.severity).label}
                        </Badge>
                        <span className="truncate text-sm">{d.title || "（无标题）"}</span>
                        {d.event_kind === "finding_status_changed" && (
                          <Badge variant="outline" className="shrink-0">
                            状态变更
                          </Badge>
                        )}
                      </div>
                    </TableCell>
                    <TableCell className="text-sm">{d.channel_name}</TableCell>
                    <TableCell>
                      <Badge variant="outline" className={toneClasses[statusMeta("delivery", d.state).tone]}>
                        {statusMeta("delivery", d.state).label}
                      </Badge>
                    </TableCell>
                    <TableCell className="text-muted-foreground text-sm">{d.attempts}</TableCell>
                    <TableCell className="text-muted-foreground max-w-md text-xs break-all">{d.last_error}</TableCell>
                    <TableCell>
                      {/* 只有失败/跳过/不确定的才给重发入口：已送达的重发会造成重复推送。
                          不确定态可能已发出，重发前必须人工核对（按钮带警告提示）。 */}
                      {(d.state === "failed" || d.state === "skipped" || d.state === "uncertain") && (
                        <Button
                          size="sm"
                          variant="outline"
                          title={d.state === "uncertain" ? "该消息可能已发出，重发会造成重复" : undefined}
                          onClick={() => retry(d.id)}
                        >
                          <RotateCcwIcon /> 重发
                        </Button>
                      )}
                    </TableCell>
                  </TableRow>
                ))
              )}
            </TableBody>
          </Table>
        </div>
      </Card>

      {maxPage > 1 && (
        <div className="flex items-center justify-end gap-2">
          <Button size="sm" variant="outline" disabled={page <= 1} onClick={() => setPage((p) => p - 1)}>
            上一页
          </Button>
          <span className="text-muted-foreground text-sm">
            {page} / {maxPage}
          </span>
          <Button size="sm" variant="outline" disabled={page >= maxPage} onClick={() => setPage((p) => p + 1)}>
            下一页
          </Button>
        </div>
      )}
    </div>
  );
}

function formatTime(iso: string): string {
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  return d.toLocaleString("zh-CN", { hour12: false });
}
