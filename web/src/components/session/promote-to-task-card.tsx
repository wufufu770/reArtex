"use client";

import { useRouter } from "next/navigation";

import { ArrowUpRight } from "lucide-react";

// PromoteToTaskCard —— 会话尾部的「升级为任务」卡片（M-03）。
//
// 只渲染按钮与载荷摘要；人点击才把预填载荷带到 Tasks 创建页（/function/tasks?handoff=…），
// 用户在 Tasks 页的新建任务抽屉里确认后才真正创建。本组件**不调用任何创建任务
// 接口、不派生任何后台任务**——「不点不创建」由组件边界保证（整个文件没有创建调用，
// 唯一副作用是导航）。
export interface PromotePayload {
  name: string; // 预填任务名（会话标题）
  description: string; // 预填描述（来源说明，事实性信息）
  goal: string; // 目标留空由用户在 Tasks 页填写
  conversation_id: number; // 来源会话（溯源用，不参与创建逻辑）
}

export function PromoteToTaskCard({ payload }: { payload: PromotePayload }) {
  const router = useRouter();
  const promote = () => {
    router.push(`/function/tasks?handoff=${encodeURIComponent(JSON.stringify(payload))}`);
  };
  return (
    <section className="mx-4 mb-2 rounded-md border border-dashed p-3">
      <h3 className="flex items-center gap-1.5 font-medium text-sm">
        <ArrowUpRight className="size-4 text-muted-foreground" />
        Promote to Task
      </h3>
      <p className="mt-1 line-clamp-2 text-muted-foreground text-xs">{payload.name}</p>
      <p className="mt-0.5 text-[11px] text-muted-foreground">
        载荷将预填到 Tasks 新建表单；在 Tasks 页确认后才创建，本会话不会自动建任务。
      </p>
      <button
        type="button"
        onClick={promote}
        className="mt-2 inline-flex items-center gap-1 rounded-md border px-2.5 py-1 text-xs transition-colors hover:bg-accent"
      >
        升级为任务（在 Tasks 页确认后才创建）
      </button>
    </section>
  );
}
