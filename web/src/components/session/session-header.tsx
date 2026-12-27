"use client";

import * as React from "react";

import Link from "next/link";

import {
  Bot,
  Link2Icon,
  MoreHorizontalIcon,
  PencilIcon,
  PinIcon,
  PinOffIcon,
  PlusIcon,
  TargetIcon,
  Trash2Icon,
  UnlinkIcon,
  UserMinusIcon,
} from "lucide-react";
import { toast } from "sonner";

import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "@/components/ui/alert-dialog";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuGroup,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover";
import { api } from "@/lib/api";
import type { Session, SessionMember } from "@/lib/session-types";
import type { Agent, Task } from "@/lib/types";
import { cn, getInitials } from "@/lib/utils";

import { memberDisplayName, presenceMeta, sessionDisplayName, sessionNameSourceLabel } from "./session-format";
import { PresenceDot } from "./session-roster";

export interface SessionHeaderProps {
  session: Session;
  members: SessionMember[];
  agentByKey: Map<string, Agent>;
  // 可加入的 agent 候选（不在席上的对话型 agent）。
  candidates: Agent[];
  onRename: (name: string) => void;
  onTogglePin: () => void;
  // 上下文绑定（0.17.84）：绑定/解绑已有任务（sessions.task_id）。
  onBindTask: (taskId: number) => void;
  onUnbindTask: () => void;
  onDelete: () => void;
  onAddMember: (agentKey: string) => void;
  onRemoveMember: (agentKey: string) => void;
  // 更新成员在场状态（PATCH /sessions/{id}/members/{agent}）；未提供时状态菜单不出现。
  onSetPresence?: (agentKey: string, presence: string) => void;
  // 会话流 / 旧对话记录 的切换条（由调用方渲染）。
  tabs?: React.ReactNode;
  // 右侧抽屉的触发按钮。
  aside?: React.ReactNode;
  busy?: boolean;
}

const KIND_LABELS: Record<string, string> = {
  task_hall: "任务大厅",
  side_question: "旁路",
};

