"use client";

// K-04（0.15.230）工作链接浏览器：以会话、任务、探索、发现、资产为节点，以
// 归属与引用为边，展示「这次会话派生了哪些任务、任务产出了哪些发现、发现锚在
// 哪些资产上」。图库沿用业务建模图的 G6（不引第二套）；数据来自只读聚合端点
// GET /api/worklink——节点可见性在服务端按既有范围规则（任务/公司/平台范围）
// 收口，越界节点不返回，前端不做任何「脱敏占位」。

import * as React from "react";

import Link from "next/link";

import type { Graph as G6Graph, LayoutOptions } from "@antv/g6";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Sheet, SheetContent, SheetDescription, SheetHeader, SheetTitle } from "@/components/ui/sheet";
import { ApiError, api, http } from "@/lib/api";
import { reportClientError } from "@/lib/client-error-reporter";
import { usePreferencesStore } from "@/stores/preferences/preferences-provider";

import { GraphNav } from "./_components/graph-nav";

type WorklinkNode = { id: string; kind: string; label: string; extra?: Record<string, unknown> };
type WorklinkEdge = { from: string; to: string; rel: string };
type WorklinkGraph = {
  nodes: WorklinkNode[];
  edges: WorklinkEdge[];
  truncated: boolean;
  hint?: string;
  limit: number;
};

type GraphLayoutName = "hier" | "force" | "grid" | "radial";

// ---------- 图元定义（节点类型 → lucide path 白描边 data URI，照业务建模图手法）----------

const svgUri = (inner: string): string =>
  `data:image/svg+xml,${encodeURIComponent(
    `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="#fff" stroke-width="2" stroke-linecap="round" stroke-linejoin="round">${inner}</svg>`,
  )}`;

const KIND_ICON: Record<string, string> = {
  session: svgUri('<path d="M21 15a2 2 0 0 1-2 2H7l-4 4V5a2 2 0 0 1 2-2h14a2 2 0 0 1 2 2z"/>'),
  task: svgUri('<circle cx="12" cy="12" r="10"/><circle cx="12" cy="12" r="6"/><circle cx="12" cy="12" r="2"/>'),
  exploration: svgUri(
    '<circle cx="12" cy="12" r="10"/><polygon points="16.24 7.76 14.12 14.12 7.76 16.24 9.88 9.88 16.24 7.76"/>',
  ),
  finding: svgUri(
    '<path d="m8 2 1.88 1.88"/><path d="M14.12 3.88 16 2"/><path d="M9 7.13v-1a3.003 3.003 0 1 1 6 0v1"/><path d="M12 20c-3.3 0-6-2.7-6-6v-3a4 4 0 0 1 4-4h4a4 4 0 0 1 4 4v3c0 3.3-2.7 6-6 6"/><path d="M12 20v-9"/><path d="M6.53 9C4.6 8.8 3 7.1 3 5"/><path d="M6 13H2"/><path d="M3 21c0-2.1 1.7-3.9 3.8-4"/><path d="M20.97 5c0 2.1-1.6 3.8-3.5 4"/><path d="M22 13h-4"/><path d="M17.2 17c2.1.1 3.8 1.9 3.8 4"/>',
  ),
  asset: svgUri(
    '<rect x="16" y="16" width="6" height="6" rx="1"/><rect x="2" y="16" width="6" height="6" rx="1"/><rect x="9" y="2" width="6" height="6" rx="1"/><path d="M5 16v-3a1 1 0 0 1 1-1h12a1 1 0 0 1 1 1v3"/><path d="M12 12V8"/>',
  ),
};

const KIND_META: Record<string, { label: string; hex: string; size: number }> = {
  session: { label: "会话", hex: "#6366f1", size: 36 },
  task: { label: "任务", hex: "#f59e0b", size: 38 },
  exploration: { label: "探索", hex: "#0ea5e9", size: 34 },
  finding: { label: "发现", hex: "#ef4444", size: 34 },
  asset: { label: "资产", hex: "#10b981", size: 32 },
};

