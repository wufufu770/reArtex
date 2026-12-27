"use client";

import * as React from "react";

import Link from "next/link";

import { Link2Icon, TargetIcon, UnlinkIcon, UsersIcon } from "lucide-react";
import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Separator } from "@/components/ui/separator";
import { api } from "@/lib/api";
import type { Session, SessionMember } from "@/lib/session-types";
import type { Agent, Task } from "@/lib/types";

import { attachmentTypeLabel, memberDisplayName, presenceMeta } from "./session-format";
import { PresenceDot } from "./session-roster";

const ROLE_LABELS: Record<string, string> = {
  dispatcher: "分发者",
  member: "成员",
  observer: "观察者",
};

// SessionSidePanel 是会话页右侧抽屉的内容：任务绑定 + 关联的工件 + 参与 agent 的状态。
export function SessionSidePanel({
  session,
  members,
  agentByKey,
  onBindTask,
  onUnbindTask,
}: {
  session: Session;
  members: SessionMember[];
  agentByKey: Map<string, Agent>;
  // 上下文绑定（0.17.84）：空态的「绑定任务」入口（绑定/解绑走会话 PATCH）。
  onBindTask: (taskId: number) => void;
  onUnbindTask: () => void;
}) {
  const attachments = session.attachments ?? [];
  const [tasks, setTasks] = React.useState<Task[]>([]);
  const [tasksErr, setTasksErr] = React.useState("");
  const [tasksTick, setTasksTick] = React.useState(0);
  const tasksErrToasted = React.useRef(false);
  // biome-ignore lint/correctness/useExhaustiveDependencies: tasksTick 是显式重试触发器
  React.useEffect(() => {
    let active = true;
    api
      .tasks()
      .then((r) => {
        if (!active) return;
        setTasks(r.tasks);
        setTasksErr("");
        tasksErrToasted.current = false;
      })
      .catch((e: unknown) => {
        if (!active) return;
        const msg = e instanceof Error ? e.message : String(e);
        setTasksErr(msg);
        // 保留上次成功快照，不把读取失败伪装成「无任务可绑定」；首错 toast 一次。
        if (!tasksErrToasted.current) {
          tasksErrToasted.current = true;
          toast.error(`读取任务列表失败：${msg}`);
        }
      });
    return () => {
      active = false;
    };
  }, [tasksTick]);
  return (
    <div className="flex flex-col gap-4 p-4">
      {/* 上下文绑定（0.17.84）：会话↔任务绑定可见、可设、可换、可解。 */}
      <section className="flex flex-col gap-2">
        <h3 className="flex items-center gap-1.5 font-medium text-xs">
          <TargetIcon className="size-3.5" />
          任务绑定
        </h3>
        {session.task_id != null ? (
          <div className="flex items-center gap-2 rounded-md border px-2 py-1.5">
            <Link
              href={`/function/tasks/detail?id=${session.task_id}`}
              className="min-w-0 flex-1 truncate text-primary text-xs hover:underline"
              title="打开任务详情"
            >
              任务 #{session.task_id}
            </Link>
            <button
              type="button"
              onClick={onUnbindTask}
              className="shrink-0 rounded p-1 text-muted-foreground transition-colors hover:text-foreground"
              title="解除绑定"
            >
              <UnlinkIcon className="size-3" />
            </button>
          </div>
        ) : (
          <>
            <p className="text-muted-foreground text-xs">未绑定任务——绑定后 agent 处理时自动带上任务上下文</p>
            {tasksErr && (
              <p role="alert" className="flex flex-wrap items-center gap-2 text-xs text-destructive">
                <span>任务列表加载失败：{tasksErr}（不代表没有可绑定任务）</span>
                <button type="button" className="underline" onClick={() => setTasksTick((n) => n + 1)}>
                  重试
                </button>
              </p>
            )}
            <select
              className="rounded-md border bg-background px-2 py-1.5 text-xs"
              value=""
              onChange={(e) => {
                if (e.target.value !== "") onBindTask(Number(e.target.value));
              }}
            >
              <option value="">— 绑定任务 —</option>
              {tasks.map((t) => (
                <option key={t.id} value={t.id}>
                  #{t.id} {(t.name || t.description || `任务 ${t.id}`).slice(0, 50)}
                </option>
              ))}
            </select>
          </>
        )}
      </section>

      <Separator />

      <section className="flex flex-col gap-2">
        <h3 className="flex items-center gap-1.5 font-medium text-xs">
          <Link2Icon className="size-3.5" />
          关联工件
        </h3>
        {attachments.length === 0 ? (
          <p className="text-muted-foreground text-xs">未关联任务 / 策略 / 资产</p>
        ) : (
          <ul className="flex flex-col gap-1.5">
            {attachments.map((attachment) => (
              <li
                key={`${attachment.attachment_type}:${attachment.identity_key}`}
                className="flex min-w-0 items-center gap-2 rounded-md border px-2 py-1.5"
              >
                <Badge variant="outline" className="shrink-0 px-1 py-0 text-[10px]">
                  {attachmentTypeLabel(attachment.attachment_type)}
                </Badge>
                <span className="min-w-0 flex-1 truncate text-xs" title={attachment.identity_key}>
                  {attachment.identity_key}
                </span>
              </li>
            ))}
          </ul>
        )}
      </section>

      <Separator />

      <section className="flex flex-col gap-2">
        <h3 className="flex items-center gap-1.5 font-medium text-xs">
          <UsersIcon className="size-3.5" />
          参与 agent
        </h3>
        {members.length === 0 ? (
          <p className="text-muted-foreground text-xs">暂无成员</p>
        ) : (
          <ul className="flex flex-col gap-2">
            {members.map((member) => {
              const meta = presenceMeta(member.presence);
              return (
                <li key={member.agent_key} className="flex min-w-0 flex-col gap-0.5">
                  <div className="flex min-w-0 items-center gap-1.5">
                    <PresenceDot presence={member.presence} />
                    <span className="min-w-0 flex-1 truncate font-medium text-xs">
                      {memberDisplayName(member, agentByKey)}
                    </span>
                    <Badge variant="secondary" className="shrink-0 px-1 py-0 text-[9px]">
                      {ROLE_LABELS[member.role] ?? member.role}
                    </Badge>
                  </div>
                  <span className="pl-3.5 text-[11px] text-muted-foreground">
                    {meta.label}
                    {member.presence === "blocked" && member.blocked_on ? ` · 卡在 ${member.blocked_on}` : ""}
                    {member.presence === "blocked" && member.eta_minutes != null
                      ? ` · 预计还需 ${member.eta_minutes} 分钟`
                      : ""}
                  </span>
                </li>
              );
            })}
          </ul>
        )}
      </section>
    </div>
  );
}
