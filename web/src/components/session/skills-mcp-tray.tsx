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
  const [detail, setDetail] = React.useState<AgentDetail | null>(null);
  const [error, setError] = React.useState<string | null>(null);

  const toggle = () => {
    const next = !open;
    setOpen(next);
    if (next && !detail && !error) {
      api
        .getAgent(agentKey)
        .then((d) => setDetail(d))
        .catch((e) => setError((e as Error).message));
    }
  };

  const skills = detail?.visibility?.skill ?? [];
  const mcpCount = detail?.visibility?.mcp?.length ?? null;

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
          {error && <div className="py-1 text-destructive">加载失败：{error}</div>}
          {!error && !detail && <div className="py-1 text-muted-foreground">加载中…</div>}
          {detail && (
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
