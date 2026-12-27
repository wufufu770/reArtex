"use client";

// K-06（0.15.232）LLM 配置向导（3 步）：选厂商 → 填模型与凭据 → /check 连通分诊
// 通过才允许保存。预设来自 llmregistry（32 家，全部带官方文档出处）；模型元数据
// 推不出就显示「未知」，不编造数字。保存带 require_cipher:true——未配置主密钥时
// 后端 409 拒绝明文落库（页面把后端原话展示出来）。入口在「系统 → LLM」页右上角。

import * as React from "react";

import Link from "next/link";
import { useRouter } from "next/navigation";

import {
  ArrowLeftIcon,
  CheckCircle2Icon,
  ExternalLinkIcon,
  Loader2Icon,
  PlugZapIcon,
  SaveIcon,
  ShieldCheckIcon,
} from "lucide-react";
import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent } from "@/components/ui/card";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { api } from "@/lib/api";
import type { LLMCheckResult, LLMModelMeta, LLMVendorPreset } from "@/lib/types";

const FORMATS = [
  { value: "openai", label: "OpenAI 兼容（chat/completions）" },
  { value: "openai-responses", label: "OpenAI Responses" },
  { value: "anthropic", label: "Anthropic（messages）" },
];

// 分诊结论的展示文案与徽章色（ok 绿；dns/model/quota 琥珀——多为可修复的配置问题；
// auth/error 红——key 无效或分类不出，不谎报）。
const STATUS_META: Record<string, { label: string; cls: string }> = {
  ok: { label: "连通（ok）", cls: "border-emerald-500/50 text-emerald-600 dark:text-emerald-400" },
  dns: { label: "域名解析失败（dns）", cls: "border-amber-500/50 text-amber-600 dark:text-amber-400" },
  auth: { label: "认证失败（auth）", cls: "border-red-500/50 text-red-600 dark:text-red-400" },
  model: { label: "模型不存在（model）", cls: "border-amber-500/50 text-amber-600 dark:text-amber-400" },
  quota: { label: "配额/限流（quota）", cls: "border-amber-500/50 text-amber-600 dark:text-amber-400" },
  error: { label: "其它失败（error）", cls: "border-red-500/50 text-red-600 dark:text-red-400" },
};

const WINDOW_SOURCE_LABELS: Record<string, string> = {
  model_name: "模型名标注",
  model_doc: "官方逐模型文档",
  vendor: "厂商统一口径",
};

const REASONING_SOURCE_LABELS: Record<string, string> = {
  model_name: "模型名标识",
  vendor_doc: "厂商文档",
  thinking_registry: "平台思考档位注册表",
};

// 推理支持的展示文案（含来路注记）；unknown 就说未知，不下结论。
function reasoningLabel(meta: LLMModelMeta | null | undefined): string {
  if (!meta || meta.reasoning_unknown) return "未知";
  if (!meta.supports_reasoning) return "不支持";
  const src = meta.reasoning_source
    ? `（${REASONING_SOURCE_LABELS[meta.reasoning_source] ?? meta.reasoning_source}）`
    : "";
  return `支持${src}`;
}

// 连通检查按钮文案。
function checkButtonText(checking: boolean, hasResult: boolean): string {
  if (checking) return "检查中…";
  return hasResult ? "重新检查" : "运行连通检查";
}

