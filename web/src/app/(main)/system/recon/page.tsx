"use client";

// K-02（0.15.228）测绘源管理页：FOFA / 360 Quake / 奇安信 Hunter / Tavily 四源的
// 凭据配置、验证（验证通过才挂载 agent 查询工具）、启停。凭据回显一律掩码
//（has_credential 布尔），明文只在提交瞬间出现在内存里；验证失败显示
// verify_error；凭据变更即清验证态，必须重新验证。

import * as React from "react";

import { Loader2Icon, ShieldCheckIcon, ShieldXIcon } from "lucide-react";
import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent } from "@/components/ui/card";
import { Input } from "@/components/ui/input";
import { Switch } from "@/components/ui/switch";
import { ApiError, http } from "@/lib/api";

type ReconSource = {
  id: number;
  name: string;
  enabled: boolean;
  verified_at?: string | null;
  verify_error?: string;
  has_credential: boolean;
};

const SOURCE_META: Record<string, { label: string; credHint: string; queryHint: string }> = {
  fofa: { label: "FOFA", credHint: "凭据格式 email:key", queryHint: '查询语法如 domain="example.com"' },
  quake: {
    label: "360 Quake",
    credHint: "凭据为 API Key（个人中心获取）",
    queryHint: '查询语法如 domain:"example.com"',
  },
  hunter: {
    label: "奇安信 Hunter",
    credHint: "凭据为 api-key（开放API页获取）",
    queryHint: '查询语法如 domain.suffix="example.com"',
  },
  tavily: { label: "Tavily", credHint: "凭据为 API Key", queryHint: "自然语言查询（公开情报检索）" },
};

function errMsg(e: unknown): string {
  return e instanceof ApiError ? `HTTP ${e.status}：${e.message}` : (e as Error).message;
}

