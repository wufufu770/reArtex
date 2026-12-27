"use client";

// 三种会话形态的创建入口（旧会话 / 群聊 / 总控）。
//
// 形态与后端对齐：
//   - 群聊   → POST /api/sessions { kind: "chat" }    @ 定向必醒，回复进会话流
//   - 总控   → POST /api/sessions { kind: "master", goal? } 群聊全部能力 + 创建即编排
//             （goal 非空 ⇒ 后端建任务并绑定，进展直接播报进会话流）
//   - 旧会话 → 不在这里建：滚回 DraftChat（选 agent、首条消息懒创建）——与迁移期
//     的旧对话流同一条路，避免出现「空对话」半截状态。
//
// 群聊/总控的成员从「可对话 agent」里多选（默认 auto 为分发者）；总控另带目标框。

import * as React from "react";

import { Loader2Icon, MessagesSquare, Radar, UserRound } from "lucide-react";
import { toast } from "sonner";

import { Button } from "@/components/ui/button";
import { Checkbox } from "@/components/ui/checkbox";
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Textarea } from "@/components/ui/textarea";
import { api } from "@/lib/api";
import type { Session } from "@/lib/session-types";
import type { Agent, Task } from "@/lib/types";

type FormKind = "chat" | "master" | "legacy";

const FORM_META: Record<FormKind, { title: string; desc: string; icon: React.ReactNode }> = {
  chat: {
    title: "群聊",
    desc: "人 + 多个 agent 同一条消息流，@谁谁响应，回复直接进群。",
    icon: <MessagesSquare className="size-5" />,
  },
  master: {
    title: "总控",
    desc: "指挥室：创建即按目标起任务，规划/认领/执行进展自动播报进群。",
    icon: <Radar className="size-5" />,
  },
  legacy: {
    title: "旧会话",
    desc: "与单个 agent 的一对一对话（原 ARTEX 形态）。",
    icon: <UserRound className="size-5" />,
  },
};

