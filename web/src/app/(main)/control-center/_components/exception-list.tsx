"use client";

import { AlertTriangleIcon } from "lucide-react";

import { Badge } from "@/components/ui/badge";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import type { ControlCenterExceptions } from "@/lib/types";

export function ExceptionList({ data, error }: { data: ControlCenterExceptions | null | undefined; error?: string }) {
  const total = data ? data.open_count + data.pending_review_count : 0;

  return (
    <Card>
      <CardHeader className="flex flex-row items-center justify-between space-y-0 pb-2">
        <CardTitle className="flex items-center gap-2 text-sm font-medium">
          <AlertTriangleIcon className="h-4 w-4 text-muted-foreground" />
          异常中心（只读占位）
        </CardTitle>
        <Badge variant={total > 0 ? "destructive" : "outline"}>{data ? `${data.open_count} 待处理` : "—"}</Badge>
      </CardHeader>
      <CardContent className="space-y-2 text-xs">
        {error ? (
          <p className="text-destructive">读取降级：{error}</p>
        ) : !data ? (
          <p className="text-sm text-muted-foreground">—</p>
        ) : (
          <>
            <div className="grid grid-cols-2 gap-2">
              <div className="rounded border p-2">
                <div className="text-muted-foreground">open</div>
                <div className="font-mono text-base font-semibold">{data.open_count}</div>
              </div>
              <div className="rounded border p-2">
                <div className="text-muted-foreground">pending_review</div>
                <div className="font-mono text-base font-semibold">{data.pending_review_count}</div>
              </div>
            </div>
            <p className="text-muted-foreground">
              {total === 0 ? "—" : "异常卡片详情与处置动作将在 D-12-W3 / D-10-W3 接入（当前页面只读）。"}
            </p>
          </>
        )}
      </CardContent>
    </Card>
  );
}
