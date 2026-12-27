"use client";

import * as React from "react";

import { BotIcon, ListFilterIcon, PencilIcon, PlusIcon, ShieldAlertIcon, Trash2Icon } from "lucide-react";
import { toast } from "sonner";

import { SodCategoryCard } from "@/components/sod-category-card";
import { TrustRulesCard } from "@/components/trust-rules-card";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent } from "@/components/ui/card";
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Separator } from "@/components/ui/separator";
import { Sheet, SheetContent, SheetDescription, SheetFooter, SheetHeader, SheetTitle } from "@/components/ui/sheet";
import { Switch } from "@/components/ui/switch";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { Textarea } from "@/components/ui/textarea";
import { api } from "@/lib/api";
import type {
  AskTimeoutConfig,
  InterceptAction,
  InterceptRule,
  JudgeConfig,
  JudgeDayUsage,
  JudgeUsage,
  LLMProfile,
  Tool,
} from "@/lib/types";

import { InterceptNav } from "./_components/intercept-nav";

// fmtTokens 把 token 数压成紧凑写法(1.2k / 3.4M),用于审批用量统计。
function fmtTokens(n: number): string {
  if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(1)}M`;
  if (n >= 1000) return `${(n / 1000).toFixed(1)}k`;
  return String(n);
}

// JudgeStat 是一块统计数字(标签 + 数值)。
function JudgeStat({ label, value }: { label: string; value: string }) {
  return (
    <div className="rounded-lg border bg-muted/20 px-3 py-2">
      <div className="text-[10px] text-muted-foreground">{label}</div>
      <div className="mt-0.5 font-semibold text-lg tabular-nums">{value}</div>
    </div>
  );
}

// JudgeSparkbars 用纯 div 画近 N 天每日消耗(输入+输出)的迷你柱图,免图表库依赖。
function JudgeSparkbars({ daily }: { daily: JudgeDayUsage[] }) {
  const max = Math.max(1, ...daily.map((d) => d.input_tokens + d.output_tokens));
  return (
    <div className="flex h-16 items-end gap-0.5">
      {daily.map((d) => {
        const total = d.input_tokens + d.output_tokens;
        const h = Math.max(2, Math.round((total / max) * 100));
        return (
          <div
            key={d.date}
            title={`${d.date} · ${d.calls} 次 · ${fmtTokens(total)} tokens`}
            className="min-w-[2px] flex-1 rounded-sm bg-violet-500/60 hover:bg-violet-500"
            style={{ height: `${h}%` }}
          />
        );
      })}
    </div>
  );
}

// ---- tool scope ----

// SDK tools are intentionally not seeded into the DB (they apply to every agent
// and have no per-agent binding). We hardcode them here so they still appear in
// the scope dialog.
function sdkTool(key: string, description: string): Tool {
  return { key, system: true, description, schema: {}, agents: [], enabled: true, kind: "builtin" };
}

const SDK_EXEC: Tool[] = [
  sdkTool("Bash", "在 shell 中执行命令"),
  sdkTool("WebFetch", "发起 HTTP/HTTPS 请求（含代理支持）"),
  sdkTool("web_search", "网络搜索"),
  sdkTool("shell_open", "开启持久 PTY 交互会话"),
  sdkTool("shell_send", "向交互会话发送输入"),
  sdkTool("shell_read", "读取交互会话输出"),
  sdkTool("shell_close", "关闭交互会话"),
  sdkTool("shell_list", "列出所有交互会话"),
];

const SDK_WRITE: Tool[] = [
  sdkTool("Write", "写入文件"),
  sdkTool("Edit", "编辑文件（精确替换）"),
  sdkTool("MultiEdit", "批量编辑文件"),
];

const SDK_KEYS = new Set([...SDK_EXEC, ...SDK_WRITE].map((t) => t.key));

function groupTools(dbTools: Tool[]) {
  const sys: Tool[] = [],
    custom: Tool[] = [];
  for (const t of dbTools) {
    if (SDK_KEYS.has(t.key)) continue; // already covered by hardcoded groups
    if (t.system) sys.push(t);
    else custom.push(t);
  }
  return [
    { label: "执行类", tools: SDK_EXEC },
    { label: "写入/编辑类", tools: SDK_WRITE },
    { label: "系统工具", tools: sys },
    { label: "自定义工具", tools: custom },
  ].filter((g) => g.tools.length > 0);
}

// ---- form state ----

type RuleForm = {
  name: string;
  enabled: boolean;
  priority: number;
  match_target: "tool_name" | "tool_input";
  match_type: "string" | "regex";
  pattern: string;
  action: InterceptAction;
  message: string;
  timeout_enabled: boolean;
  timeout_seconds: number;
  timeout_action: "deny" | "allow";
  tool_scope: string[]; // A-10：空 = 全局
};

const defaultForm = (): RuleForm => ({
  name: "",
  enabled: true,
  priority: 0,
  match_target: "tool_name",
  match_type: "string",
  pattern: "",
  action: "deny",
  message: "",
  timeout_enabled: true,
  timeout_seconds: 60,
  timeout_action: "deny",
  tool_scope: [],
});

// ---- small components ----

function ActionBadge({ action }: { action: InterceptAction }) {
  if (action === "allow") return <Badge variant="secondary">允许</Badge>;
  if (action === "deny") return <Badge variant="destructive">禁止</Badge>;
  return (
    <Badge variant="outline" className="border-amber-400 text-amber-600">
      申请
    </Badge>
  );
}

function Field({ label, children }: { label: string; children: React.ReactNode }) {
  return (
    <div className="space-y-1.5">
      <Label className="font-medium text-muted-foreground text-xs uppercase tracking-wide">{label}</Label>
      {children}
    </div>
  );
}

// ---- LLM fallback judge card ----

const FOLLOW_ACTIVE = "0"; // profile_id 0 = 跟随激活/默认配置

const defaultJudge = (): JudgeConfig => ({
  enabled: false,
  profile_id: 0,
  prompt: "",
  timeout_seconds: 15,
  // 必须与后端 defaultJudgeFailAction 一致（deny）。这是表单初值：
  // 若这里仍是 "allow"，管理员打开页面直接保存就会把 "allow" 写回 DB，
  // 静默恢复「判官挂了也放行」的 fail-open。
  fail_action: "deny",
  // SD-7(0.18.37)：与后端 defaultJudgeAskTimeoutSecs 对齐(60，不再是 300)。
  // 这里若仍是 300，管理员打开页面直接保存就会把过时的 300 写回 DB，
  // 让判官 ask 的等待窗口比代码默认长 5 倍。
  ask_timeout_seconds: 60,
  ask_timeout_action: "deny",
});

function JudgeCard() {
  const [cfg, setCfg] = React.useState<JudgeConfig>(defaultJudge());
  const [profiles, setProfiles] = React.useState<LLMProfile[]>([]);
  const [loading, setLoading] = React.useState(true);
  const [loadError, setLoadError] = React.useState("");
  const [saving, setSaving] = React.useState(false);
  const [usage, setUsage] = React.useState<JudgeUsage | null>(null);
  const loadSeqRef = React.useRef(0);

  // 审批用量统计:失败不打断配置页,仅在开启时拉取。
  const loadUsage = React.useCallback(async () => {
    try {
      setUsage(await api.interceptJudgeUsage(30));
    } catch {
      // 忽略:统计不可用不应影响配置编辑
    }
  }, []);

  // 读取失败时显式留错并禁止保存，避免 defaultJudge() 的关闭态/默认值写回后端。
  // 序号守卫：保存后回读已完成时，迟到的首屏失败不得覆盖 cfg 或置 loadError。
  const load = React.useCallback(async () => {
    const seq = ++loadSeqRef.current;
    setLoading(true);
    try {
      const [j, ps] = await Promise.all([api.interceptGetJudgeConfig(), api.llmProfiles()]);
      if (seq !== loadSeqRef.current) return;
      setCfg(j);
      setProfiles(ps);
      setLoadError("");
    } catch (e) {
      if (seq !== loadSeqRef.current) return;
      const msg = (e as Error).message || "加载模型兜底配置失败";
      setLoadError(msg);
      toast.error(`加载模型兜底配置失败: ${msg}`);
    } finally {
      if (seq === loadSeqRef.current) setLoading(false);
    }
  }, []);

  React.useEffect(() => {
    void load();
  }, [load]);

  // 开启后(含初次加载把开关读为 true 时)拉取审批用量统计。
  React.useEffect(() => {
    if (cfg.enabled) void loadUsage();
  }, [cfg.enabled, loadUsage]);

  function patch(p: Partial<JudgeConfig>) {
    setCfg((c) => ({ ...c, ...p }));
  }

  async function save() {
    // 读取失败时 cfg 仍是 defaultJudge()，绝不把已启用审批关掉或把默认值写回后端。
    if (loadError) {
      toast.error("模型兜底配置尚未成功读取，请先重试读取再保存");
      return;
    }
    setSaving(true);
    try {
      await api.interceptSetJudgeConfig(cfg);
      toast.success("模型兜底配置已保存");
      await load(); // 回读:提示词若清空则回填内置模板
    } catch (e) {
      toast.error(`保存失败: ${(e as Error).message}`);
    } finally {
      setSaving(false);
    }
  }

  async function restorePrompt() {
    if (loadError) {
      toast.error("模型兜底配置尚未成功读取，请先重试读取再恢复模板");
      return;
    }
    // 清空提示词并保存 → 服务端下次返回内置模板全文,回填到输入框。
    const seq = ++loadSeqRef.current;
    setSaving(true);
    try {
      await api.interceptSetJudgeConfig({ ...cfg, prompt: "" });
      const j = await api.interceptGetJudgeConfig();
      if (seq !== loadSeqRef.current) return;
      setCfg(j);
      setLoadError("");
      toast.success("已恢复内置默认模板");
    } catch (e) {
      toast.error(`恢复失败: ${(e as Error).message}`);
    } finally {
      setSaving(false);
    }
  }

  return (
    <div className="space-y-4">
      {loadError && (
        <div className="flex flex-wrap items-center gap-2 text-destructive text-sm">
          <span>读取模型兜底配置失败：{loadError}；已禁用保存，以免默认关闭态覆盖既有启用配置</span>
          <Button variant="outline" size="sm" className="h-7 text-xs" onClick={load}>
            重试
          </Button>
        </div>
      )}
      {/* 启用开关 —— 独立高亮条 */}
      <div
        className={`flex items-center justify-between gap-3 rounded-lg border px-4 py-3 ${
          cfg.enabled ? "border-violet-400/50 bg-violet-50/40 dark:bg-violet-950/20" : "bg-muted/40"
        }`}
      >
        <div className="flex items-center gap-2.5">
          <BotIcon className={`h-5 w-5 shrink-0 ${cfg.enabled ? "text-violet-600" : "text-muted-foreground"}`} />
          <div>
            <p className="font-semibold text-sm leading-tight">模型兜底审批</p>
            <p className="mt-0.5 text-muted-foreground text-xs">
              在<span className="font-medium text-foreground">拦截范围</span>内、且
              <span className="font-medium text-foreground">没有任何拦截规则命中</span>的命令，才由模型做语义判断（放行
              / 转人工 / 拦截）
            </p>
          </div>
        </div>
        <div className="flex shrink-0 items-center gap-2">
          <span className="text-muted-foreground text-xs">{cfg.enabled ? "已启用" : "未启用"}</span>
          <Switch
            checked={cfg.enabled}
            disabled={loading || Boolean(loadError)}
            onCheckedChange={(v) => patch({ enabled: v })}
          />
        </div>
      </div>

      {/* 审批 Token 用量统计(全局累计,独立于各模型配置) */}
      {cfg.enabled && usage && (
        <Card>
          <CardContent className="p-4">
            <div className="mb-3 flex items-center justify-between">
              <div>
                <p className="font-medium text-sm">审批 Token 消耗</p>
                <p className="text-muted-foreground text-xs">
                  模型兜底审批累计用量,单独计量(worker=judge),不与各模型配置的统计混在一起
                </p>
              </div>
              <Button variant="ghost" size="sm" className="h-7 text-xs" onClick={loadUsage}>
                刷新
              </Button>
            </div>
            <div className="grid grid-cols-2 gap-3 sm:grid-cols-5">
              <JudgeStat label="审批调用" value={usage.calls.toLocaleString()} />
              <JudgeStat label="输入 Token" value={fmtTokens(usage.input_tokens)} />
              <JudgeStat label="输出 Token" value={fmtTokens(usage.output_tokens)} />
              <JudgeStat label="缓存读" value={fmtTokens(usage.cache_read_tokens)} />
              <JudgeStat label="缓存写" value={fmtTokens(usage.cache_write_tokens)} />
            </div>
            {usage.daily.length > 0 && (
              <div className="mt-4">
                <p className="mb-2 text-[10px] text-muted-foreground uppercase tracking-wider">
                  近 30 天每日消耗(输入 + 输出)
                </p>
                <JudgeSparkbars daily={usage.daily} />
              </div>
            )}
          </CardContent>
        </Card>
      )}

      {cfg.enabled && (
        <div className="grid gap-4 lg:grid-cols-5">
          {/* 左:提示词编辑器(直接展开,主区域) */}
          <Card className="lg:col-span-3">
            <CardContent className="flex h-full flex-col gap-2 p-4">
              <div className="flex items-center justify-between">
                <div>
                  <p className="font-medium text-sm">审批提示词</p>
                  <p className="text-muted-foreground text-xs">模型据此判定 ALLOW / ASK / DENY，可直接编辑</p>
                </div>
                <Button variant="ghost" size="sm" className="h-7 text-xs" onClick={restorePrompt} disabled={saving}>
                  恢复默认模板
                </Button>
              </div>
              <Textarea
                className="min-h-[22rem] flex-1 resize-none font-mono text-xs leading-relaxed"
                value={cfg.prompt}
                onChange={(e) => patch({ prompt: e.target.value })}
                placeholder="留空使用内置模板"
                spellCheck={false}
              />
              <p className="text-right text-[11px] text-muted-foreground">{cfg.prompt.length} 字</p>
            </CardContent>
          </Card>

          {/* 右:判定参数(设置栏) */}
          <Card className="lg:col-span-2">
            <CardContent className="space-y-5 p-4">
              <div className="space-y-4">
                <p className="font-semibold text-[10px] text-muted-foreground uppercase tracking-wider">
                  判定模型与策略
                </p>
                <Field label="审批模型">
                  <Select value={String(cfg.profile_id || 0)} onValueChange={(v) => patch({ profile_id: Number(v) })}>
                    <SelectTrigger>
                      <SelectValue />
                    </SelectTrigger>
                    <SelectContent>
                      <SelectItem value={FOLLOW_ACTIVE}>跟随激活配置</SelectItem>
                      {profiles.map((p) => (
                        <SelectItem key={p.id} value={p.id}>
                          {p.name}（{p.model}）
                        </SelectItem>
                      ))}
                    </SelectContent>
                  </Select>
                </Field>
                <Field label="模型判定超时（秒）">
                  <Input
                    type="number"
                    min={1}
                    value={cfg.timeout_seconds}
                    onChange={(e) => {
                      const n = parseInt(e.target.value, 10);
                      if (n > 0) patch({ timeout_seconds: n });
                    }}
                  />
                </Field>
                <Field label="模型失败时（出错 / 超时 / 无法解析）">
                  <Select
                    value={cfg.fail_action}
                    onValueChange={(v) => patch({ fail_action: v as JudgeConfig["fail_action"] })}
                  >
                    <SelectTrigger>
                      <SelectValue />
                    </SelectTrigger>
                    <SelectContent>
                      <SelectItem value="allow">放行</SelectItem>
                      <SelectItem value="ask">转人工审批</SelectItem>
                      <SelectItem value="deny">拦截</SelectItem>
                    </SelectContent>
                  </Select>
                </Field>
              </div>

              <Separator />

              <div className="space-y-4">
                <p className="font-semibold text-[10px] text-muted-foreground uppercase tracking-wider">
                  人工审批（模型判为「转人工」时）
                </p>
                <Field label="审批等待超时（秒）">
                  <Input
                    type="number"
                    min={10}
                    value={cfg.ask_timeout_seconds}
                    onChange={(e) => {
                      const n = parseInt(e.target.value, 10);
                      if (n > 0) patch({ ask_timeout_seconds: n });
                    }}
                  />
                </Field>
                <Field label="超时后默认动作">
                  <Select
                    value={cfg.ask_timeout_action}
                    onValueChange={(v) => patch({ ask_timeout_action: v as JudgeConfig["ask_timeout_action"] })}
                  >
                    <SelectTrigger>
                      <SelectValue />
                    </SelectTrigger>
                    <SelectContent>
                      <SelectItem value="deny">拦截</SelectItem>
                      <SelectItem value="allow">放行</SelectItem>
                    </SelectContent>
                  </Select>
                </Field>
              </div>
            </CardContent>
          </Card>
        </div>
      )}

      <div className="flex justify-end">
        <Button
          size="sm"
          onClick={save}
          disabled={saving || loading || Boolean(loadError)}
          title={loadError ? "请先成功读取模型兜底配置后再保存，以免默认关闭态覆盖既有启用配置" : undefined}
        >
          {saving ? "保存中…" : "保存配置"}
        </Button>
      </div>
    </div>
  );
}

// ---- SD-7：全通路 ask 超时与 auditor 故障兜底 ----

// ASK_TIMEOUT_READONLY 是只呈现的档位：本卡不把它们的设置接到判定面(接线会改
// 各通路的判定输入)，所以这里显示后端解析出的**设置值**并明确标注「未接线」。
const ASK_TIMEOUT_READONLY: { key: string; label: string; hint: string }[] = [
  {
    key: "rule",
    label: "拦截规则 ask",
    hint: "等待时长由规则行的超时字段决定(未配置时 60 秒 / 拒绝)",
  },
  {
    key: "shortcircuit",
    label: "短路表 ask",
    hint: "等待时长由短路表决定(未配置时 60 秒 / 拒绝)",
  },
  {
    key: "model",
    label: "判官 ask",
    hint: "等待时长由上方判官配置决定，本档设置当前不参与判定",
  },
];

function AskTimeoutCard() {
  const [cfg, setCfg] = React.useState<AskTimeoutConfig | null>(null);
  const [loading, setLoading] = React.useState(true);
  const [loadError, setLoadError] = React.useState("");
  const [saving, setSaving] = React.useState(false);
  const [globalSeconds, setGlobalSeconds] = React.useState("60");
  const [globalAction, setGlobalAction] = React.useState<"allow" | "deny">("deny");
  const [mergedSeconds, setMergedSeconds] = React.useState("60");
  const [mergedAction, setMergedAction] = React.useState<"allow" | "deny">("deny");
  const [allowConfirm, setAllowConfirm] = React.useState(false);
  const [auditorAction, setAuditorAction] = React.useState<"retry_ask" | "retry_pass_lowrisk">("retry_ask");
  const [lowriskConfirm, setLowriskConfirm] = React.useState(false);
  const loadSeqRef = React.useRef(0);

  // 读取失败时显式留错并置空 cfg，禁止用表单默认 60/deny/retry_ask 覆盖后端既有配置。
  // 序号守卫：保存后回读已完成时，迟到的首屏失败不得把 cfg 置 null 锁死保存。
  const load = React.useCallback(async () => {
    const seq = ++loadSeqRef.current;
    setLoading(true);
    try {
      const c = await api.interceptGetAskTimeoutConfig();
      if (seq !== loadSeqRef.current) return;
      setCfg(c);
      setGlobalSeconds(String(c.global.seconds));
      setGlobalAction(c.global.action);
      const merged = c.sources.merged_gate;
      setMergedSeconds(String(merged?.seconds ?? c.defaults.seconds));
      setMergedAction(merged?.action ?? c.defaults.action);
      setAllowConfirm(c.allow_confirmed);
      setAuditorAction(c.auditor.fail_action);
      setLowriskConfirm(c.auditor.lowrisk_pass_confirmed);
      setLoadError("");
    } catch (e) {
      if (seq !== loadSeqRef.current) return;
      const msg = (e as Error).message || "加载超时/兜底配置失败";
      setCfg(null);
      setLoadError(msg);
      toast.error(`加载超时/兜底配置失败: ${msg}`);
    } finally {
      if (seq === loadSeqRef.current) setLoading(false);
    }
  }, []);

  React.useEffect(() => {
    void load();
  }, [load]);

  const minSeconds = cfg?.defaults.min_seconds ?? 10;
  const maxSeconds = cfg?.defaults.max_seconds ?? 900;
  // ASK-TIMEOUT-INHERIT-1：merged_gate 未显式配置时表单填的是继承的生效值，
  // 不能当成「已配置」写回，否则保存全局档会物化合并闸覆盖，破坏继承。
  const mergedConfigured = cfg?.sources.merged_gate?.configured === true;
  // 任何一个**要写入**的可写档选了「放行」，就必须显式确认 —— 与后端 400 口径一致。
  const wantsAllow = globalAction === "allow" || (mergedConfigured && mergedAction === "allow");

  function readSeconds(raw: string, label: string): number | null {
    const n = Number.parseInt(raw, 10);
    if (!Number.isFinite(n) || n < minSeconds || n > maxSeconds) {
      toast.error(`${label} 需在 ${minSeconds}-${maxSeconds} 秒之间`);
      return null;
    }
    return n;
  }

  async function save() {
    // 读取失败时 cfg 为 null，绝不把默认值（60/deny/retry_ask）写回后端。
    if (!cfg || loadError) {
      toast.error("超时与兜底配置尚未成功读取，请先重试读取再保存");
      return;
    }
    const g = readSeconds(globalSeconds, "全局等待超时");
    if (g === null) return;
    const m = readSeconds(mergedSeconds, "合并闸等待超时");
    if (m === null) return;
    if (wantsAllow && !allowConfirm) {
      toast.error("把超时动作改成「放行」必须勾选确认：未确认的 allow 运行时仍按拒绝执行");
      return;
    }
    if (auditorAction === "retry_pass_lowrisk" && !lowriskConfirm) {
      toast.error("开启低风险自动放行必须勾选确认");
      return;
    }
    setSaving(true);
    try {
      await api.interceptSetAskTimeoutConfig({
        global: { seconds: g, action: globalAction },
        // 只有原配置已显式存在时才提交 merged_gate；未配置时保持继承全局档。
        ...(mergedConfigured ? { sources: { merged_gate: { seconds: m, action: mergedAction } } } : {}),
        // 改成非 allow 时显式清掉确认标记(形态照判官 fail_action 离开 allow 即清)。
        allow_confirmed: wantsAllow,
        auditor: {
          fail_action: auditorAction,
          ...(auditorAction === "retry_pass_lowrisk" ? { lowrisk_pass_confirmed: true } : {}),
        },
      });
      toast.success("超时与兜底配置已保存");
      await load();
    } catch (e) {
      toast.error(`保存失败: ${(e as Error).message}`);
    } finally {
      setSaving(false);
    }
  }

  return (
    <Card>
      <CardContent className="space-y-4 p-4">
        <div className="flex items-start justify-between gap-3">
          <div>
            <p className="font-semibold text-sm">审批超时与故障兜底</p>
            <p className="mt-0.5 text-muted-foreground text-xs">
              人工审批等不到人时的统一口径：默认 <span className="font-medium text-foreground">60 秒</span>、到点按{" "}
              <span className="font-medium text-foreground">拒绝</span>{" "}
              处理（本卡不改「批不批」，只改「等多久」）。可配区间 {minSeconds}-{maxSeconds} 秒。
            </p>
          </div>
          <Button
            variant="ghost"
            size="sm"
            className="h-7 shrink-0 text-xs"
            onClick={load}
            disabled={loading || saving}
          >
            刷新
          </Button>
        </div>

        {loadError && (
          <div className="flex flex-wrap items-center gap-2 text-destructive text-sm">
            <span>读取超时/兜底配置失败：{loadError}；已禁用保存，以免默认值覆盖既有配置</span>
            <Button variant="outline" size="sm" className="h-7 text-xs" onClick={load}>
              重试
            </Button>
          </div>
        )}

        {loading ? (
          <p className="text-muted-foreground text-sm">加载中…</p>
        ) : (
          <>
            <div className="rounded-lg border px-4 py-3">
              <div className="mb-2 flex items-center justify-between gap-2">
                <div>
                  <p className="font-medium text-sm">全局默认</p>
                  <p className="text-muted-foreground text-xs">
                    {cfg?.global.configured ? "已显式配置" : "未配置，按代码默认 60 秒 / 拒绝执行"}
                  </p>
                </div>
                <Badge variant={cfg?.global.configured ? "secondary" : "outline"} className="shrink-0 text-[10px]">
                  {cfg?.global.configured ? "已配置" : "默认"}
                </Badge>
              </div>
              <div className="flex items-end gap-3">
                <Field label="等待超时（秒）">
                  <Input
                    type="number"
                    min={minSeconds}
                    max={maxSeconds}
                    className="w-28"
                    value={globalSeconds}
                    onChange={(e) => setGlobalSeconds(e.target.value)}
                  />
                </Field>
                <Field label="超时后动作">
                  <Select value={globalAction} onValueChange={(v) => setGlobalAction(v as "allow" | "deny")}>
                    <SelectTrigger className="w-36">
                      <SelectValue />
                    </SelectTrigger>
                    <SelectContent>
                      <SelectItem value="deny">拒绝（默认）</SelectItem>
                      <SelectItem value="allow">放行（需确认）</SelectItem>
                    </SelectContent>
                  </Select>
                </Field>
              </div>
            </div>

            <div className="rounded-lg border px-4 py-3">
              <div className="mb-2 flex items-center justify-between gap-2">
                <div>
                  <p className="font-medium text-sm">合并闸 ask（auditor / 种类升级）</p>
                  <p className="text-muted-foreground text-xs">
                    当前唯一真正读取这些设置的 ask 通路；未配置时继承上面的全局档
                  </p>
                </div>
                <div className="flex shrink-0 items-center gap-2">
                  <Badge variant={mergedConfigured ? "secondary" : "outline"} className="text-[10px]">
                    {mergedConfigured ? "已配置" : "继承全局"}
                  </Badge>
                  {mergedConfigured && (
                    <Button
                      size="sm"
                      variant="ghost"
                      disabled={saving || !cfg || Boolean(loadError)}
                      onClick={async () => {
                        setSaving(true);
                        try {
                          await api.interceptSetAskTimeoutConfig({
                            sources: { merged_gate: { clear: true } },
                          });
                          toast.success("已恢复继承全局档");
                          await load();
                        } catch (e) {
                          toast.error(`恢复继承失败: ${(e as Error).message}`);
                        } finally {
                          setSaving(false);
                        }
                      }}
                    >
                      恢复继承
                    </Button>
                  )}
                </div>
              </div>
              <div className="flex items-end gap-3">
                <Field label="等待超时（秒）">
                  <Input
                    type="number"
                    min={minSeconds}
                    max={maxSeconds}
                    className="w-28"
                    value={mergedSeconds}
                    onChange={(e) => setMergedSeconds(e.target.value)}
                  />
                </Field>
                <Field label="超时后动作">
                  <Select value={mergedAction} onValueChange={(v) => setMergedAction(v as "allow" | "deny")}>
                    <SelectTrigger className="w-36">
                      <SelectValue />
                    </SelectTrigger>
                    <SelectContent>
                      <SelectItem value="deny">拒绝（默认）</SelectItem>
                      <SelectItem value="allow">放行（需确认）</SelectItem>
                    </SelectContent>
                  </Select>
                </Field>
              </div>
            </div>

            {wantsAllow && (
              <div className="flex items-start justify-between gap-3 rounded-lg border border-amber-400/50 bg-amber-50/40 px-4 py-3 dark:bg-amber-950/20">
                <div>
                  <p className="font-medium text-sm">确认「超时即放行」</p>
                  <p className="text-muted-foreground text-xs">
                    不勾选时后端直接拒绝写入(400)；未确认的 allow 即使已在库里，运行时也按拒绝执行。
                  </p>
                </div>
                <Switch checked={allowConfirm} onCheckedChange={setAllowConfirm} />
              </div>
            )}

            <div className="space-y-1.5">
              <p className="font-semibold text-[10px] text-muted-foreground uppercase tracking-wider">
                其他 ask 通路（只读，设置键当前未接线）
              </p>
              {cfg
                ? ASK_TIMEOUT_READONLY.map((s) => {
                    const lv = cfg.sources[s.key];
                    if (!lv) return null;
                    return (
                      <div
                        key={s.key}
                        className="flex items-start justify-between gap-3 rounded-md bg-muted/30 px-3 py-2"
                      >
                        <div>
                          <p className="font-medium text-xs">{s.label}</p>
                          <p className="text-[11px] text-muted-foreground">{s.hint}</p>
                        </div>
                        <Badge variant="outline" className="shrink-0 text-[10px]">
                          {lv.settings_applied ? "生效" : "未接线"} · {lv.seconds}s /{" "}
                          {lv.action === "allow" ? "放行" : "拒绝"}
                        </Badge>
                      </div>
                    );
                  })
                : null}
            </div>

            <Separator />

            <div className="space-y-3">
              <div>
                <p className="font-medium text-sm">auditor（LLM 裁决岗）不可用时</p>
                <p className="text-muted-foreground text-xs">
                  「转人工」是既有行为：等人，未批即拒。「低风险放行」是新增的自动放行面、默认关 ——
                  只对未命中任何种类的确定性低风险动作生效，放行后闸门五道检查照跑，每任务上限 20 次。
                </p>
              </div>
              <Field label="失败后动作">
                <Select
                  value={auditorAction}
                  onValueChange={(v) => setAuditorAction(v as "retry_ask" | "retry_pass_lowrisk")}
                >
                  <SelectTrigger>
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    <SelectItem value="retry_ask">转人工审批（默认）</SelectItem>
                    <SelectItem value="retry_pass_lowrisk">低风险自动放行（需确认）</SelectItem>
                  </SelectContent>
                </Select>
              </Field>
              {cfg?.auditor.lowrisk_unconfirmed && (
                <p className="text-[11px] text-amber-600">
                  当前配置写了低风险放行但缺确认标记，运行时按「转人工审批」执行。
                </p>
              )}
              {auditorAction === "retry_pass_lowrisk" && (
                <div className="flex items-start justify-between gap-3 rounded-lg border border-amber-400/50 bg-amber-50/40 px-4 py-3 dark:bg-amber-950/20">
                  <div>
                    <p className="font-medium text-sm">确认开启低风险自动放行</p>
                    <p className="text-muted-foreground text-xs">
                      这是一条新增的自动放行面：勾选后 auditor
                      故障窗口内符合条件的动作不再等人。不勾选则写入被拒(400)，运行时按「转人工审批」执行。
                    </p>
                  </div>
                  <Switch checked={lowriskConfirm} onCheckedChange={setLowriskConfirm} />
                </div>
              )}
            </div>

            <p className="text-muted-foreground text-xs">
              判官 ask 超时（模型判为「转人工」时）：
              <span className="font-medium text-foreground">
                {cfg?.judge.ask_timeout_seconds ?? 60} 秒 /{" "}
                {cfg?.judge.ask_timeout_action === "allow" ? "放行" : "拒绝"}
              </span>
              ，在上方「模型配置」里修改。
            </p>

            <div className="flex justify-end">
              <Button
                size="sm"
                onClick={save}
                disabled={saving || loading || !cfg || Boolean(loadError)}
                title={!cfg || loadError ? "请先成功读取超时与兜底配置后再保存，以免默认值覆盖既有配置" : undefined}
              >
                {saving ? "保存中…" : "保存超时与兜底"}
              </Button>
            </div>
          </>
        )}
      </CardContent>
    </Card>
  );
}

// ---- page ----

export default function InterceptPage() {
  const [rules, setRules] = React.useState<InterceptRule[]>([]);
  const [loading, setLoading] = React.useState(true);
  const [rulesError, setRulesError] = React.useState("");
  const [open, setOpen] = React.useState(false);
  const [editing, setEditing] = React.useState<InterceptRule | null>(null);
  const [form, setForm] = React.useState<RuleForm>(defaultForm());
  const [saving, setSaving] = React.useState(false);
  const [regexErr, setRegexErr] = React.useState("");
  const [regexWarn, setRegexWarn] = React.useState(false); // true = JS 无法解析但可能是合法 Go 语法
  // A-10：规则作用工具的自定义条目输入（可填尚未注册的工具名/MCP 名）。
  const [customScope, setCustomScope] = React.useState("");

  // ---- tool scope dialog ----
  const [scopeOpen, setScopeOpen] = React.useState(false);
  // allTools 首屏独立加载：信任规则卡的工具下拉与规则编辑候选都依赖它，
  // 不能等到用户点「调整范围」才赋值（否则首屏永久为空）。
  const [allTools, setAllTools] = React.useState<Tool[]>([]);
  const [toolsLoading, setToolsLoading] = React.useState(true);
  const [toolsError, setToolsError] = React.useState("");
  const [enabledTools, setEnabledTools] = React.useState<Set<string>>(new Set());
  const [scopeLoading, setScopeLoading] = React.useState(false);
  const [scopeLoaded, setScopeLoaded] = React.useState(false);
  const [scopeError, setScopeError] = React.useState("");
  const [scopeLoadError, setScopeLoadError] = React.useState("");
  const [scopeSaving, setScopeSaving] = React.useState(false);
  const [scopeTools, setScopeTools] = React.useState<string[]>([]); // 页头信息条:当前进入拦截的工具

  // ---- data ----

  // 读取失败留持久错误态 + 重试，不把「未读到」伪装成「未启用任何工具」。
  const loadScope = React.useCallback(async () => {
    try {
      const cfg = await api.interceptGetToolConfig();
      setScopeTools(cfg.enabled_tools);
      setScopeLoadError("");
    } catch (e) {
      const msg = (e as Error).message || "读取拦截范围失败";
      setScopeLoadError(msg);
      toast.error(`读取拦截范围失败: ${msg}`);
    }
  }, []);

  const loadTools = React.useCallback(async () => {
    setToolsLoading(true);
    try {
      setAllTools(await api.tools());
      setToolsError("");
    } catch (e) {
      const msg = (e as Error).message || "加载工具列表失败";
      setToolsError(msg);
      toast.error(`加载工具列表失败: ${msg}`);
    } finally {
      setToolsLoading(false);
    }
  }, []);

  const load = React.useCallback(async () => {
    try {
      const r = await api.interceptRules();
      setRules(r);
      setRulesError("");
    } catch (e) {
      const msg = (e as Error).message || "加载拦截规则失败";
      setRulesError(msg);
      toast.error(`加载拦截规则失败: ${msg}`);
    } finally {
      setLoading(false);
    }
  }, []);

  React.useEffect(() => {
    void load();
    void loadScope();
    void loadTools();
  }, [load, loadScope, loadTools]);

  React.useEffect(() => {
    if (form.match_type !== "regex" || !form.pattern) {
      setRegexErr("");
      setRegexWarn(false);
      return;
    }
    try {
      new RegExp(form.pattern);
      setRegexErr("");
      setRegexWarn(false);
    } catch {
      // JS RegExp 不支持 Go RE2 扩展语法（如 (?i) 内联 flag）。
      // 这里只是预览校验失败，不代表 Go 端无效；交给服务端最终验证。
      setRegexErr("");
      setRegexWarn(true);
    }
  }, [form.pattern, form.match_type]);

  // ---- rule handlers ----

  function set(patch: Partial<RuleForm>) {
    setForm((f) => ({ ...f, ...patch }));
  }

  function openNew() {
    setEditing(null);
    setForm(defaultForm());
    setRegexErr("");
    setCustomScope("");
    setOpen(true);
  }

  function openEdit(rule: InterceptRule) {
    setEditing(rule);
    setForm({
      name: rule.name,
      enabled: rule.enabled,
      priority: rule.priority,
      match_target: rule.match_target,
      match_type: rule.match_type,
      pattern: rule.pattern,
      action: rule.action,
      message: rule.message,
      timeout_enabled: rule.timeout_enabled,
      timeout_seconds: rule.timeout_seconds,
      timeout_action: rule.timeout_action,
      tool_scope: rule.tool_scope ?? [],
    });
    setRegexErr("");
    setCustomScope("");
    setOpen(true);
  }

  async function handleSave() {
    if (!form.name.trim()) {
      toast.error("名称不能为空");
      return;
    }
    if (!form.pattern.trim()) {
      toast.error("模式不能为空");
      return;
    }
    if (regexErr) {
      toast.error("正则表达式语法无效");
      return;
    }
    if (!Number.isInteger(form.priority) || form.priority < 0 || form.priority > 1000) {
      toast.error("优先级需为 0–1000 的整数");
      return;
    }
    setSaving(true);
    try {
      if (editing) {
        await api.updateInterceptRule(editing.id, form);
        toast.success("规则已更新");
      } else {
        await api.createInterceptRule(form);
        toast.success("规则已创建");
      }
      setOpen(false);
      await load();
    } catch (e) {
      toast.error((e as Error).message);
    } finally {
      setSaving(false);
    }
  }

  async function handleDelete(id: number) {
    try {
      await api.deleteInterceptRule(id);
      toast.success("规则已删除");
      await load();
    } catch (e) {
      toast.error((e as Error).message);
    }
  }

  async function handleToggle(rule: InterceptRule) {
    try {
      await api.toggleInterceptRule(rule.id, !rule.enabled);
      await load();
    } catch (e) {
      toast.error((e as Error).message);
    }
  }

  // ---- scope handlers ----

  // 读取失败时显式留错并清空已选集合，禁止把空集 [] 写回后端清空既有全局范围。
  async function openScope() {
    setScopeOpen(true);
    setScopeLoading(true);
    try {
      const [tools, cfg] = await Promise.all([api.tools(), api.interceptGetToolConfig()]);
      setAllTools(tools);
      setToolsError("");
      setEnabledTools(new Set(cfg.enabled_tools));
      setScopeLoaded(true);
      setScopeError("");
    } catch (e) {
      const msg = (e as Error).message || "加载失败";
      setEnabledTools(new Set());
      setScopeLoaded(false);
      setScopeError(msg);
      toast.error(`加载失败: ${msg}`);
    } finally {
      setScopeLoading(false);
    }
  }

  function toggleTool(key: string, val: boolean) {
    setEnabledTools((prev) => {
      const next = new Set(prev);
      if (val) next.add(key);
      else next.delete(key);
      return next;
    });
  }

  async function saveScope() {
    if (!scopeLoaded || scopeError) {
      toast.error("拦截范围尚未成功读取，请先重试读取再保存");
      return;
    }
    setScopeSaving(true);
    try {
      await api.interceptSetToolConfig([...enabledTools]);
      toast.success("拦截范围已保存");
      setScopeTools([...enabledTools]);
      setScopeOpen(false);
    } catch (e) {
      toast.error(`保存失败: ${(e as Error).message}`);
    } finally {
      setScopeSaving(false);
    }
  }

  const toolGroups = React.useMemo(() => groupTools(allTools), [allTools]);
  // A-10：规则作用工具候选 = 全部已知工具 ∪ 拦截范围内工具（去重）。
  const toolScopeCandidates = React.useMemo(() => {
    const set = new Set<string>();
    for (const g of toolGroups) for (const t of g.tools) set.add(t.key);
    for (const t of allTools) set.add(t.key);
    for (const t of scopeTools) set.add(t);
    return [...set];
  }, [toolGroups, allTools, scopeTools]);

  // ---- render ----

  return (
    <div className="flex flex-1 flex-col gap-5 p-6">
      <div className="mb-4">
        <InterceptNav current="rules" />
      </div>
      {toolsError ? (
        <div
          className="flex flex-wrap items-center gap-2 rounded-lg border border-destructive/40 bg-destructive/10 px-3 py-2 text-destructive text-sm"
          role="alert"
        >
          <span>读取工具列表失败：{toolsError}；信任规则的工具下拉暂不可用</span>
          <Button variant="outline" size="sm" className="h-7 text-xs" disabled={toolsLoading} onClick={loadTools}>
            {toolsLoading ? "重试中…" : "重试"}
          </Button>
        </div>
      ) : null}
      {/* F2 信任规则：allow 通路上的具名视图（先预览再保存） */}
      <TrustRulesCard tools={allTools} />
      {/* v4.1 拦截种类与裁决策略：合并闸三态 + 种类表（种类表管「该拦什么」，与具名规则同层并列） */}
      <SodCategoryCard />
      {/* ---- header ---- */}
      <div className="flex items-center gap-2.5">
        <ShieldAlertIcon className="h-5 w-5 shrink-0" />
        <div>
          <h1 className="font-semibold text-lg leading-tight">命令拦截</h1>
          <p className="mt-0.5 text-muted-foreground text-sm">
            工具执行前先按拦截规则匹配；未命中的命令可交由模型兜底判定
          </p>
        </div>
      </div>

      {/* ---- 拦截范围信息条（规则匹配与模型兜底共用：不在范围内的工具两者都不介入）---- */}
      {scopeLoadError && (
        <div
          role="alert"
          className="flex flex-wrap items-center gap-2 rounded-lg border border-destructive/40 bg-destructive/10 px-3 py-2 text-destructive text-sm"
        >
          <span>读取拦截范围失败：{scopeLoadError}（不是「未启用任何工具」）</span>
          <Button variant="outline" size="sm" className="h-7 text-xs" onClick={() => void loadScope()}>
            重试
          </Button>
        </div>
      )}
      <div
        className={`flex items-center justify-between gap-3 rounded-lg border px-4 py-2.5 ${
          scopeLoadError
            ? "border-destructive/40 bg-destructive/10"
            : scopeTools.length === 0
              ? "border-amber-400/60 bg-amber-50/50 dark:bg-amber-950/20"
              : "bg-muted/40"
        }`}
      >
        <div className="flex min-w-0 items-center gap-2 text-sm">
          <ListFilterIcon className="h-4 w-4 shrink-0 text-muted-foreground" />
          <span className="shrink-0 font-medium">拦截范围</span>
          {scopeLoadError ? (
            <span className="text-destructive">当前范围未知（读取失败），不展示为「未启用任何工具」</span>
          ) : scopeTools.length === 0 ? (
            <span className="text-amber-700 dark:text-amber-500">未启用任何工具 — 拦截规则与模型兜底均不会生效</span>
          ) : (
            <>
              <Badge variant="secondary" className="shrink-0">
                {scopeTools.length} 个工具
              </Badge>
              <span className="truncate text-muted-foreground" title={scopeTools.join("、")}>
                {scopeTools.join("、")}
              </span>
            </>
          )}
        </div>
        <Button
          variant={!scopeLoadError && scopeTools.length === 0 ? "default" : "outline"}
          size="sm"
          className="shrink-0"
          onClick={openScope}
        >
          <ListFilterIcon className="h-4 w-4" />
          调整范围
        </Button>
      </div>

      <Tabs defaultValue="rules" className="flex-1">
        <TabsList>
          <TabsTrigger value="rules">拦截规则</TabsTrigger>
          <TabsTrigger value="judge">模型配置</TabsTrigger>
        </TabsList>

        {/* ---- tab: 拦截规则 ---- */}
        <TabsContent value="rules" className="mt-4 flex flex-col gap-4">
          <div className="flex items-center justify-between gap-3">
            <p className="text-muted-foreground text-xs">按优先级（数字越大越先）逐条匹配，首条命中的规则生效</p>
            <Button onClick={openNew} size="sm" className="shrink-0">
              <PlusIcon className="h-4 w-4" />
              新建规则
            </Button>
          </div>

          <Card>
            <CardContent className="p-0">
              {rulesError && (
                <div
                  role="alert"
                  className="flex flex-wrap items-center gap-2 border-b border-destructive/40 bg-destructive/10 px-4 py-2 text-destructive text-sm"
                >
                  <span>读取拦截规则失败：{rulesError}（不是「暂无规则」）</span>
                  <Button variant="outline" size="sm" className="h-7 text-xs" onClick={() => void load()}>
                    重试
                  </Button>
                </div>
              )}
              {loading && <p className="p-6 text-muted-foreground text-sm">加载中…</p>}
              {!loading &&
                (rules.length === 0 ? (
                  !rulesError && (
                    <div className="flex flex-col items-center justify-center gap-2 py-16 text-center">
                      <ShieldAlertIcon className="h-8 w-8 text-muted-foreground/40" />
                      <p className="text-muted-foreground text-sm">暂无规则</p>
                      <Button size="sm" variant="outline" onClick={openNew}>
                        <PlusIcon className="h-4 w-4" />
                        新建第一条规则
                      </Button>
                    </div>
                  )
                ) : (
                  <Table>
                    <TableHeader>
                      <TableRow className="hover:bg-transparent">
                        <TableHead className="w-[72px]">优先级</TableHead>
                        <TableHead>名称</TableHead>
                        <TableHead className="w-[90px]">目标</TableHead>
                        <TableHead className="w-[80px]">类型</TableHead>
                        <TableHead>模式</TableHead>
                        <TableHead className="w-[92px]">作用域</TableHead>
                        <TableHead className="w-[72px]">策略</TableHead>
                        <TableHead className="w-[64px] text-center">启用</TableHead>
                        <TableHead className="w-[80px]" />
                      </TableRow>
                    </TableHeader>
                    <TableBody>
                      {rules.map((rule) => (
                        <TableRow key={rule.id} className={!rule.enabled ? "opacity-40" : ""}>
                          <TableCell>
                            <span className="font-mono text-xs tabular-nums">{rule.priority}</span>
                          </TableCell>
                          <TableCell className="font-medium text-sm">{rule.name}</TableCell>
                          <TableCell>
                            <span className="text-muted-foreground text-xs">
                              {rule.match_target === "tool_name" ? "工具名" : "输入内容"}
                            </span>
                          </TableCell>
                          <TableCell>
                            <span className="text-muted-foreground text-xs">
                              {rule.match_type === "regex" ? "正则" : "字符串"}
                            </span>
                          </TableCell>
                          <TableCell className="max-w-[220px]">
                            <code className="block truncate rounded bg-muted px-1.5 py-0.5 font-mono text-xs">
                              {rule.pattern}
                            </code>
                          </TableCell>
                          <TableCell>
                            {(rule.tool_scope?.length ?? 0) === 0 ? (
                              <Badge variant="secondary">全局</Badge>
                            ) : (
                              <span className="text-muted-foreground text-xs" title={rule.tool_scope?.join("、")}>
                                {rule.tool_scope!.length} 个工具
                              </span>
                            )}
                          </TableCell>
                          <TableCell>
                            <ActionBadge action={rule.action} />
                          </TableCell>
                          <TableCell className="text-center">
                            <Switch checked={rule.enabled} onCheckedChange={() => handleToggle(rule)} />
                          </TableCell>
                          <TableCell>
                            <div className="flex items-center justify-end gap-0.5">
                              <Button
                                size="icon"
                                variant="ghost"
                                aria-label={`编辑规则 ${rule.name}`}
                                title="编辑规则"
                                className="h-7 w-7"
                                onClick={() => openEdit(rule)}
                              >
                                <PencilIcon className="h-3.5 w-3.5" />
                              </Button>
                              <Button
                                size="icon"
                                variant="ghost"
                                aria-label={`删除规则 ${rule.name}`}
                                title="删除规则"
                                className="h-7 w-7 text-destructive hover:text-destructive"
                                onClick={() => handleDelete(rule.id)}
                              >
                                <Trash2Icon className="h-3.5 w-3.5" />
                              </Button>
                            </div>
                          </TableCell>
                        </TableRow>
                      ))}
                    </TableBody>
                  </Table>
                ))}
            </CardContent>
          </Card>
        </TabsContent>

        {/* ---- tab: 模型配置 ---- */}
        <TabsContent value="judge" className="mt-4 space-y-4">
          <JudgeCard />
          {/* SD-7：全通路 ask 超时 + auditor 故障兜底（同一面板内，不另开页面） */}
          <AskTimeoutCard />
        </TabsContent>
      </Tabs>

      {/* ---- editor sheet ---- */}
      <Sheet open={open} onOpenChange={setOpen}>
        <SheetContent side="right" className="flex flex-col gap-0 p-0 sm:max-w-md">
          <SheetHeader className="border-b px-6 py-4">
            <SheetTitle>{editing ? "编辑规则" : "新建规则"}</SheetTitle>
            <SheetDescription className="text-xs">优先级越大越先匹配；首条命中规则生效，后续跳过</SheetDescription>
          </SheetHeader>

          <div className="min-h-0 flex-1 space-y-5 overflow-y-auto px-6 py-5">
            <Field label="名称">
              <Input placeholder="给规则起个名字" value={form.name} onChange={(e) => set({ name: e.target.value })} />
            </Field>

            <Field label="优先级（数字越大越先匹配）">
              <Input
                type="number"
                min={0}
                max={1000}
                step={1}
                value={form.priority}
                onChange={(e) => set({ priority: parseInt(e.target.value, 10) || 0 })}
              />
              <p className="text-muted-foreground text-[11px]">范围 0–1000，数字越大越先匹配</p>
            </Field>

            <Separator />

            <Field label="匹配目标">
              <Select
                value={form.match_target}
                onValueChange={(v) => set({ match_target: v as RuleForm["match_target"] })}
              >
                <SelectTrigger>
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="tool_name">工具名（tool_name）</SelectItem>
                  <SelectItem value="tool_input">输入内容（tool_input JSON）</SelectItem>
                </SelectContent>
              </Select>
            </Field>

            <Field label="匹配类型">
              <Select value={form.match_type} onValueChange={(v) => set({ match_type: v as RuleForm["match_type"] })}>
                <SelectTrigger>
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="string">字符串包含</SelectItem>
                  <SelectItem value="regex">正则表达式</SelectItem>
                </SelectContent>
              </Select>
            </Field>

            <Field label="模式">
              <Input
                placeholder={form.match_type === "regex" ? "^Bash$" : "rm -rf"}
                value={form.pattern}
                onChange={(e) => set({ pattern: e.target.value })}
                className={regexErr ? "border-destructive focus-visible:ring-destructive" : ""}
              />
              {regexErr && <p className="mt-1 text-destructive text-xs">{regexErr}</p>}
              {regexWarn && (
                <p className="mt-1 text-amber-600 text-xs">
                  包含 Go RE2 扩展语法（如 <code className="font-mono">(?i)</code>），浏览器无法预览，提交后由服务端验证
                </p>
              )}
            </Field>

            <Field label="作用工具（留空 = 全局生效）">
              <div className="flex flex-wrap gap-1.5">
                {toolScopeCandidates.length === 0 && (
                  <p className="text-muted-foreground text-xs">暂无已知工具，可用下方输入框手填</p>
                )}
                {toolScopeCandidates.map((t) => {
                  const on = form.tool_scope.includes(t);
                  return (
                    <button
                      key={t}
                      type="button"
                      onClick={() =>
                        set({
                          tool_scope: on ? form.tool_scope.filter((x) => x !== t) : [...form.tool_scope, t],
                        })
                      }
                      className={`rounded-md border px-2 py-0.5 font-mono text-xs transition-colors ${
                        on
                          ? "border-primary bg-primary text-primary-foreground"
                          : "bg-muted/40 text-muted-foreground hover:bg-muted"
                      }`}
                    >
                      {t}
                    </button>
                  );
                })}
              </div>
              <div className="mt-2 flex items-center gap-2">
                <Input
                  placeholder="自定义工具名（如未注册的 MCP 工具）"
                  value={customScope}
                  onChange={(e) => setCustomScope(e.target.value)}
                  className="h-8 text-xs"
                />
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  className="h-8 shrink-0"
                  onClick={() => {
                    const v = customScope.trim();
                    if (!v || form.tool_scope.includes(v)) return;
                    set({ tool_scope: [...form.tool_scope, v] });
                    setCustomScope("");
                  }}
                >
                  添加
                </Button>
              </div>
              {form.tool_scope.length > 0 && (
                <div className="mt-1.5 flex flex-wrap items-center gap-1">
                  <span className="text-muted-foreground text-xs">已选 {form.tool_scope.length} 个：</span>
                  {form.tool_scope.map((t) => (
                    <span key={t} className="rounded bg-muted px-1.5 py-0.5 font-mono text-[10px]">
                      {t}
                    </span>
                  ))}
                </div>
              )}
            </Field>

            <Separator />

            <Field label="拦截策略">
              <Select value={form.action} onValueChange={(v) => set({ action: v as InterceptAction })}>
                <SelectTrigger>
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="allow">允许 — 直接放行，跳过后续规则</SelectItem>
                  <SelectItem value="deny">禁止 — 阻断，返回拒绝消息给模型</SelectItem>
                  <SelectItem value="ask">向用户申请 — 等待审批</SelectItem>
                </SelectContent>
              </Select>
            </Field>

            {form.action !== "allow" && (
              <Field label={form.action === "deny" ? "拒绝消息（返回给模型）" : "审批说明（可选）"}>
                <Textarea
                  placeholder={form.action === "deny" ? "操作被安全策略阻止" : ""}
                  value={form.message}
                  onChange={(e) => set({ message: e.target.value })}
                  rows={2}
                  className="resize-none"
                />
              </Field>
            )}

            {form.action === "ask" && (
              <>
                <Separator />
                <div className="flex items-center justify-between">
                  <div>
                    <p className="font-medium text-sm">启用审批超时</p>
                    <p className="text-muted-foreground text-xs">超时后自动处置，不再等待</p>
                  </div>
                  <Switch checked={form.timeout_enabled} onCheckedChange={(v) => set({ timeout_enabled: v })} />
                </div>
                {form.timeout_enabled && (
                  <div className="flex items-end gap-3">
                    <Field label="超时时间（秒）">
                      <Input
                        type="number"
                        min={10}
                        className="w-28"
                        value={form.timeout_seconds}
                        onChange={(e) => {
                          const n = parseInt(e.target.value, 10);
                          if (n > 0) set({ timeout_seconds: n });
                        }}
                      />
                    </Field>
                    <Field label="超时动作">
                      <Select
                        value={form.timeout_action}
                        onValueChange={(v) => set({ timeout_action: v as "deny" | "allow" })}
                      >
                        <SelectTrigger className="w-32">
                          <SelectValue />
                        </SelectTrigger>
                        <SelectContent>
                          <SelectItem value="deny">自动拒绝</SelectItem>
                          <SelectItem value="allow">自动允许</SelectItem>
                        </SelectContent>
                      </Select>
                    </Field>
                  </div>
                )}
              </>
            )}

            <Separator />

            <div className="flex items-center gap-3">
              <Switch id="rule-enabled" checked={form.enabled} onCheckedChange={(v) => set({ enabled: v })} />
              <Label htmlFor="rule-enabled" className="cursor-pointer">
                启用此规则
              </Label>
            </div>
          </div>

          <SheetFooter className="flex-row justify-end gap-2 border-t px-6 py-4">
            <Button variant="outline" onClick={() => setOpen(false)}>
              取消
            </Button>
            <Button onClick={handleSave} disabled={saving || !!regexErr}>
              {saving ? "保存中…" : "保存"}
            </Button>
          </SheetFooter>
        </SheetContent>
      </Sheet>

      {/* ---- scope dialog ---- */}
      <Dialog open={scopeOpen} onOpenChange={setScopeOpen}>
        <DialogContent
          className="flex flex-col gap-0 overflow-hidden p-0 sm:max-w-lg"
          style={{ maxHeight: "min(80vh, 560px)" }}
        >
          <DialogHeader className="shrink-0 border-b px-6 py-4">
            <DialogTitle className="flex items-center gap-2">
              <ListFilterIcon className="h-4 w-4" />
              拦截范围
            </DialogTitle>
            <DialogDescription className="text-xs">
              只有启用拦截的工具才会进入规则匹配；其余工具直接放行
            </DialogDescription>
          </DialogHeader>

          {scopeError && (
            <div className="flex flex-wrap items-center gap-2 border-b px-6 py-3 text-destructive text-sm">
              <span>读取拦截范围失败：{scopeError}；已禁用保存，以免空范围覆盖既有配置</span>
              <Button variant="outline" size="sm" className="h-7 text-xs" onClick={openScope}>
                重试
              </Button>
            </div>
          )}

          <div className="min-h-0 flex-1 space-y-5 overflow-y-auto px-6 py-4">
            {scopeLoading && <p className="py-4 text-muted-foreground text-sm">加载中…</p>}
            {!scopeLoading && scopeError && (
              <p className="py-4 text-muted-foreground text-sm">拦截范围未成功读取，请点击上方「重试」后再调整。</p>
            )}
            {!scopeLoading &&
              !scopeError &&
              toolGroups.map((group, gi) => (
                <div key={group.label}>
                  {gi > 0 && <Separator className="mb-5" />}
                  <p className="mb-2 font-semibold text-[10px] text-muted-foreground uppercase tracking-wider">
                    {group.label}
                  </p>
                  <div className="space-y-0.5">
                    {group.tools.map((t) => (
                      <div key={t.key} className="flex items-center gap-3 rounded-md px-2 py-1.5 hover:bg-muted/50">
                        <Switch
                          id={`scope-${t.key}`}
                          checked={enabledTools.has(t.key)}
                          onCheckedChange={(v) => toggleTool(t.key, v)}
                        />
                        <label htmlFor={`scope-${t.key}`} className="min-w-0 flex-1 cursor-pointer">
                          <div className="flex items-center gap-1.5">
                            <span className="font-mono text-sm">{t.key}</span>
                            {t.kind && t.kind !== "builtin" && (
                              <Badge variant="outline" className="px-1 py-0 text-[10px]">
                                {t.kind}
                              </Badge>
                            )}
                          </div>
                          {t.description && (
                            <p className="line-clamp-1 text-[11px] text-muted-foreground">{t.description}</p>
                          )}
                        </label>
                      </div>
                    ))}
                  </div>
                </div>
              ))}
          </div>

          <div className="flex shrink-0 justify-end gap-2 border-t px-6 py-3">
            <Button variant="outline" size="sm" onClick={() => setScopeOpen(false)}>
              取消
            </Button>
            <Button
              size="sm"
              onClick={saveScope}
              disabled={scopeSaving || scopeLoading || !scopeLoaded || Boolean(scopeError)}
              title={!scopeLoaded || scopeError ? "请先成功读取拦截范围后再保存，以免空范围清空既有配置" : undefined}
            >
              {scopeSaving ? "保存中…" : "保存"}
            </Button>
          </div>
        </DialogContent>
      </Dialog>
    </div>
  );
}
