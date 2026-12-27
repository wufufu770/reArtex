"use client";

import * as React from "react";

import { ArrowDownIcon, PanelRightIcon } from "lucide-react";
import { toast } from "sonner";

import { Button } from "@/components/ui/button";
import {
  MessageScroller,
  MessageScrollerButton,
  MessageScrollerContent,
  MessageScrollerProvider,
  MessageScrollerViewport,
  useMessageScroller,
} from "@/components/ui/message-scroller";
import { Sheet, SheetContent, SheetDescription, SheetHeader, SheetTitle } from "@/components/ui/sheet";
import { api } from "@/lib/api";
import type { Session, SessionMember, SessionMessage } from "@/lib/session-types";
import type { Agent, ChatAttachment } from "@/lib/types";
import { cn } from "@/lib/utils";

import { SessionComposer } from "./session-composer";
import { SessionHeader } from "./session-header";
import { SessionSidePanel } from "./session-side-panel";
import { SessionTimeline } from "./session-timeline";

const PRESENCE_POLL_MS = 5000;

function mergeMessages(prev: SessionMessage[], next: SessionMessage[]): SessionMessage[] {
  if (next.length === 0) return prev;
  const byId = new Map<number, SessionMessage>();
  for (const message of prev) byId.set(message.id, message);
  for (const message of next) byId.set(message.id, message);
  return [...byId.values()].sort((a, b) => a.id - b.id);
}

// ScrollToEndOnSend：自己发出消息后回到底部 —— 哪怕之前翻到了上面，发出去的话也得
// 看得见；回到底部的同时恢复贴底跟随，这一回合陆续到的回复会接着往下贴。
// useMessageScroller 只能在 MessageScrollerProvider 里调用，所以单拎成一个组件。
function ScrollToEndOnSend({ seq }: { seq: number }) {
  const { scrollToEnd } = useMessageScroller();
  React.useEffect(() => {
    if (seq > 0) scrollToEnd();
  }, [seq, scrollToEnd]);
  return null;
}

export interface SessionViewProps {
  session: Session;
  agentByKey: Map<string, Agent>;
  // 可加入的 agent 候选（对话型 agent）。
  candidates: Agent[];
  // 该会话由旧对话迁移而来时，旧对话记录面板（渲染在「旧对话记录」页签里）。
  legacyPanel?: React.ReactNode;
  onSessionChanged: () => void;
  onSessionDeleted: (id: number) => void;
}