// 枚举外的 kind 兜底：后端新增类型而前端未更新时照常渲染（照业务建模图 0.13.5 的教训）。
const FALLBACK_KIND_META = { label: "未知", hex: "#94a3b8", size: 32 };
const kindMeta = (k: string): { label: string; hex: string; size: number } => KIND_META[k] ?? FALLBACK_KIND_META;
const kindIcon = (k: string): string => KIND_ICON[k] ?? "";

// 发现节点描边随 severity（其余类型不描）。
const SEVERITY_STROKE: Record<string, string> = {
  critical: "#e11d48",
  high: "#dc2626",
  medium: "#d97706",
};

const REL_COLOR: Record<string, string> = {
  owns: "#8b5cf6",
  produces: "#f59e0b",
  anchors: "#06b6d4",
  derives: "#64748b",
};
const REL_LABEL: Record<string, string> = {
  owns: "拥有",
  produces: "产出",
  anchors: "锚定",
  derives: "派生",
};

const KIND_ORDER = ["session", "task", "exploration", "finding", "asset"];

const layoutSortKey = (d: unknown): string => {
  const n = (d as { worklink?: WorklinkNode }).worklink;
  const rank = n ? KIND_ORDER.indexOf(n.kind) : -1;
  return `${rank < 0 ? KIND_ORDER.length : rank}:${n?.label ?? ""}`;
};

// 工作链接是「会话 → 任务 → 探索/发现 → 资产」的派生结构：默认层次布局从左到右
// 铺开层级最易读；力导向/网格/径向按需切换。
const LAYOUT_PRESETS: Record<GraphLayoutName, { label: string; layout: LayoutOptions; behaviors: string[] }> = {
  hier: {
    label: "层次（左→右）",
    layout: { type: "antv-dagre", rankdir: "LR", nodesep: 24, ranksep: 64 },
    behaviors: ["drag-element", "drag-canvas", "zoom-canvas"],
  },
  force: {
    label: "力导向",
    layout: {
      type: "d3-force",
      collide: { radius: 40 },
      link: { distance: 90 },
      manyBody: { strength: -180 },
    },
    behaviors: ["drag-element-force", "drag-canvas", "zoom-canvas"],
  },
  grid: {
    label: "网格排序",
    layout: { type: "grid", sortBy: layoutSortKey, padding: 40 },
    behaviors: ["drag-element", "drag-canvas", "zoom-canvas"],
  },
  radial: {
    label: "径向排序",
    layout: { type: "radial", sortBy: layoutSortKey, unitRadius: 110 },
    behaviors: ["drag-element", "drag-canvas", "zoom-canvas"],
  },
};

function num(v: unknown): number {
  return typeof v === "number" ? v : 0;
}
function str(v: unknown): string {
  return typeof v === "string" ? v : "";
}

// 图内上下游：与选中节点相连的边 + 对端节点（点一下钻取到对端）。
type Neighbor = { dir: "in" | "out"; rel: string; node: WorklinkNode };

function neighborsOf(id: string, nodes: WorklinkNode[], edges: WorklinkEdge[]): Neighbor[] {
  const byID = new Map(nodes.map((n) => [n.id, n]));
  const out: Neighbor[] = [];
  for (const e of edges) {
    if (e.from === id) {
      const n = byID.get(e.to);
      if (n) out.push({ dir: "out", rel: e.rel, node: n });
    } else if (e.to === id) {
      const n = byID.get(e.from);
      if (n) out.push({ dir: "in", rel: e.rel, node: n });
    }
  }
  return out;
}

// drillHref 给出节点对应的既有详情页（钻取出口——不新造详情面）。
function drillHref(n: WorklinkNode): { href: string; label: string } | null {
  switch (n.kind) {
    case "finding":
      return {
        href: `/function/findings/detail?id=${num(n.extra?.finding_id)}&context_task=${num(n.extra?.task_id)}`,
        label: "打开发现详情",
      };
    case "task":
    case "exploration":
      return { href: `/function/tasks/detail?id=${num(n.extra?.task_id)}`, label: "打开任务详情" };
    case "session":
      return { href: `/chat?c=${num(n.extra?.conversation_id)}`, label: "打开会话" };
    case "asset":
      return { href: "/function/assets", label: "打开资产页" };
    default:
      return null;
  }
}

