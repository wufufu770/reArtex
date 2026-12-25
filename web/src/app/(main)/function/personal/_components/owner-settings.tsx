"use client";

// PA-DUET-1 Owner 设定面（「PS 适配层」）只读展示面板：白名单键与枚举选项、
// 四级生效来源（chat > task-hall > project > owner）、凭据拒绝错误与档案纪律。
// 不提供自由文本 system prompt 输入框；写入校验完全由服务端白名单 + scope_ref
// + credentialHit（拒值并审计）把关，前端不放宽也不绕过。

import * as React from "react";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { ApiError, http } from "@/lib/api";

type PrefMeta = {
  key: string;
  label: string;
  description: string;
  options?: string[];
  injects_task?: boolean;
};

type ScopeMeta = {
  scope: string;
  label: string;
  needs_ref: boolean;
  precedence: number;
};

type PrefSchema = {
  keys: PrefMeta[];
  scopes: ScopeMeta[];
  notes_policy: string;
};

type ProfileResponse = {
  initialized: boolean;
  display_name: string;
  notes?: string;
  pref_schema?: PrefSchema;
};

type PreferenceRow = {
  scope: string;
  scope_ref: number;
  pref_key: string;
  pref_value: string;
};

type PreferencesResponse = {
  preferences: PreferenceRow[];
  pref_schema?: PrefSchema;
  effective_sources?: Record<string, string>;
};

function formatError(e: unknown): string {
  return e instanceof ApiError ? `HTTP ${e.status}：${e.message}` : `读取失败：${(e as Error).message}`;
}

function isCredentialRejection(msg: string): boolean {
  return msg.includes("凭据") || msg.toLowerCase().includes("credential");
}

