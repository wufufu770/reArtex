"use client";

import * as React from "react";

import { BellIcon, DatabaseIcon, ExternalLinkIcon, PlusIcon, RadioIcon, SendIcon, Trash2Icon } from "lucide-react";
import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Sheet, SheetContent, SheetDescription, SheetHeader, SheetTitle } from "@/components/ui/sheet";
import { Switch } from "@/components/ui/switch";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { Textarea } from "@/components/ui/textarea";
import { api } from "@/lib/api";
import type { NotificationChannel, NotificationFilter, NotificationMeta, Settings } from "@/lib/types";

import {
  CHANNEL_FIELDS,
  type ChannelForm,
  emptyForm,
  KIND_LABEL,
  parseIDs,
  parseKeywords,
  parseKV,
  SEVERITY_OPTIONS,
} from "./_components/channel-fields";
import { ConfigField, FilterSummary } from "./_components/channel-form";
import { DeliveryList } from "./_components/delivery-list";
import { formatBacklog, StatTile } from "./_components/stat-tile";
import { TeamMatrix } from "./_components/team-matrix";

// 本页只负责编排：加载数据、维护表单状态、调用接口。
// 字段定义与解析在 _components/channel-fields.ts，控件与过滤摘要在
// _components/channel-form.tsx，投递记录在 _components/delivery-list.tsx——
// 拆开是因为它们各自能被单独读懂，而挤在一个文件里时这个页面接近 1100 行。
// digestBadge 把渠道的推送模式徽章文案拼出来：汇总模式附渠道级配置摘要
// （L-02：digest_interval_minutes/digest_min_items），未配置的部分不显示。
function digestBadge(ch: NotificationChannel): string {
  if (ch.mode !== "digest") return "实时";
  let label = "汇总";
  const iv = ch.config.digest_interval_minutes;
  if (typeof iv === "number" && iv > 0) label += ` · ${iv} 分钟`;
  const mi = ch.config.digest_min_items;
  if (typeof mi === "number" && mi > 1) label += ` · ≥${mi} 条`;
  return label;
}