// SessionHeader 是会话页顶部：会话名（可改）+ agent 花名册（presence 状态点）+ 操作。
export function SessionHeader({
  session,
  members,
  agentByKey,
  candidates,
  onRename,
  onTogglePin,
  onBindTask,
  onUnbindTask,
  onDelete,
  onAddMember,
  onRemoveMember,
  onSetPresence,
  tabs,
  aside,
  busy,
}: SessionHeaderProps) {
  const [editing, setEditing] = React.useState(false);
  const [draft, setDraft] = React.useState(session.name);
  const [deleteOpen, setDeleteOpen] = React.useState(false);
  // 绑定任务的候选列表（选择弹层打开时现拉）。
  const [pickOpen, setPickOpen] = React.useState(false);
  const [bindTasks, setBindTasks] = React.useState<Task[]>([]);
  const [bindTasksErr, setBindTasksErr] = React.useState("");
  const [bindTasksTick, setBindTasksTick] = React.useState(0);
  const bindTasksErrToasted = React.useRef(false);
  const inputRef = React.useRef<HTMLInputElement>(null);
  const pinned = Boolean(session.pinned_at);

  // biome-ignore lint/correctness/useExhaustiveDependencies: bindTasksTick 是显式重试触发器
  React.useEffect(() => {
    if (!pickOpen) return;
    let active = true;
    api
      .tasks()
      .then((r) => {
        if (!active) return;
        setBindTasks(r.tasks);
        setBindTasksErr("");
        bindTasksErrToasted.current = false;
      })
      .catch((e: unknown) => {
        if (!active) return;
        const msg = e instanceof Error ? e.message : String(e);
        setBindTasksErr(msg);
        // 保留上次成功快照，不把读取失败伪装成「暂无可绑定的任务」；首错 toast 一次。
        if (!bindTasksErrToasted.current) {
          bindTasksErrToasted.current = true;
          toast.error(`读取可绑定任务失败：${msg}`);
        }
      });
    return () => {
      active = false;
    };
  }, [pickOpen, bindTasksTick]);

  React.useEffect(() => {
    if (!editing) return;
    setDraft(session.name);
    inputRef.current?.focus();
    inputRef.current?.select();
  }, [editing, session.name]);

  function commit() {
    const value = draft.trim();
    setEditing(false);
    if (!value || value === session.name) return;
    onRename(value);
  }

  return (
    <div className="flex min-w-0 flex-col gap-2 border-b px-4 py-2.5">
      <div className="flex min-w-0 items-center gap-2">
        {editing ? (
          <input
            ref={inputRef}
            value={draft}
            onChange={(event) => setDraft(event.target.value)}
            onBlur={commit}
            onKeyDown={(event) => {
              if (event.key === "Enter") commit();
              if (event.key === "Escape") setEditing(false);
            }}
            className="min-w-0 max-w-72 flex-1 rounded-md border border-input bg-background px-2 py-1 text-sm"
            aria-label="会话名"
          />
        ) : (
          <button
            type="button"
            onDoubleClick={() => setEditing(true)}
            title="双击重命名"
            className="min-w-0 max-w-72 truncate text-left font-medium text-sm hover:underline"
          >
            {sessionDisplayName(session)}
          </button>
        )}
        {session.kind !== "chat" && KIND_LABELS[session.kind] && (
          <Badge variant="outline" className="shrink-0 px-1.5 py-0 text-[10px]">
            {KIND_LABELS[session.kind]}
          </Badge>
        )}
        {/* A4：默认名不算信息，不渲染徽章；只有用户命名/生成标题才值得占一格。 */}
        {session.name_source !== "default" && (
          <Badge variant="secondary" className="shrink-0 px-1.5 py-0 text-[10px]">
            {sessionNameSourceLabel(session)}
          </Badge>
        )}
        {/* 上下文绑定（0.17.84）：绑定任务可见（点击进任务详情）。 */}
        {session.task_id != null && (
          <Link
            href={`/function/tasks/detail?id=${session.task_id}`}
            className="flex shrink-0 items-center gap-1 rounded-full border px-1.5 py-0 font-medium text-[10px] text-primary hover:bg-accent"
            title="会话已绑定任务（点击打开任务详情）"
          >
            <TargetIcon className="size-3" />
            任务 #{session.task_id}
          </Link>
        )}
        <div className="ml-auto flex min-w-0 items-center gap-1.5">
          {tabs}
          {aside}
          <DropdownMenu>
            <DropdownMenuTrigger asChild>
              <Button variant="ghost" size="icon-sm" className="text-muted-foreground" aria-label="会话操作">
                <MoreHorizontalIcon />
              </Button>
            </DropdownMenuTrigger>
            <DropdownMenuContent align="end">
              <DropdownMenuGroup>
                <DropdownMenuItem onSelect={() => setEditing(true)}>
                  <PencilIcon />
                  重命名
                </DropdownMenuItem>
                <DropdownMenuItem onSelect={onTogglePin}>
                  {pinned ? <PinOffIcon /> : <PinIcon />}
                  {pinned ? "取消置顶" : "置顶"}
                </DropdownMenuItem>
                {session.task_id == null ? (
                  <DropdownMenuItem onSelect={() => setPickOpen(true)}>
                    <TargetIcon />
                    绑定任务…
                  </DropdownMenuItem>
                ) : (
                  <>
                    {/* 后端首个为准：已绑定时直接 bind_task 必然 409，先解绑再绑定。 */}
                    <DropdownMenuItem disabled>
                      <TargetIcon />
                      换绑需先解除当前绑定
                    </DropdownMenuItem>
                    <DropdownMenuItem onSelect={onUnbindTask}>
                      <UnlinkIcon />
                      解除绑定（任务 #{session.task_id}）
                    </DropdownMenuItem>
                  </>
                )}
              </DropdownMenuGroup>
              <DropdownMenuSeparator />
              <DropdownMenuGroup>
                <DropdownMenuItem variant="destructive" onSelect={() => setDeleteOpen(true)}>
                  <Trash2Icon />
                  删除
                </DropdownMenuItem>
              </DropdownMenuGroup>
            </DropdownMenuContent>
          </DropdownMenu>
        </div>
      </div>

      <div className="flex min-w-0 flex-wrap items-center gap-1.5">
        {members.length === 0 && <span className="text-muted-foreground text-xs">暂无成员</span>}
        {members.map((member) => {
          const meta = presenceMeta(member.presence);
          const name = memberDisplayName(member, agentByKey);
          return (
            <DropdownMenu key={member.agent_key}>
              <DropdownMenuTrigger asChild>
                <button
                  type="button"
                  className={cn(
                    "flex min-w-0 items-center gap-1.5 rounded-md border px-1.5 py-0.5 text-xs hover:bg-accent/50",
                    member.left_at && "opacity-60",
                  )}
                  title={`${name} · ${meta.label}${member.role === "dispatcher" ? " · 分发者" : ""}`}
                >
                  <span className="flex size-4 shrink-0 items-center justify-center rounded-full bg-muted text-[9px]">
                    {getInitials(name)}
                  </span>
                  <PresenceDot presence={member.presence} />
                  <span className="max-w-28 truncate">{name}</span>
                </button>
              </DropdownMenuTrigger>
              <DropdownMenuContent align="start">
                {onSetPresence && !member.left_at && (
                  <DropdownMenuGroup>
                    <DropdownMenuItem onSelect={() => onSetPresence(member.agent_key, "listening")}>
                      在听
                    </DropdownMenuItem>
                    <DropdownMenuItem onSelect={() => onSetPresence(member.agent_key, "working")}>
                      工作中
                    </DropdownMenuItem>
                    <DropdownMenuItem onSelect={() => onSetPresence(member.agent_key, "blocked")}>
                      需关注（阻塞）
                    </DropdownMenuItem>
                    <DropdownMenuItem onSelect={() => onSetPresence(member.agent_key, "idle")}>
                      在席（空闲）
                    </DropdownMenuItem>
                  </DropdownMenuGroup>
                )}
                {onSetPresence && !member.left_at && <DropdownMenuSeparator />}
                <DropdownMenuGroup>
                  <DropdownMenuItem
                    disabled={member.role === "dispatcher"}
                    onSelect={() => onRemoveMember(member.agent_key)}
                  >
                    <UserMinusIcon />
                    移出会话
                  </DropdownMenuItem>
                </DropdownMenuGroup>
              </DropdownMenuContent>
            </DropdownMenu>
          );
        })}
        <Popover>
          <PopoverTrigger asChild>
            <Button size="sm" variant="ghost" className="h-6 px-1.5 text-xs" disabled={busy}>
              <PlusIcon />
              添加 agent
            </Button>
          </PopoverTrigger>
          <PopoverContent align="start" className="w-56 p-1">
            <p className="px-2 py-1 font-medium text-[11px] text-muted-foreground">加入会话</p>
            {candidates.length === 0 && <p className="px-2 py-1.5 text-muted-foreground text-xs">没有可加入的 agent</p>}
            {candidates.map((agent) => (
              <button
                key={agent.key}
                type="button"
                disabled={busy}
                onClick={() => onAddMember(agent.key)}
                className="flex w-full items-center gap-2 rounded px-2 py-1.5 text-left text-sm hover:bg-accent disabled:opacity-50"
              >
                <Bot className="size-3.5 shrink-0" />
                <span className="min-w-0 flex-1 truncate">{agent.name}</span>
                <span className="shrink-0 text-[11px] text-muted-foreground">{agent.key}</span>
              </button>
            ))}
          </PopoverContent>
        </Popover>
        {(session.attachments ?? []).length > 0 && (
          <span className="flex items-center gap-1 text-[11px] text-muted-foreground">
            <Link2Icon className="size-3" />
            {session.attachments?.length} 个关联工件
          </span>
        )}
      </div>

      {/* 绑定任务的选择弹层（菜单外独立一层，避免 Popover 嵌 DropdownMenu 焦点打架）。
          仅在未绑定时可打开，避免对已绑定会话发 bind_task 触发 409。 */}
      <Dialog open={pickOpen && session.task_id == null} onOpenChange={setPickOpen}>
        <DialogContent className="max-w-sm">
          <DialogHeader>
            <DialogTitle>绑定任务</DialogTitle>
            <DialogDescription>
              选一个已有任务绑定到本会话，agent 处理时自动带上任务上下文；已绑定会话需先解绑再换绑。
            </DialogDescription>
          </DialogHeader>
          <div className="grid max-h-72 gap-1 overflow-y-auto">
            {bindTasksErr && (
              <div role="alert" className="flex flex-wrap items-center gap-2 py-2 text-xs text-destructive">
                <span>任务列表加载失败：{bindTasksErr}（不代表暂无可绑定的任务）</span>
                <Button size="sm" variant="outline" onClick={() => setBindTasksTick((n) => n + 1)}>
                  重试
                </Button>
              </div>
            )}
            {bindTasks.length === 0 && !bindTasksErr && (
              <p className="py-2 text-muted-foreground text-sm">暂无可绑定的任务</p>
            )}
            {bindTasks.map((t) => (
              <button
                key={t.id}
                type="button"
                disabled={busy}
                onClick={() => {
                  setPickOpen(false);
                  onBindTask(Number(t.id));
                }}
                className="flex w-full items-center gap-2 rounded px-2 py-1.5 text-left text-sm hover:bg-accent disabled:opacity-50"
              >
                <TargetIcon className="size-3.5 shrink-0 text-primary" />
                <span className="min-w-0 flex-1 truncate">
                  #{t.id} {(t.name || t.description || `任务 ${t.id}`).slice(0, 60)}
                </span>
              </button>
            ))}
          </div>
        </DialogContent>
      </Dialog>

      <AlertDialog open={deleteOpen} onOpenChange={setDeleteOpen}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>删除会话「{sessionDisplayName(session)}」？</AlertDialogTitle>
            <AlertDialogDescription>会话消息和成员记录将一并删除，此操作不可撤销。</AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>取消</AlertDialogCancel>
            <AlertDialogAction onClick={onDelete}>删除</AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  );
}
