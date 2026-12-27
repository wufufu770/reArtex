"use client";
import * as React from "react";

import { ChevronDown, ChevronRight } from "lucide-react";

import { api } from "@/lib/api";
import type { AgentDetail } from "@/lib/types";

// SkillsMcpTray —— 会话侧的可折叠托盘（M-03）：skill 速查表每技能 1 行 + 本
// agent 绑定的 MCP。数据来自 api.getAgent(agentKey) 的 visibility
// （{ mcp: number[]; skill: string[] }）——agent 列表接口只有计数，明细在这里。
// 展开才拉取（延迟加载），拉取失败显示一行错误、不影响会话本身。
// 纯展示组件：不注册/不改任何工具面（工具注册硬锁属 H-01/0.15.44 #12 既有层）。
export function SkillsMcpTray({ agentKey }: { agentKey: string }) {
  const [open, setOpen] = React.useState(false);
  // 数据与错误按 agentKey 归属，避免切换 Agent 会话时闪出上一个 agent 的托盘。
  const [detail, setDetail] = React.useState<{ agent: string; data: AgentDetail } | null>(null);
  const [error, setError] = React.useState<{ agent: string; message: string } | null>(null);
  const reqRef = React.useRef(0);
  const prevAgentRef = React.useRef(agentKey);

  const fetchDetail = React.useCallback(() => {
    const seq = ++reqRef.current;
    api
      .getAgent(agentKey)
      .then((d) => {
        if (seq !== reqRef.current) return;
        setDetail({ agent: agentKey, data: d });
      })
      .catch((e) => {
        if (seq !== reqRef.current) return;
        setError({ agent: agentKey, message: (e as Error).message });
      });
  }, [agentKey]);

  // 切换 Agent 会话时清空上一个 agent 的缓存；展开态直接重拉，收起态等下次展开再拉。
  React.useEffect(() => {
    if (prevAgentRef.current === agentKey) return;
    prevAgentRef.current = agentKey;
    reqRef.current += 1;
    setDetail(null);
    setError(null);
    if (open) fetchDetail();
  }, [agentKey, open, fetchDetail]);

  const currentDetail = detail?.agent === agentKey ? detail.data : null;
  const currentError = error?.agent === agentKey ? error.message : null;

  const toggle = () => {
    const next = !open;
    setOpen(next);
    if (next && !currentDetail && !currentError) fetchDetail();
  };

  const skills = currentDetail?.visibility?.skill ?? [];
  const mcpCount = currentDetail?.visibility?.mcp?.length ?? null;

  return (
    <div className="border-b px-4 py-1.5 text-xs">
      <button
        type="button"
        onClick={toggle}
        className="inline-flex items-center gap-1 text-muted-foreground transition-colors hover:text-foreground"
      >
        {open ? <ChevronDown className="size-3.5" /> : <ChevronRight className="size-3.5" />}
        Skills / MCP 托盘
        {mcpCount != null && (
          <span className="tabular-nums">
            （{skills.length} skills · {mcpCount} MCP）
          </span>
        )}
      </button>
      {open && (
        <div className="mt-1.5 max-h-40 overflow-y-auto">
          {currentError && <div className="py-1 text-destructive">加载失败：{currentError}</div>}
          {!currentError && !currentDetail && <div className="py-1 text-muted-foreground">加载中…</div>}
          {currentDetail && (
            <>
              {skills.length === 0 ? (
                <div className="py-1 text-muted-foreground">本 agent 未绑定 skill</div>
              ) : (
                <ul className="space-y-0.5">
                  {skills.map((s) => (
                    <li key={s} className="truncate">
                      <span className="font-mono">{s}</span>
                    </li>
                  ))}
                </ul>
              )}
              <div className="mt-1.5 text-muted-foreground">
                MCP：{mcpCount == null ? "—" : `${mcpCount} 个绑定（会话内按需延迟加载）`}
              </div>
            </>
          )}
        </div>
      )}
    </div>
  );
}