export default function LLMWizardPage() {
  const router = useRouter();
  const [presets, setPresets] = React.useState<LLMVendorPreset[]>([]);
  const [loading, setLoading] = React.useState(true);
  const [step, setStep] = React.useState(1);

  const [preset, setPreset] = React.useState<LLMVendorPreset | null>(null); // null = 自定义网关
  const [vendor, setVendor] = React.useState("");
  const [name, setName] = React.useState("");
  const [model, setModel] = React.useState("");
  const [baseUrl, setBaseUrl] = React.useState("");
  const [format, setFormat] = React.useState("openai");
  const [apiKey, setApiKey] = React.useState("");
  const [proxy, setProxy] = React.useState("");
  const [meta, setMeta] = React.useState<LLMModelMeta | null>(null);

  const [checking, setChecking] = React.useState(false);
  const [checkRes, setCheckRes] = React.useState<LLMCheckResult | null>(null);
  const [saving, setSaving] = React.useState(false);
  // 连通结果只对应发起检查时的连接参数：参数变化或切换步骤立即作废在途检查与结果。
  const checkSeqRef = React.useRef(0);
  const connectionKey = JSON.stringify([
    vendor,
    model.trim(),
    baseUrl.trim(),
    preset ? "" : format,
    apiKey.trim(),
    proxy.trim(),
  ]);
  const checkedKeyRef = React.useRef<string | null>(null);

  React.useEffect(() => {
    api
      .llmPresets()
      .then((r) => setPresets(r.presets ?? []))
      .catch((e) => toast.error(`加载厂商预设失败：${(e as Error).message}`))
      .finally(() => setLoading(false));
  }, []);

  // 模型元数据（本地推断，无外呼）：模型名/厂商变化即查；窗口 0 = 未知。
  React.useEffect(() => {
    const m = model.trim();
    if (!m) {
      setMeta(null);
      return;
    }
    let stale = false;
    api
      .llmModelMeta(vendor, m)
      .then((r) => {
        if (!stale) setMeta(r);
      })
      .catch(() => {
        if (!stale) setMeta(null);
      });
    return () => {
      stale = true;
    };
  }, [vendor, model]);

  // 作废连通结论与在途检查，避免过期「连通」放行失效配置。
  function invalidateCheck() {
    checkSeqRef.current += 1;
    checkedKeyRef.current = null;
    setCheckRes(null);
    setChecking(false);
  }

  function goStep(next: number) {
    invalidateCheck();
    setStep(next);
  }

  function pickVendor(p: LLMVendorPreset | null) {
    invalidateCheck();
    setPreset(p);
    setVendor(p?.vendor ?? "");
    setModel(p?.default_model ?? "");
    setBaseUrl(p?.base_url ?? "");
    setFormat(p?.format ?? "openai");
    setName(p ? `${p.vendor_zh} ${p.default_model}` : "");
    setApiKey("");
    setProxy("");
    setMeta(null);
    setStep(2);
  }

  // 第 2 步可前进：模型、key、base_url 都非空（预设厂商的 format 随预设；自定义走选择器）。
  const step2Ready = model.trim() !== "" && apiKey.trim() !== "" && baseUrl.trim() !== "";

  async function runCheck() {
    if (checking) return;
    const seq = ++checkSeqRef.current;
    const key = connectionKey;
    setChecking(true);
    setCheckRes(null);
    try {
      const r = await api.llmCheck({
        vendor: vendor || undefined,
        model: model.trim(),
        base_url: baseUrl.trim(),
        format: preset ? undefined : format,
        api_key: apiKey.trim(),
        proxy: proxy.trim() || undefined,
      });
      if (seq !== checkSeqRef.current) return;
      checkedKeyRef.current = key;
      setCheckRes(r);
      if (r.status === "ok") toast.success(`连通 · ${r.latency_ms}ms`);
      else toast.error(`未连通（${STATUS_META[r.status]?.label ?? r.status}）`);
    } catch (e) {
      if (seq !== checkSeqRef.current) return;
      toast.error(`检查出错：${(e as Error).message}`);
    } finally {
      if (seq === checkSeqRef.current) setChecking(false);
    }
  }

  async function save() {
    if (saving || checkRes?.status !== "ok" || checkedKeyRef.current !== connectionKey) return;
    setSaving(true);
    try {
      await api.saveLLMProfile({
        name: name.trim() || `${preset?.vendor_zh ?? "自定义"} ${model.trim()}`,
        format,
        model: model.trim(),
        models: [model.trim()],
        base_url: baseUrl.trim(),
        api_key: apiKey.trim(),
        proxy: proxy.trim() || undefined,
        require_cipher: true,
        pool_exclude: true, // 新建默认不参与轮询（与后端缺省一致）
        streaming: true,
      });
      toast.success("已保存（key 密文落库）。到「系统 → LLM」卡片上「设为激活」即可启用。");
      router.push("/system/llm");
    } catch (e) {
      // 未配主密钥时后端 409，原话会解释怎么配——直接展示，不吞。
      toast.error(`保存失败：${(e as Error).message}`);
    } finally {
      setSaving(false);
    }
  }

  const status = checkRes ? (STATUS_META[checkRes.status] ?? { label: checkRes.status, cls: "" }) : null;

  return (
    <div className="space-y-6 p-4 md:p-6">
      <div className="flex items-center justify-between">
        <div>
          <h1 className="font-semibold text-xl">LLM 配置向导</h1>
          <p className="text-muted-foreground text-sm">选厂商 → 填模型与凭据 → 连通检查通过才可保存（key 密文落库）</p>
        </div>
        <Button size="sm" variant="outline" asChild>
          <Link href="/system/llm">
            <ArrowLeftIcon /> 返回模型配置
          </Link>
        </Button>
      </div>

      {/* 步骤指示 */}
      <div className="flex items-center gap-2 text-sm">
        {["选厂商", "模型与凭据", "连通检查与保存"].map((s, i) => (
          <React.Fragment key={s}>
            {i > 0 && <span className="text-muted-foreground">→</span>}
            <Badge variant={step === i + 1 ? "default" : "outline"}>
              {i + 1}. {s}
            </Badge>
          </React.Fragment>
        ))}
      </div>

      {step === 1 && (
        <Card>
          <CardContent className="space-y-3 pt-6">
            <p className="text-muted-foreground text-sm">
              选择厂商后，base_url、认证头形态与模型列表自动填入（数据带官方文档出处，可点开核对）。都不合适就用「自定义网关」。
            </p>
            {loading ? (
              <div className="flex items-center gap-2 py-8 text-muted-foreground text-sm">
                <Loader2Icon className="size-4 animate-spin" /> 加载厂商预设…
              </div>
            ) : (
              <div className="grid grid-cols-2 gap-2 md:grid-cols-4">
                <button
                  type="button"
                  aria-label="自定义网关"
                  onClick={() => pickVendor(null)}
                  className="rounded-lg border border-dashed p-3 text-left text-sm hover:bg-accent"
                >
                  <div className="font-medium">自定义网关</div>
                  <div className="text-muted-foreground text-xs">不在此列表的厂商 / 自托管服务</div>
                </button>
                {presets.map((p) => (
                  <button
                    key={p.vendor}
                    type="button"
                    aria-label={`选择厂商 ${p.vendor_zh}`}
                    onClick={() => pickVendor(p)}
                    className="rounded-lg border p-3 text-left text-sm hover:bg-accent"
                  >
                    <div className="font-medium">{p.vendor_zh}</div>
                    <div className="text-muted-foreground text-xs">
                      {p.models.length} 个预设模型 ·{" "}
                      {p.context_window > 0 ? `${Math.round(p.context_window / 1000)}K 窗口` : "窗口未知"}
                    </div>
                  </button>
                ))}
              </div>
            )}
          </CardContent>
        </Card>
      )}

      {step === 2 && (
        <Card>
          <CardContent className="space-y-4 pt-6">
            <div className="flex items-center gap-2 text-sm">
              <Badge variant="outline">{preset ? preset.vendor_zh : "自定义网关"}</Badge>
              {preset && (
                <a
                  className="inline-flex items-center gap-1 text-muted-foreground text-xs underline-offset-2 hover:underline"
                  href={preset.source}
                  target="_blank"
                  rel="noreferrer"
                >
                  <ExternalLinkIcon className="size-3" /> 预设出处（官方文档）
                </a>
              )}
            </div>

            <div className="grid gap-4 md:grid-cols-2">
              <div className="space-y-1.5">
                <Label htmlFor="wiz-model">模型</Label>
                {preset ? (
                  <Select
                    value={model}
                    onValueChange={(v) => {
                      invalidateCheck();
                      setModel(v);
                    }}
                  >
                    <SelectTrigger id="wiz-model" aria-label="模型">
                      <SelectValue placeholder="选择模型" />
                    </SelectTrigger>
                    <SelectContent>
                      {preset.models.map((m) => (
                        <SelectItem key={m} value={m}>
                          {m}
                          {m === preset.default_model ? "（默认）" : ""}
                        </SelectItem>
                      ))}
                    </SelectContent>
                  </Select>
                ) : (
                  <Input
                    id="wiz-model"
                    aria-label="模型"
                    value={model}
                    onChange={(e) => {
                      invalidateCheck();
                      setModel(e.target.value);
                    }}
                    placeholder="服务端模型名，如 glm-5.3-flash"
                  />
                )}
                {preset && <p className="text-muted-foreground text-xs">认证头形态：{preset.auth_header}</p>}
              </div>
              <div className="space-y-1.5">
                <Label htmlFor="wiz-base">Base URL</Label>
                <Input
                  id="wiz-base"
                  aria-label="Base URL"
                  value={baseUrl}
                  onChange={(e) => {
                    invalidateCheck();
                    setBaseUrl(e.target.value);
                  }}
                  placeholder="https://…"
                />
              </div>
              {!preset && (
                <div className="space-y-1.5">
                  <Label>请求形态（format）</Label>
                  <Select
                    value={format}
                    onValueChange={(v) => {
                      invalidateCheck();
                      setFormat(v);
                    }}
                  >
                    <SelectTrigger aria-label="请求形态">
                      <SelectValue />
                    </SelectTrigger>
                    <SelectContent>
                      {FORMATS.map((f) => (
                        <SelectItem key={f.value} value={f.value}>
                          {f.label}
                        </SelectItem>
                      ))}
                    </SelectContent>
                  </Select>
                </div>
              )}
              <div className="space-y-1.5">
                <Label htmlFor="wiz-key">API Key</Label>
                <Input
                  id="wiz-key"
                  aria-label="API Key"
                  type="password"
                  value={apiKey}
                  onChange={(e) => {
                    invalidateCheck();
                    setApiKey(e.target.value);
                  }}
                  placeholder="只保存在本平台；连通检查只用本次填的 key"
                  autoComplete="off"
                />
              </div>
              <div className="space-y-1.5">
                <Label htmlFor="wiz-proxy">代理（可选）</Label>
                <Input
                  id="wiz-proxy"
                  aria-label="代理"
                  value={proxy}
                  onChange={(e) => {
                    invalidateCheck();
                    setProxy(e.target.value);
                  }}
                  placeholder="http://127.0.0.1:7890"
                />
              </div>
              <div className="space-y-1.5">
                <Label htmlFor="wiz-name">配置名称</Label>
                <Input id="wiz-name" aria-label="配置名称" value={name} onChange={(e) => setName(e.target.value)} />
              </div>
            </div>

            {/* 模型元数据：推不出就「未知」，不编造数字 */}
            <div className="flex flex-wrap items-center gap-x-6 gap-y-1 rounded-lg border px-3 py-2 text-sm">
              <span>
                上下文窗口：
                {meta?.context_window ? (
                  <span className="font-medium">
                    {meta.context_window.toLocaleString()} tokens
                    {meta.context_window_source
                      ? `（${WINDOW_SOURCE_LABELS[meta.context_window_source] ?? meta.context_window_source}）`
                      : ""}
                  </span>
                ) : (
                  <span className="text-muted-foreground">未知</span>
                )}
              </span>
              <span>
                推理：
                <span className={meta?.reasoning_unknown ? "text-muted-foreground" : "font-medium"}>
                  {reasoningLabel(meta)}
                </span>
              </span>
            </div>

            <div className="flex items-center gap-2">
              <Button variant="outline" onClick={() => goStep(1)}>
                <ArrowLeftIcon /> 上一步
              </Button>
              <Button disabled={!step2Ready} onClick={() => goStep(3)}>
                下一步
              </Button>
            </div>
          </CardContent>
        </Card>
      )}

      {step === 3 && (
        <Card>
          <CardContent className="space-y-4 pt-6">
            <div className="flex items-start gap-2.5 rounded-lg border px-3.5 py-3 text-sm">
              <ShieldCheckIcon className="mt-0.5 size-4 shrink-0 text-muted-foreground" />
              <p className="text-muted-foreground leading-relaxed">
                连通检查会对所选地址发一次真实最小请求；只使用本次填写 的 key（不回落到已存配置的
                key），结果里的错误详情已对凭据打码。
                {checkRes?.status === "ok" ? " 检查已通过，可以保存。" : " 检查通过后才能保存。"}
              </p>
            </div>

            <div className="flex items-center gap-2">
              <Button variant="outline" onClick={() => goStep(2)}>
                <ArrowLeftIcon /> 上一步
              </Button>
              <Button variant="outline" onClick={runCheck} disabled={checking}>
                {checking ? <Loader2Icon className="animate-spin" /> : <PlugZapIcon />}
                {checkButtonText(checking, !!checkRes)}
              </Button>
            </div>

            {checkRes && status && (
              <div className="space-y-2 rounded-lg border p-3">
                <div className="flex items-center gap-2">
                  {checkRes.status === "ok" && (
                    <CheckCircle2Icon className="size-4 text-emerald-600 dark:text-emerald-400" />
                  )}
                  <Badge variant="outline" className={status.cls}>
                    {status.label}
                  </Badge>
                  <span className="text-muted-foreground text-xs">{checkRes.latency_ms}ms</span>
                </div>
                <pre className="max-h-40 overflow-auto whitespace-pre-wrap rounded bg-muted p-2 font-mono text-xs">
                  {checkRes.detail}
                </pre>
                {checkRes.model_meta && checkRes.model_meta.context_window > 0 && (
                  <p className="text-muted-foreground text-xs">
                    窗口 {checkRes.model_meta.context_window.toLocaleString()} tokens · 推理
                    {reasoningLabel(checkRes.model_meta)}
                  </p>
                )}
              </div>
            )}

            <div className="flex items-center gap-2">
              <Button
                onClick={save}
                disabled={checkRes?.status !== "ok" || checkedKeyRef.current !== connectionKey || saving}
              >
                {saving ? <Loader2Icon className="animate-spin" /> : <SaveIcon />}
                {saving ? "保存中…" : "保存配置"}
              </Button>
              {!checkRes && <span className="text-muted-foreground text-sm">先运行连通检查。</span>}
              {checkRes && checkRes.status !== "ok" && (
                <span className="text-muted-foreground text-sm">
                  分诊未通过（{status?.label}）——按详情修正后重试；限流类可稍后再试。
                </span>
              )}
            </div>
          </CardContent>
        </Card>
      )}
    </div>
  );
}