export function OwnerSettings() {
  const [profile, setProfile] = React.useState<ProfileResponse | null>(null);
  const [prefs, setPrefs] = React.useState<PreferencesResponse | null>(null);
  const [profileError, setProfileError] = React.useState("");
  const [prefsError, setPrefsError] = React.useState("");
  const [loading, setLoading] = React.useState(false);
  const [loaded, setLoaded] = React.useState(false);
  const [open, setOpen] = React.useState(false);
  const abortRef = React.useRef<AbortController | null>(null);

  const load = React.useCallback(async () => {
    abortRef.current?.abort();
    const controller = new AbortController();
    abortRef.current = controller;
    setLoading(true);
    // 两路独立捕获：任一端点失败都显示「读取失败」，不伪装成空配置/未设置。
    const [p, pref] = await Promise.allSettled([
      http<ProfileResponse>("/personal/profile", { signal: controller.signal }),
      http<PreferencesResponse>("/personal/preferences", { signal: controller.signal }),
    ]);
    if (controller.signal.aborted) return;
    if (p.status === "fulfilled") {
      setProfile(p.value);
      setProfileError("");
    } else {
      setProfile(null);
      setProfileError(formatError(p.reason));
    }
    if (pref.status === "fulfilled") {
      setPrefs(pref.value);
      setPrefsError("");
    } else {
      setPrefs(null);
      setPrefsError(formatError(pref.reason));
    }
    setLoaded(true);
    setLoading(false);
  }, []);

  // 折叠面板展开时才拉取（避免今日视图首屏多余请求）；失败可通过重试再读。
  React.useEffect(() => {
    if (open) void load();
    return () => abortRef.current?.abort();
  }, [open, load]);

  const schema = profile?.pref_schema ?? prefs?.pref_schema ?? null;
  const scopes = [...(schema?.scopes ?? [])].sort((a, b) => b.precedence - a.precedence);
  const scopeLabel = (scope: string) => scopes.find((s) => s.scope === scope)?.label ?? scope;
  const effective = prefs?.effective_sources ?? {};

  return (
    <details
      className="mt-4"
      open={open}
      onToggle={(e) => {
        const next = (e.currentTarget as HTMLDetailsElement).open;
        if (next !== open) setOpen(next);
      }}
    >
      <summary className="cursor-pointer text-muted-foreground text-sm hover:text-foreground">
        Owner 设定面（白名单 / 枚举选项 / 四级生效来源 / 凭据纪律）
      </summary>

      <Card className="mt-2">
        <CardHeader className="flex flex-row flex-wrap items-center justify-between gap-2 pb-2">
          <div>
            <CardTitle className="text-base">Owner 设定面 · PS 适配基座</CardTitle>
            <p className="text-muted-foreground text-xs">
              只读元数据展示：白名单键与枚举选项、四级合并来源、凭据拒值审计；无自由文本 system prompt 输入。
            </p>
          </div>
          <Button size="sm" variant="outline" onClick={() => void load()} disabled={loading}>
            {loading ? "读取中…" : "重新读取"}
          </Button>
        </CardHeader>
        <CardContent className="flex flex-col gap-4">
          {/* 凭据拒绝与读取失败分别独立呈现，不吞错、不伪装成未设置。 */}
          {profileError && (
            <div className="flex flex-wrap items-center gap-2 rounded-md border border-destructive/40 bg-destructive/5 px-3 py-2 text-sm">
              <Badge variant={isCredentialRejection(profileError) ? "destructive" : "outline"}>
                {isCredentialRejection(profileError) ? "凭据拒绝" : "读取失败"}
              </Badge>
              <span className="text-destructive">档案：{profileError}</span>
            </div>
          )}
          {prefsError && (
            <div className="flex flex-wrap items-center gap-2 rounded-md border border-destructive/40 bg-destructive/5 px-3 py-2 text-sm">
              <Badge variant={isCredentialRejection(prefsError) ? "destructive" : "outline"}>
                {isCredentialRejection(prefsError) ? "凭据拒绝" : "读取失败"}
              </Badge>
              <span className="text-destructive">偏好：{prefsError}</span>
            </div>
          )}

          {!loading && loaded && schema === null && !profileError && !prefsError && (
            <div className="text-muted-foreground text-sm">白名单元数据读取失败</div>
          )}

          {schema && (
            <>
              <div className="rounded-md border bg-muted/20 px-3 py-2 text-xs">
                <div className="font-medium text-foreground">四级生效来源（优先级从高到低）</div>
                <div className="text-muted-foreground mt-1">
                  {scopes.map((s) => `${s.scope}（${s.label}${s.needs_ref ? "，需 scope_ref" : ""}）`).join(" ＞ ")}
                  {" · 下级覆盖上级同名键"}
                </div>
                <div className="text-muted-foreground mt-1">{schema.notes_policy}</div>
              </div>

              <div className="flex flex-col gap-2">
                <div className="font-medium text-sm">白名单键与枚举选项（{schema.keys.length} 个）</div>
                {schema.keys.map((k) => {
                  const src = effective[k.key];
                  return (
                    <div key={k.key} className="flex flex-col gap-1 rounded-md border px-3 py-2 text-sm">
                      <div className="flex flex-wrap items-center gap-2">
                        <span className="font-mono font-medium">{k.key}</span>
                        <span className="text-muted-foreground">{k.label}</span>
                        {k.injects_task ? (
                          <Badge variant="outline">渗透确定性键 · 注入任务态势</Badge>
                        ) : (
                          <Badge variant="secondary">仅 Owner 设定 · 不进 planner</Badge>
                        )}
                        <Badge variant={src ? "default" : "outline"}>
                          生效来源：{src ? scopeLabel(src) : "未设置（全局级）"}
                        </Badge>
                      </div>
                      <div className="text-muted-foreground text-xs">{k.description}</div>
                      {k.options && k.options.length > 0 && (
                        <div className="flex flex-wrap items-center gap-1">
                          <span className="text-muted-foreground text-xs">枚举/短值：</span>
                          {k.options.map((opt) => (
                            <Badge key={opt} variant="outline" className="font-mono text-[11px]">
                              {opt}
                            </Badge>
                          ))}
                        </div>
                      )}
                    </div>
                  );
                })}
              </div>

              {prefs && (
                <div className="text-muted-foreground text-xs">
                  已存偏好行：{prefs.preferences.length} 条 · 凭据形状值一律拒写并落审计链（HTTP 400）
                  {profile?.initialized ? ` · 档案：${profile.display_name || "未命名"}` : " · 档案未初始化"}
                </div>
              )}
            </>
          )}
        </CardContent>
      </Card>
    </details>
  );
}
