"use client";

import { Badge } from "@/components/ui/badge";

// SingleLoopBadge —— Legacy 会话（Conversation）单循环徽章（M-03）。
//
// 只在 conv.single_loop === "on"（0.15.44 #12 单循环硬锁，后端已把本会话工具面
// 剥掉 spawn_task、建任务只能走 propose_task_escalation 提议卡）时挂载。
// 计数来自 agent 列表接口的绑定数（tool_count / skill_count）；上下文百分比
// 后端还没有字段——缺失显示「—」，不编造数字（卡面纪律）。
export function SingleLoopBadge({
  toolCount,
  skillCount,
  contextPct,
}: {
  toolCount: number | null;
  skillCount: number | null;
  contextPct: number | null;
}) {
  const fmt = (v: number | null) => (v == null ? "—" : String(v));
  return (
    <Badge
      variant="outline"
      className="shrink-0 px-1.5 py-0 text-[10px]"
      title="单循环硬锁会话：本会话工具面已剥 spawn_task，建任务只能走人工批准的升级提议卡。上下文百分比待后端字段。"
    >
      Single Loop · {fmt(toolCount)} tools · {fmt(skillCount)} skills · {fmt(contextPct)}% context
    </Badge>
  );
}