// ---------- 筛选条 ----------

function FilterBar({
  tasks,
  taskId,
  onTask,
  from,
  to,
  onFrom,
  onTo,
}: {
  tasks: { id: string; label: string }[];
  taskId: string;
  onTask: (v: string) => void;
  from: string;
  to: string;
  onFrom: (v: string) => void;
  onTo: (v: string) => void;
}) {
  return (
    <div className="flex flex-wrap items-center gap-2">
      <select
        aria-label="任务"
        className="h-8 max-w-[280px] rounded-md border bg-background px-2 text-sm"
        value={taskId}
        onChange={(e) => onTask(e.target.value)}
      >
        <option value="">全部任务（按时间窗）</option>
        {tasks.map((t) => (
          <option key={t.id} value={t.id}>
            {t.label}
          </option>
        ))}
      </select>
      <input
        aria-label="起始日期"
        type="date"
        className="h-8 rounded-md border bg-background px-2 text-sm"
        value={from}
        onChange={(e) => onFrom(e.target.value)}
      />
      <span className="text-muted-foreground text-xs">至</span>
      <input
        aria-label="结束日期"
        type="date"
        className="h-8 rounded-md border bg-background px-2 text-sm"
        value={to}
        onChange={(e) => onTo(e.target.value)}
      />
    </div>
  );
}

// ---------- 详情面板 ----------

function NodeSheet({
  node,
  nodes,
  edges,
  onClose,
  onHop,
}: {
  node: WorklinkNode | null;
  nodes: WorklinkNode[];
  edges: WorklinkEdge[];
  onClose: () => void;
  onHop: (n: WorklinkNode) => void;
}) {
  const meta = kindMeta(node === null ? "" : node.kind);
  const drill = node ? drillHref(node) : null;
  const candidates: Array<[string, string] | null> = node
    ? [
        ["ID", node.id],
        node.kind === "finding" ? ["漏洞类", str(node.extra?.vulnclass)] : null,
        node.kind === "finding" ? ["处置状态", str(node.extra?.status)] : null,
        node.kind === "task" || node.kind === "exploration" ? ["状态", str(node.extra?.status)] : null,
        node.kind === "task" ? ["创建时间", str(node.extra?.created_at)] : null,
        node.kind === "exploration" ? ["描述", str(node.extra?.description)] : null,
        node.kind === "exploration" ? ["目标", str(node.extra?.goal)] : null,
        node.kind === "session" ? ["Agent", str(node.extra?.agent_key)] : null,
        node.kind === "session" ? ["角色", str(node.extra?.role) === "hall" ? "大厅会话" : "成员会话"] : null,
        node.kind === "asset" ? ["类型", str(node.extra?.type)] : null,
      ]
    : [];
  const rows = candidates.filter((r): r is [string, string] => r !== null && r[1] !== "");
  return (
    <Sheet
      open={node !== null}
      onOpenChange={(open) => {
        if (!open) onClose();
      }}
    >
      <SheetContent side="right" className="overflow-y-auto data-[side=right]:sm:max-w-md">
        {node && (
          <>
            <SheetHeader>
              <SheetTitle className="flex items-center gap-2">
                <span className="inline-block size-3 rounded-full" style={{ background: meta.hex }} />
                {node.label}
              </SheetTitle>
              <SheetDescription>{meta.label}</SheetDescription>
            </SheetHeader>
            <div className="mt-2 space-y-4 text-sm">
              {node.kind === "finding" && (
                <Badge variant="outline" className="border-destructive/40 text-destructive">
                  {str(node.extra?.severity) || "未知严重度"}
                </Badge>
              )}
              <dl className="space-y-1">
                {rows.map(([k, v]) => (
                  <div key={k} className="flex gap-2 text-xs">
                    <dt className="w-20 shrink-0 text-muted-foreground">{k}</dt>
                    <dd className="break-all">{v}</dd>
                  </div>
                ))}
              </dl>
              {drill && (
                <Button asChild size="sm" variant="outline">
                  <Link href={drill.href}>{drill.label}</Link>
                </Button>
              )}
              <NeighborList id={node.id} nodes={nodes} edges={edges} onHop={onHop} />
            </div>
          </>
        )}
      </SheetContent>
    </Sheet>
  );
}

