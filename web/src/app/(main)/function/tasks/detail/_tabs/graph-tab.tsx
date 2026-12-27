"use client";

import * as React from "react";

import { RefreshCwIcon } from "lucide-react";

import { ExplorationGraph } from "@/components/exploration-graph";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import { Card, CardContent } from "@/components/ui/card";
import { api } from "@/lib/api";
import type { Edge, TaskNode } from "@/lib/types";
import { visibleSetInterval } from "@/lib/visible-interval";

export function GraphTab({ taskId }: { taskId: string }) {
  const [nodes, setNodes] = React.useState<TaskNode[]>([]);
  const [edges, setEdges] = React.useState<Edge[]>([]);
  const [err, setErr] = React.useState("");
  const [reloadTick, setReloadTick] = React.useState(0);
  // 上一次图数据的签名:轮询拿到相同数据时跳过 setState,避免整图无谓重建(拖动时
  // 才不会被 20s 轮询打断而顿挫)。只取影响渲染的字段。
  const sigRef = React.useRef("");

  // 换任务:立刻清空上一任务的节点/边与错误态,禁止旧实体数据残留。
  React.useEffect(() => {
    void taskId; // 换任务触发器
    sigRef.current = "";
    setNodes([]);
    setEdges([]);
    setErr("");
  }, [taskId]);

  React.useEffect(() => {
    void reloadTick; // 显式重试触发器
    let cancelled = false;
    const load = () => {
      api
        .explorationGraph(taskId)
        .then((g) => {
          if (cancelled) return;
          const ns = g.nodes ?? [];
          const es = g.edges ?? [];
          const sig = JSON.stringify([
            ns.map((n) => [n.id, n.type, n.state, n.priority, n.payload]),
            es.map((e) => [e.src, e.dst, e.rel]),
          ]);
          setErr("");
          if (sig === sigRef.current) return; // 无变化 → 不重建
          sigRef.current = sig;
          setNodes(ns);
          setEdges(es);
        })
        .catch((e) => {
          if (!cancelled) setErr((e as Error).message || "读取探索链路失败");
        });
    };
    load();
    const timer = visibleSetInterval(load, 20000);
    return () => {
      cancelled = true;
      timer();
    };
  }, [taskId, reloadTick]);

  return (
    <div className="flex flex-col gap-2">
      {err && (
        <Alert variant="destructive" className="py-2">
          <AlertDescription className="flex flex-wrap items-center gap-2 text-xs">
            <span>探索链路读取失败：{err}（不是「暂无节点」，请重试）</span>
            <Button size="sm" variant="outline" onClick={() => setReloadTick((n) => n + 1)}>
              <RefreshCwIcon data-icon="inline-start" /> 重试
            </Button>
          </AlertDescription>
        </Alert>
      )}
      <Card>
        <CardContent className="p-0">
          {err && nodes.length === 0 ? (
            <p className="py-10 text-center text-destructive text-sm">读取失败，状态未知（请点上方重试）</p>
          ) : (
            <ExplorationGraph nodes={nodes} edges={edges} className="h-[72vh]" />
          )}
        </CardContent>
      </Card>
    </div>
  );
}
