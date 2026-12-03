"use client";

import { NetworkIcon } from "lucide-react";

import { Badge } from "@/components/ui/badge";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import type { ControlCenterDAGCounts, ControlCenterDAGNode } from "@/lib/types";

const STATUS_OPTIONS = ["", "pending", "in_progress", "completed", "failed", "skipped"] as const;

export function PlanDagView({
  counts,
  countsError,
  nodes,
  total,
  hasMore,
  loadingMore,
  statusFilter,
  onStatusFilterChange,
  onLoadMore,
}: {
  counts: ControlCenterDAGCounts | null | undefined;
  countsError?: string;
  nodes: ControlCenterDAGNode[];
  total: number;
  hasMore: boolean;
  loadingMore: boolean;
  statusFilter: string;
  onStatusFilterChange: (next: string) => void;
  onLoadMore: () => void;
}) {
  return (
    <Card className="lg:col-span-2">
      <CardHeader className="flex flex-row flex-wrap items-center justify-between gap-2 space-y-0 pb-2">
        <CardTitle className="flex items-center gap-2 text-sm font-medium">
          <NetworkIcon className="h-4 w-4 text-muted-foreground" />
          Plan DAG（只读）
        </CardTitle>
        <div className="flex flex-wrap items-center gap-1.5 text-xs">
          {STATUS_OPTIONS.map((st) => (
            <button
              key={st || "all"}
              type="button"
              onClick={() => onStatusFilterChange(st)}
              className={`rounded border px-2 py-0.5 transition-colors ${
                statusFilter === st
                  ? "border-primary bg-primary text-primary-foreground"
                  : "border-border text-muted-foreground hover:text-foreground"
              }`}
            >
              {st || "全部"}
            </button>
          ))}
        </div>
      </CardHeader>
      <CardContent className="space-y-3">
        {countsError ? (
          <p className="text-xs text-destructive">计数降级：{countsError}</p>
        ) : !counts ? (
          <p className="text-sm text-muted-foreground">—</p>
        ) : (
          <div className="grid grid-cols-3 gap-2 text-xs sm:grid-cols-6">
            <div className="rounded border p-2">
              <div className="text-muted-foreground">总计</div>
              <div className="font-mono text-base font-semibold">{counts.total}</div>
            </div>
            <div className="rounded border p-2">
              <div className="text-muted-foreground">pending</div>
              <div className="font-mono text-base font-semibold">{counts.pending}</div>
            </div>
            <div className="rounded border p-2">
              <div className="text-muted-foreground">in_progress</div>
              <div className="font-mono text-base font-semibold">{counts.in_progress}</div>
            </div>
            <div className="rounded border p-2">
              <div className="text-muted-foreground">completed</div>
              <div className="font-mono text-base font-semibold">{counts.completed}</div>
            </div>
            <div className="rounded border p-2">
              <div className="text-muted-foreground">failed</div>
              <div className="font-mono text-base font-semibold">{counts.failed}</div>
            </div>
            <div className="rounded border p-2">
              <div className="text-muted-foreground">skipped</div>
              <div className="font-mono text-base font-semibold">{counts.skipped}</div>
            </div>
          </div>
        )}

        {nodes.length === 0 ? (
          <div className="rounded border border-dashed p-4 text-center text-xs text-muted-foreground">—</div>
        ) : (
          <div className="space-y-1.5">
            <div className="max-h-64 divide-y overflow-y-auto rounded border text-xs">
              {nodes.map((n) => (
                <div key={n.id} className="flex items-center justify-between gap-2 px-3 py-2">
                  <div className="min-w-0">
                    <span className="font-mono text-muted-foreground">#{n.id}</span>{" "}
                    <span className="font-medium">node {n.node_id}</span>{" "}
                    <span className="text-muted-foreground">({n.kind})</span>
                  </div>
                  <div className="flex shrink-0 items-center gap-2">
                    <span className="font-mono text-muted-foreground">
                      retry {n.retries_used}/{n.max_retries}
                    </span>
                    <Badge variant="outline">{n.status}</Badge>
                  </div>
                </div>
              ))}
            </div>
            <div className="flex items-center justify-between text-xs text-muted-foreground">
              <span>
                已加载 {nodes.length} / {total}
              </span>
              {hasMore ? (
                <button
                  type="button"
                  disabled={loadingMore}
                  onClick={onLoadMore}
                  className="rounded border px-2 py-0.5 text-foreground hover:bg-muted disabled:opacity-50"
                >
                  {loadingMore ? "加载中..." : "加载更多"}
                </button>
              ) : null}
            </div>
          </div>
        )}
      </CardContent>
    </Card>
  );
}