export default function ReconSourcesPage() {
  const [sources, setSources] = React.useState<ReconSource[]>([]);
  const [loading, setLoading] = React.useState(true);
  // 读失败保留上次快照，不把「未读到」伪装成空列表；持久错误横幅提供重试入口。
  const [loadError, setLoadError] = React.useState<string | null>(null);
  const [creds, setCreds] = React.useState<Record<string, string>>({});
  const [verifying, setVerifying] = React.useState("");
  const [saving, setSaving] = React.useState("");

  const load = React.useCallback(async () => {
    setLoading(true);
    try {
      const r = await http<{ sources: ReconSource[] }>("/recon/sources");
      setSources(Array.isArray(r.sources) ? r.sources : []);
      setLoadError(null);
    } catch (e) {
      setLoadError(errMsg(e));
      toast.error(`加载失败：${errMsg(e)}`);
    } finally {
      setLoading(false);
    }
  }, []);

  React.useEffect(() => {
    void load();
  }, [load]);

  const saveCredential = async (name: string) => {
    const cred = (creds[name] ?? "").trim();
    if (cred === "") {
      toast.error("凭据不能为空");
      return;
    }
    setSaving(name);
    try {
      await http(`/recon/sources/${name}/credential`, {
        method: "POST",
        body: JSON.stringify({ credential: cred }),
      });
      setCreds({ ...creds, [name]: "" });
      toast.success("凭据已保存，验证态已清——请点击「验证」");
      await load();
    } catch (e) {
      toast.error(`保存失败：${errMsg(e)}`);
    } finally {
      setSaving("");
    }
  };

  const verify = async (name: string) => {
    setVerifying(name);
    try {
      const r = await http<{ ok: boolean; error?: string }>(`/recon/sources/${name}/verify`, { method: "POST" });
      if (r.ok) {
        toast.success("验证通过——查询工具已挂载");
      } else {
        toast.error(`验证失败：${r.error ?? "未知错误"}`);
      }
      await load();
    } catch (e) {
      toast.error(`验证失败：${errMsg(e)}`);
    } finally {
      setVerifying("");
    }
  };

  const toggle = async (s: ReconSource) => {
    try {
      await http(`/recon/sources/${s.name}`, {
        method: "PATCH",
        body: JSON.stringify({ enabled: !s.enabled }),
      });
      await load();
    } catch (e) {
      toast.error(`启停失败：${errMsg(e)}`);
    }
  };

  return (
    /* 视口绑定（0.17.88）：源卡列表区内滚（同 assets 模式）；外层 wrapper 已有
       padding，页面级 p-* 系重复双内缩，随本收口一并去掉。 */
    <div className="flex h-[calc(100vh-6rem)] min-h-0 flex-col gap-6">
      <header>
        <h1 className="font-semibold text-xl">测绘源</h1>
        <p className="text-muted-foreground text-sm">
          外部测绘源（FOFA / Quake / Hunter / Tavily）。凭据加密落库、回显掩码；
          <span className="font-medium">只有验证通过且启用的源才挂载对应的 agent 查询工具</span>
          ；查询走受控出口（代理不可达即失败，不回退直连）；结果消毒后进资产库。
        </p>
      </header>

      {loadError && (
        <div
          role="alert"
          className="flex flex-wrap items-center justify-between gap-3 rounded-lg border border-destructive/40 bg-destructive/10 px-4 py-3 text-sm text-destructive"
        >
          <span>
            读取失败，状态未知：{loadError}
            {sources.length > 0 ? "；当前展示上次成功读取的快照，请重试确认" : ""}
          </span>
          <Button type="button" size="sm" variant="outline" onClick={() => void load()}>
            重试
          </Button>
        </div>
      )}
      {loading && (
        <div className="flex items-center gap-2 py-6 text-muted-foreground text-sm">
          <Loader2Icon className="size-4 animate-spin" /> 加载中…
        </div>
      )}
      {/* 源卡列表视口内滚动（0.17.88） */}
      <div className="min-h-0 flex-1 space-y-6 overflow-y-auto pr-1">
        {!loading && loadError && sources.length === 0 ? (
          <p className="py-6 text-center text-muted-foreground text-sm">读取失败，状态未知，请点击上方「重试」</p>
        ) : (
          !loading &&
          sources.map((s) => {
            const meta = SOURCE_META[s.name] ?? { label: s.name, credHint: "", queryHint: "" };
            const verified = s.verified_at != null && s.verified_at !== "";
            return (
              <Card key={s.name}>
                <CardContent className="space-y-3 pt-4">
                  <div className="flex flex-wrap items-center gap-x-4 gap-y-2">
                    <span className="font-semibold text-base">{meta.label}</span>
                    {verified ? (
                      <Badge variant="outline" className="border-emerald-500/50 bg-emerald-500/10 text-emerald-600">
                        <ShieldCheckIcon className="mr-1 size-3" />
                        已验证
                      </Badge>
                    ) : (
                      <Badge variant="outline" className="border-muted-foreground/40 bg-muted/30 text-muted-foreground">
                        <ShieldXIcon className="mr-1 size-3" />
                        未验证
                      </Badge>
                    )}
                    <Badge variant="outline" className="text-[11px]">
                      {s.has_credential ? "凭据已配置（掩码）" : "未配置凭据"}
                    </Badge>
                    <span className="text-muted-foreground text-xs">{meta.credHint}</span>
                    <div className="ml-auto flex items-center gap-2">
                      <span className="text-muted-foreground text-xs">{s.enabled ? "已启用" : "已停用"}</span>
                      <Switch
                        checked={s.enabled}
                        onCheckedChange={() => void toggle(s)}
                        aria-label={`${meta.label} 启停`}
                      />
                    </div>
                  </div>
                  <div className="flex flex-wrap items-center gap-2">
                    <Input
                      type="password"
                      value={creds[s.name] ?? ""}
                      onChange={(e) => setCreds({ ...creds, [s.name]: e.target.value })}
                      placeholder={s.has_credential ? "已配置——输入新值即覆盖并清验证态" : meta.credHint}
                      className="w-80 font-mono text-xs"
                      autoComplete="off"
                    />
                    <Button
                      size="sm"
                      variant="outline"
                      disabled={saving === s.name}
                      onClick={() => void saveCredential(s.name)}
                    >
                      {saving === s.name && <Loader2Icon className="mr-1 size-3 animate-spin" />}
                      保存凭据
                    </Button>
                    <Button
                      size="sm"
                      disabled={verifying === s.name || !s.has_credential}
                      onClick={() => void verify(s.name)}
                    >
                      {verifying === s.name && <Loader2Icon className="mr-1 size-3 animate-spin" />}
                      验证
                    </Button>
                  </div>
                  {s.verify_error != null && s.verify_error !== "" && (
                    <p className="font-mono text-destructive text-xs">{s.verify_error}</p>
                  )}
                  {verified && s.verified_at != null && (
                    <p className="text-muted-foreground text-xs">
                      验证时间：{new Date(s.verified_at).toLocaleString()}
                    </p>
                  )}
                  <p className="text-muted-foreground text-xs">查询语法提示：{meta.queryHint}</p>
                </CardContent>
              </Card>
            );
          })
        )}
      </div>
    </div>
  );
}