function NeighborList({
  id,
  nodes,
  edges,
  onHop,
}: {
  id: string;
  nodes: WorklinkNode[];
  edges: WorklinkEdge[];
  onHop: (n: WorklinkNode) => void;
}) {
  const items = neighborsOf(id, nodes, edges);
  return (
    <div>
      <div className="mb-1 font-medium text-xs">图内上下游（点击钻取）</div>
      {items.length === 0 && <div className="text-muted-foreground text-xs">无</div>}
      <div className="space-y-1">
        {items.map((it) => (
          <button
            key={`${it.dir}-${it.rel}-${it.node.id}`}
            type="button"
            className="flex w-full items-center gap-2 rounded-md border px-2 py-1.5 text-left text-xs hover:bg-muted"
            onClick={() => onHop(it.node)}
          >
            <span
              className="inline-block size-2 shrink-0 rounded-full"
              style={{ background: kindMeta(it.node.kind).hex }}
            />
            <span className="text-muted-foreground">{it.dir === "in" ? "←" : "→"}</span>
            <span className="text-muted-foreground">{REL_LABEL[it.rel] ?? it.rel}</span>
            <span className="truncate">{it.node.label}</span>
          </button>
        ))}
      </div>
    </div>
  );
}

// ---------- 节点索引（文字版）----------

// G6 画在 canvas 上：键盘与读屏用户到不了任何节点。索引是同一份数据的文字版，
// 点选打开与画布点击同一个详情面板。
function NodeIndex({ nodes, onPick }: { nodes: WorklinkNode[]; onPick: (n: WorklinkNode) => void }) {
  const groups: Array<[string, WorklinkNode[]]> = [];
  for (const k of KIND_ORDER) {
    const xs = nodes.filter((n) => n.kind === k);
    if (xs.length > 0) groups.push([k, xs]);
  }
  const rest = nodes.filter((n) => !KIND_ORDER.includes(n.kind));
  if (rest.length > 0) groups.push(["", rest]); // 枚举外的 kind 也要可达
  return (
    <details className="rounded-md border px-3 py-2 text-xs">
      <summary className="cursor-pointer font-medium">节点索引（{nodes.length}）——文字版，点选即打开详情</summary>
      <div className="mt-2 max-h-64 space-y-2 overflow-y-auto">
        {groups.map(([k, xs]) => (
          <div key={k || "_other"} className="flex flex-wrap items-center gap-1">
            <span className="w-8 shrink-0 text-muted-foreground">{kindMeta(k).label}</span>
            {xs.map((n) => (
              <button
                key={n.id}
                type="button"
                data-node-id={n.id}
                className="max-w-[260px] truncate rounded border px-1.5 py-0.5 hover:bg-muted"
                onClick={() => onPick(n)}
              >
                {n.label}
              </button>
            ))}
          </div>
        ))}
      </div>
    </details>
  );
}

// ---------- 页面 ----------

