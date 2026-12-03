"use client";

import { CpuIcon } from "lucide-react";

import { Badge } from "@/components/ui/badge";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import type { ControlCenterWorkerPool } from "@/lib/types";

export function WorkerPoolCard({ data, error }: { data: ControlCenterWorkerPool | null | undefined; error?: string }) {
  return (
    <Card>
      <CardHeader className="flex flex-row items-center justify-between space-y-0 pb-2">
        <CardTitle className="flex items-center gap-2 text-sm font-medium">
          <CpuIcon className="h-4 w-4 text-muted-foreground" />
          Worker 池
        </CardTitle>
        <Badge variant="outline">{data ? `${data.running_count} 运行 / ${data.active_count} 注册` : "—"}</Badge>
      </CardHeader>
      <CardContent>
        {error ? (
          <p className="text-xs text-destructive">读取降级：{error}</p>
        ) : !data || data.workers.length === 0 ? (
          <p className="text-sm text-muted-foreground">—</p>
        ) : (
          <ul className="max-h-52 space-y-2 overflow-y-auto text-xs">
            {data.workers.map((w) => (
              <li key={w.worker_name} className="space-y-1 rounded border p-2">
                <div className="flex items-center justify-between gap-2">
                  <span className="font-mono font-medium">{w.worker_name}</span>
                  <span className="font-mono text-muted-foreground">
                    {w.running_intent_id ? `intent #${w.running_intent_id}` : "idle"}
                  </span>
                </div>
                <div className="flex flex-wrap items-center justify-between gap-1 text-muted-foreground">
                  <div className="flex flex-wrap gap-1">
                    {w.capabilities.length === 0 ? (
                      <span>—</span>
                    ) : (
                      w.capabilities.map((c) => (
                        <Badge key={c} variant="secondary" className="text-[10px]">
                          {c}
                        </Badge>
                      ))
                    )}
                  </div>
                  <span className="font-mono">
                    {w.lease_remaining_sec !== undefined ? `租约 ${w.lease_remaining_sec}s` : "—"}
                  </span>
                </div>
              </li>
            ))}
          </ul>
        )}
      </CardContent>
    </Card>
  );
}
