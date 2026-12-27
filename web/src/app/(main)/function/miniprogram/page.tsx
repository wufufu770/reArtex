"use client";

// 小程序渗透页（0.12.0 §四-B8）：token 池管理 + 解包产物浏览 + 任务入口。
// K-11（0.15.237）新增「审计」tab：wxapkg 上传解包 + 八类静态审计
// （密钥线索只落指纹；OSV 是唯一出网步，失败如实透出 osv_error 不谎报无漏洞）。
// 链路说明（SKILL.md 为准）：包获取（人工口子）→ 解包还原 → 运行时 → 接口发现
// → 越权矩阵（Burp 重放，任务路径）。本页是配置与产物面；执行在对话与任务里。

import * as React from "react";

import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { api } from "@/lib/api";
import type { MiniappAuditResult, MiniprogramArtifact, MiniprogramAudit, MiniprogramToken } from "@/lib/types";

// renderCell 是审计结果单元格渲染（数组逗号连；字符串原样）。
function renderCell(val: string[] | string): string {
  if (Array.isArray(val)) {
    return val.length === 0 ? "（无）" : val.join(" · ");
  }
  return val;
}

function errText(e: unknown): string {
  return e instanceof Error && e.message ? e.message : String(e);
}

export default function MiniprogramPage() {
  const [taskId, setTaskId] = React.useState<string>("");
  const [tokens, setTokens] = React.useState<MiniprogramToken[]>([]);
  const [artifacts, setArtifacts] = React.useState<MiniprogramArtifact[]>([]);
  const [loading, setLoading] = React.useState(false);
  const [showAdd, setShowAdd] = React.useState(false);
  const [form, setForm] = React.useState({ app_id: "", label: "", value: "" });
  const [runtimeUrl, setRuntimeUrl] = React.useState("");
  const [runtimeInput, setRuntimeInput] = React.useState("");
  const [runtimeDirty, setRuntimeDirty] = React.useState(false);
  const [keyConfigured, setKeyConfigured] = React.useState<boolean | null>(null);
  // 各主接口独立错误态：读失败必须显式报错 + 重试，不伪装空 token/空产物/未配运行时（P2-3）。
  const [keyError, setKeyError] = React.useState("");
  const [tokensError, setTokensError] = React.useState("");
  const [artifactsError, setArtifactsError] = React.useState("");
  const [runtimeError, setRuntimeError] = React.useState("");

  // 审计 tab 状态（K-11）。
  const [auditAppId, setAuditAppId] = React.useState("");
  const [auditOSV, setAuditOSV] = React.useState(false);
  const [auditBusy, setAuditBusy] = React.useState(false);
  const [auditResult, setAuditResult] = React.useState<MiniappAuditResult | null>(null);
  const [auditHistory, setAuditHistory] = React.useState<MiniprogramAudit[]>([]);
  // 历史列表归属的 AppID（发起时快照，不随当前输入框漂移）。
  const [historyAppId, setHistoryAppId] = React.useState("");
  const [historyError, setHistoryError] = React.useState("");
  const [unpackFiles, setUnpackFiles] = React.useState<string[]>([]);
  const fileInputRef = React.useRef<HTMLInputElement>(null);
  // 卸载/请求序号守卫：丢弃在途旧响应，避免旧失败或迟到成功覆盖新成功态与用户编辑。
  const aliveRef = React.useRef(true);
  const loadSeqRef = React.useRef(0);
  const historySeqRef = React.useRef(0);
  // 与 runtimeDirty 同步的 ref：load 回调不随输入重订阅，但需同步感知用户是否正在编辑。
  const runtimeDirtyRef = React.useRef(false);
  React.useEffect(() => {
    aliveRef.current = true;
    return () => {
      aliveRef.current = false;
    };
  }, []);

  const load = React.useCallback(() => {
    const id = taskId.trim();
    const seq = ++loadSeqRef.current;
    const fresh = () => aliveRef.current && seq === loadSeqRef.current;
    setLoading(true);
    setKeyError("");
    setTokensError("");
    setArtifactsError("");
    // 不在此处清 runtimeError：只有真正成功读到运行时地址才清错误并回填输入框，
    // 避免重试瞬间解除 saveRuntime 守卫，用旧 runtimeInput 覆盖既有配置。
    api
      .mpEncryptionStatus()
      .then((st) => {
        if (!fresh()) return;
        setKeyConfigured(st.master_key_configured);
        setKeyError("");
      })
      .catch((e: unknown) => {
        if (!fresh()) return;
        setKeyError(errText(e));
      });
    // allSettled：单个接口失败不影响其它接口，同时避免吞错成空数据；
    // 没有 .finally().catch() 这种不可达链。失败分支保留上次成功快照，不伪装空数据。
    void Promise.allSettled([
      id ? api.mpTokens(Number(id)) : Promise.resolve({ tokens: [] }),
      api.mpArtifacts(),
      api.mpRuntime(),
    ])
      .then(([tsRes, artsRes, rtRes]) => {
        if (!fresh()) return;
        if (tsRes.status === "fulfilled") {
          setTokens(tsRes.value.tokens ?? []);
          setTokensError("");
        } else {
          setTokensError(errText(tsRes.reason));
        }
        if (artsRes.status === "fulfilled") {
          setArtifacts(artsRes.value.apps ?? []);
          setArtifactsError("");
        } else {
          setArtifactsError(errText(artsRes.reason));
        }
        if (rtRes.status === "fulfilled") {
          const url = rtRes.value.url ?? "";
          setRuntimeUrl(url);
          setRuntimeError("");
          // 成功读取且用户未在编辑时才回填输入框并解锁保存；迟到响应不覆盖用户编辑。
          if (!runtimeDirtyRef.current) {
            setRuntimeInput(url);
            runtimeDirtyRef.current = false;
            setRuntimeDirty(false);
          }
        } else {
          setRuntimeError(errText(rtRes.reason));
        }
      })
      .finally(() => {
        if (fresh()) setLoading(false);
      });
  }, [taskId]);

  React.useEffect(() => {
    load();
  }, [load]);

  const addToken = async () => {
    if (!taskId.trim() || !form.app_id || !form.label || !form.value) {
      toast.error("任务 id / AppID / 角色标签 / 凭据值 均必填");
      return;
    }
    try {
      const res = await api.mpTokenSave({ task_id: Number(taskId), ...form });
      toast.success(
        res.encrypted === false
          ? `token 已保存（${form.label}）——未加密：未配置主密钥，明文落过渡列`
          : `token 已保存（${form.label}）`,
      );
      setForm({ app_id: form.app_id, label: "", value: "" });
      load();
    } catch (err) {
      toast.error(`保存失败：${String(err)}`);
    }
  };

  const saveRuntime = async () => {
    if (runtimeError) {
      toast.error("运行时地址读取失败，请先重试读取再保存，以免清空既有配置");
      return;
    }
    try {
      await api.mpRuntimeSet(runtimeInput);
      // 作废在途读取：更早的读响应不得在保存成功后回填旧地址、覆盖刚保存的值。
      loadSeqRef.current += 1;
      setLoading(false);
      toast.success(runtimeInput ? "运行时地址已设置，内嵌浏览器可用" : "运行时地址已清除");
      setRuntimeUrl(runtimeInput);
      runtimeDirtyRef.current = false;
      setRuntimeDirty(false);
    } catch (err) {
      toast.error(`设置失败：${String(err)}`);
    }
  };

  const delToken = async (id: number) => {
    try {
      await api.mpTokenDelete(id);
      toast.success("token 已删除");
      load();
    } catch (err) {
      toast.error(`删除失败：${String(err)}`);
    }
  };

  // ---- 审计 tab（K-11）----
  const unpack = async () => {
    const f = fileInputRef.current?.files?.[0];
    const appid = auditAppId.trim();
    if (!f || !appid) {
      toast.error("AppID 与 .wxapkg 文件均必填");
      return;
    }
    setAuditBusy(true);
    try {
      const res = await api.mpUnpack(appid, f);
      setUnpackFiles(res.files ?? []);
      toast.success(`解包完成：${res.files?.length ?? 0} 个文件`);
      load();
    } catch (err) {
      toast.error(`解包失败：${err instanceof Error ? err.message : String(err)}`);
    } finally {
      setAuditBusy(false);
    }
  };

  const runAudit = async () => {
    const appid = auditAppId.trim();
    if (!appid) {
      toast.error("AppID 必填");
      return;
    }
    setAuditBusy(true);
    try {
      const res = await api.mpAudit(appid, auditOSV);
      setAuditResult(res.result);
      toast.success(res.result.osv_error ? "审计完成（OSV 步失败已如实记录，见 osv_error）" : "审计完成");
      loadHistory(appid);
    } catch (err) {
      toast.error(`审计失败：${err instanceof Error ? err.message : String(err)}`);
    } finally {
      setAuditBusy(false);
    }
  };

  const loadHistory = React.useCallback((appid: string) => {
    const seq = ++historySeqRef.current;
    const fresh = () => aliveRef.current && seq === historySeqRef.current;
    if (!appid) {
      setAuditHistory([]);
      setHistoryAppId("");
      setHistoryError("");
      return;
    }
    setHistoryError("");
    api
      .mpAudits(appid)
      .then((r) => {
        if (!fresh()) return;
        setHistoryAppId(appid);
        setAuditHistory(r.audits ?? []);
        setHistoryError("");
      })
      .catch((e: unknown) => {
        if (!fresh()) return;
        setHistoryAppId(appid);
        setAuditHistory([]);
        setHistoryError(errText(e));
      });
  }, []);

  // osvCellText 是 OSV 比对单元格文案（失败如实透出，不谎报无漏洞）。
  const osvCellText = (() => {
    if (!auditResult) return "";
    if (auditResult.osv_error) return `失败：${auditResult.osv_error}`;
    const hits = (auditResult.osv_vulns ?? []).length;
    if (hits > 0) return `命中 ${hits} 条`;
    const refs = (auditResult.osv_refs ?? []).length;
    if (refs > 0) return `已查 ${refs} 项依赖，无命中`;
    return "未送查（osv 未开启或无依赖清单）";
  })();

  const categoryRows: [string, string[] | string][] = auditResult
    ? [
        ["端点与域名", [...(auditResult.endpoints ?? []), ...(auditResult.domains ?? [])]],
        [
          "硬编码密钥（只落指纹）",
          (auditResult.secret_hints ?? []).map((h) => `${h.file}:${h.line} [${h.kind}] 指纹 ${h.fingerprint}`),
        ],
        [
          "云环境 / 函数 / 集合",
          [
            ...(auditResult.cloud_envs ?? []),
            ...(auditResult.cloud_functions ?? []),
            ...(auditResult.collections ?? []),
          ],
        ],
        ["签名候选", auditResult.signature_candidates ?? []],
        ["路由表", auditResult.routes ?? []],
        ["sourceMap", auditResult.has_sourcemap ? "存在（已标注）" : "未发现"],
        ["OSV 依赖比对", osvCellText],
      ]
    : [];

  // 三个主接口的空态与错误态严格分离：只有读取成功且确实为空时才显示「暂无」。
  let tokensEmpty: React.ReactNode = null;
  if (tokensError) {
    tokensEmpty = (
      <div role="alert" className="flex flex-wrap items-center gap-2 px-3 py-4 text-destructive text-xs">
        <span>token 池读取失败：{tokensError}（非「暂无 token」）</span>
        <Button variant="outline" size="sm" className="h-6 px-2 text-xs" disabled={loading} onClick={load}>
          重试
        </Button>
      </div>
    );
  } else if (taskId && tokens.length === 0 && !loading) {
    tokensEmpty = <div className="px-3 py-4 text-muted-foreground text-xs">暂无 token</div>;
  }

  let artifactsEmpty: React.ReactNode = null;
  if (artifactsError) {
    artifactsEmpty = (
      <div role="alert" className="flex flex-wrap items-center gap-2 px-3 py-4 text-destructive text-xs">
        <span>解包产物读取失败：{artifactsError}（非「暂无解包产物」）</span>
        <Button variant="outline" size="sm" className="h-6 px-2 text-xs" disabled={loading} onClick={load}>
          重试
        </Button>
      </div>
    );
  } else if (artifacts.length === 0) {
    artifactsEmpty = <div className="px-3 py-4 text-muted-foreground text-xs">暂无解包产物</div>;
  }

  let runtimeBody: React.ReactNode;
  if (runtimeUrl) {
    // P2 前端：sandbox 含 allow-scripts + allow-same-origin 等于没有隔离——
    // 同源文档可自行摘掉 sandbox，并读写宿主 DOM / localStorage / artex_token。
    // 参照 (main)/mcp/page.tsx 的取舍说明，这里不做「已沙箱隔离」的假声明。
    // 为何不能直接删 allow-same-origin：/mp-runtime/ 是 wxa-runner dev server
    // 的同源反代（server/mp_runtime_proxy.go），小程序运行时依赖自身同源
    // storage/cookie 与相对路径 XHR/WebSocket；去掉后 iframe 变成不透明源，
    // 运行时会因读不到 storage 且跨源请求缺 CORS 而不可用。
    // 安全前提：runtimeUrl 是操作者配置的唯一固定测试目标（非 agent 可控），
    // 应视为与「在浏览器同源直接打开被测 dev server」等价的可信调试面；
    // 仅对受控靶标启用，不把它当作隔离不可信页面的边界（真隔离需独立浏览器
    // profile / 单独部署 + postMessage 桥接，属后续设计决策）。
    runtimeBody = (
      <iframe
        src="/mp-runtime/"
        title="小程序运行时"
        className="h-[60vh] w-full border-0"
        sandbox="allow-scripts allow-same-origin allow-forms allow-popups"
      />
    );
  } else if (runtimeError) {
    runtimeBody = (
      <div role="alert" className="flex flex-wrap items-center gap-2 px-3 py-6 text-destructive text-xs">
        <span>运行时地址读取失败：{runtimeError}（非「未配置运行时地址」）</span>
        <Button variant="outline" size="sm" className="h-6 px-2 text-xs" disabled={loading} onClick={load}>
          重试
        </Button>
      </div>
    );
  } else {
    runtimeBody = <div className="px-3 py-6 text-center text-muted-foreground text-xs">未配置运行时地址</div>;
  }

  return (
    <div className="flex h-full flex-col gap-4 p-4">
      <div className="flex flex-wrap items-center gap-2">
        <h1 className="font-semibold text-lg">小程序渗透</h1>
        <span className="text-muted-foreground text-xs" />
        <Button variant="outline" size="sm" className="ml-auto h-8 text-xs" onClick={load} disabled={loading}>
          {loading ? "加载中…" : "刷新"}
        </Button>
      </div>

      {(keyError || tokensError || artifactsError || runtimeError) && (
        <div
          role="alert"
          className="flex flex-wrap items-center gap-2 rounded-lg border border-destructive/40 bg-destructive/10 px-3 py-2 text-destructive text-xs"
        >
          <span>
            数据读取失败（不按空数据处理）：
            {[
              keyError && `主密钥状态：${keyError}`,
              tokensError && `token 池：${tokensError}`,
              artifactsError && `解包产物：${artifactsError}`,
              runtimeError && `运行时地址：${runtimeError}`,
            ]
              .filter(Boolean)
              .join("；")}
          </span>
          <Button variant="outline" size="sm" className="h-6 px-2 text-xs" disabled={loading} onClick={load}>
            重试
          </Button>
        </div>
      )}

      <Tabs defaultValue="overview" className="flex flex-1 flex-col gap-4">
        <TabsList>
          <TabsTrigger value="overview">概览</TabsTrigger>
          <TabsTrigger value="audit">审计</TabsTrigger>
        </TabsList>

        <TabsContent value="overview" className="flex flex-col gap-4">
          {keyConfigured === false && (
            <div className="rounded-md border border-amber-500/40 bg-amber-500/10 px-3 py-2 text-amber-600 text-xs dark:text-amber-400">
              未配置主密钥（ARTEX_MASTER_KEY_FILE）：token 明文落过渡列，配置后新写入即加密。
            </div>
          )}

          <div className="flex flex-wrap items-center gap-2">
            <input
              className="h-8 w-40 rounded-md border bg-background px-2 text-sm"
              placeholder="任务 id（加载该任务的池）"
              value={taskId}
              onChange={(e) => setTaskId(e.target.value)}
            />
            <Button variant="outline" size="sm" className="h-8 text-xs" onClick={() => setShowAdd((v) => !v)}>
              {showAdd ? "收起" : "添加 token"}
            </Button>
          </div>

          {showAdd && (
            <div className="flex flex-wrap items-end gap-2 rounded-lg border p-3">
              <label className="text-muted-foreground text-xs">
                AppID
                <input
                  className="ml-1 h-8 w-36 rounded-md border bg-background px-2 text-sm"
                  value={form.app_id}
                  onChange={(e) => setForm({ ...form, app_id: e.target.value })}
                  placeholder="wx1a2b3c4d"
                />
              </label>
              <label className="text-muted-foreground text-xs">
                角色标签
                <input
                  className="ml-1 h-8 w-28 rounded-md border bg-background px-2 text-sm"
                  value={form.label}
                  onChange={(e) => setForm({ ...form, label: e.target.value })}
                  placeholder="admin / userA / anonymous"
                />
              </label>
              <label className="text-muted-foreground text-xs">
                凭据值（有主密钥时加密落库）
                <input
                  className="ml-1 h-8 w-72 rounded-md border bg-background px-2 text-sm"
                  type="password"
                  value={form.value}
                  onChange={(e) => setForm({ ...form, value: e.target.value })}
                  placeholder="bearer token / session 凭据"
                />
              </label>
              <Button size="sm" className="h-8 text-xs" onClick={addToken}>
                保存
              </Button>
              <span className="text-[10px] text-muted-foreground">保存后仅显示指纹</span>
            </div>
          )}

          {/* token 池 */}
          <div className="rounded-lg border">
            <div className="border-b px-3 py-2 font-medium text-sm">token 池{taskId ? `（任务 #${taskId}）` : ""}</div>
            <div className="divide-y">
              {!taskId && (
                <div className="px-3 py-4 text-muted-foreground text-xs">输入任务 id 加载该任务的 token 池。</div>
              )}
              {tokensEmpty}
              {tokens.map((t) => (
                <div key={t.id} className="flex flex-wrap items-center gap-2 px-3 py-2 text-xs">
                  <Badge variant="outline" className="text-[10px]">
                    {t.label}
                  </Badge>
                  <span className="text-muted-foreground">app {t.app_id}</span>
                  <Badge variant="outline" className="text-[10px]">
                    指纹 {t.fingerprint}
                  </Badge>
                  <Badge variant="outline" className="text-[10px]">
                    {t.scope}
                  </Badge>
                  <Button
                    variant="ghost"
                    size="sm"
                    className="ml-auto h-7 text-red-600 text-xs"
                    onClick={() => delToken(t.id)}
                  >
                    删除
                  </Button>
                </div>
              ))}
            </div>
          </div>

          {/* 内嵌浏览器：运行时反代（同源 iframe）+ 地址配置 */}
          <div className="rounded-lg border">
            <div className="flex flex-wrap items-center gap-2 border-b px-3 py-2">
              <span className="font-medium text-sm">内嵌浏览器（小程序运行时）</span>
              {runtimeUrl && (
                <Badge variant="secondary" className="text-[10px]">
                  {runtimeUrl}
                </Badge>
              )}
              <div className="ml-auto flex items-center gap-1">
                <input
                  className="h-8 w-56 rounded-md border bg-background px-2 text-xs"
                  placeholder="运行时地址（如 http://127.0.0.1:3000）"
                  value={runtimeInput}
                  onChange={(e) => {
                    runtimeDirtyRef.current = true;
                    setRuntimeInput(e.target.value);
                    setRuntimeDirty(true);
                  }}
                />
                <Button size="sm" className="h-8 text-xs" disabled={!runtimeDirty} onClick={saveRuntime}>
                  保存
                </Button>
              </div>
            </div>
            {runtimeUrl && (
              <div className="border-b px-3 py-1.5 text-[10px] text-muted-foreground">
                内嵌运行时与控制台同源且可读写宿主存储（非沙箱隔离）；仅接入受控靶标，勿加载不可信页面。
              </div>
            )}
            {runtimeBody}
          </div>

          {/* 解包产物 */}
          <div className="rounded-lg border">
            <div className="border-b px-3 py-2 font-medium text-sm">解包产物（artifacts/miniprogram/）</div>
            <div className="divide-y">
              {artifactsEmpty}
              {artifacts.map((a) => (
                <div key={a.app_id} className="px-3 py-2 text-xs">
                  <div className="font-medium">{a.app_id}</div>
                  <div className="text-muted-foreground">{a.files.join(" · ") || "（空目录）"}</div>
                </div>
              ))}
            </div>
          </div>
        </TabsContent>

        {/* K-11 审计 tab */}
        <TabsContent value="audit" className="flex flex-col gap-4">
          <div className="rounded-lg border p-3">
            <div className="mb-2 font-medium text-sm">wxapkg 解包 + 八类静态审计</div>
            <div className="flex flex-wrap items-center gap-2">
              <Input
                className="h-8 w-44 text-xs"
                placeholder="AppID（如 wx1a2b3c4d）"
                value={auditAppId}
                onChange={(e) => setAuditAppId(e.target.value)}
                data-testid="mp-audit-appid"
              />
              <input
                ref={fileInputRef}
                type="file"
                accept=".wxapkg"
                className="h-8 text-xs"
                data-testid="mp-audit-file"
              />
              <Button
                size="sm"
                className="h-8 text-xs"
                disabled={auditBusy}
                onClick={() => void unpack()}
                data-testid="mp-unpack-btn"
              >
                解包
              </Button>
              <label className="flex items-center gap-1 text-muted-foreground text-xs">
                <input
                  type="checkbox"
                  checked={auditOSV}
                  onChange={(e) => setAuditOSV(e.target.checked)}
                  data-testid="mp-audit-osv"
                />
                OSV 依赖比对（出网，走受控出口；失败如实记录）
              </label>
              <Button
                size="sm"
                className="h-8 text-xs"
                disabled={auditBusy || !auditAppId.trim()}
                onClick={() => void runAudit()}
                data-testid="mp-audit-btn"
              >
                跑审计
              </Button>
            </div>
            {unpackFiles.length > 0 && (
              <div className="mt-2 text-muted-foreground text-xs">
                已解包 {unpackFiles.length} 个文件：{unpackFiles.slice(0, 8).join(" · ")}
                {unpackFiles.length > 8 ? " …" : ""}
              </div>
            )}
          </div>

          {auditResult && (
            <div className="rounded-lg border" data-testid="mp-audit-result">
              <div className="border-b px-3 py-2 font-medium text-sm">
                审计结果 — {auditResult.app_id}
                {auditResult.has_sourcemap && (
                  <Badge variant="secondary" className="ml-2 text-[10px]">
                    sourceMap 存在
                  </Badge>
                )}
              </div>
              <div className="divide-y">
                {categoryRows.map(([label, val]) => (
                  <div key={label} className="px-3 py-2 text-xs">
                    <div className="font-medium">{label}</div>
                    <div className="text-muted-foreground">{renderCell(val)}</div>
                  </div>
                ))}
              </div>
            </div>
          )}

          {(auditHistory.length > 0 || historyError) && (
            <div className="rounded-lg border">
              <div className="border-b px-3 py-2 font-medium text-sm">审计历史（{historyAppId || "—"}）</div>
              <div className="divide-y">
                {historyError && (
                  <div role="alert" className="flex flex-wrap items-center gap-2 px-3 py-3 text-destructive text-xs">
                    <span>审计历史读取失败：{historyError}（非「无历史」）</span>
                    <Button
                      variant="outline"
                      size="sm"
                      className="h-6 px-2 text-xs"
                      onClick={() => loadHistory(auditAppId.trim())}
                    >
                      重试
                    </Button>
                  </div>
                )}
                {auditHistory.map((a) => (
                  <div key={a.id} className="flex items-center gap-2 px-3 py-2 text-xs">
                    <Badge variant="outline" className="text-[10px]">
                      #{a.id}
                    </Badge>
                    <span className="text-muted-foreground">{new Date(a.created_at).toLocaleString("zh-CN")}</span>
                    <Button
                      variant="ghost"
                      size="sm"
                      className="ml-auto h-7 text-xs"
                      onClick={() => setAuditResult(a.result)}
                    >
                      查看结果
                    </Button>
                  </div>
                ))}
              </div>
            </div>
          )}
        </TabsContent>
      </Tabs>
    </div>
  );
}