export default function WorklinkPage() {
  const containerRef = React.useRef<HTMLDivElement | null>(null);
  const graphRef = React.useRef<G6Graph | null>(null);
  const byIDRef = React.useRef<Map<string, WorklinkNode>>(new Map());

  const [tasks, setTasks] = React.useState<{ id: string; label: string }[]>([]);
  const [taskId, setTaskId] = React.useState("");
  const [from, setFrom] = React.useState("");
  const [to, setTo] = React.useState("");
  const [layout, setLayout] = React.useState<GraphLayoutName>("hier");
  const [graph, setGraph] = React.useState<WorklinkGraph | null>(null);
  const [selected, setSelected] = React.useState<WorklinkNode | null>(null);
  const [loading, setLoading] = React.useState(false);
  const [error, setError] = React.useState("");
  const [graphError, setGraphError] = React.useState("");
  // graphEpoch：G6 建图 effect 的重试代（引擎加载失败或「一键重排」后 +1）。
  const [graphEpoch, setGraphEpoch] = React.useState(0);
  const theme = usePreferencesStore((s) => s.resolvedThemeMode);
  const aliveRef = React.useRef(true);
  const loadSeqRef = React.useRef(0);
  const filtersRef = React.useRef({ taskId, from, to });
  filtersRef.current = { taskId, from, to };
  React.useEffect(() => {
    aliveRef.current = true;
    return () => {
      aliveRef.current = false;
    };
  }, []);

  React.useEffect(() => {
    api
      .tasks()
      .then((r) => {
        if (!aliveRef.current) return;
        setTasks(
          r.tasks.map((t) => ({
            id: String(t.id),
            label: t.name?.trim() || t.description.trim().slice(0, 48) || `任务 #${t.id}`,
          })),
        );
      })
      .catch(() => {
        if (aliveRef.current) setError("任务清单加载失败");
      });
  }, []);

  const load = React.useCallback(() => {
    const seq = ++loadSeqRef.current;
    const fresh = () =>
      aliveRef.current &&
      seq === loadSeqRef.current &&
      taskId === filtersRef.current.taskId &&
      from === filtersRef.current.from &&
      to === filtersRef.current.to;
    setLoading(true);
    setError("");
    const q = new URLSearchParams();
    if (taskId) q.set("task_id", taskId);
    if (from) q.set("from", from);
    if (to) q.set("to", to);
    const qs = q.toString();
    http<WorklinkGraph>(`/worklink${qs ? `?${qs}` : ""}`)
      .then((g) => {
        if (!fresh()) return;
        setGraph({
          nodes: Array.isArray(g.nodes) ? g.nodes : [],
          edges: Array.isArray(g.edges) ? g.edges : [],
          truncated: Boolean(g.truncated),
          hint: typeof g.hint === "string" ? g.hint : "",
          limit: typeof g.limit === "number" ? g.limit : 0,
        });
        setSelected(null);
      })
      .catch((e) => {
        if (!fresh()) return;
        setGraph(null);
        setError(e instanceof ApiError ? `加载失败（HTTP ${e.status}）：${e.message}` : (e as Error).message);
      })
      .finally(() => {
        if (fresh()) setLoading(false);
      });
  }, [taskId, from, to]);

  React.useEffect(() => {
    load();
  }, [load]);

  const nodes = graph?.nodes ?? [];
  const edges = graph?.edges ?? [];

  // 数据应用（图已建时增量更新；数据变化不重建整图）。
  const applyData = React.useCallback(() => {
    const g = graphRef.current;
    if (!g) return;
    byIDRef.current = new Map(nodes.map((n) => [n.id, n]));
    const nodeData = nodes.map((n) => {
      const meta = kindMeta(n.kind);
      const sev = n.kind === "finding" ? SEVERITY_STROKE[str(n.extra?.severity)] : undefined;
      return {
        id: n.id,
        worklink: n,
        size: meta.size,
        fill: meta.hex,
        stroke: sev ?? "#ffffff",
        lineWidth: sev ? 4 : 1.5,
        iconSrc: kindIcon(n.kind),
        labelText: n.label,
      };
    });
    const edgeData = edges.map((e) => ({
      source: e.from,
      target: e.to,
      stroke: REL_COLOR[e.rel] ?? "#94a3b8",
      lineWidth: 1.2,
      labelText: REL_LABEL[e.rel] ?? e.rel,
      labelFontSize: 9,
      labelBackground: true,
      labelPadding: [0, 2],
    }));
    g.setData({ nodes: nodeData, edges: edgeData });
    void g.render().catch((err: unknown) => {
      if (graphRef.current && !graphRef.current.destroyed) console.error("[worklink] render:", err);
    });
  }, [nodes, edges]);

  React.useEffect(() => {
    if (graphRef.current) applyData();
  }, [applyData]);

  // 画布配色跟随页面主题（G6 画布是硬编码 hex：背景透明、由外层 bg-background 承担）。
  const dark = theme === "dark";
  const canvas = React.useMemo(
    () =>
      dark
        ? {
            bg: "transparent",
            labelFill: "#94a3b8",
            labelBg: "rgba(17,24,39,0.78)",
            edge: "#475569",
            edgeLabel: "#94a3b8",
          }
        : {
            bg: "transparent",
            labelFill: "#475569",
            labelBg: "rgba(255,255,255,0.75)",
            edge: "#94a3b8",
            edgeLabel: "#64748b",
          },
    [dark],
  );
  // applyData 走 ref：建图 effect 只依赖 canvas（主题）与 layout（布局档）。
  const applyDataRef = React.useRef(applyData);
  applyDataRef.current = applyData;
  // biome-ignore lint/correctness/useExhaustiveDependencies: graphEpoch 是刻意的重试代，不参与闭包。
  React.useEffect(() => {
    let destroyed = false;
    let g: G6Graph | null = null;
    void (async () => {
      const { Graph } = await import("@antv/g6");
      if (destroyed || !containerRef.current) return;
      g = new Graph({
        container: containerRef.current,
        autoResize: true,
        autoFit: "view",
        background: canvas.bg,
        node: {
          style: {
            size: (d: unknown) => (d as { size?: number }).size ?? 34,
            fill: (d: unknown) => (d as { fill?: string }).fill ?? "#6366f1",
            stroke: (d: unknown) => (d as { stroke?: string }).stroke ?? "#fff",
            lineWidth: (d: unknown) => (d as { lineWidth?: number }).lineWidth ?? 1.5,
            iconSrc: (d: unknown) => (d as { iconSrc?: string }).iconSrc,
            iconWidth: 16,
            iconHeight: 16,
            labelText: (d: unknown) => (d as { labelText?: string }).labelText ?? "",
            labelFontSize: 10,
            labelPlacement: "bottom",
            labelFill: canvas.labelFill,
            labelBackground: true,
            labelBackgroundFill: canvas.labelBg,
            labelBackgroundRadius: 3,
            labelPadding: [1, 3],
          },
        },
        edge: {
          style: {
            stroke: (d: unknown) => (d as { stroke?: string }).stroke ?? canvas.edge,
            lineWidth: (d: unknown) => (d as { lineWidth?: number }).lineWidth ?? 1,
            labelText: (d: unknown) => (d as { labelText?: string }).labelText ?? "",
            labelFontSize: (d: unknown) => (d as { labelFontSize?: number }).labelFontSize ?? 9,
            labelFill: (d: unknown) => (d as { labelFill?: string }).labelFill ?? canvas.edgeLabel,
            labelBackground: (d: unknown) => (d as { labelBackground?: boolean }).labelBackground ?? false,
            labelBackgroundFill: (d: unknown) =>
              (d as { labelBackgroundFill?: string }).labelBackgroundFill ?? canvas.labelBg,
            labelPadding: (d: unknown) => (d as { labelPadding?: number[] }).labelPadding,
          },
        },
        layout: LAYOUT_PRESETS[layout].layout,
        behaviors: LAYOUT_PRESETS[layout].behaviors,
      });
      g.on("node:click", (evt: unknown) => {
        const id = (evt as { target?: { id?: string } }).target?.id;
        if (!id) return;
        const n = byIDRef.current.get(id);
        if (n) setSelected(n);
      });
      graphRef.current = g;
      applyDataRef.current();
    })().catch((err: unknown) => {
      // G6 是独立的大 chunk：加载失败必须有人接管，否则图静默不初始化。
      if (destroyed) return;
      console.error("[worklink] 图引擎加载失败:", err);
      reportClientError(`g6 import failed: ${err instanceof Error ? err.message : String(err)}`);
      setGraphError("图引擎加载失败，请刷新重试");
    });
    return () => {
      destroyed = true;
      try {
        g?.stopLayout();
      } catch {
        /* 图可能尚未建成 */
      }
      g?.destroy();
      graphRef.current = null;
    };
  }, [canvas, graphEpoch, layout]);

  return (
    <div className="flex flex-col gap-3 p-4 md:p-6">
      <div className="mb-4">
        <GraphNav current="worklink" />
      </div>
      <header>
        <h1 className="font-semibold text-xl">工作链接</h1>
        <p className="text-muted-foreground text-sm">
          会话 → 任务 → 探索/发现 → 资产的派生与归属关系。资产节点按既有范围规则显示（选中任务＝任务范围；
          未选任务＝公司或平台范围），范围外的节点不会出现。
        </p>
      </header>

      <div className="flex flex-wrap items-center gap-2">
        <FilterBar tasks={tasks} taskId={taskId} onTask={setTaskId} from={from} to={to} onFrom={setFrom} onTo={setTo} />
        <select
          aria-label="布局"
          className="h-8 rounded-md border bg-background px-2 text-sm"
          value={layout}
          title="布局：切换即按该布局重排全部节点"
          onChange={(e) => setLayout(e.target.value as GraphLayoutName)}
        >
          {(Object.keys(LAYOUT_PRESETS) as GraphLayoutName[]).map((k) => (
            <option key={k} value={k}>
              {LAYOUT_PRESETS[k].label}
            </option>
          ))}
        </select>
        <Button
          variant="outline"
          size="sm"
          className="h-8 text-xs"
          title="按当前布局重新排列（撤销手动拖动）"
          onClick={() => setGraphEpoch((k) => k + 1)}
        >
          一键重排
        </Button>
        <Button variant="outline" size="sm" className="h-8 text-xs" onClick={load} disabled={loading}>
          {loading ? "加载中…" : "刷新"}
        </Button>
        <div className="ml-auto flex items-center gap-2 text-muted-foreground text-xs">
          <span>
            {nodes.length} 节点 / {edges.length} 边
          </span>
          {Object.keys(KIND_META).map((k) => (
            <Badge key={k} variant="outline" className="gap-1 text-[10px]">
              <span className="inline-block size-2 rounded-full" style={{ background: KIND_META[k]?.hex }} />
              {KIND_META[k]?.label}
            </Badge>
          ))}
        </div>
      </div>

      {error && (
        <div className="rounded-md border border-red-500/30 bg-red-500/10 px-3 py-2 text-red-600 text-xs">{error}</div>
      )}
      {graph?.truncated && (
        <div
          role="status"
          className="rounded-md border border-amber-500/40 bg-amber-500/10 px-3 py-2 text-amber-700 text-xs dark:text-amber-300"
        >
          结果已截断：{graph.hint || `节点数超过上限 ${graph.limit}——请缩小范围`}
        </div>
      )}

      <div className="relative h-[calc(100vh-280px)] min-h-[440px] overflow-hidden rounded-lg border bg-background">
        <div ref={containerRef} className="h-full w-full" />
        {graphError && (
          <div className="absolute inset-0 flex items-center justify-center">
            <div className="text-center">
              <div className="mb-2 text-red-500 text-sm">{graphError}</div>
              <Button
                size="sm"
                variant="outline"
                className="h-7 text-xs"
                onClick={() => {
                  setGraphError("");
                  setGraphEpoch((k) => k + 1);
                }}
              >
                重试
              </Button>
            </div>
          </div>
        )}
        {!loading && !error && !graphError && nodes.length === 0 && (
          <div className="pointer-events-none absolute inset-0 flex items-center justify-center text-muted-foreground text-sm">
            {taskId ? "该任务在当前时间窗内没有可显示的节点" : "当前时间窗内没有任务——放宽时间范围或选择具体任务"}
          </div>
        )}
      </div>

      <NodeIndex nodes={nodes} onPick={setSelected} />
      <NodeSheet node={selected} nodes={nodes} edges={edges} onClose={() => setSelected(null)} onHop={setSelected} />
    </div>
  );
}
