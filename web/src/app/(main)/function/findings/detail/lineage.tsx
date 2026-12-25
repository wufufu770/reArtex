"use client";

import * as React from "react";

import { ExplorationGraph } from "@/components/exploration-graph";
import { Button } from "@/components/ui/button";
import { api } from "@/lib/api";
import type { Edge, TaskNode } from "@/lib/types";

// FindingLineageView renders the exploration sub-graph from the task's initial
// node down to this finding's node — the same 攻击链路图 canvas as the task graph,
// scoped to just this finding's lineage.
export function FindingLineageView({ findingId }: { findingId: string }) {
  const [nodes, setNodes] = React.useState<TaskNode[]>([]);
  const [edges, setEdges] = React.useState<Edge[]>([]);
  const [loaded, setLoaded] = React.useState(false);
  const [error, setError] = React.useState("");
  const [reload, setReload] = React.useState(0);

  // biome-ignore lint/correctness/useExhaustiveDependencies: reload token intentionally re-runs this request.
  React.useEffect(() => {
    let alive = true;
    setError("");
    setLoaded(false);
    setNodes([]);
    setEdges([]);
    api
      .findingLineage(findingId)
      .then((g) => {
        if (!alive) return;
        setNodes(g.nodes ?? []);
        setEdges(g.edges ?? []);
        setLoaded(true);
      })
      .catch((e: Error) => {
        if (!alive) return;
        setError(e.message || "读取探索链路失败");
      });
    return () => {
      alive = false;
    };
  }, [findingId, reload]);

  if (error) {
    return (
      <div className="flex flex-wrap items-center justify-center gap-2 p-6 text-destructive text-sm">
        <span>链路读取失败：{error}</span>
        <Button variant="outline" size="sm" onClick={() => setReload((n) => n + 1)}>
          重试
        </Button>
      </div>
    );
  }

  if (loaded && nodes.length === 0) {
    return (
      <p className="text-muted-foreground p-6 text-sm">无链路可展示（该漏洞未关联探索节点，或所属任务已删除）。</p>
    );
  }

  return (
    <ExplorationGraph nodes={nodes} edges={edges} className="h-[68vh]" emptyHint={loaded ? "无链路" : "加载中…"} />
  );
}
