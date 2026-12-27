"use client";

import * as React from "react";

import Link from "next/link";

import {
  ArrowDownIcon,
  ArrowUpIcon,
  Loader2Icon,
  PlugZapIcon,
  PlusIcon,
  RefreshCwIcon,
  RotateCcwIcon,
  SaveIcon,
  StarIcon,
  Trash2Icon,
  TriangleAlertIcon,
  WandSparklesIcon,
  XIcon,
  ZapIcon,
} from "lucide-react";
import { toast } from "sonner";

import { RoleModelsCard } from "@/app/(main)/system/llm/role-models-card";
import { RolePolicyCard } from "@/app/(main)/system/llm/role-policy-card";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent } from "@/components/ui/card";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Separator } from "@/components/ui/separator";
import { Sheet, SheetContent, SheetDescription, SheetHeader, SheetTitle } from "@/components/ui/sheet";
import { Switch } from "@/components/ui/switch";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { Textarea } from "@/components/ui/textarea";
import { api } from "@/lib/api";
import type {
  LLMEndpointStatus,
  LLMPoolMember,
  LLMPoolStatus,
  LLMProfile,
  LLMRetryOverride,
  ThinkingCapability,
} from "@/lib/types";
import { cn } from "@/lib/utils";
import { visibleSetInterval } from "@/lib/visible-interval";

import { ProfileRetryFields, RetryPolicyPanel, ZERO_OVERRIDE } from "./_components/retry";

// 思考开关(thinking.type)与思考强度(reasoning_effort)是两个【互相独立】的字段，
// 各自单独设置——有些接口没有 thinking 字段、只靠强度参数就能激活思考，故需解耦。
// 存库空字符串 = 该字段【不发送】；Radix Select 不接受空 value，故 UI 用 "none"
// 哨兵表示不发送，存取时与 "" 互转（NONE / fromStore / toStore）。
const NONE = "none";
const fromStore = (v?: string) => (v ? v : NONE);
const toStore = (v: string) => (v === NONE ? "" : v);
const THINKING_TYPES: { value: string; label: string }[] = [
  { value: NONE, label: "不发送（默认）" },
  { value: "disabled", label: "关闭" },
  { value: "enabled", label: "开启" },
];
// 输出上限用哪个请求字段名（仅 openai 格式有意义）。NONE ↔ "" 走同一套哨兵转换。
const MAX_TOKENS_FIELDS: { value: string; label: string }[] = [
  { value: NONE, label: "max_tokens（默认）" },
  { value: "max_completion_tokens", label: "max_completion_tokens" },
];
// 另外两种格式各自定死了字段名，选项对它们无意义，说明文案里直接讲清楚。
const MAX_TOKENS_FIELD_HINTS: Record<string, string> = {
  openai:
    "上限发哪个键。max_tokens 是默认，绝大多数兼容网关只认它；OpenAI 官方推理模型（o 系列 / GPT-5）反过来只认 max_completion_tokens，收到 max_tokens 会直接报 unsupported_parameter。",
  anthropic: "仅 openai 格式可选。Anthropic 的字段名固定为 max_tokens。",
  "openai-responses": "仅 openai 格式可选。Responses API 的字段名固定为 max_output_tokens。",
};
const EFFORT_LEVELS: { value: string; label: string }[] = [
  { value: NONE, label: "不发送（默认）" },
  { value: "low", label: "low" },
  { value: "medium", label: "medium" },
  { value: "high", label: "high" },
  { value: "xhigh", label: "xhigh" },
  { value: "max", label: "max" },
];
// 思考档位能力发现（方案 v9.2 批次 A）：注册表 + 探测两层。模型名/格式变化 →
// 下拉按注册表重填（THINKING_REGISTRY 兜底：未收录/未取到时回退旧静态全集，
// 行为不回归）；「测试思考档位」逐档实测，探测不过的档位灰显。
const THINKING_REGISTRY_FALLBACK = EFFORT_LEVELS;
const THINKING_LEVEL_LABELS: Record<string, string> = {
  none: "none（完全关）",
  minimal: "minimal",
  low: "low",
  medium: "medium",
  high: "high",
  xhigh: "xhigh",
  max: "max",
};

function cooldownText(secs: number) {
  if (secs <= 0) return "";
  if (secs < 60) return `${secs}s`;
  return `${Math.ceil(secs / 60)}min`;
}

// A-13：凭据熔断窗口的到期时刻（RFC3339 → 本地 HH:MM），供「已熔断至 HH:MM」文案。
function untilText(iso: string) {
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  return `${String(d.getHours()).padStart(2, "0")}:${String(d.getMinutes()).padStart(2, "0")}`;
}

// 一个配置在卡片上显示的「是否正常」。没填 Key 的配置根本发不出请求，比熔断更该先说；
// 其余状态来自轮询的熔断记录（轮询关着时不会产生新记录，此时「正常」= 没有已知故障）。
type Health = { label: string; cls: string; hint?: string };
function healthOf(p: LLMProfile, m?: LLMPoolMember): Health {
  if (!p.api_key_hint) {
    return {
      label: "未配置 Key",
      cls: "border-muted-foreground/40 text-muted-foreground",
      hint: "未填 API Key，无法调用",
    };
  }
  if (m?.state === "tripped") {
    return {
      label: m.cooldown_secs > 0 ? `已熔断 · ${cooldownText(m.cooldown_secs)}` : "已熔断",
      cls: "border-destructive/50 text-destructive",
      hint: m.last_error,
    };
  }
  if (m?.state === "degraded") {
    return {
      label: `异常 · 失败 ${m.fails} 次`,
      cls: "border-amber-500/50 text-amber-600 dark:text-amber-400",
      hint: m.last_error,
    };
  }
  return { label: "正常", cls: "border-emerald-500/50 text-emerald-600 dark:text-emerald-400" };
}

// ─────────────────────────────────────────────────────────────────────────────
// 端点健康（网关候选地址）：当前生效端点 + 候选红绿灯 + 最近切换。
// 数据来自轮询状态的 endpoints 字段；字段缺失（后端未发版）时整体不渲染，优雅降级。
// ─────────────────────────────────────────────────────────────────────────────

function ProfileEndpoints({ ep }: { ep: LLMEndpointStatus }) {
  const candidates = ep.candidates ?? [];
  // 后端最多留 20 条，这里只展示最近 5 条。
  const switches = (ep.switches ?? []).slice(0, 5);
  return (
    <div className="ml-7 grid gap-1.5 rounded-md bg-muted/50 p-2 text-xs">
      <div className="flex flex-wrap items-center gap-x-2">
        <span className="shrink-0 text-muted-foreground">当前生效端点</span>
        <code className="truncate font-mono" title={ep.current}>
          {ep.current || "（未设置）"}
        </code>
        {ep.main && (
          <span className="truncate text-muted-foreground" title={ep.main}>
            （主 {ep.main}）
          </span>
        )}
      </div>
      {candidates.length > 0 && (
        <div className="grid gap-1">
          {candidates.map((c) => (
            <div key={c.url} className="flex items-center gap-1.5">
              <span
                className={cn("size-1.5 shrink-0 rounded-full", c.alive ? "bg-emerald-500" : "bg-destructive")}
                title={c.alive ? "探活通过" : "不可达"}
              />
              <code className="truncate font-mono" title={c.url}>
                {c.url}
              </code>
              {c.latency_ms !== undefined && (
                <span className="ml-auto shrink-0 text-muted-foreground tabular-nums">{c.latency_ms}ms</span>
              )}
            </div>
          ))}
        </div>
      )}
      {switches.length > 0 && (
        <div className="grid gap-0.5 border-t pt-1.5">
          <span className="text-muted-foreground">最近切换</span>
          {switches.map((s) => (
            <div key={`${s.at}|${s.from}|${s.to}`} className="flex flex-wrap items-center gap-x-2">
              <span className="shrink-0 text-muted-foreground tabular-nums">
                {new Date(s.at).toLocaleString("zh-CN")}
              </span>
              <code className="truncate font-mono" title={`${s.from} → ${s.to}`}>
                {s.from} → {s.to}
              </code>
              {s.cause && (
                <span className="truncate text-muted-foreground" title={s.cause}>
                  {s.cause}
                </span>
              )}
            </div>
          ))}
        </div>
      )}
    </div>
  );
}