export default function NotifyPage() {
  const [meta, setMeta] = React.useState<NotificationMeta | null>(null);
  const [channels, setChannels] = React.useState<NotificationChannel[]>([]);
  const [channelsErr, setChannelsErr] = React.useState("");
  const [tab, setTab] = React.useState<"channels" | "teams" | "deliveries">("channels");

  const [open, setOpen] = React.useState(false);
  const [editing, setEditing] = React.useState<NotificationChannel | null>(null);
  const [form, setForm] = React.useState<ChannelForm>(emptyForm("dingtalk"));
  const [saving, setSaving] = React.useState(false);
  const [testing, setTesting] = React.useState(false);

  const [globalSaving, setGlobalSaving] = React.useState(false);
  const [baseURL, setBaseURL] = React.useState("");
  const [digestMin, setDigestMin] = React.useState("");
  // notifyMeta 读失败必须显式留错并禁用保存：baseURL 保持默认空值，一旦点
  // 「保存全局设置」就会把 notify_public_base_url 抹空，所有通知都丢「查看详情」按钮。
  const [metaError, setMetaError] = React.useState("");
  const [metaLoading, setMetaLoading] = React.useState(true);

  // 外部通道（0.15.19/20 批次 D）：飞书桥 + 企微广播的出向目标（settings KV）。
  // settings 读失败必须显式留错并禁用保存：静默失败会让飞书地址/Amber 配置保持
  // 表单默认空值，一旦点保存就会把后端既有配置抹掉（如 amber_base_url）。
  const [settings, setSettings] = React.useState<Settings | null>(null);
  const [settingsError, setSettingsError] = React.useState("");
  const [settingsLoading, setSettingsLoading] = React.useState(true);
  const [bridgeURL, setBridgeURL] = React.useState("");
  const [bridgeSecret, setBridgeSecret] = React.useState("");
  const [wecomHook, setWecomHook] = React.useState("");
  const [extSaving, setExtSaving] = React.useState(false);
  // 外置记忆库（0.15.40 批次 J）：Amber 开关 + 地址（令牌是环境变量面）。
  const [amberEnabled, setAmberEnabled] = React.useState(false);
  const [amberURL, setAmberURL] = React.useState("");
  const [amberSaving, setAmberSaving] = React.useState(false);

  // 序号守卫 + 服务端基线：并发请求只认最后一次；后台刷新保留其它卡片未提交的草稿（P2-8）。
  const notifySeqRef = React.useRef(0);
  const metaSeqRef = React.useRef(0);
  const settingsSeqRef = React.useRef(0);
  const metaSnapshotRef = React.useRef<NotificationMeta | null>(null);
  // settingsSnapshotRef 保存「最近一次成功读取」的服务端快照；读失败不清空，
  // 以免重试成功时误判为首次加载而全量覆盖其它卡片未保存的草稿。
  const settingsSnapshotRef = React.useRef<Settings | null>(null);
  const settingsEverLoadedRef = React.useRef(false);
  const globalDraftRef = React.useRef({ baseURL, digestMin });
  const extDraftRef = React.useRef({ bridgeURL, bridgeSecret, wecomHook });
  const amberDraftRef = React.useRef({ amberEnabled, amberURL });
  React.useEffect(() => {
    globalDraftRef.current = { baseURL, digestMin };
  }, [baseURL, digestMin]);
  React.useEffect(() => {
    extDraftRef.current = { bridgeURL, bridgeSecret, wecomHook };
  }, [bridgeURL, bridgeSecret, wecomHook]);
  React.useEffect(() => {
    amberDraftRef.current = { amberEnabled, amberURL };
  }, [amberEnabled, amberURL]);

  // 独立入口便于错误态「重试」；与 load() 共用，保存成功后也走这里刷新。
  const loadSettings = React.useCallback(() => {
    const seq = ++settingsSeqRef.current;
    setSettingsLoading(true);
    api
      .settings()
      .then((s) => {
        if (seq !== settingsSeqRef.current) return;
        const prev = settingsSnapshotRef.current;
        const first = !settingsEverLoadedRef.current;
        if (first) settingsEverLoadedRef.current = true;
        settingsSnapshotRef.current = s;
        setSettings(s);
        setSettingsError("");
        // 仅首次成功用服务端值全量重建表单；失败后的重试恢复与后台刷新一样按快照判脏保护草稿。
        const ext = extDraftRef.current;
        const amber = amberDraftRef.current;
        if (first || ext.bridgeURL === (prev?.feishu_bridge_url ?? "")) {
          setBridgeURL(s.feishu_bridge_url ?? "");
        }
        if (first) {
          // 掩码输入只写不读，仅首次成功时清空；重试恢复与其它卡片的保存不得抹掉用户输入。
          setBridgeSecret("");
          setWecomHook("");
        }
        if (first || amber.amberEnabled === Boolean(prev?.amber_enabled)) {
          setAmberEnabled(s.amber_enabled ?? false);
        }
        if (first || amber.amberURL === (prev?.amber_base_url ?? "")) {
          setAmberURL(s.amber_base_url ?? "");
        }
      })
      .catch((e) => {
        if (seq !== settingsSeqRef.current) return;
        const msg = (e as Error).message || "未知错误";
        setSettings(null);
        // 保留已确认的服务端快照作为重试恢复时的判脏基线。
        setSettingsError(msg);
        toast.error("读取系统设置失败：" + msg);
      })
      .finally(() => {
        if (seq === settingsSeqRef.current) setSettingsLoading(false);
      });
  }, []);

  // 独立入口便于推送配置错误态「重试」；与 load() 共用序号与快照判脏逻辑。
  const loadMeta = React.useCallback(() => {
    const seq = ++metaSeqRef.current;
    setMetaLoading(true);
    api
      .notifyMeta()
      .then((m) => {
        if (seq !== metaSeqRef.current) return;
        const prev = metaSnapshotRef.current;
        metaSnapshotRef.current = m;
        setMeta(m);
        setMetaError("");
        const first = prev === null;
        const d = globalDraftRef.current;
        if (first || d.baseURL === prev.public_base_url) setBaseURL(m.public_base_url);
        if (first || d.digestMin === prev.digest_interval_min) setDigestMin(m.digest_interval_min);
      })
      .catch((e) => {
        if (seq !== metaSeqRef.current) return;
        const msg = (e as Error).message || "未知错误";
        setMeta(null);
        setMetaError(msg);
        toast.error("读取推送配置失败：" + msg);
      })
      .finally(() => {
        if (seq === metaSeqRef.current) setMetaLoading(false);
      });
  }, []);

  // 独立入口便于渠道错误态「重试」；与 load() 共用序号，读失败保留上次快照。
  const loadChannels = React.useCallback(() => {
    const seq = ++notifySeqRef.current;
    // 渠道列表加载失败要报出来：静默失败会显示成「一个渠道都没有」，
    // 用户会以为配置丢了，比直接报错更让人慌。
    api
      .notifyChannels()
      .then((cs) => {
        if (seq !== notifySeqRef.current) return;
        setChannels(cs);
        setChannelsErr("");
      })
      .catch((e) => {
        if (seq !== notifySeqRef.current) return;
        const msg = (e as Error).message || "未知错误";
        setChannelsErr(msg);
        toast.error("读取渠道列表失败：" + msg);
      });
  }, []);

  const load = React.useCallback(() => {
    loadChannels();
    loadMeta();
    loadSettings();
  }, [loadChannels, loadMeta, loadSettings]);
  React.useEffect(() => {
    load();
    return () => {
      notifySeqRef.current += 1;
      metaSeqRef.current += 1;
      settingsSeqRef.current += 1;
    };
  }, [load]);

  // 外部通道保存：secret/webhook 掩码语义——输入留空=保持原值，填了=更新；
  // URL 清空=关闭该目标。
  async function saveExternalChannels() {
    if (!settings || settingsError) {
      toast.error("系统设置尚未成功读取，请先重试读取再保存");
      return;
    }
    setExtSaving(true);
    try {
      const patch: Partial<Settings> = { feishu_bridge_url: bridgeURL.trim() };
      if (bridgeSecret.trim()) patch.feishu_bridge_secret = bridgeSecret.trim();
      if (wecomHook.trim()) patch.wecom_webhook_url = wecomHook.trim();
      await api.setSettings(patch);
      toast.success("外部通道配置已保存（每条广播现取，即时生效）");
      setBridgeSecret("");
      setWecomHook("");
      loadSettings();
    } catch (e) {
      toast.error("保存失败：" + (e as Error).message);
    } finally {
      setExtSaving(false);
    }
  }

  // 外置记忆库保存：地址 http(s) 校验在后端（putExternalChannelURL 同一函数）。
  async function saveAmber() {
    if (!settings || settingsError) {
      toast.error("系统设置尚未成功读取，请先重试读取再保存");
      return;
    }
    setAmberSaving(true);
    try {
      await api.setSettings({
        amber_enabled: amberEnabled,
        amber_base_url: amberURL.trim(),
      });
      toast.success("记忆库配置已保存（终态写入/curator 现取，即时生效）");
      loadSettings();
    } catch (e) {
      toast.error("保存失败：" + (e as Error).message);
    } finally {
      setAmberSaving(false);
    }
  }

  function setF(patch: Partial<ChannelForm>) {
    setForm((f) => ({ ...f, ...patch }));
  }
  function setCfg(key: string, value: unknown) {
    setForm((f) => ({ ...f, config: { ...f.config, [key]: value } }));
  }

  function openAdd() {
    setEditing(null);
    setForm(emptyForm(meta?.kinds[0]?.kind ?? "dingtalk"));
    setOpen(true);
  }

  function openEdit(ch: NotificationChannel) {
    setEditing(ch);
    // filter 在后端是 Go 结构体，永远序列化成对象（不会是 null），所以不需要兜底。
    const f = ch.filter;
    setForm({
      name: ch.name,
      kind: ch.kind,
      mode: ch.mode,
      enabled: ch.enabled,
      ratePerMin: String(ch.rate_per_min),
      // 后端回显的 config 里凭据是掩码值；原样放进表单，提交时原样送回，
      // 后端据此保留库中原值。
      config: { ...ch.config },
      minSeverity: f.min_severity ?? "",
      includeText: (f.vulnclass_include ?? []).join("\n"),
      excludeText: (f.vulnclass_exclude ?? []).join("\n"),
      taskIDsText: (f.task_ids ?? []).join(","),
      assetIDsText: (f.asset_ids ?? []).join(","),
      onStatusChange: f.on_status_change ?? false,
    });
    setOpen(true);
  }

  // buildConfig 把表单状态转成渠道 config。
  //
  // 唯一的规则，两类值：
  //   - 掩码值（"__masked__..."）原样送回 → 后端解读为「这个字段没改，保留库中原值」
  //   - 其余一律按用户输入提交，空串即「清空该字段」
  //
  // 之所以不特殊照顾凭据字段（比如「凭据留空就跳过」），是因为那会让用户**无法清除**
  // 一个设错的密钥——界面上没有任何操作能表达「我要把它删掉」。现在的规则下，
  // 清空输入框就等于清空该字段，语义唯一且用户可控。
  // 掩码值不会出现在输入框里（见 ConfigField），所以「框里有字」永远等于
  // 「用户主动填的」。
  function buildConfig(): Record<string, unknown> {
    const defs = CHANNEL_FIELDS[form.kind] ?? [];
    const out: Record<string, unknown> = {};
    for (const d of defs) {
      const raw = form.config[d.key];
      if (d.kind === "switch") {
        out[d.key] = raw === true;
        continue;
      }
      if (typeof raw === "string" && raw.startsWith("__masked__")) {
        out[d.key] = raw;
        continue;
      }
      if (d.kind === "number") {
        const n = Number(raw);
        out[d.key] = Number.isFinite(n) && n > 0 ? n : 0;
        continue;
      }
      if (d.kind === "kv") {
        out[d.key] = parseKV(String(raw ?? ""));
        continue;
      }
      if (d.kind === "list") {
        out[d.key] = String(raw ?? "")
          .split(/[\s,，]+/)
          .map((s) => s.trim())
          .filter(Boolean);
        continue;
      }
      out[d.key] = String(raw ?? "").trim();
    }
    // 渠道级汇总配置（L-02）：digest 模式才随 config 提交；切回 realtime 时从
    // config 里摘掉，不留惰值。留空/非法不写键 = 后端回落全局与默认。
    delete out.digest_interval_minutes;
    delete out.digest_min_items;
    if (form.mode === "digest") {
      const iv = Number(form.config.digest_interval_minutes);
      const mi = Number(form.config.digest_min_items);
      if (Number.isFinite(iv) && iv > 0) out.digest_interval_minutes = Math.floor(iv);
      if (Number.isFinite(mi) && mi > 0) out.digest_min_items = Math.floor(mi);
    }
    return out;
  }

  function buildFilter(): NotificationFilter {
    return {
      min_severity: form.minSeverity || undefined,
      vulnclass_include: parseKeywords(form.includeText),
      vulnclass_exclude: parseKeywords(form.excludeText),
      task_ids: parseIDs(form.taskIDsText),
      asset_ids: parseIDs(form.assetIDsText),
      on_status_change: form.onStatusChange,
    };
  }

  async function saveForm() {
    if (!form.name.trim()) {
      toast.error("请填写渠道名称");
      return;
    }
    setSaving(true);
    try {
      const payload = {
        name: form.name.trim(),
        kind: form.kind,
        mode: form.mode,
        enabled: form.enabled,
        config: buildConfig(),
        filter: buildFilter(),
        rate_per_min: form.ratePerMin.trim() === "" ? undefined : Number(form.ratePerMin),
      };
      if (editing) {
        await api.notifyUpdateChannel(editing.id, payload);
        toast.success("已保存");
        setOpen(false);
      } else {
        await api.notifyCreateChannel(payload);
        toast.success("已添加渠道");
        setOpen(false);
      }
      load();
    } catch (e) {
      toast.error("保存失败：" + (e as Error).message);
    } finally {
      setSaving(false);
    }
  }

  async function testChannel() {
    if (!editing) return;
    setTesting(true);
    try {
      const r = await api.notifyTestChannel(editing.id);
      toast.success(`已发出测试消息（${r.latency_ms} ms），请到群里确认`);
    } catch (e) {
      // 后端把渠道返回的原始错误如实回传，这是排查配置的唯一线索，原样展示。
      toast.error("测试失败：" + (e as Error).message, { duration: 12000 });
    } finally {
      setTesting(false);
    }
  }

  async function quickTest(ch: NotificationChannel) {
    setTesting(true);
    try {
      const r = await api.notifyTestChannel(ch.id);
      toast.success(`「${ch.name}」测试消息已发出（${r.latency_ms} ms），请到群里确认`);
    } catch (e) {
      toast.error("测试失败：" + (e as Error).message, { duration: 12000 });
    } finally {
      setTesting(false);
    }
  }

  async function removeChannel(ch: NotificationChannel) {
    try {
      await api.notifyDeleteChannel(ch.id);
      toast.success(`已删除：${ch.name}`);
      setOpen(false);
      load();
    } catch (e) {
      toast.error("删除失败：" + (e as Error).message);
    }
  }

  async function toggleEnabled(ch: NotificationChannel) {
    try {
      await api.notifyUpdateChannel(ch.id, { enabled: !ch.enabled });
      load();
    } catch (e) {
      toast.error("操作失败：" + (e as Error).message);
    }
  }

  async function toggleGlobal(on: boolean) {
    setGlobalSaving(true);
    try {
      await api.setSettings({ notify_enabled: on });
      setMeta((m) => (m ? { ...m, enabled: on } : m));
      toast.success(on ? "推送已开启" : "推送已暂停");
    } catch (e) {
      toast.error("操作失败：" + (e as Error).message);
    } finally {
      setGlobalSaving(false);
    }
  }

  async function saveGlobal() {
    if (!meta || metaError) {
      toast.error("推送配置尚未成功读取，请先重试读取再保存");
      return;
    }
    setGlobalSaving(true);
    try {
      const patch: Record<string, unknown> = { notify_public_base_url: baseURL.trim() };
      const n = Number(digestMin);
      if (Number.isFinite(n) && n > 0) patch.notify_digest_interval_min = n;
      await api.setSettings(patch);
      toast.success("已保存");
      load();
    } catch (e) {
      toast.error("保存失败：" + (e as Error).message);
    } finally {
      setGlobalSaving(false);
    }
  }

  const fields = CHANNEL_FIELDS[form.kind] ?? [];
  const secretKeys = new Set(meta?.kinds.find((k) => k.kind === form.kind)?.secret_keys ?? []);
  const defaultRate = meta?.kinds.find((k) => k.kind === form.kind)?.default_rate_per_min ?? 0;

  return (
    <div className="flex flex-1 flex-col gap-4 md:gap-6">
      <div className="flex items-start justify-between gap-4">
        <div>
          <h1 className="text-xl font-semibold tracking-tight">通知推送</h1>
          <p className="text-muted-foreground text-sm">
            发现漏洞时推送到钉钉 / 飞书 / 企业微信等渠道 · 每个渠道可独立设推送时机与过滤规则
          </p>
        </div>
        {meta && (
          // 用 div 而不是 label：Switch 自带 aria-label，外面再套一层 label
          // 既关联不到任何原生控件，又会让点击文字看起来应该能切换。
          <div className="flex shrink-0 items-center gap-2 text-sm">
            <span className="text-muted-foreground">总开关</span>
            <Switch
              checked={meta.enabled}
              disabled={globalSaving}
              onCheckedChange={toggleGlobal}
              aria-label="推送总开关"
            />
          </div>
        )}
      </div>

      {channelsErr && (
        <div
          role="alert"
          className="flex flex-wrap items-center gap-2 rounded-lg border border-destructive/40 bg-destructive/10 px-3 py-2 text-destructive text-sm"
        >
          <span>读取渠道列表失败：{channelsErr}；渠道网格可能与统计面的真实渠道数不一致</span>
          <Button variant="outline" size="sm" className="h-7 text-xs" onClick={loadChannels}>
            重试
          </Button>
        </div>
      )}

      {metaError && (
        <div
          role="alert"
          className="flex flex-wrap items-center gap-2 rounded-lg border border-destructive/40 bg-destructive/10 px-3 py-2 text-destructive text-sm"
        >
          <span>
            读取推送配置失败：{metaError}；已禁用「保存全局设置」，以免回链地址被清空导致所有通知丢失「查看详情」按钮
          </span>
          <Button variant="outline" size="sm" className="h-7 text-xs" disabled={metaLoading} onClick={loadMeta}>
            {metaLoading ? "重试中…" : "重试"}
          </Button>
        </div>
      )}

      {settingsError && (
        <div
          role="alert"
          className="flex flex-wrap items-center gap-2 rounded-lg border border-destructive/40 bg-destructive/10 px-3 py-2 text-destructive text-sm"
        >
          <span>
            读取系统设置失败：{settingsError}；已禁用「保存外部通道」「保存记忆库配置」，以免默认空值覆盖既有配置
          </span>
          <Button variant="outline" size="sm" className="h-7 text-xs" disabled={settingsLoading} onClick={loadSettings}>
            {settingsLoading ? "重试中…" : "重试"}
          </Button>
        </div>
      )}

      {meta && (
        <div className="grid grid-cols-2 gap-3 sm:grid-cols-3 lg:grid-cols-5">
          <StatTile label="渠道" value={`${meta.stats.channels_on} / ${meta.stats.channels}`} hint="启用 / 总数" />
          <StatTile label="今日送达" value={String(meta.stats.sent_today)} />
          <StatTile label="待发送" value={String(meta.stats.pending)} />
          <StatTile label="失败" value={String(meta.stats.failed)} tone={meta.stats.failed > 0 ? "red" : undefined} />
          <StatTile
            label="最久积压"
            value={formatBacklog(meta.stats.backlog_age_ms)}
            // 积压年龄比积压条数有用得多：积压 3 条可以是从 3 秒到 3 小时。
            hint={meta.stats.backlog_age_ms > 5 * 60_000 ? "推送可能卡住了" : undefined}
            tone={meta.stats.backlog_age_ms > 5 * 60_000 ? "red" : undefined}
          />
        </div>
      )}

      <Card className="gap-3">
        <CardHeader>
          <CardTitle className="text-base">全局设置</CardTitle>
        </CardHeader>
        <CardContent className="grid gap-4 sm:grid-cols-2">
          <div className="grid gap-2">
            <Label htmlFor="n-base">回链地址</Label>
            <Input
              id="n-base"
              placeholder="https://artex.example.com"
              value={baseURL}
              onChange={(e) => setBaseURL(e.target.value)}
            />
            <p className="text-muted-foreground text-xs">消息里「查看详情」按钮指向的地址。留空则不带按钮。</p>
          </div>
          <div className="grid gap-2">
            <Label htmlFor="n-digest">汇总周期（分钟）</Label>
            <Input
              id="n-digest"
              type="number"
              min={1}
              max={1440}
              placeholder="30"
              value={digestMin}
              onChange={(e) => setDigestMin(e.target.value)}
            />
            <p className="text-muted-foreground text-xs">仅对「汇总」模式的渠道生效。</p>
          </div>
          <div className="sm:col-span-2">
            <Button
              onClick={saveGlobal}
              disabled={globalSaving || !meta || Boolean(metaError)}
              title={
                !meta || metaError
                  ? "请先成功读取推送配置后再保存，以免回链地址被置空导致通知丢失「查看详情」按钮"
                  : undefined
              }
            >
              保存全局设置
            </Button>
          </div>
        </CardContent>
      </Card>

      {/* 外部通道（0.15.19/20 批次 D）：审批广播出向目标——ask pending 落库后
          同一次事件扇出两目标（互不影响）；裁决统一回审批页/飞书命令。 */}
      <Card className="gap-3">
        <CardHeader>
          <CardTitle className="flex items-center gap-2 text-base">
            <RadioIcon className="size-4 text-primary" /> 外部通道（审批广播）
            <span className="text-muted-foreground text-xs font-normal">
              ask 落库后自动推送审批要素；裁决统一回审批页。详见 docs/外部通道.md
            </span>
          </CardTitle>
        </CardHeader>
        <CardContent className="grid gap-4 sm:grid-cols-2">
          <div className="grid gap-2">
            <Label htmlFor="n-feishu-url">飞书桥接收端点</Label>
            <Input
              id="n-feishu-url"
              placeholder="http://127.0.0.1:8791/internal/approval"
              value={bridgeURL}
              disabled={extSaving}
              onChange={(e) => setBridgeURL(e.target.value)}
            />
            <Input
              id="n-feishu-secret"
              type="password"
              placeholder={
                settings?.feishu_bridge_set
                  ? "共享口令已配置（留空保持）"
                  : "共享口令（与桥侧 BRIDGE_SHARED_SECRET 同值）"
              }
              value={bridgeSecret}
              disabled={extSaving}
              onChange={(e) => setBridgeSecret(e.target.value)}
            />
            <p className="text-muted-foreground text-xs">
              桥以飞书 WS 长连接运行（feishu-bridge/，零公网面）；审批卡推 allowlist 私聊，人在飞书 /approve 裁决。
            </p>
          </div>
          <div className="grid gap-2">
            <Label htmlFor="n-wecom-hook">企微群机器人 Webhook</Label>
            <Input
              id="n-wecom-hook"
              type="password"
              placeholder={
                settings?.wecom_webhook_set
                  ? "Webhook 已配置（留空保持）"
                  : "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=…"
              }
              value={wecomHook}
              disabled={extSaving}
              onChange={(e) => setWecomHook(e.target.value)}
            />
            <p className="text-muted-foreground text-xs">
              审批卡推企微群（markdown）；webhook 无入向面——裁决在审批页或飞书通道完成。
            </p>
          </div>
          <div className="sm:col-span-2">
            <Button
              onClick={saveExternalChannels}
              disabled={extSaving || !settings || Boolean(settingsError)}
              title={!settings || settingsError ? "请先成功读取系统设置后再保存，以免默认空值覆盖既有配置" : undefined}
            >
              {extSaving ? "保存中…" : "保存外部通道"}
            </Button>
          </div>
        </CardContent>
      </Card>

      {/* 外置记忆库（0.15.40 批次 J）：Amber 可选组件——开关默认关，未部署时零行为变化 */}
      <Card className="gap-3">
        <CardHeader>
          <CardTitle className="flex items-center gap-2 text-base">
            <DatabaseIcon className="size-4 text-primary" /> 外置记忆库（Amber）
            <span className="text-muted-foreground text-xs font-normal">
              任务终态经验摘要写入隔离区；晋升走 curator/人工，worker 无自证权限
            </span>
          </CardTitle>
        </CardHeader>
        <CardContent className="grid gap-4 sm:grid-cols-2">
          <div className="flex items-center gap-3">
            <Switch
              id="n-amber-enabled"
              checked={amberEnabled}
              disabled={amberSaving}
              onCheckedChange={(v) => setAmberEnabled(v)}
            />
            <Label htmlFor="n-amber-enabled" className="text-sm">
              启用（服务须已在 {settings?.amber_base_url || "127.0.0.1:8002"} 部署）
            </Label>
          </div>
          <div className="grid gap-2">
            <Label htmlFor="n-amber-url">Amber 服务地址</Label>
            <Input
              id="n-amber-url"
              placeholder="http://127.0.0.1:8002"
              value={amberURL}
              disabled={amberSaving}
              onChange={(e) => setAmberURL(e.target.value)}
            />
            <p className="text-muted-foreground text-xs">
              角色令牌（AMBER_WORKER_TOKEN / AMBER_OWNER_TOKEN）是服务环境变量面
              {`${settings?.amber_token_set ? "——已配置" : "——未配置（匿名只写隔离区）"}；外置记忆库仍在测试阶段，后续单独建库。`}
            </p>
          </div>
          <div className="sm:col-span-2 flex items-center gap-3">
            <Button
              onClick={saveAmber}
              disabled={amberSaving || !settings || Boolean(settingsError)}
              title={!settings || settingsError ? "请先成功读取系统设置后再保存，以免默认空值覆盖既有配置" : undefined}
            >
              {amberSaving ? "保存中…" : "保存记忆库配置"}
            </Button>
            {/* 0.15.41：浏览记忆/看 curator 观察/启动指引收口到自进化面板 */}
            <a className="text-primary inline-flex items-center gap-1 text-sm" href="/system/self-evolve">
              <ExternalLinkIcon className="size-3.5" /> 打开自进化面板（记忆浏览 / 测评回执 / 启动指引）
            </a>
          </div>
        </CardContent>
      </Card>

      <Tabs
        value={tab}
        onValueChange={(v) => setTab(v as "channels" | "teams" | "deliveries")}
        className="flex flex-col gap-4"
      >
        <TabsList>
          <TabsTrigger value="channels">渠道</TabsTrigger>
          <TabsTrigger value="teams">团队</TabsTrigger>
          <TabsTrigger value="deliveries">投递记录</TabsTrigger>
        </TabsList>

        <TabsContent value="channels">
          {/* 渠道网格限高滚动：页面不被拉长（0.17.88） */}
          <div className="max-h-[36rem] overflow-y-auto pr-1">
            <div className="grid grid-cols-1 gap-4 sm:grid-cols-2 lg:grid-cols-3">
              <button
                type="button"
                onClick={openAdd}
                className="text-foreground/70 border-foreground/70 hover:bg-muted/60 hover:shadow-sm flex min-h-[130px] flex-col items-center justify-center gap-2 rounded-xl border border-dashed transition"
              >
                <PlusIcon className="size-6" />
                <span className="text-sm">添加渠道</span>
              </button>

              {channels.map((ch) => (
                <Card
                  key={ch.id}
                  role="button"
                  tabIndex={0}
                  onClick={() => openEdit(ch)}
                  onKeyDown={(e) => {
                    if (e.target !== e.currentTarget || (e.key !== "Enter" && e.key !== " ")) return;
                    e.preventDefault();
                    openEdit(ch);
                  }}
                  className="hover:border-primary/60 cursor-pointer gap-3 transition hover:shadow-sm"
                >
                  <CardHeader>
                    <div className="flex items-center gap-2">
                      <BellIcon className="text-muted-foreground size-4 shrink-0" />
                      <CardTitle className="truncate text-base">{ch.name}</CardTitle>
                      {/* 卡片整体可点（进入编辑），所以这两个控件必须各自吞掉冒泡，
                        否则开关/删除会顺带触发编辑。把 stopPropagation 挂在控件自己
                        身上，而不是套一层 div：套 div 会造出一个「看起来可交互但没有
                        角色」的静态元素，既触发 a11y 告警，语义上也说不通。 */}
                      <div className="ml-auto flex items-center gap-2">
                        {/* 快捷测试：免进编辑弹窗，卡片上直接发一条测试消息 */}
                        <Button
                          size="icon"
                          variant="ghost"
                          aria-label="发送测试消息"
                          title="发送测试消息"
                          disabled={testing}
                          onClick={(e) => {
                            e.stopPropagation();
                            void quickTest(ch);
                          }}
                        >
                          <SendIcon className="text-muted-foreground" />
                        </Button>
                        <Switch
                          checked={ch.enabled}
                          onCheckedChange={() => toggleEnabled(ch)}
                          onClick={(e) => e.stopPropagation()}
                          aria-label="启用"
                        />
                        <Button
                          size="icon"
                          variant="outline"
                          aria-label="删除"
                          onClick={(e) => {
                            e.stopPropagation();
                            // void 显式丢弃 Promise：removeChannel 自己 catch 并 toast，
                            // 这里不需要 await（onClick 不是 async）。
                            void removeChannel(ch);
                          }}
                        >
                          <Trash2Icon className="text-destructive" />
                        </Button>
                      </div>
                    </div>
                  </CardHeader>
                  <CardContent className="grid gap-3">
                    <div className="flex flex-wrap items-center gap-2">
                      <Badge variant="outline">{KIND_LABEL[ch.kind] ?? ch.kind}</Badge>
                      <Badge variant="outline">{digestBadge(ch)}</Badge>
                      {!ch.enabled && <Badge variant="outline">已停用</Badge>}
                    </div>
                    <FilterSummary filter={ch.filter} />
                  </CardContent>
                </Card>
              ))}
            </div>
          </div>
        </TabsContent>

        <TabsContent value="teams">
          <TeamMatrix />
        </TabsContent>

        <TabsContent value="deliveries">
          <DeliveryList channels={channels} />
        </TabsContent>
      </Tabs>

      <Sheet open={open} onOpenChange={setOpen}>
        <SheetContent side="right" className="w-full data-[side=right]:sm:max-w-lg">
          <SheetHeader>
            <SheetTitle>{editing ? editing.name : "添加通知渠道"}</SheetTitle>
            <SheetDescription>
              {KIND_LABEL[form.kind] ?? form.kind}
              {defaultRate > 0 ? ` · 默认限流 ${defaultRate} 条/分钟` : " · 不限流"}
            </SheetDescription>
          </SheetHeader>

          <div className="flex min-h-0 flex-1 flex-col overflow-y-auto px-4">
            <div className="grid gap-4 py-4">
              <div className="grid gap-2">
                <Label>渠道类型</Label>
                <Select
                  value={form.kind}
                  onValueChange={(v) => {
                    // 换类型等于换一套凭据字段，不能把旧配置合并进来。
                    setF({ kind: v, config: {} });
                  }}
                  disabled={!!editing}
                >
                  <SelectTrigger>
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    {(meta?.kinds ?? []).map((k) => (
                      <SelectItem key={k.kind} value={k.kind}>
                        {KIND_LABEL[k.kind] ?? k.kind}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
                {editing && (
                  <p className="text-muted-foreground text-xs">
                    渠道类型不可修改——改了类型等于换一套凭据，请新建渠道。
                  </p>
                )}
              </div>

              <div className="grid gap-2">
                <Label htmlFor="n-name">渠道名称</Label>
                <Input
                  id="n-name"
                  placeholder="应急响应群 / 日常播报群"
                  value={form.name}
                  onChange={(e) => setF({ name: e.target.value })}
                />
              </div>

              {fields.length === 0 ? (
                <p className="text-muted-foreground text-sm">
                  该渠道的表单尚未定义（前端缺 CHANNEL_FIELDS 条目），请补全后再试。
                </p>
              ) : (
                fields.map((d) => (
                  <ConfigField
                    key={d.key}
                    def={d}
                    value={form.config[d.key]}
                    isSecret={secretKeys.has(d.key)}
                    onChange={(v) => setCfg(d.key, v)}
                  />
                ))
              )}

              <div className="grid gap-2">
                <Label>推送时机</Label>
                <Select value={form.mode} onValueChange={(v) => setF({ mode: v as "realtime" | "digest" })}>
                  <SelectTrigger>
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    <SelectItem value="realtime">实时 · 每条漏洞单独发一条</SelectItem>
                    <SelectItem value="digest">汇总 · 按周期合并成一条</SelectItem>
                  </SelectContent>
                </Select>
                <p className="text-muted-foreground text-xs">
                  想做「高危实时、其余汇总」就建两个渠道：一个实时 + 门槛高危，一个汇总 + 不限级别。
                </p>
              </div>

              <div className="grid gap-2">
                <Label htmlFor="n-rate">限流（条/分钟）</Label>
                <Input
                  id="n-rate"
                  type="number"
                  min={0}
                  placeholder={defaultRate > 0 ? String(defaultRate) : "0 = 不限"}
                  value={form.ratePerMin}
                  onChange={(e) => setF({ ratePerMin: e.target.value })}
                />
                <p className="text-muted-foreground text-xs">
                  留空用渠道默认值；0 表示不限流。超限不会丢消息，只会推迟发送。
                </p>
              </div>

              {form.mode === "digest" && (
                <div className="grid gap-4 rounded-lg border bg-muted/30 p-3">
                  <p className="text-muted-foreground text-xs">渠道级汇总配置（留空跟随全局设置，仅汇总模式生效）</p>
                  <div className="grid gap-2">
                    <Label htmlFor="n-digest-interval">汇总周期（分钟）</Label>
                    <Input
                      id="n-digest-interval"
                      type="number"
                      min={0}
                      placeholder={`留空跟随全局（当前 ${digestMin || "默认"} 分钟）`}
                      value={
                        form.config.digest_interval_minutes == null ? "" : String(form.config.digest_interval_minutes)
                      }
                      onChange={(e) =>
                        setCfg("digest_interval_minutes", e.target.value === "" ? undefined : Number(e.target.value))
                      }
                    />
                  </div>
                  <div className="grid gap-2">
                    <Label htmlFor="n-digest-min-items">最少条数</Label>
                    <Input
                      id="n-digest-min-items"
                      type="number"
                      min={0}
                      placeholder="默认 1（攒一条即发）"
                      value={form.config.digest_min_items == null ? "" : String(form.config.digest_min_items)}
                      onChange={(e) =>
                        setCfg("digest_min_items", e.target.value === "" ? undefined : Number(e.target.value))
                      }
                    />
                    <p className="text-muted-foreground text-xs">
                      待发投递攒够这个条数且周期到期才合成一条消息；凑不齐就继续等（配置者的显式取舍，不丢消息）。
                    </p>
                  </div>
                </div>
              )}

              <div className="border-t pt-4">
                <p className="mb-3 text-sm font-medium">过滤规则（留空即不过滤）</p>
                <div className="grid gap-4">
                  <div className="grid gap-2">
                    <Label>最低级别</Label>
                    <Select
                      value={form.minSeverity || "all"}
                      onValueChange={(v) => setF({ minSeverity: v === "all" ? "" : v })}
                    >
                      <SelectTrigger>
                        <SelectValue />
                      </SelectTrigger>
                      <SelectContent>
                        {SEVERITY_OPTIONS.map((o) => (
                          <SelectItem key={o.value || "all"} value={o.value || "all"}>
                            {o.label}
                          </SelectItem>
                        ))}
                      </SelectContent>
                    </Select>
                  </div>
                  <div className="grid gap-2">
                    <Label htmlFor="n-inc">只推这些漏洞类型</Label>
                    <Textarea
                      id="n-inc"
                      placeholder={"SQL注入\n命令执行"}
                      value={form.includeText}
                      onChange={(e) => setF({ includeText: e.target.value })}
                    />
                    <p className="text-muted-foreground text-xs">
                      每行一个关键词，大小写不敏感的子串匹配。留空=全部类型。
                    </p>
                  </div>
                  <div className="grid gap-2">
                    <Label htmlFor="n-exc">排除这些漏洞类型</Label>
                    <Textarea
                      id="n-exc"
                      placeholder={"信息泄露"}
                      value={form.excludeText}
                      onChange={(e) => setF({ excludeText: e.target.value })}
                    />
                    <p className="text-muted-foreground text-xs">排除优先于包含：同时命中时会被排除。</p>
                  </div>
                  <div className="grid gap-2">
                    <Label htmlFor="n-tasks">限定任务 ID</Label>
                    <Input
                      id="n-tasks"
                      placeholder="1, 2, 3"
                      value={form.taskIDsText}
                      onChange={(e) => setF({ taskIDsText: e.target.value })}
                    />
                  </div>
                  <div className="grid gap-2">
                    <Label htmlFor="n-assets">限定资产 ID</Label>
                    <Input
                      id="n-assets"
                      placeholder="10, 11"
                      value={form.assetIDsText}
                      onChange={(e) => setF({ assetIDsText: e.target.value })}
                    />
                    <p className="text-muted-foreground text-xs">任务/资产留空=不限；填写后要求与漏洞有交集。</p>
                  </div>
                  <div className="flex items-center gap-2 text-sm">
                    <Switch
                      checked={form.onStatusChange}
                      onCheckedChange={(v) => setF({ onStatusChange: v })}
                      aria-label="接收状态变更"
                    />
                    漏洞处置状态变更时也推送（仅实时模式）
                  </div>
                </div>
              </div>

              <div className="flex items-center gap-2 text-sm">
                <Switch checked={form.enabled} onCheckedChange={(v) => setF({ enabled: v })} aria-label="启用" />
                启用该渠道
              </div>
            </div>

            <div className="flex gap-2 pt-2 pb-6">
              <Button onClick={saveForm} disabled={saving}>
                {editing ? "保存" : "添加"}
              </Button>
              {editing && (
                <Button variant="outline" onClick={testChannel} disabled={testing}>
                  <SendIcon /> 发送测试消息
                </Button>
              )}
            </div>
          </div>
        </SheetContent>
      </Sheet>
    </div>
  );
}