// SessionView 是会话页主体：会话头（名字 + 花名册 + 状态）· 共享消息流 · 输入框。
export function SessionView({
  session,
  agentByKey,
  candidates,
  legacyPanel,
  onSessionChanged,
  onSessionDeleted,
}: SessionViewProps) {
  const [messages, setMessages] = React.useState<SessionMessage[]>([]);
  const [members, setMembers] = React.useState<SessionMember[]>(session.members ?? []);
  const [attachments, setAttachments] = React.useState(session.attachments ?? []);
  // （0.17.85）任务大厅前端面已删：大厅额度（taskHallQuota）随大厅语义移除。
  const [running, setRunning] = React.useState(false);
  const [sending, setSending] = React.useState(false);
  const [busy, setBusy] = React.useState(false);
  const [panelOpen, setPanelOpen] = React.useState(false);
  // 页签始终默认「会话流」（群聊/总控的主界面）；「旧对话记录」只是迁移期的查阅
  // 入口，手点可达 —— 默认落进去会让群聊看起来「变回」旧会话。
  const [tab, setTab] = React.useState<"stream" | "legacy">("stream");
  const [uploading, setUploading] = React.useState(false);
  const [pendingAttachments, setPendingAttachments] = React.useState<ChatAttachment[]>([]);
  // 每成功发出一条消息 +1，驱动 ScrollToEndOnSend 回到底部（0 = 本次挂载还没发过）。
  const [sentSeq, setSentSeq] = React.useState(0);
  const cursorRef = React.useRef(0);
  // 显式消息读取错误态：历史会话读失败不能伪装成「没有消息」的空态，
  // 必须给出失败原因与重试入口（P2-10）。
  const [messagesError, setMessagesError] = React.useState("");
  const [messagesLoading, setMessagesLoading] = React.useState(true);
  const messagesSeqRef = React.useRef(0);

  // 换会话时重置：消息、名册、页签、运行状态与读取错误态。
  // 只认 session.id —— 父组件每次轮询都会重建 session 对象（含新的 members 数组），
  // 跟着它重置会把刚拉到的消息和用户选的页签清掉。
  // running 必须归零：否则旧会话仍在跑时切到新会话，增量轮询 effect 会因 session.id
  // 变化而立刻用 cursorRef=0 再发一次全量拉取，与 loadMessages() 并发写 messages/cursorRef。
  // biome-ignore lint/correctness/useExhaustiveDependencies: 只在换会话时重置。
  React.useEffect(() => {
    cursorRef.current = 0;
    setMessages([]);
    setMembers(session.members ?? []);
    setAttachments(session.attachments ?? []);
    setPendingAttachments([]);
    setTab("stream");
    setRunning(false);
    setSending(false);
    setMessagesError("");
  }, [session.id]);

  // 首次拉取消息（since=0 取全量），之后按 cursor 增量；失败留错供重试，
  // 不把读取失败画成空消息流。seq 用于丢弃切会话后的过期响应。
  const loadMessages = React.useCallback(async () => {
    const seq = ++messagesSeqRef.current;
    setMessagesLoading(true);
    setMessagesError("");
    try {
      const result = await api.sessionMessages(session.id, 0);
      if (seq !== messagesSeqRef.current) return;
      setMessages(result.items);
      cursorRef.current = result.cursor;
      setRunning(result.running);
    } catch (e) {
      if (seq !== messagesSeqRef.current) return;
      setMessagesError((e as Error).message || "未知错误");
    } finally {
      if (seq === messagesSeqRef.current) setMessagesLoading(false);
    }
  }, [session.id]);

  React.useEffect(() => {
    void loadMessages();
    return () => {
      messagesSeqRef.current += 1; // 丢弃卸载/换会话时的在途响应
    };
  }, [loadMessages]);

  // 有回合在跑时轮询增量。
  React.useEffect(() => {
    if (!running) return;
    let live = true;
    let timer: ReturnType<typeof setTimeout>;
    const tick = async () => {
      let keepPolling = true;
      try {
        const result = await api.sessionMessages(session.id, cursorRef.current);
        if (!live) return;
        // 增量拉取成功说明消息已补齐：清掉初始读取失败残留的错误横幅与重试按钮。
        setMessagesError("");
        if (result.items.length) setMessages((prev) => mergeMessages(prev, result.items));
        cursorRef.current = Math.max(cursorRef.current, result.cursor);
        keepPolling = result.running;
        setRunning(result.running);
      } catch {
        /* 瞬时失败：下一轮重试 */
      } finally {
        if (live && keepPolling) timer = setTimeout(() => void tick(), 1000);
      }
    };
    void tick();
    return () => {
      live = false;
      clearTimeout(timer);
    };
  }, [running, session.id]);

  // 名册 / 关联 / 额度：低频刷新（详情 + presence）。
  React.useEffect(() => {
    let live = true;
    let timer: ReturnType<typeof setTimeout>;
    const poll = async () => {
      try {
        const detail = await api.session(session.id);
        if (!live) return;
        if (detail.members) setMembers(detail.members);
        if (detail.attachments) setAttachments(detail.attachments);
      } catch {
        /* 详情接口不可用时用列表里带的摘要 */
      }
      try {
        const presence = await api.sessionPresence(session.id);
        if (live && presence.length) setMembers(presence);
      } catch {
        /* presence 读不到时保留上一次的名册 */
      }
      if (live) timer = setTimeout(() => void poll(), PRESENCE_POLL_MS);
    };
    void poll();
    return () => {
      live = false;
      clearTimeout(timer);
    };
  }, [session.id]);

  // 任务大厅型会话顺带读额度（没配额度时后端回 404 ⇒ 客户端兜成 null）。
  async function rename(name: string) {
    try {
      await api.updateSession(session.id, { name });
      onSessionChanged();
    } catch (error) {
      toast.error(`重命名失败：${(error as Error).message}`);
    }
  }

  async function togglePin() {
    try {
      await api.updateSession(session.id, { pinned: !session.pinned_at });
      onSessionChanged();
    } catch (error) {
      toast.error(`置顶失败：${(error as Error).message}`);
    }
  }

  // 上下文绑定（0.17.84）：绑定/解绑已有任务（sessions.task_id）——agent 的工具/
  // 记忆/联网按该任务身份放行，findings 抽屉跟随它。
  async function bindTask(taskId: number) {
    try {
      await api.updateSession(session.id, { bind_task: taskId });
      toast.success(`已绑定任务 #${taskId}：agent 处理时自动带上该任务上下文`);
      onSessionChanged();
    } catch (error) {
      toast.error(`绑定失败：${(error as Error).message}`);
    }
  }

  async function unbindTask() {
    try {
      await api.updateSession(session.id, { unbind_task: true });
      toast.success("已解除任务绑定");
      onSessionChanged();
    } catch (error) {
      toast.error(`解绑失败：${(error as Error).message}`);
    }
  }

  async function removeSession() {
    try {
      await api.deleteSession(session.id);
      onSessionDeleted(session.id);
    } catch (error) {
      toast.error(`删除失败：${(error as Error).message}`);
    }
  }

  async function addMember(agentKey: string) {
    setBusy(true);
    try {
      await api.addSessionMember(session.id, agentKey);
      onSessionChanged();
    } catch (error) {
      toast.error(`加入失败：${(error as Error).message}`);
    } finally {
      setBusy(false);
    }
  }

  // 更新成员在场状态（PATCH /sessions/{id}/members/{agent}）：working/blocked/
  // listening/idle。唤醒器会把 working 覆盖回 listening，所以这里主要是把卡住的
  // 成员标 blocked、或把误标的拨回 listening。
  async function setPresence(agentKey: string, presence: string) {
    setBusy(true);
    try {
      await api.updateSessionMemberPresence(session.id, agentKey, { presence });
      onSessionChanged();
    } catch (error) {
      toast.error(`状态更新失败：${(error as Error).message}`);
    } finally {
      setBusy(false);
    }
  }

  async function removeMember(agentKey: string) {
    setBusy(true);
    try {
      await api.removeSessionMember(session.id, agentKey);
      onSessionChanged();
    } catch (error) {
      toast.error(`移出失败：${(error as Error).message}`);
    } finally {
      setBusy(false);
    }
  }

  async function pickFiles(files: File[]) {
    if (files.length === 0) return;
    setUploading(true);
    try {
      // scope=session 的 id 必须与服务端校验目录一致：<workDir>/sessions/session-<id>/uploads/。
      const result = await api.chatUpload("session", `session-${session.id}`, files);
      setPendingAttachments((prev) => [...prev, ...result.attachments]);
    } catch (error) {
      toast.error(`上传失败：${(error as Error).message}`);
    } finally {
      setUploading(false);
    }
  }

  async function send(body: string, toAgent: string) {
    if (sending || running) return;
    setSending(true);
    try {
      const seated = members.some((member) => member.agent_key === toAgent);
      if (toAgent && !seated) {
        // @ 到不在席的 agent ⇒ 先热加入再定向（§4.3 的加入方式②）。
        try {
          await api.addSessionMember(session.id, toAgent);
        } catch (error) {
          toast.error(`加入会话失败：${(error as Error).message}`);
          // 向上抛让 SessionComposer 保留草稿与待发附件，不出现文案/附件撕裂（C-P2-11）。
          throw error;
        }
      }
      const atts = pendingAttachments;
      try {
        const result = (await api.postSessionMessage(session.id, {
          body,
          to_agent: toAgent,
          kind: "note",
          attachments: atts.length ? atts.map(({ name, path, size }) => ({ name, path, size })) : undefined,
        })) as { status?: string; message?: { body?: string } };
        // 失败关闭校验：带附件时确认服务端确实把清单写进了落库正文；没写进去就当发送失败，
        // 保留附件与草稿，绝不出现「上传成功 → chip 消失 → agent 拿不到文件」。
        if (atts.length && typeof result?.message?.body === "string") {
          const missing = atts.find((att) => !result.message?.body?.includes(att.path));
          if (missing) throw new Error(`附件 ${missing.name} 未写入会话消息，已保留草稿与附件`);
        }
        setPendingAttachments((prev) => prev.filter((item) => !atts.some((sent) => sent.path === item.path)));
        setRunning(true);
        setTab("stream");
        setSentSeq((seq) => seq + 1);
      } catch (error) {
        toast.error(`发送失败：${(error as Error).message}`);
        // 发送失败时不清 pendingAttachments，并向上抛让 SessionComposer 不清输入文本。
        throw error;
      }
    } finally {
      setSending(false);
    }
  }

  const sessionForPanel: Session = { ...session, members, attachments };
  const tabs = legacyPanel ? (
    <div className="flex items-center gap-0.5 rounded-md border p-0.5">
      <button
        type="button"
        onClick={() => setTab("stream")}
        className={cn(
          "rounded px-2 py-1 text-xs transition-colors",
          tab === "stream" ? "bg-accent text-accent-foreground" : "text-muted-foreground hover:text-foreground",
        )}
      >
        会话流
      </button>
      <button
        type="button"
        onClick={() => setTab("legacy")}
        className={cn(
          "rounded px-2 py-1 text-xs transition-colors",
          tab === "legacy" ? "bg-accent text-accent-foreground" : "text-muted-foreground hover:text-foreground",
        )}
      >
        旧对话记录
      </button>
    </div>
  ) : undefined;

  // 消息流内容分三态：读取失败（不画空消息） / 首次加载中 / 正常时间线。
  let streamContent: React.ReactNode;
  if (messages.length === 0 && messagesError) {
    streamContent = (
      <div role="alert" className="flex flex-col items-start gap-2 px-1 py-4 text-xs">
        <span className="text-destructive">会话消息读取失败，未显示空白消息流：{messagesError}</span>
        <Button
          variant="outline"
          size="sm"
          className="h-6 px-2 text-xs"
          disabled={messagesLoading}
          onClick={() => void loadMessages()}
        >
          {messagesLoading ? "重试中…" : "重试读取消息"}
        </Button>
      </div>
    );
  } else if (messages.length === 0 && messagesLoading) {
    streamContent = <p className="px-1 py-4 text-muted-foreground text-xs">加载会话消息…</p>;
  } else {
    streamContent = (
      <SessionTimeline
        messages={messages}
        agentByKey={agentByKey}
        emptyHint="这个会话还没有消息 —— 在下面输入，或 @ 一个 agent 让它加入。"
      />
    );
  }

  return (
    <div className="flex min-h-0 min-w-0 flex-1 flex-col">
      <SessionHeader
        session={sessionForPanel}
        members={members}
        agentByKey={agentByKey}
        candidates={candidates}
        onRename={(name) => void rename(name)}
        onTogglePin={() => void togglePin()}
        onBindTask={(taskId) => void bindTask(taskId)}
        onUnbindTask={() => void unbindTask()}
        onDelete={() => void removeSession()}
        onAddMember={(agentKey) => void addMember(agentKey)}
        onRemoveMember={(agentKey) => void removeMember(agentKey)}
        onSetPresence={(agentKey, presence) => void setPresence(agentKey, presence)}
        tabs={tabs}
        aside={
          <button
            type="button"
            onClick={() => setPanelOpen(true)}
            className="rounded p-1 text-muted-foreground hover:text-foreground"
            title="关联与状态"
            aria-label="打开关联与状态面板"
          >
            <PanelRightIcon className="size-4" />
          </button>
        }
        busy={busy}
      />

      {tab === "legacy" && legacyPanel ? (
        <div className="flex min-h-0 min-w-0 flex-1 flex-col">{legacyPanel}</div>
      ) : (
        <>
          {messagesError && messages.length > 0 && (
            <div
              role="alert"
              className="flex flex-wrap items-center gap-2 border-destructive/40 border-b bg-destructive/10 px-4 py-2 text-destructive text-xs"
            >
              <span>读取会话消息失败：{messagesError}（当前显示上次成功读取的内容）</span>
              <Button
                variant="outline"
                size="sm"
                className="h-6 px-2 text-xs"
                disabled={messagesLoading}
                onClick={() => void loadMessages()}
              >
                {messagesLoading ? "重试中…" : "重试"}
              </Button>
            </div>
          )}
          {/* 消息流：打开即落在最新消息（defaultScrollPosition="end"，换会话 = 重新挂载 = 重新落底）；
              停在底部时新消息自动跟随（autoScroll —— 用户往上翻了就不再拽回去）；离开顶 / 底端时
              浮出「回到顶部 / 回到底部」，贴端自动隐藏（显隐由组件按可滚方向切换）。 */}
          <MessageScrollerProvider autoScroll defaultScrollPosition="end">
            <MessageScroller className="min-w-0 flex-1">
              <MessageScrollerViewport aria-label="会话消息">
                <MessageScrollerContent className="gap-3 px-4 py-3">{streamContent}</MessageScrollerContent>
              </MessageScrollerViewport>
              {/* 两个按钮都给 ArrowDown：start 方向由 MessageScrollerButton 的样式自动转 180°。
                  常驻可见（用户要求一键直达，不要「滚离才浮现」的智能显隐）：覆盖库默认的
                  data-[active=false] 隐藏态（透明+平移出界+禁点）。 */}
              <MessageScrollerButton
                direction="start"
                title="回到顶部"
                className="data-[active=false]:pointer-events-auto data-[active=false]:translate-y-0 data-[active=false]:scale-100 data-[active=false]:opacity-100"
              >
                <ArrowDownIcon />
                <span className="sr-only">回到顶部</span>
              </MessageScrollerButton>
              <MessageScrollerButton
                direction="end"
                title="回到底部（最新消息）"
                className="data-[active=false]:pointer-events-auto data-[active=false]:translate-y-0 data-[active=false]:scale-100 data-[active=false]:opacity-100"
              >
                <ArrowDownIcon />
                <span className="sr-only">回到底部</span>
              </MessageScrollerButton>
              <ScrollToEndOnSend seq={sentSeq} />
            </MessageScroller>
          </MessageScrollerProvider>
          <SessionComposer
            members={members}
            candidates={candidates}
            agentByKey={agentByKey}
            onSend={send}
            onPickFiles={pickFiles}
            attachments={pendingAttachments}
            onRemoveAttachment={(path) => setPendingAttachments((prev) => prev.filter((item) => item.path !== path))}
            uploading={uploading}
            running={running}
            disabled={running || sending}
          />
        </>
      )}

      <Sheet open={panelOpen} onOpenChange={setPanelOpen}>
        <SheetContent side="right">
          <SheetHeader>
            <SheetTitle>关联与状态</SheetTitle>
            <SheetDescription>会话关联的工件、参与 agent 的状态与配额。</SheetDescription>
          </SheetHeader>
          <div className="min-h-0 flex-1 overflow-y-auto">
            <SessionSidePanel
              session={sessionForPanel}
              members={members}
              agentByKey={agentByKey}
              onBindTask={(taskId) => void bindTask(taskId)}
              onUnbindTask={() => void unbindTask()}
            />
          </div>
        </SheetContent>
      </Sheet>
    </div>
  );
}