// ─────────────────────────────────────────────────────────────────────────────
// 轮询配置抽屉
// ─────────────────────────────────────────────────────────────────────────────

function PoolSheet({
  open,
  onOpenChange,
  pool,
  onReload,
}: {
  open: boolean;
  onOpenChange: (o: boolean) => void;
  pool: LLMPoolStatus | null;
  onReload: () => Promise<void>;
}) {
  const [busy, setBusy] = React.useState(false);
  const [saving, setSaving] = React.useState(false);
  // 可编辑名单：有序 profile_id，激活恒在首位（后端保证，编辑器也禁止越过它）。
  // null = 尚未从后端链派生；关闭抽屉即丢弃未保存的本地编辑，下次打开重新派生。
  const [members, setMembers] = React.useState<string[] | null>(null);

  // 从后端链派生名单：参与轮询的成员（激活||未排除），后端已按实际尝试顺序排好。
  const chainMembers = React.useCallback(
    (p: LLMPoolStatus) => p.chain.filter((m) => m.active || !m.excluded).map((m) => m.profile_id),
    [],
  );

  React.useEffect(() => {
    if (open && pool && members === null) setMembers(chainMembers(pool));
    if (!open && members !== null) setMembers(null);
  }, [open, pool, members, chainMembers]);

  // 冷却倒计时是后端算出的剩余秒数——抽屉开着且有配置不正常时才定时拉，让它走起来。
  React.useEffect(() => {
    if (!open || !pool?.enabled || !pool.chain.some((m) => m.state !== "ok")) return;
    const t = visibleSetInterval(() => void onReload(), 10_000);
    return () => t();
  }, [open, pool, onReload]);

  async function toggle(patch: { llm_pool_enabled?: boolean; llm_pool_bind_fallback?: boolean }) {
    if (busy) return;
    setBusy(true);
    try {
      await api.setSettings(patch);
      await onReload();
      if (patch.llm_pool_enabled !== undefined) {
        toast.success(patch.llm_pool_enabled ? "已开启 LLM 轮询" : "已关闭 LLM 轮询");
      } else {
        toast.success("已更新兜底设置");
      }
    } catch (e) {
      toast.error(`设置失败：${(e as Error).message}`);
    } finally {
      setBusy(false);
    }
  }

  async function recover(id?: string) {
    try {
      await api.resetLLMPool(id);
      await onReload();
      toast.success(id ? "已恢复该配置" : "已恢复全部配置");
    } catch (e) {
      toast.error(`恢复失败：${(e as Error).message}`);
    }
  }

  // move/remove/join 只改本地名单，保存时一次性落库（数组顺序即链序）。
  // 激活配置占据第 0 位且不可移动——上下移动不允许越过它。
  function move(index: number, offset: -1 | 1) {
    if (members === null || index <= 0) return;
    const target = index + offset;
    if (target <= 0 || target >= members.length) return;
    const next = [...members];
    [next[index], next[target]] = [next[target], next[index]];
    setMembers(next);
  }
  function remove(id: string) {
    if (members === null) return;
    setMembers(members.filter((m) => m !== id));
  }
  function join(id: string) {
    if (members === null || members.includes(id)) return;
    setMembers([...members, id]);
  }
  async function save() {
    if (saving || members === null) return;
    setSaving(true);
    try {
      // 后端按位置写 priority、名单外一律出链，返回刷新后的链——所见即所存。
      await api.saveLLMPoolMembers(members);
      await onReload();
      toast.success("已保存轮询配置，即时生效（正在跑的这一轮调用仍用旧链）");
    } catch (e) {
      toast.error(`保存失败：${(e as Error).message}`);
    } finally {
      setSaving(false);
    }
  }

  const enabled = pool?.enabled ?? false;
  const chain = pool?.chain ?? [];
  const tripped = chain.filter((m) => m.state === "tripped");
  // 编辑视图：本地名单（保存前）与链外候选（可加入）。dirty = 与后端不一致。
  const list = members ?? [];
  const rows = list
    .map((id, index) => ({ m: chain.find((c) => c.profile_id === id), index }))
    .filter((r): r is { m: LLMPoolMember; index: number } => r.m !== undefined);
  const candidates = chain.filter((m) => !m.active && m.excluded && !list.includes(m.profile_id));
  const dirty = members !== null && pool !== null && members.join(",") !== chainMembers(pool).join(",");

  return (
    <Sheet open={open} onOpenChange={onOpenChange}>
      <SheetContent side="right" className="flex flex-col gap-0 p-0 data-[side=right]:sm:max-w-lg">
        <SheetHeader className="px-4">
          <SheetTitle className="flex items-center gap-2">
            <ZapIcon className="size-4" /> LLM 轮询 · 故障转移
          </SheetTitle>
          <SheetDescription>
            开启后，<b>未指定模型</b>的 Agent 在当前配置不可用（余额不足 / Key 失效 / 限流 /
            服务异常）时自动切到下一个配置。
          </SheetDescription>
        </SheetHeader>

        <div className="flex min-h-0 flex-1 flex-col gap-4 overflow-y-auto px-4 pb-6">
          <div className="flex items-center justify-between gap-4 rounded-lg border p-3">
            <div className="grid gap-0.5">
              <Label className="text-sm">启用轮询</Label>
              <p className="text-muted-foreground text-xs">默认关闭。关闭时始终只用激活配置，失败即失败。</p>
            </div>
            <Switch
              checked={enabled}
              disabled={busy}
              onCheckedChange={(v) => void toggle({ llm_pool_enabled: v })}
              aria-label="LLM 轮询开关"
            />
          </div>

          {enabled && (
            <>
              <div className="flex items-center justify-between gap-4 rounded-lg border p-3">
                <div className="grid gap-0.5">
                  <Label className="text-sm">指定模型失败时也兜底</Label>
                  <p className="text-muted-foreground text-xs">
                    默认关闭：Agent 或任务指定了某个配置就只用它，失败即失败（不会悄悄换成别的模型）。
                    开启后，指定的配置失败时也会回落到下面的轮询链。
                  </p>
                </div>
                <Switch
                  checked={pool?.bind_fallback ?? false}
                  disabled={busy}
                  onCheckedChange={(v) => void toggle({ llm_pool_bind_fallback: v })}
                  aria-label="绑定配置失败兜底开关"
                />
              </div>

              <Separator />

              <div className="grid gap-2">
                <div className="flex items-center justify-between">
                  <Label className="text-sm">轮询顺序</Label>
                  <div className="flex items-center gap-1">
                    {dirty && (
                      <Button
                        size="sm"
                        variant="ghost"
                        disabled={saving}
                        onClick={() => pool && setMembers(chainMembers(pool))}
                      >
                        <RotateCcwIcon /> 放弃修改
                      </Button>
                    )}
                    <Button size="sm" disabled={!dirty || saving} onClick={() => void save()}>
                      <SaveIcon /> {saving ? "保存中…" : "保存"}
                    </Button>
                    {tripped.length > 0 && (
                      <Button size="sm" variant="ghost" onClick={() => void recover()}>
                        <RotateCcwIcon /> 全部恢复
                      </Button>
                    )}
                  </div>
                </div>
                {list.length < 2 && (
                  <p className="text-muted-foreground text-xs">
                    当前只有 {list.length} 个参与轮询的配置，轮询不会生效——至少需要 2 个已填 API Key 且参与轮询的配置。
                  </p>
                )}
                {rows.map(({ m, index }) => {
                  const active = m.active;
                  // 端点维度的状态（候选地址/切换历史）。endpoints 缺省（后端未发版）时不渲染。
                  const ep = pool?.endpoints?.find((e) => e.profile_id === m.profile_id);
                  return (
                    <div
                      key={m.profile_id}
                      className={cn(
                        "grid gap-1 rounded-lg border p-2.5 text-sm",
                        m.state === "tripped" && "border-destructive/40",
                      )}
                    >
                      <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
                        <span className="w-5 shrink-0 text-center font-mono text-muted-foreground text-xs">
                          {index + 1}
                        </span>
                        <span className="font-medium">{m.name}</span>
                        {active && (
                          <Badge variant="outline" className="border-amber-400/50 text-amber-500">
                            激活
                          </Badge>
                        )}
                        <div className="ml-auto flex items-center gap-2">
                          {m.state === "tripped" && m.cooldown_secs > 0 && (
                            <span className="text-muted-foreground text-xs">冷却 {cooldownText(m.cooldown_secs)}</span>
                          )}
                          {m.state === "degraded" && (
                            <span className="text-muted-foreground text-xs">连续失败 {m.fails} 次</span>
                          )}
                          {m.state !== "ok" && (
                            <Button
                              size="icon"
                              variant="ghost"
                              className="size-7"
                              aria-label="立即恢复"
                              title="立即恢复：清除熔断，下次调用重试该配置"
                              onClick={() => void recover(m.profile_id)}
                            >
                              <RotateCcwIcon className="size-3.5" />
                            </Button>
                          )}
                          {!active && (
                            <>
                              <Button
                                size="icon-sm"
                                variant="ghost"
                                aria-label="上移"
                                title="上移：更早被尝试"
                                disabled={saving || index === 1}
                                onClick={() => move(index, -1)}
                              >
                                <ArrowUpIcon />
                              </Button>
                              <Button
                                size="icon-sm"
                                variant="ghost"
                                aria-label="下移"
                                title="下移：更晚被尝试"
                                disabled={saving || index === list.length - 1}
                                onClick={() => move(index, 1)}
                              >
                                <ArrowDownIcon />
                              </Button>
                              <Button
                                size="icon-sm"
                                variant="ghost"
                                aria-label="移出轮询"
                                title="移出轮询：不再作为故障转移目标"
                                disabled={saving}
                                onClick={() => remove(m.profile_id)}
                              >
                                <XIcon />
                              </Button>
                            </>
                          )}
                        </div>
                      </div>
                      <div className="flex flex-wrap items-center gap-x-3 pl-7 text-muted-foreground text-xs">
                        <code className="truncate font-mono">{m.model}</code>
                      </div>
                      {m.last_error && (
                        <p className="truncate pl-7 font-mono text-muted-foreground text-xs" title={m.last_error}>
                          {m.last_error}
                        </p>
                      )}
                      {ep && <ProfileEndpoints ep={ep} />}
                    </div>
                  );
                })}
                {rows.length === 0 && (
                  <div className="rounded-lg border border-dashed p-4 text-center text-muted-foreground text-sm">
                    暂无参与轮询的配置
                  </div>
                )}
                {candidates.length > 0 && (
                  <div className="grid gap-1.5 rounded-lg border border-dashed p-2.5">
                    <p className="text-muted-foreground text-xs">
                      未参与轮询的配置——点击加入会排在链尾（也可在各配置编辑里开关「不参与轮询」）：
                    </p>
                    {candidates.map((m) => (
                      <div key={m.profile_id} className="flex items-center gap-2 text-sm">
                        <span className="font-medium">{m.name}</span>
                        <code className="truncate font-mono text-muted-foreground text-xs">{m.model}</code>
                        <Button
                          size="icon-sm"
                          variant="ghost"
                          className="ml-auto shrink-0"
                          aria-label="加入轮询"
                          title="加入轮询：作为故障转移目标，排在链尾（保存后可再调整顺序）"
                          disabled={saving}
                          onClick={() => join(m.profile_id)}
                        >
                          <PlusIcon />
                        </Button>
                      </div>
                    ))}
                  </div>
                )}
              </div>

              <div className="rounded-lg border border-dashed p-3 text-muted-foreground text-xs leading-relaxed">
                在上面直接编辑成员与顺序（激活配置恒为第 1 顺位，不可移动/移出），点「保存」落库并即时生效——正在跑的
                这一轮调用仍用旧链。某个配置失败后进入冷却（60s → 5min → 30min），冷却期内被跳过，恢复后自动切回。
                上下文窗口装不下当前请求的配置会被跳过。指定了模型的 Agent 与任务默认不参与轮询。
              </div>
            </>
          )}
        </div>
      </SheetContent>
    </Sheet>
  );
}

