"use client";

import { CoinsIcon } from "lucide-react";

import { Badge } from "@/components/ui/badge";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { Progress } from "@/components/ui/progress";
import type { ControlCenterBudget } from "@/lib/types";

export function BudgetCard({ data, error }: { data: ControlCenterBudget | null | undefined; error?: string }) {
  const pct =
    data && data.token_limit > 0 ? Math.min(100, Math.round((data.tokens_used / data.token_limit) * 100)) : null;

  return (
    <Card>
      <CardHeader className="flex flex-row items-center justify-between space-y-0 pb-2">
        <CardTitle className="flex items-center gap-2 text-sm font-medium">
          <CoinsIcon className="h-4 w-4 text-muted-foreground" />
          预算消耗
        </CardTitle>
        <Badge variant="outline">{data?.approx ? "近似口径" : "—"}</Badge>
      </CardHeader>
      <CardContent className="space-y-3">
        {error ? (
          <p className="text-xs text-destructive">读取降级：{error}</p>
        ) : !data ? (
          <p className="text-sm text-muted-foreground">—</p>
        ) : (
          <>
            <div className="flex items-baseline justify-between font-mono text-sm">
              <span>{data.tokens_used.toLocaleString()}</span>
              <span className="text-xs text-muted-foreground">
                / {data.token_limit > 0 ? data.token_limit.toLocaleString() : "不限"}
              </span>
            </div>
            {pct !== null ? <Progress value={pct} /> : null}
            <div className="text-xs text-muted-foreground">来源：{data.source || "—"}</div>
          </>
        )}
      </CardContent>
    </Card>
  );
}
