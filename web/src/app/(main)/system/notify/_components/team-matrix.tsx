"use client";

// L-03（0.15.241）团队通知：群组 × 事件类型 × 渠道 路由矩阵。
//
// 数据形态：GET /api/notify/teams 一次拿全（群组+路由+事件类型词表+渠道清单）；
// 每个群组一张打勾矩阵（行=事件类型，列=渠道），勾选只改本地草稿，保存时整组
// PUT 提交——后端「先清后插」整组替换，不存在半新半旧的中间态。
//
// 语义提示（fail-closed 的可见面）：只要存在任一群组，路由就是分发的唯一真相源
// ——没打勾的事件类型不再产生任何投递（含预算/SoD/个人提醒类）。这条提示常驻
// 页面顶部，避免「建了群组之后其它事件怎么不发了」的困惑。

import * as React from "react";

import { PlusIcon, Trash2Icon } from "lucide-react";
import { toast } from "sonner";

import { Button } from "@/components/ui/button";
import { Checkbox } from "@/components/ui/checkbox";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { api } from "@/lib/api";
import type { NotifyTeam, NotifyTeamsOverview } from "@/lib/types";

const cellKey = (teamId: number, kind: string, chId: number) => `${teamId}|${kind}|${chId}`;

export function TeamMatrix() {
  const [data, setData] = React.useState<NotifyTeamsOverview | null>(null);
  // 显式读取错误态：notifyTeams 失败不能只 toast，否则 data 恒 null，
  // 页面会永久停在「读取团队路由…」，用户既看不到原因也无从重试。
  const [loadError, setLoadError] = React.useState("");
  // draft 是「勾选=启用路由」的本地草稿：key 为 team|kind|channel。保存前唯一
  // 状态源；保存成功后用服务端回包重建。停用的已存路由在草稿里就是没勾——
  // 整组替换语义下 UI 状态即真相，不需要「配了但关着」的第三态。
  const [draft, setDraft] = React.useState<Record<string, boolean>>({});
  // savedDraftRef 是上次成功读取/保存时的服务端快照：刷新时只用它和当前 draft
  // 比对，保住用户改过的格子，不能整页重建抹掉其它群组未提交的勾选（P2-8）。
  const savedDraftRef = React.useRef<Record<string, boolean>>({});
  const draftRef = React.useRef(draft);
  const seqRef = React.useRef(0);
  React.useEffect(() => {
    draftRef.current = draft;
  }, [draft]);
  const [saving, setSaving] = React.useState<number | null>(null);
  const [addOpen, setAddOpen] = React.useState(false);
  const [name, setName] = React.useState("");
  const [note, setNote] = React.useState("");

  const load = React.useCallback(() => {
    const seq = ++seqRef.current;
    setLoadError("");
    api
      .notifyTeams()
      .then((ov) => {
        if (seq !== seqRef.current) return;
        const prevSaved = savedDraftRef.current;
        const current = draftRef.current;
        const server: Record<string, boolean> = {};
        const next: Record<string, boolean> = {};
        for (const t of ov.teams) {
          for (const r of t.routes) {
            const key = cellKey(t.id, r.event_kind, r.channel_id);
            server[key] = r.enabled;
            const prev = prevSaved[key];
            const cur = current[key];
            next[key] = prev !== undefined && cur !== undefined && cur !== prev ? cur : r.enabled;
          }
        }
        // 新增勾选（服务端还没有路由行）同样保留，只要所属群组仍存在。
        const teamIds = new Set(ov.teams.map((t) => t.id));
        for (const [key, v] of Object.entries(current)) {
          if (key in next || !v) continue;
          if (teamIds.has(Number(key.split("|")[0])) && prevSaved[key] === undefined) next[key] = v;
        }
        savedDraftRef.current = server;
        setData(ov);
        setDraft(next);
        setLoadError("");
      })
      .catch((e) => {
        if (seq !== seqRef.current) return;
        const msg = (e as Error).message || "未知错误";
        setLoadError(msg);
        toast.error(`读取团队路由失败：${msg}`);
      });
  }, []);

  React.useEffect(() => {
    load();
    return () => {
      seqRef.current += 1;
    };
  }, [load]);

  const errorBanner = loadError ? (
    <div
      role="alert"
      className="flex flex-wrap items-center gap-2 rounded-lg border border-destructive/40 bg-destructive/10 px-3 py-2 text-destructive text-sm"
    >
      <span>
        读取团队路由失败：{loadError}
        {data ? "（当前显示上次成功读取的内容）" : ""}
      </span>
      <Button variant="outline" size="sm" className="h-7 text-xs" onClick={() => void load()}>
        重试
      </Button>
    </div>
  ) : null;

  if (!data) {
    return errorBanner ?? <p className="text-muted-foreground text-sm">读取团队路由…</p>;
  }

  const on = (teamId: number, kind: string, chId: number) => !!draft[cellKey(teamId, kind, chId)];

  const savedOn = (t: NotifyTeam, kind: string, chId: number) =>
    t.routes.some((r) => r.event_kind === kind && r.channel_id === chId && r.enabled);

  const dirty = (t: NotifyTeam) => {
    for (const k of data.kinds) {
      for (const c of data.channels) {
        if (on(t.id, k.value, c.id) !== savedOn(t, k.value, c.id)) return true;
      }
    }
    return false;
  };

  const toggle = (teamId: number, kind: string, chId: number, v: boolean) => {
    setDraft((d) => ({ ...d, [cellKey(teamId, kind, chId)]: v }));
  };

  const saveTeam = async (t: NotifyTeam) => {
    if (!data) return;
    const routes: { event_kind: string; channel_id: number; enabled: boolean }[] = [];
    for (const k of data.kinds) {
      for (const c of data.channels) {
        if (on(t.id, k.value, c.id)) routes.push({ event_kind: k.value, channel_id: c.id, enabled: true });
      }
    }
    setSaving(t.id);
    try {
      const r = await api.notifyPutTeamRoutes(t.id, routes);
      // 只刷新当前群组的已存路由，不整页 load 重建其它群组的草稿（P2-8）。
      setData((prev) =>
        prev
          ? { ...prev, teams: prev.teams.map((item) => (item.id === t.id ? { ...item, routes: r.routes } : item)) }
          : prev,
      );
      const saved = { ...savedDraftRef.current };
      for (const k of data.kinds) {
        for (const c of data.channels) delete saved[cellKey(t.id, k.value, c.id)];
      }
      for (const route of r.routes) saved[cellKey(t.id, route.event_kind, route.channel_id)] = route.enabled;
      savedDraftRef.current = saved;
      toast.success("路由已保存");
    } catch (e) {
      toast.error(`保存路由失败：${(e as Error).message}`);
    } finally {
      setSaving(null);
    }
  };

  const removeTeam = async (t: NotifyTeam) => {
    // 删除群组会连带删掉它的全部路由；该群组此前独占的事件类型会回到「无路由
    // 不投递」状态——确认框把后果说清楚。
    if (!window.confirm(`删除群组「${t.name}」？其全部路由将一并删除，相关事件将不再投递。`)) return;
    try {
      await api.notifyDeleteTeam(t.id);
      toast.success("已删除群组");
      load();
    } catch (e) {
      toast.error(`删除失败：${(e as Error).message}`);
    }
  };

  const addTeam = async () => {
    if (!name.trim()) {
      toast.error("请填写群组名称");
      return;
    }
    try {
      await api.notifyCreateTeam(name.trim(), note.trim());
      toast.success("已添加群组");
      setAddOpen(false);
      setName("");
      setNote("");
      load();
    } catch (e) {
      toast.error(`保存失败：${(e as Error).message}`);
    }
  };

  const hasTeams = data.teams.length > 0;

  return (
    <div className="flex flex-col gap-4">
      {errorBanner}
      {hasTeams && (
        <p className="rounded-lg border bg-muted/30 p-3 text-muted-foreground text-xs">
          团队路由已启用：事件只发给矩阵中打勾的渠道；未打勾的事件类型不再产生任何投递 （包括预算预警、SoD
          降级、个人提醒类）——需要继续接收的事件类型请把对应渠道勾进矩阵。
        </p>
      )}

      <div className="flex items-center justify-between">
        <div>
          <h2 className="font-medium text-base">通知群组</h2>
          <p className="text-muted-foreground text-xs">
            每个群组一张「事件类型 × 渠道」矩阵：不同群组收不同事件，不同事件走不同机器人。
          </p>
        </div>
        <Button onClick={() => setAddOpen(true)}>
          <PlusIcon /> 添加群组
        </Button>
      </div>

      {data.teams.length === 0 ? (
        <p className="text-muted-foreground text-sm">
          尚未创建群组——当前所有启用渠道按各自过滤条件接收全部事件；建群组后分发改由矩阵决定。
        </p>
      ) : (
        data.teams.map((t) => (
          <div key={t.id} className="rounded-xl border">
            <div className="flex items-center gap-2 border-b px-4 py-3">
              <div className="min-w-0">
                <p className="truncate font-medium text-sm">{t.name}</p>
                {t.note && <p className="truncate text-muted-foreground text-xs">{t.note}</p>}
              </div>
              <div className="ml-auto flex items-center gap-2">
                {dirty(t) && <span className="text-amber-600 text-xs">未保存</span>}
                <Button variant="outline" size="sm" disabled={saving === t.id} onClick={() => saveTeam(t)}>
                  保存路由
                </Button>
                <Button variant="ghost" size="icon" aria-label="删除群组" onClick={() => removeTeam(t)}>
                  <Trash2Icon className="text-destructive" />
                </Button>
              </div>
            </div>
            <div className="overflow-x-auto px-4 py-3">
              <table className="w-full min-w-[520px] text-sm">
                <thead>
                  <tr>
                    <th className="px-2 py-1 text-left font-normal text-muted-foreground">事件类型</th>
                    {data.channels.map((c) => (
                      <th key={c.id} className="px-2 py-1 text-center font-normal">
                        <span className={c.enabled ? "" : "text-muted-foreground line-through"}>{c.name}</span>
                        <span className="block font-normal text-muted-foreground text-xs">{c.kind}</span>
                      </th>
                    ))}
                  </tr>
                </thead>
                <tbody>
                  {data.kinds.map((k) => (
                    <tr key={k.value} className="border-t">
                      <td className="px-2 py-1.5">
                        {k.label}
                        <span className="block font-normal text-muted-foreground text-xs">{k.value}</span>
                      </td>
                      {data.channels.map((c) => (
                        <td key={c.id} className="px-2 py-1.5 text-center">
                          <Checkbox
                            aria-label={`${t.name} ${k.label} → ${c.name}`}
                            checked={on(t.id, k.value, c.id)}
                            onCheckedChange={(v) => toggle(t.id, k.value, c.id, v === true)}
                          />
                        </td>
                      ))}
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          </div>
        ))
      )}

      <Dialog open={addOpen} onOpenChange={setAddOpen}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>添加通知群组</DialogTitle>
            <DialogDescription>
              建群组后分发改由路由矩阵决定：只有打勾的事件×渠道会产生投递（fail-closed）。
            </DialogDescription>
          </DialogHeader>
          <div className="grid gap-4 py-2">
            <div className="grid gap-2">
              <Label htmlFor="nt-name">群组名称</Label>
              <Input
                id="nt-name"
                value={name}
                onChange={(e) => setName(e.target.value)}
                placeholder="红队群 / 值班群"
              />
            </div>
            <div className="grid gap-2">
              <Label htmlFor="nt-note">说明</Label>
              <Input id="nt-note" value={note} onChange={(e) => setNote(e.target.value)} placeholder="选填" />
            </div>
          </div>
          <DialogFooter>
            <Button onClick={addTeam}>添加</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </div>
  );
}