export function CreateSessionDialog({
  open,
  onOpenChange,
  agents,
  onCreated,
  onPickLegacy,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  agents: Agent[];
  onCreated: (session: Session) => void;
  onPickLegacy: (agentKey: string) => void;
}) {
  const [form, setForm] = React.useState<FormKind>("chat");
  const [selected, setSelected] = React.useState<string[]>(["auto"]);
  const [goal, setGoal] = React.useState("");
  const [sessionName, setSessionName] = React.useState("");
  const [legacyAgent, setLegacyAgent] = React.useState("auto");
  // 上下文绑定（0.17.84）：可选绑定已有任务（后端 createSession 早已支持 task_id）。
  const [bindTaskId, setBindTaskId] = React.useState("");
  const [tasks, setTasks] = React.useState<Task[]>([]);
  const [tasksErr, setTasksErr] = React.useState("");
  const [tasksTick, setTasksTick] = React.useState(0);
  const tasksErrToasted = React.useRef(false);
  const [submitting, setSubmitting] = React.useState(false);

  // 打开时回到默认形态（群聊），成员保留上次选择 —— 重开一次不必重新勾。
  React.useEffect(() => {
    if (open) {
      setForm("chat");
      setGoal("");
      setSessionName("");
      setBindTaskId("");
    }
  }, [open]);

  // biome-ignore lint/correctness/useExhaustiveDependencies: tasksTick 是显式重试触发器
  React.useEffect(() => {
    if (!open) return;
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
  }, [open, tasksTick]);

  const toggleAgent = (key: string) => {
    setSelected((prev) => (prev.includes(key) ? prev.filter((k) => k !== key) : [...prev, key]));
  };

  async function submit() {
    if (submitting) return;
    if (form === "legacy") {
      // 旧会话不在这里建（首条消息懒创建）⇒ 切到草稿区必须给出**显式反馈**，
      // 否则右栏若本来就停在草稿区，用户会以为点了没反应。
      const agentName = agents.find((a) => a.key === legacyAgent)?.name ?? legacyAgent;
      onPickLegacy(legacyAgent);
      onOpenChange(false);
      toast.info(`旧会话（${agentName}）已就绪：在输入框发送第一条消息即创建`);
      return;
    }
    const members = selected.length > 0 ? selected : ["auto"];
    const trimmedGoal = goal.trim();
    const boundTask = bindTaskId !== "" ? Number(bindTaskId) : null;
    if (form === "master" && trimmedGoal === "" && boundTask == null) {
      toast.error("总控会话需要填任务目标或绑定已有任务（也可以留空创建，之后在群里 @auto 说目标）");
      return;
    }
    setSubmitting(true);
    try {
      const created = await api.createSession({
        kind: form === "master" ? "master" : "chat",
        agents: members,
        dispatcher: members.includes("auto") ? "auto" : members[0],
        // 可选显式名（A4）：不填走三轨命名的自动档（首条人话生成标题）。
        ...(sessionName.trim() !== "" ? { name: sessionName.trim() } : {}),
        // 绑定已有任务与 goal 新建任务互斥：绑了旧任务就不起新任务。
        ...(form === "master" && boundTask == null && trimmedGoal !== "" ? { goal: trimmedGoal } : {}),
        ...(boundTask != null ? { task_id: boundTask } : {}),
      });
      onCreated(created);
      onOpenChange(false);
      if (boundTask != null) {
        toast.success(`会话已绑定任务 #${boundTask}：agent 处理时自动带上该任务上下文`);
      } else if (form === "master") {
        toast.success(
          created.task_id ? `总控已创建：任务 #${created.task_id} 编排中，进展将播报进本会话` : "总控已创建",
        );
      } else {
        toast.success("群聊已创建：在下方输入消息，@ 成员即可唤醒它");
      }
    } catch (e) {
      toast.error(`新建失败：${(e as Error).message}`);
    } finally {
      setSubmitting(false);
    }
  }

  const busy = submitting;

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="max-w-lg">
        <DialogHeader>
          <DialogTitle>新建会话</DialogTitle>
          <DialogDescription>选择会话形态：三种形态承载不同的协作方式。</DialogDescription>
        </DialogHeader>
        <div className="grid gap-2">
          {(Object.keys(FORM_META) as FormKind[]).map((kind) => {
            const meta = FORM_META[kind];
            const active = form === kind;
            return (
              <button
                key={kind}
                type="button"
                onClick={() => setForm(kind)}
                className={`flex items-start gap-3 rounded-lg border p-3 text-left transition-colors ${
                  active ? "border-primary bg-accent" : "hover:bg-accent/50"
                }`}
              >
                <span className="mt-0.5 text-primary">{meta.icon}</span>
                <span className="min-w-0">
                  <span className="block font-medium text-sm">{meta.title}</span>
                  <span className="block text-muted-foreground text-xs">{meta.desc}</span>
                </span>
              </button>
            );
          })}
        </div>

        {form !== "legacy" ? (
          <div className="grid gap-2">
            <div className="grid gap-1.5">
              <label className="font-medium text-sm" htmlFor="session-name">
                会话名称（可选）
              </label>
              <Input
                id="session-name"
                value={sessionName}
                onChange={(e) => setSessionName(e.target.value)}
                placeholder="不填则用首条消息自动生成标题"
                className="h-8"
              />
            </div>
            <div className="font-medium text-sm">成员（{selected.length} 人，分发者默认 auto）</div>
            <div className="flex flex-wrap gap-1.5">
              {agents.map((a) => (
                <span
                  key={a.key}
                  className="flex items-center gap-1.5 rounded-md border px-2 py-1 text-xs has-[[data-state=checked]]:border-primary"
                >
                  <Checkbox
                    checked={selected.includes(a.key)}
                    onCheckedChange={() => toggleAgent(a.key)}
                    aria-label={`选择成员 ${a.name}`}
                  />
                  {a.name}
                </span>
              ))}
            </div>
            {/* 上下文绑定（0.17.84）：绑定已有任务 ⇒ agent 的工具/记忆/联网按该任务
                的身份放行（sessions.task_id），findings 抽屉也跟随它。 */}
            <div className="grid gap-1.5">
              <label className="font-medium text-sm" htmlFor="bind-task">
                绑定已有任务（可选）
              </label>
              <select
                id="bind-task"
                value={bindTaskId}
                onChange={(e) => {
                  setBindTaskId(e.target.value);
                  if (e.target.value !== "") setGoal("");
                }}
                className="rounded-md border bg-background px-2 py-1.5 text-sm"
              >
                <option value="">— 不绑定（纯对话）—</option>
                {tasks.map((t) => (
                  <option key={t.id} value={t.id}>
                    #{t.id} {(t.name || t.description || `任务 ${t.id}`).slice(0, 60)}
                  </option>
                ))}
              </select>
              {tasksErr && (
                <div role="alert" className="flex flex-wrap items-center gap-2 text-xs text-destructive">
                  <span>任务列表加载失败：{tasksErr}（不代表没有可绑定任务）</span>
                  <Button type="button" size="sm" variant="outline" onClick={() => setTasksTick((n) => n + 1)}>
                    重试
                  </Button>
                </div>
              )}
              <span className="text-muted-foreground text-xs">
                绑定后 @ 唤醒的 agent 自动带上任务上下文（工具/漏洞/联网按任务身份放行）
              </span>
            </div>
          </div>
        ) : (
          <div className="grid gap-2">
            <div className="font-medium text-sm">对话对象</div>
            <select
              value={legacyAgent}
              onChange={(e) => setLegacyAgent(e.target.value)}
              className="rounded-md border bg-background px-2 py-1.5 text-sm"
            >
              {agents.map((a) => (
                <option key={a.key} value={a.key}>
                  {a.name}
                </option>
              ))}
            </select>
          </div>
        )}

        {form === "master" && (
          <div className="grid gap-2">
            <div className="font-medium text-sm">任务目标</div>
            {bindTaskId !== "" ? (
              <div className="rounded-md border border-dashed p-2 text-muted-foreground text-xs">
                已绑定已有任务 #{bindTaskId}——目标由该任务决定，不需要再填（要按新目标起新任务就改回「不绑定」）。
              </div>
            ) : (
              <Textarea
                value={goal}
                onChange={(e) => setGoal(e.target.value)}
                placeholder="例：对 192.168.132.77 做端口探测，只针对这个 IP"
                rows={3}
              />
            )}
          </div>
        )}

        <div className="flex justify-end gap-2">
          <Button variant="outline" onClick={() => onOpenChange(false)}>
            取消
          </Button>
          <Button onClick={() => void submit()} disabled={busy}>
            {busy && <Loader2Icon className="size-4 animate-spin" />}
            {form === "legacy" ? "去发第一条消息" : "创建"}
          </Button>
        </div>
      </DialogContent>
    </Dialog>
  );
}
