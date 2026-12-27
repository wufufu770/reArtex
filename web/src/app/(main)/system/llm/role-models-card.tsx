"use client";

// K-09（0.15.235）六角色模型分配卡：六行（主模型/守门/漏洞评审/监督/指挥/监测），
// 每行显示当前绑定（或「未绑定（回退默认）」）、调用点接线状态（如实标注，不谎报
// 已接线）、下拉改绑与解绑。改绑即时生效（下一次调用起——monitor 判定面每次构造
// 现查绑定，其余角色的调用点状态见后端 note，不粉饰）。

import * as React from "react";

import { UnlinkIcon } from "lucide-react";
import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { api } from "@/lib/api";
import type { LLMProfile, RoleModelView } from "@/lib/types";

const ROLE_LABELS: Record<string, string> = {
  main: "主模型",
  gate: "守门（SoD 判官）",
  review: "漏洞评审",
  supervise: "监督",
  command: "指挥",
  monitor: "监测",
};

// 调用点状态的徽章色：wired=绿（真接线）、agent-surface=蓝（走既有面）、
// pending-*=琥珀（待接线，原因见 note——不谎报已生效）。
function callPointBadge(cp: string) {
  if (cp === "wired")
    return (
      <Badge className="border-emerald-500/40 bg-emerald-500/15 text-emerald-600 dark:text-emerald-400">已接线</Badge>
    );
  if (cp === "agent-surface")
    return <Badge className="border-blue-500/40 bg-blue-500/15 text-blue-600 dark:text-blue-400">既有绑定面</Badge>;
  return <Badge className="border-amber-500/40 bg-amber-500/15 text-amber-600 dark:text-amber-400">待接线</Badge>;
}

export function RoleModelsCard({ profiles, onChanged }: { profiles: LLMProfile[]; onChanged: () => void }) {
  const [roles, setRoles] = React.useState<RoleModelView[]>([]);
  // 请求序号守卫：写后递增作废旧 GET，避免首屏迟到的读取覆盖最新绑定。
  const reqSeqRef = React.useRef(0);

  const load = React.useCallback(() => {
    const seq = ++reqSeqRef.current;
    api
      .roleModels()
      .then((r) => {
        if (seq !== reqSeqRef.current) return;
        setRoles(r.roles ?? []);
      })
      .catch((e) => {
        if (seq !== reqSeqRef.current) return;
        toast.error(`读取角色分配失败：${(e as Error).message}`);
      });
  }, []);

  React.useEffect(() => {
    load();
  }, [load]);

  async function bind(role: string, profileName: string) {
    try {
      const r = await api.setRoleModel(role, profileName);
      toast.success(
        `已绑定：${ROLE_LABELS[role] ?? role} → ${r.profile_name}${r.call_point === "wired" ? "（下一次调用即生效）" : ""}`,
      );
      reqSeqRef.current += 1;
      load();
      onChanged();
    } catch (e) {
      toast.error(`绑定失败：${(e as Error).message}`);
    }
  }

  async function unbind(role: string) {
    try {
      await api.deleteRoleModel(role);
      toast.success(`已解绑：${ROLE_LABELS[role] ?? role}（回退默认主模型）`);
      reqSeqRef.current += 1;
      load();
      onChanged();
    } catch (e) {
      toast.error(`解绑失败：${(e as Error).message}`);
    }
  }

  return (
    <Card>
      <CardHeader>
        <CardTitle>角色分配</CardTitle>
        <CardDescription>
          六个 LLM 角色各自绑定模型配置；未绑定的角色回退默认主模型（页面明确标注，不静默用错模型）。
          调用点状态如实标注：监测判定已接线（改绑下一次调用即生效）；守门/评审的调用点在锁定装配线上待人工决策接线；
          监督当前是确定性状态机没有模型调用；主模型/指挥由既有 agent 绑定面承载。
        </CardDescription>
      </CardHeader>
      <CardContent className="flex flex-col gap-1">
        {roles.map((v) => (
          <div
            key={v.role}
            className="flex flex-wrap items-center gap-2 rounded-md px-1 py-1.5 text-sm hover:bg-accent/50"
          >
            <span className="w-44 shrink-0 font-medium">{ROLE_LABELS[v.role] ?? v.role}</span>
            {callPointBadge(v.call_point)}
            {v.fallback ? (
              <span className="text-muted-foreground text-xs">未绑定（回退默认）</span>
            ) : (
              <span className="flex flex-wrap items-center gap-1.5 text-xs">
                <span className="font-mono">{v.profile_name}</span>
                {v.model && <span className="text-muted-foreground">· {v.model}</span>}
                {v.vendor && <span className="text-muted-foreground">· {v.vendor}</span>}
                {v.updated_at && <span className="text-muted-foreground">· {v.updated_at}</span>}
              </span>
            )}
            <div className="ml-auto flex items-center gap-1.5">
              <Select value={v.fallback ? "" : v.profile_name} onValueChange={(name) => void bind(v.role, name)}>
                <SelectTrigger size="sm" className="w-52">
                  <SelectValue placeholder={profiles.length === 0 ? "先创建模型配置" : "绑定到…"} />
                </SelectTrigger>
                <SelectContent>
                  {profiles.map((p) => (
                    <SelectItem key={p.id} value={p.name}>
                      {p.name}
                      {p.model ? `（${p.model}）` : ""}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
              <Button
                variant="ghost"
                size="icon-xs"
                disabled={v.fallback}
                title={v.fallback ? "本就未绑定" : "解绑并回退默认主模型"}
                onClick={() => void unbind(v.role)}
              >
                <UnlinkIcon />
              </Button>
            </div>
            {v.note && <div className="w-full pl-1 text-muted-foreground text-xs">{v.note}</div>}
          </div>
        ))}
        {roles.length === 0 && (
          <div className="rounded-md border border-dashed p-6 text-center text-muted-foreground text-sm">
            角色视图加载中或不可用。
          </div>
        )}
      </CardContent>
    </Card>
  );
}