// ─────────────────────────────────────────────────────────────────────────────
// 模型配置抽屉（新建 / 编辑共用同一套表单）
// ─────────────────────────────────────────────────────────────────────────────

function ProfileSheet({
  profile,
  open,
  onOpenChange,
  onSaved,
}: {
  profile: LLMProfile | null; // null = 新建
  open: boolean;
  onOpenChange: (o: boolean) => void;
  onSaved: (id: string) => void;
}) {
  const isNew = !profile;
  const [name, setName] = React.useState("");
  const [format, setFormat] = React.useState<"anthropic" | "openai" | "openai-responses">("anthropic");
  const [model, setModel] = React.useState("");
  const [baseUrl, setBaseUrl] = React.useState("");
  // 备用网关地址：多行文本，每行一个 URL，存的是「除主地址外的候选」。
  // 保存时与主地址合成 base_urls（主地址恒在首位——接口语义「第一行为主」）。
  const [baseUrls, setBaseUrls] = React.useState("");
  const [proxy, setProxy] = React.useState("");
  const [apiKey, setApiKey] = React.useState("");
  const [keyHint, setKeyHint] = React.useState("");
  const [rps, setRps] = React.useState("0");
  const [rpm, setRpm] = React.useState("0");
  const [cw, setCw] = React.useState("0"); // 上下文窗口(K tokens);0=默认200K
  const [thinkingType, setThinkingType] = React.useState(NONE);
  const [effort, setEffort] = React.useState(NONE);
  const [priority, setPriority] = React.useState("0"); // 轮询顺位;越大越先
  // 轮询池成员显式加入：新建默认「不参与轮询」——激活的配置是唯一默认可用，
  // 其余配置必须显式勾选参与才会进故障转移链（与后端 pgSaveProfile 缺省一致）。
  const [poolExclude, setPoolExclude] = React.useState(true);
  const [streaming, setStreaming] = React.useState(true); // true=流式(默认);false=非流式
  const [maxTokens, setMaxTokens] = React.useState("0"); // 单次回复输出上限;0=不发送
  const [maxTokensField, setMaxTokensField] = React.useState(NONE); // 上限用哪个字段名;NONE=max_tokens
  const [sessionHeaderKey, setSessionHeaderKey] = React.useState(""); // 自定义会话头名;空=不发送
  const [retry, setRetry] = React.useState<LLMRetryOverride>(ZERO_OVERRIDE); // 本配置的重试覆盖;全 0=跟随全局
  const [testing, setTesting] = React.useState(false);
  const [saving, setSaving] = React.useState(false);
  const [models, setModels] = React.useState<string[]>([]);
  // E1 多模型：本 profile 的模型列表（chips）。model 是默认模型，恒在列表里。
  const [modelList, setModelList] = React.useState<string[]>([]);
  const [loadingModels, setLoadingModels] = React.useState(false);
  const [modelsOpen, setModelsOpen] = React.useState(false);
  // 思考档位能力（批次 A）：注册表查询结果 + 探测按钮状态 + 逐档实测结果。
  const [thinkCap, setThinkCap] = React.useState<ThinkingCapability | null>(null);
  const [probing, setProbing] = React.useState(false);
  const [probeRes, setProbeRes] = React.useState<Record<string, { ok: boolean; error?: string }>>({});

  // 每次打开时从传入的 profile 灌一遍表单（新建则重置为默认值）。抽屉关掉再打开
  // 就是一次干净的开始，不会留下上一个配置的残影。
  React.useEffect(() => {
    if (!open) return;
    setName(profile?.name ?? "");
    setFormat(profile?.format === "openai" || profile?.format === "openai-responses" ? profile.format : "anthropic");
    setModel(profile?.model ?? "");
    setBaseUrl(profile?.base_url ?? "");
    // 备用地址 = 候选列表去掉主地址后的剩余项（兼容后端把主地址也放进 base_urls 首位的情况）。
    const mainUrl = profile?.base_url ?? "";
    setBaseUrls((profile?.base_urls ?? []).filter((u) => u && u !== mainUrl).join("\n"));
    setProxy(profile?.proxy ?? "");
    setRps(String(profile?.rate_per_second ?? 0));
    setRpm(String(profile?.rate_per_minute ?? 0));
    setCw(String(profile?.context_window_k ?? 0));
    setThinkingType(fromStore(profile?.thinking_type));
    setEffort(fromStore(profile?.reasoning_effort));
    setPriority(String(profile?.priority ?? 0));
    setPoolExclude(profile?.pool_exclude ?? true); // 新建缺省不参与轮询（显式加入语义）
    setStreaming(profile?.streaming ?? true);
    setMaxTokens(String(profile?.max_tokens ?? 0));
    setMaxTokensField(fromStore(profile?.max_tokens_field));
    setSessionHeaderKey(profile?.session_header_key ?? "");
    setRetry(profile?.retry ?? ZERO_OVERRIDE);
    setApiKey("");
    setKeyHint(profile?.api_key_hint ?? "");
    setModels([]);
    setModelsOpen(false);
    setThinkCap(null);
    setProbeRes({});
    let nextModels: string[] = [];
    if (profile?.models?.length) {
      nextModels = profile.models;
    } else if (profile) {
      nextModels = [profile.model];
    }
    setModelList(nextModels);
  }, [open, profile]);

  const profileId = profile ? Number(profile.id) : undefined;

  // 模型名/格式变化 → 查注册表重填档位下拉（批次 A 第一层）。查询失败静默回退
  // 静态全集（fallback 兜底，不打扰保存流程）。模型名为空不发请求（回退全集）。
  React.useEffect(() => {
    if (!open || !model.trim()) {
      setThinkCap(null);
      return;
    }
    let stale = false;
    api
      .thinkingLevels(format, model.trim())
      .then((c) => {
        if (!stale) setThinkCap(c);
      })
      .catch(() => {
        if (!stale) setThinkCap(null);
      });
    return () => {
      stale = true;
    };
  }, [open, format, model]);

  // 强度下拉的选项集：注册表 levels（shape=effort）+ 「不发送」哨兵 + 当前已存值
  // （自定义兜底：注册表没收录的档位仍可选择/回显，第三层手动兜底）。
  const effortOptions = React.useMemo(() => {
    const levels =
      thinkCap && thinkCap.shape === "effort" && thinkCap.levels.length > 0
        ? thinkCap.levels
        : THINKING_REGISTRY_FALLBACK.filter((o) => o.value !== NONE).map((o) => o.value);
    const opts = [{ value: NONE, label: "不发送（默认）" }];
    for (const l of levels) {
      const bad = probeRes[l] && !probeRes[l].ok;
      opts.push({ value: l, label: (THINKING_LEVEL_LABELS[l] ?? l) + (bad ? "（实测失败）" : "") });
    }
    const cur = fromStore(effort);
    if (cur !== NONE && !levels.includes(cur)) {
      opts.push({ value: cur, label: `${cur}（自定义）` });
    }
    return opts;
  }, [thinkCap, probeRes, effort]);

  async function loadModels() {
    if (loadingModels) return;
    setLoadingModels(true);
    setModels([]);
    try {
      const r = await api.fetchLLMModels(format, baseUrl, apiKey, proxy, profileId);
      if (r.ok && r.models && r.models.length > 0) {
        setModels(r.models);
        setModelsOpen(true);
        toast.success(`已加载 ${r.models.length} 个模型`);
      } else {
        toast.error(`加载模型失败：${r.error ?? "未获取到模型"}`);
      }
    } catch (e) {
      toast.error(`加载模型出错：${(e as Error).message}`);
    } finally {
      setLoadingModels(false);
    }
  }

  async function testConnection() {
    if (testing) return;
    setTesting(true);
    try {
      // 用配置实际会跑的思考参数来测，这样不支持该字段的模型在这里就失败，
      // 而不是等到跑任务时才炸。传 profile id：Key 输入框留空时用已存的 Key。
      const r = await api.testLLM(
        format,
        model,
        baseUrl,
        apiKey,
        proxy,
        toStore(thinkingType),
        toStore(effort),
        profileId,
        streaming,
        sessionHeaderKey.trim(),
      );
      // 回复内容一并展示：看得见模型确实说了话，才算和会话里跑通是一回事。
      if (r.ok)
        toast.success(`连接成功 · ${r.latency_ms ?? "?"}ms · ${r.model ?? model}`, {
          description: r.reply ? `回复：${r.reply}` : undefined,
        });
      else toast.error(`连接失败：${r.error ?? "未知"}`);
    } catch (e) {
      toast.error(`测试出错：${(e as Error).message}`);
    } finally {
      setTesting(false);
    }
  }

  // 测试思考档位（批次 A 第二层）：对注册表给的每个候选档发一次最小请求，
  // 以「非空响应」判定该档位实际可用；结果回填下拉（不过的档位灰显标注）。
  // mimo 这类「effort 发了就空响应」的网关，在这里就被拦下来，不用等跑任务爆。
  async function probeThinking() {
    if (probing) return;
    const levels =
      thinkCap?.shape === "switch"
        ? ["enabled", "disabled"]
        : effortOptions.filter((o) => o.value !== NONE).map((o) => o.value);
    if (!model.trim()) {
      toast.error("先填模型名再测档位");
      return;
    }
    setProbing(true);
    try {
      const r = await api.thinkingProbe({
        provider: format,
        model: model.trim(),
        base_url: baseUrl,
        proxy,
        api_key: apiKey,
        thinking_type: toStore(thinkingType),
        reasoning_effort: toStore(effort),
        profile_id: profileId,
        streaming,
        session_header_key: sessionHeaderKey.trim(),
        shape: thinkCap?.shape,
        levels,
      });
      if (!r.ok) {
        toast.error(`探测失败：${r.error ?? "未知"}`);
        return;
      }
      const next: Record<string, { ok: boolean; error?: string }> = {};
      let okN = 0;
      for (const item of r.results) {
        next[item.level] = { ok: item.ok, error: item.error };
        if (item.ok) okN++;
      }
      setProbeRes(next);
      const failed = r.results.filter((x) => !x.ok).map((x) => x.level);
      if (failed.length === 0) toast.success(`全部 ${r.results.length} 档实测可用`);
      else toast.error(`${okN}/${r.results.length} 档可用，不可用：${failed.join("、")}`);
    } catch (e) {
      toast.error(`探测出错：${(e as Error).message}`);
    } finally {
      setProbing(false);
    }
  }

  async function save() {
    if (!name.trim() || !model.trim()) {
      toast.error("请填写名称与模型");
      return;
    }
    if (priority.trim() && (!Number.isInteger(Number(priority)) || Number(priority) < 0 || Number(priority) > 1000)) {
      toast.error("轮询优先级需为 0–1000 的整数");
      return;
    }
    if (saving) return;
    setSaving(true);
    try {
      // base_urls = 主地址 + 备用行，去空去重，主地址恒在首位（第一行为主）。
      // 主地址为空时由备用行顶上（第一行自然成为主地址）；空数组 = 只用主地址。
      const backupLines = baseUrls
        .split("\n")
        .map((s) => s.trim())
        .filter(Boolean);
      const baseUrlsOut = Array.from(new Set([baseUrl.trim(), ...backupLines].filter(Boolean)));
      const { id } = await api.saveLLMProfile({
        ...(profile ? { id: Number(profile.id) } : {}),
        name: name.trim(),
        format,
        model: model.trim(),
        base_url: baseUrl.trim(),
        base_urls: baseUrlsOut,
        proxy: proxy.trim(),
        api_key: apiKey,
        rate_per_second: Number(rps) || 0,
        rate_per_minute: Number(rpm) || 0,
        context_window_k: Number(cw) || 0,
        thinking_type: toStore(thinkingType),
        reasoning_effort: toStore(effort),
        priority: Number(priority) || 0,
        pool_exclude: poolExclude,
        streaming,
        max_tokens: Math.max(0, Number(maxTokens) || 0),
        // 字段名开关只对 openai(Chat Completions) 有意义，其它格式一律回落到默认；
        // 后端也会再做一次同样的归一化，这里只是别让 UI 送出自相矛盾的值。
        max_tokens_field: format === "openai" ? toStore(maxTokensField) : "",
        session_header_key: sessionHeaderKey.trim(),
        retry,
        // E1：模型列表（默认模型恒在首位，后端也会归一化）。
        models: Array.from(new Set([model.trim(), ...modelList].filter(Boolean))),
      });
      if (isNew) toast.success(`已新建：${name.trim()}（在卡片上「设为激活」以启用）`);
      else toast.success(profile?.is_default ? "已保存，激活配置即时生效，无需重启" : "已保存");
      onSaved(String(id));
      onOpenChange(false);
    } catch (e) {
      toast.error(`保存失败：${(e as Error).message}`);
    } finally {
      setSaving(false);
    }
  }

  // 思考档位注记（方案 v9.2 批次 A）：注册表判定形状 → 一句说明。
  let capNote = " 填写模型名后按注册表自动列出该模型支持的档位。";
  if (thinkCap) {
    if (thinkCap.shape === "switch") {
      capNote = " 注册表判定该模型仅认思考开关，不支持强度档位。";
    } else {
      capNote = ` 注册表档位：${thinkCap.levels.join(" / ")}${thinkCap.default ? `（模型默认 ${thinkCap.default}）` : ""}${thinkCap.known ? "" : "（未收录模型，档位未验证）"}${thinkCap.note ? `。${thinkCap.note}` : ""}`;
    }
  }

  return (
    <Sheet open={open} onOpenChange={onOpenChange}>
      <SheetContent
        side="right"
        className="flex flex-col gap-0 p-0 data-[side=right]:min-w-[420px] data-[side=right]:sm:max-w-xl"
      >
        <SheetHeader className="px-4">
          <SheetTitle className="flex items-center gap-2">
            {isNew ? "新建模型配置" : `编辑：${profile?.name}`}
            {profile?.is_default && (
              <Badge variant="outline" className="border-amber-400/50 text-amber-500">
                激活中
              </Badge>
            )}
          </SheetTitle>
          <SheetDescription>
            {isNew
              ? "新建后不会自动激活，请在卡片上「设为激活」以启用。"
              : "修改后点击保存；激活配置保存后对全部 Agent 立即生效。"}
          </SheetDescription>
        </SheetHeader>

        <div className="flex min-h-0 flex-1 flex-col gap-4 overflow-y-auto px-4 pb-4">
          <div className="grid gap-4 sm:grid-cols-2">
            <div className="grid gap-2">
              <Label htmlFor="p-name">名称</Label>
              <Input
                id="p-name"
                placeholder="例如：OpenAI 生产"
                value={name}
                onChange={(e) => setName(e.target.value)}
              />
            </div>
            <div className="grid gap-2">
              <Label>格式</Label>
              <Select value={format} onValueChange={(v) => setFormat(v as "anthropic" | "openai" | "openai-responses")}>
                <SelectTrigger>
                  <SelectValue placeholder="选择格式" />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="anthropic">Anthropic</SelectItem>
                  <SelectItem value="openai">OpenAI (Chat Completions)</SelectItem>
                  <SelectItem value="openai-responses">OpenAI (Responses API)</SelectItem>
                </SelectContent>
              </Select>
            </div>
          </div>

          <div className="grid gap-2">
            <Label htmlFor="p-model">模型</Label>
            <div className="flex gap-2">
              <Input
                id="p-model"
                className="font-mono"
                placeholder="claude-opus-4-8"
                value={model}
                onChange={(e) => setModel(e.target.value)}
              />
              {/* modal: 这个 Popover 的内容被 portal 到 <body>，在 Sheet 的滚动锁之外，
                  不加 modal 时列表能渲染却滚不动。modal 让它自己持有最上层滚动锁。 */}
              <Popover open={modelsOpen} onOpenChange={setModelsOpen} modal>
                <PopoverTrigger asChild>
                  <Button
                    type="button"
                    variant="outline"
                    size="icon"
                    className="shrink-0"
                    disabled={loadingModels}
                    onClick={loadModels}
                    title="从 API 加载可用模型"
                  >
                    {loadingModels ? <Loader2Icon className="animate-spin" /> : <RefreshCwIcon />}
                  </Button>
                </PopoverTrigger>
                {models.length > 0 && (
                  <PopoverContent className="max-h-72 w-72 gap-0 overflow-y-auto overscroll-contain p-1" align="end">
                    {models.map((m) => (
                      <button
                        key={m}
                        type="button"
                        className="w-full shrink-0 rounded-md px-2 py-1.5 text-left font-mono text-xs hover:bg-accent hover:text-accent-foreground"
                        onClick={() => {
                          setModel(m);
                          setModelList((prev) => (prev.includes(m) ? prev : [...prev, m]));
                          setModelsOpen(false);
                        }}
                      >
                        {m}
                      </button>
                    ))}
                  </PopoverContent>
                )}
              </Popover>
            </div>
          </div>

          {/* E1 多模型 chips：默认模型（model 字段）恒在列表中；可增删。 */}
          {modelList.length > 0 && (
            <div className="flex flex-wrap items-center gap-1.5">
              {modelList.map((m) => (
                <Badge
                  key={m}
                  variant={m === model ? "default" : "outline"}
                  className="gap-1 py-0.5 pr-1 pl-2 font-mono text-[10px]"
                >
                  {m === model ? "默认·" : ""}
                  {m}
                  {m !== model && (
                    <button
                      type="button"
                      aria-label={`移除模型 ${m}`}
                      className="ml-0.5 rounded px-0.5 text-muted-foreground hover:bg-accent hover:text-foreground"
                      onClick={() => setModelList((prev) => prev.filter((x) => x !== m))}
                    >
                      ×
                    </button>
                  )}
                </Badge>
              ))}
              <span className="text-[10px] text-muted-foreground">点击列表项可加入；默认模型不可移除</span>
            </div>
          )}

          <div className="grid gap-2">
            <Label htmlFor="p-base-url">Base URL（可选）</Label>
            <Input
              id="p-base-url"
              className="font-mono"
              placeholder="https://api.openai.com/v1"
              value={baseUrl}
              onChange={(e) => setBaseUrl(e.target.value)}
            />
          </div>

          <div className="grid gap-2">
            <Label htmlFor="p-base-urls">备用网关地址（可选，每行一个）</Label>
            <Textarea
              id="p-base-urls"
              className="max-h-40 min-h-16 font-mono text-xs"
              rows={3}
              placeholder={"https://mirror-a.example.com/v1\nhttps://mirror-b.example.com/v1"}
              value={baseUrls}
              onChange={(e) => setBaseUrls(e.target.value)}
            />
            <p className="text-muted-foreground text-xs">
              主地址连不上（连接类失败）时按从上到下的顺序探测切换，恢复后自动回切主地址。每行一个
              URL，与主地址组成候选列表（主地址恒为第一项，即「第一行为主」）；留空 = 只用主地址。
            </p>
          </div>

          <div className="grid gap-2">
            <Label htmlFor="p-proxy">代理（可选）</Label>
            <Input
              id="p-proxy"
              className="font-mono"
              placeholder="socks5://user:pass@127.0.0.1:1080 · http://127.0.0.1:8080"
              value={proxy}
              onChange={(e) => setProxy(e.target.value)}
            />
            <p className="text-muted-foreground text-xs">
              仅 LLM 出站请求走此代理，支持 http/https/socks5，可带账号密码（如
              socks5://user:pass@host:port，密码含特殊字符需 URL 编码）；留空表示不使用代理（直连）。
            </p>
          </div>

          <div className="grid gap-2">
            <Label htmlFor="p-session-header">自定义会话头（可选）</Label>
            <Input
              id="p-session-header"
              className="font-mono"
              placeholder="如 x-session-id（留空=不发送）"
              value={sessionHeaderKey}
              onChange={(e) => setSessionHeaderKey(e.target.value)}
            />
            <p className="text-muted-foreground text-xs">
              填写头名后，每次请求都会带上这个 HTTP 头，头值自动填为 <b>当前会话的 session id</b>（chat 会话如
              conv-12、worker 如 exp3-worker-i87）。用于按 session-id 头做提示缓存 /
              粘性路由的网关；同一会话多轮稳定、不同会话互不相同。留空则不发送。
            </p>
          </div>

          <div className="grid gap-2">
            <Label htmlFor="p-api-key">API Key</Label>
            <Input
              id="p-api-key"
              type="password"
              placeholder={keyHint ? `已设置（${keyHint}），留空保持不变` : "sk-…"}
              value={apiKey}
              onChange={(e) => setApiKey(e.target.value)}
            />
          </div>

          <div className="grid gap-4 sm:grid-cols-3">
            <div className="grid gap-2">
              <Label htmlFor="p-rps">每秒限速</Label>
              <Input id="p-rps" type="number" min={0} value={rps} onChange={(e) => setRps(e.target.value)} />
            </div>
            <div className="grid gap-2">
              <Label htmlFor="p-rpm">每分钟限速</Label>
              <Input id="p-rpm" type="number" min={0} value={rpm} onChange={(e) => setRpm(e.target.value)} />
            </div>
            <div className="grid gap-2">
              <Label htmlFor="p-cw">上下文窗口(K)</Label>
              <Input
                id="p-cw"
                type="number"
                min={0}
                max={1000}
                value={cw}
                onChange={(e) => setCw(e.target.value)}
                placeholder="200"
              />
            </div>
          </div>
          <p className="-mt-2 text-muted-foreground text-xs">
            限速 0 = 不限，全 Agent 共享。上下文窗口单位 K（千 token），0 = 默认 200K，上限 1000（即
            1M）；设太高会导致压缩不触发。
          </p>

          <div className="grid gap-3 rounded-lg border p-3">
            <div className="flex items-center justify-between gap-4">
              <div className="grid gap-0.5">
                <Label htmlFor="p-priority" className="text-sm">
                  轮询优先级
                </Label>
                <p className="text-muted-foreground text-xs">
                  范围 0–1000，数字越大越先被选中；激活配置恒为第 1 顺位，与本值无关。顺序也可在「LLM
                  轮询」抽屉里直接编辑——那里的保存会按链位覆写本值。
                </p>
              </div>
              <Input
                id="p-priority"
                type="number"
                min={0}
                max={1000}
                step={1}
                className="w-24 shrink-0"
                value={priority}
                onChange={(e) => setPriority(e.target.value)}
              />
            </div>
            <div className="flex items-center justify-between gap-4 border-t pt-3">
              <div className="grid gap-0.5">
                <Label className="text-sm">不参与轮询</Label>
                <p className="text-muted-foreground text-xs">
                  开启后不会被当作故障转移目标（仍可被 Agent / 任务显式指定使用）。 适合「只给某个 Agent
                  专用、不希望别人失败时烧掉」的昂贵配置。
                </p>
              </div>
              <Switch checked={poolExclude} onCheckedChange={setPoolExclude} aria-label="不参与轮询" />
            </div>
            <div className="flex items-center justify-between gap-4 border-t pt-3">
              <div className="grid gap-0.5">
                <Label className="text-sm">流式输出 · streaming</Label>
                <p className="text-muted-foreground text-xs">
                  开启（默认）走流式 SSE，有运行中实时进度与实时 token 计数。 关闭则走真·非流式（stream:false，
                  一次性返回完整响应）——可绕开部分网关糟糕的 SSE 实现（空帧 / 思考字段丢帧），
                  代价是失去运行中的实时进度。
                </p>
              </div>
              <Switch checked={streaming} onCheckedChange={setStreaming} aria-label="流式输出" />
            </div>
          </div>

          <div className="grid gap-3 rounded-lg border p-3">
            <div className="flex items-center justify-between gap-4">
              <div className="grid gap-0.5">
                <Label htmlFor="p-max-tokens" className="text-sm">
                  输出上限 · max tokens
                </Label>
                <p className="text-muted-foreground text-xs">
                  单次回复最多生成多少 token，随每次请求发出。0（默认）= 不发送该字段，由服务端默认值决定。
                  这与上面的「上下文窗口」是两回事：那是模型总容量，只在本地用来算压缩阈值。
                  设太小会让推理模型在思考阶段就被截断，一个字答案都出不来。
                </p>
              </div>
              <Input
                id="p-max-tokens"
                type="number"
                min={0}
                className="w-28 shrink-0"
                value={maxTokens}
                onChange={(e) => setMaxTokens(e.target.value)}
                placeholder="0"
              />
            </div>
            <div className="flex items-center justify-between gap-4 border-t pt-3">
              <div className="grid gap-0.5">
                <Label className="text-sm">上限字段名</Label>
                <p className="text-muted-foreground text-xs">{MAX_TOKENS_FIELD_HINTS[format]}</p>
              </div>
              <Select
                value={format === "openai" ? maxTokensField : NONE}
                onValueChange={setMaxTokensField}
                disabled={format !== "openai"}
              >
                <SelectTrigger className="w-56 shrink-0">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  {MAX_TOKENS_FIELDS.map((o) => (
                    <SelectItem key={o.value} value={o.value}>
                      {o.label}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </div>
          </div>

          <div className="grid gap-3 rounded-lg border p-3">
            <div className="flex items-center justify-between gap-4">
              <div className="grid gap-0.5">
                <Label className="text-sm">思考开关 · thinking.type</Label>
                <p className="text-muted-foreground text-xs">
                  控制是否发送 thinking 字段。不发送=不带该字段（兼容 MiniMax 等不支持 的模型）；关闭=发
                  disabled；开启=发 enabled。与下面的强度互相独立。
                  {thinkCap?.shape === "switch" && thinkCap.note ? ` 注册表：${thinkCap.note}` : ""}
                </p>
              </div>
              <Select value={thinkingType} onValueChange={setThinkingType}>
                <SelectTrigger className="w-32 shrink-0">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  {THINKING_TYPES.map((o) => {
                    const bad = thinkCap?.shape === "switch" && probeRes[o.value] && !probeRes[o.value].ok;
                    return (
                      <SelectItem key={o.value} value={o.value} disabled={!!bad}>
                        {o.label + (bad ? "（实测失败）" : "")}
                      </SelectItem>
                    );
                  })}
                </SelectContent>
              </Select>
            </div>
            <div className="flex items-center justify-between gap-4 border-t pt-3">
              <div className="grid min-w-0 gap-0.5">
                <Label className="text-sm">思考强度 · reasoning_effort</Label>
                <p className="text-muted-foreground text-xs">
                  独立的强度档位（OpenAI reasoning_effort / Anthropic output_config.effort）。 有些接口没有 thinking
                  字段、只靠强度即可激活思考，故可单独设置、不发送思考开关。
                  {capNote}
                </p>
              </div>
              <div className="flex shrink-0 items-center gap-2">
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  onClick={probeThinking}
                  disabled={probing || !model.trim()}
                  title="对每个候选档发一次最小请求，实测该模型真正支持的档位"
                >
                  {probing ? <Loader2Icon className="animate-spin" /> : <ZapIcon />}
                  {probing ? "探测中…" : "测试档位"}
                </Button>
                <Select value={effort} onValueChange={setEffort} disabled={thinkCap?.shape === "switch"}>
                  <SelectTrigger className="w-36 shrink-0">
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    {effortOptions.map((o) => {
                      const bad = thinkCap?.shape === "effort" && probeRes[o.value] && !probeRes[o.value].ok;
                      return (
                        <SelectItem key={o.value} value={o.value} disabled={!!bad}>
                          {o.label + (bad ? "（实测失败）" : "")}
                        </SelectItem>
                      );
                    })}
                  </SelectContent>
                </Select>
              </div>
            </div>
          </div>

          <ProfileRetryFields value={retry} onChange={setRetry} />
        </div>

        <div className="flex gap-2 border-t px-4 py-3">
          <Button variant="outline" onClick={testConnection} disabled={testing}>
            {testing ? <Loader2Icon className="animate-spin" /> : <PlugZapIcon />}
            {testing ? "测试中…" : "测试连接"}
          </Button>
          <Button onClick={save} disabled={saving} className="flex-1">
            {saving && <Loader2Icon className="animate-spin" />}
            {!saving && (isNew ? <PlusIcon /> : <SaveIcon />)}
            {isNew ? "新建" : "保存"}
          </Button>
        </div>
      </SheetContent>
    </Sheet>
  );
}

// ─────────────────────────────────────────────────────────────────────────────

export default function LLMPage() {
  const [profiles, setProfiles] = React.useState<LLMProfile[]>([]);
  // 首次/刷新读取失败要和存储里真的没有配置区分开，绝不显示「还没有模型配置」
  // 与「无备用 LLM」黄条，而是明示读取失败并提供重试。
  const [profilesLoaded, setProfilesLoaded] = React.useState(false);
  const [profilesError, setProfilesError] = React.useState<string | null>(null);
  const [pool, setPool] = React.useState<LLMPoolStatus | null>(null);
  const [poolOpen, setPoolOpen] = React.useState(false);
  // 抽屉的开关和内容分开存：关闭时 editing 保持不变，否则关闭动画期间标题会从
  // 「编辑 X」闪成「新建」。editing = null 表示新建。
  const [editOpen, setEditOpen] = React.useState(false);
  const [editing, setEditing] = React.useState<LLMProfile | null>(null);
  // 探索累计 token（W9 /llm/totals，按探索聚合的总量面——0.13.3 前端对齐批接入）。
  const [totalsSum, setTotalsSum] = React.useState<{ input: number; output: number } | null>(null);
  // 卸载/请求序号守卫：丢弃过时的失败与成功响应，避免旧失败覆盖新成功态。
  const aliveRef = React.useRef(true);
  const loadSeqRef = React.useRef(0);
  React.useEffect(() => {
    aliveRef.current = true;
    return () => {
      aliveRef.current = false;
    };
  }, []);
  const openEditor = React.useCallback((p: LLMProfile | null) => {
    setEditing(p);
    setEditOpen(true);
  }, []);

  const loadPool = React.useCallback(async (isFresh: () => boolean = () => aliveRef.current) => {
    try {
      const p = await api.llmPool();
      if (isFresh()) setPool(p);
    } catch {
      /* ignore */
    }
  }, []);

  const load = React.useCallback(async () => {
    const seq = ++loadSeqRef.current;
    const fresh = () => aliveRef.current && seq === loadSeqRef.current;
    try {
      const list = await api.llmProfiles();
      if (!fresh()) return;
      setProfiles(list);
      setProfilesError(null);
      setProfilesLoaded(true);
    } catch (e) {
      if (!fresh()) return;
      const msg = (e as Error).message || "未知错误";
      setProfiles([]);
      setProfilesLoaded(false);
      setProfilesError(msg);
      toast.error(`读取模型配置失败：${msg}`);
    }
    try {
      const t = await api.llmTotals();
      let input = 0;
      let output = 0;
      for (const u of Object.values(t.totals ?? {})) {
        input += u.input_tokens ?? 0;
        output += u.output_tokens ?? 0;
      }
      if (fresh()) setTotalsSum({ input, output });
    } catch {
      /* ignore */
    }
    await loadPool(fresh);
  }, [loadPool]);

  React.useEffect(() => {
    void load();
  }, [load]);

  // 卡片上的健康徽章按 profile id 取轮询状态。
  const health = React.useMemo(() => {
    const m = new Map<string, LLMPoolMember>();
    for (const c of pool?.chain ?? []) m.set(c.profile_id, c);
    return m;
  }, [pool]);

  // A-13：凭据维度的断路（对同一 host 连续 401/403 → 30 分钟断路窗）。卡片徽标
  // 只反映轮询 health 维度，凭据熔断单独在顶部横幅直陈，便于「换凭据还是等恢复」
  // 的判断；窗口自然过期后下次快照自动消失。
  const credTripped = React.useMemo(() => {
    return (pool?.cred_breakers ?? []).map((cb) => ({
      ...cb,
      profileName: profiles.find((p) => p.id === cb.profile_id)?.name ?? `配置 #${cb.profile_id}`,
    }));
  }, [pool, profiles]);

  async function activate(id: string, name: string) {
    try {
      await api.activateLLMProfile(id);
      toast.success(`已激活：${name}`);
      await load();
    } catch (e) {
      toast.error(`激活失败：${(e as Error).message}`);
    }
  }

  async function remove(p: LLMProfile) {
    if (p.is_default) {
      toast.error("无法删除当前激活的配置");
      return;
    }
    try {
      await api.deleteLLMProfile(p.id);
      toast.success(`已删除：${p.name}`);
      await load();
    } catch (e) {
      toast.error(`删除失败：${(e as Error).message}`);
    }
  }

  const poolOn = pool?.enabled ?? false;
  // 备用链引导：配置不足两个、或轮询总开关未开时，主配置故障就没有任何兜底——黄条提醒。
  // 走琥珀色 + 现有卡片风格，不上致命色（红）。
  const noFallback = profilesLoaded && (profiles.length < 2 || !poolOn);

  return (
    <div className="flex flex-1 flex-col gap-4 md:gap-6">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <h1 className="font-semibold text-xl tracking-tight">LLM</h1>
          <p className="text-muted-foreground text-sm">
            全 Agent 共享的格式 / 模型 / 限速配置。点击卡片编辑，星标为当前激活配置。
            {totalsSum && totalsSum.input + totalsSum.output > 0 && (
              <span className="ml-2 tabular-nums">
                探索累计：输入 {totalsSum.input.toLocaleString()} / 输出 {totalsSum.output.toLocaleString()} token
              </span>
            )}
          </p>
        </div>
        <div className="flex items-center gap-2">
          <Button size="sm" variant="outline" onClick={() => setPoolOpen(true)}>
            <ZapIcon /> 轮询配置
            {poolOn && (
              <Badge variant="outline" className="ml-1 border-emerald-500/50 text-emerald-600 dark:text-emerald-400">
                已开启
              </Badge>
            )}
          </Button>
          <Button size="sm" variant="outline" onClick={() => openEditor(null)}>
            <PlusIcon /> 新建
          </Button>
          {/* K-06 配置向导：选厂商 → 填凭据 → /check 通过才可保存（独立页，见 /llm/new） */}
          <Button size="sm" variant="outline" asChild>
            <Link href="/llm/new">
              <WandSparklesIcon /> 配置向导
            </Link>
          </Button>
        </div>
      </div>

      {profilesError && (
        <div
          role="alert"
          className="flex flex-wrap items-center justify-between gap-3 rounded-lg border border-destructive/40 bg-destructive/10 px-3.5 py-3 text-destructive"
        >
          <span className="flex items-start gap-2.5 text-sm leading-relaxed">
            <TriangleAlertIcon className="mt-0.5 size-4 shrink-0" />
            模型配置读取失败：{profilesError}。已隐藏列表与空态提示，请重试。
          </span>
          <Button size="sm" variant="outline" onClick={() => void load()}>
            <RefreshCwIcon className="size-4" /> 重试
          </Button>
        </div>
      )}

      {noFallback && (
        <div className="flex items-start gap-2.5 rounded-lg border border-amber-400/50 bg-amber-400/5 px-3.5 py-3">
          <TriangleAlertIcon className="mt-0.5 size-4 shrink-0 text-amber-600 dark:text-amber-400" />
          <p className="text-sm leading-relaxed">
            {"当前无备用 LLM（或轮询未开启），主配置故障时全部通道停摆——添加第二个配置并开启 LLM 轮询。"}
          </p>
        </div>
      )}

      {credTripped.length > 0 && (
        <div className="flex items-start gap-2.5 rounded-lg border border-amber-400/50 bg-amber-400/5 px-3.5 py-3">
          <TriangleAlertIcon className="mt-0.5 size-4 shrink-0 text-amber-600 dark:text-amber-400" />
          <p className="text-sm leading-relaxed">
            {`凭据已熔断：${credTripped
              .map(
                (cb) =>
                  `${cb.profileName} → ${cb.host}（${cb.last_reason} ×${cb.consecutive}，已熔断至 ${untilText(cb.open_until)}）`,
              )
              .join("；")}——更换凭据可立即恢复，或等待窗口到期自动恢复。`}
          </p>
        </div>
      )}

      <Tabs defaultValue="profiles" className="flex-1">
        <TabsList>
          <TabsTrigger value="profiles">模型配置</TabsTrigger>
          <TabsTrigger value="roles">角色策略</TabsTrigger>
          <TabsTrigger value="retry">重试与退避</TabsTrigger>
        </TabsList>

        <TabsContent value="profiles" className="mt-4">
          <div className="grid grid-cols-1 gap-4 md:grid-cols-2 xl:grid-cols-3">
            {profiles.map((p) => {
              const h = healthOf(p, health.get(p.id));
              // 网关候选徽标：备用数 = 候选列表去掉主地址后的条数（兼容主地址在列表首位的情况）。
              const mainUrl = p.base_url ?? p.base_urls?.[0] ?? "";
              const backups = (p.base_urls ?? []).filter((u) => u && u !== mainUrl);
              return (
                // biome-ignore lint/a11y/useSemanticElements: 卡片内含自己的操作按钮，用原生 <button> 会造成按钮嵌套（非法 HTML）
                <Card
                  key={p.id}
                  role="button"
                  tabIndex={0}
                  onClick={() => openEditor(p)}
                  onKeyDown={(e) => {
                    if (e.target !== e.currentTarget || (e.key !== "Enter" && e.key !== " ")) return;
                    e.preventDefault();
                    openEditor(p);
                  }}
                  className={cn(
                    "cursor-pointer gap-0 py-4 outline-none transition-colors hover:border-foreground/30",
                    p.is_default && "border-amber-400/50 bg-amber-400/5",
                  )}
                >
                  <CardContent className="grid gap-2 px-4">
                    <div className="flex items-start gap-2">
                      <StarIcon
                        className={cn(
                          "mt-0.5 size-4 shrink-0",
                          p.is_default ? "fill-amber-400 text-amber-400" : "text-muted-foreground",
                        )}
                      />
                      <div className="min-w-0 flex-1">
                        <div className="flex flex-wrap items-center gap-2">
                          <span className="truncate font-medium text-sm">{p.name}</span>
                          <Badge variant="outline" className="uppercase">
                            {p.format}
                          </Badge>
                          <Badge variant="outline" className={cn("ml-auto", h.cls)} title={h.hint}>
                            {h.label}
                          </Badge>
                        </div>
                        <code className="mt-1 block truncate font-mono text-muted-foreground text-xs">{p.model}</code>
                      </div>
                    </div>

                    <div className="flex flex-wrap gap-x-3 gap-y-0.5 pl-6 text-muted-foreground text-xs">
                      {backups.length > 0 && (
                        <Badge
                          variant="outline"
                          className="text-[10px]"
                          title={[p.base_url, ...backups].filter(Boolean).join("\n")}
                        >
                          主地址 + {backups.length} 个备用
                        </Badge>
                      )}
                      {p.api_key_hint && <span>{p.api_key_hint}</span>}
                      <span>
                        {p.rate_per_second}/s · {p.rate_per_minute}/min
                      </span>
                      {p.proxy && <span className="truncate">代理 {p.proxy}</span>}
                      {p.reasoning_effort && (
                        <span>思考 {p.reasoning_effort === "off" ? "关" : p.reasoning_effort}</span>
                      )}
                      {/* 轮询相关的两个字段只在轮询开着时才有意义，关着时不占版面 */}
                      {poolOn &&
                        !p.is_default &&
                        (p.pool_exclude ? <span>不参与轮询</span> : <span>优先级 {p.priority ?? 0}</span>)}
                    </div>

                    <div className="mt-1 flex gap-2">
                      <Button
                        size="sm"
                        variant="outline"
                        className="flex-1"
                        disabled={p.is_default}
                        onClick={(e) => {
                          e.stopPropagation();
                          void activate(p.id, p.name);
                        }}
                      >
                        {p.is_default ? "已激活" : "设为激活"}
                      </Button>
                      <Button
                        size="icon"
                        variant="outline"
                        aria-label="删除配置"
                        onClick={(e) => {
                          e.stopPropagation();
                          void remove(p);
                        }}
                      >
                        <Trash2Icon className="text-destructive" />
                      </Button>
                    </div>
                  </CardContent>
                </Card>
              );
            })}
            {!profilesLoaded && (
              <div className="col-span-full rounded-lg border border-dashed p-10 text-center text-muted-foreground text-sm">
                {profilesError ? "配置读取失败，请点击上方「重试」重新加载。" : "正在读取模型配置…"}
              </div>
            )}
            {profilesLoaded && profiles.length === 0 && (
              <div className="col-span-full rounded-lg border border-dashed p-10 text-center text-muted-foreground text-sm">
                还没有模型配置，点击右上角「新建」创建第一个。
              </div>
            )}
          </div>
        </TabsContent>

        <TabsContent value="roles" className="mt-4">
          <RolePolicyCard profiles={profiles} onSaved={() => void load()} />
          {/* K-09 六角色模型分配：绑定持久化+回退标注+调用点状态如实展示 */}
          <div className="mt-4">
            <RoleModelsCard profiles={profiles} onChanged={() => void load()} />
          </div>
        </TabsContent>
        <TabsContent value="retry" className="mt-4">
          <RetryPolicyPanel />
        </TabsContent>
      </Tabs>

      <ProfileSheet profile={editing} open={editOpen} onOpenChange={setEditOpen} onSaved={() => void load()} />
      <PoolSheet open={poolOpen} onOpenChange={setPoolOpen} pool={pool} onReload={loadPool} />
    </div>
  );
}
