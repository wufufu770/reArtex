"use client";

// J-02（0.15.220）渗透测试项目追踪页：卡片墙 + 状态筛选 + 闲置天数标注。
// 数据源 GET /api/personal/projects（含每项目聚合：进行中任务数 / 阻塞数 /
// 闲置天数 / 目标达成 x/y）。只展示渗透测试项目——没有通用任务/日程/邮件入口。
// 新建项目弹窗仅 name + description（卡面骨架口径）。

import * as React from "react";

import { FolderKanbanIcon, Loader2Icon, PlusIcon, RefreshCwIcon } from "lucide-react";
import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent } from "@/components/ui/card";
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
import { Textarea } from "@/components/ui/textarea";
import { ApiError, http } from "@/lib/api";
import { cn } from "@/lib/utils";

import { PersonalNav } from "../personal/_components/personal-nav";

// ── 契约类型（与 server/personal_api.go 对齐）────────────────────────────────

type PersonalProjectStats = {
  running_tasks: number;
  blocked_tasks: number;
  idle_days: number;
  last_activity?: string;
};

type PersonalProjectRow = {
  id: number;
  name: string;
  description: string;
  status: string; // active | paused | completed | archived（库 CHECK 兜底）
  created_at: string;
  updated_at: string;
  objectives_met: number;
  objectives_total: number;
  stats: PersonalProjectStats;
};

// ── 防御式收敛：未知/残缺形态一律安全默认（外部响应是不可信数据）──────────────

function normalizeProject(raw: unknown): PersonalProjectRow | null {
  const p = (raw ?? {}) as Partial<PersonalProjectRow>;
  if (typeof p.id !== "number" || typeof p.name !== "string" || !p.name) return null;
  const s = (p.stats ?? {}) as Partial<PersonalProjectStats>;
  return {
    id: p.id,
    name: p.name,
    description: typeof p.description === "string" ? p.description : "",
    status: typeof p.status === "string" ? p.status : "active",
    created_at: typeof p.created_at === "string" ? p.created_at : "",
    updated_at: typeof p.updated_at === "string" ? p.updated_at : "",
    objectives_met: typeof p.objectives_met === "number" ? p.objectives_met : 0,
    objectives_total: typeof p.objectives_total === "number" ? p.objectives_total : 0,
    stats: {
      running_tasks: typeof s.running_tasks === "number" ? s.running_tasks : 0,
      blocked_tasks: typeof s.blocked_tasks === "number" ? s.blocked_tasks : 0,
      idle_days: typeof s.idle_days === "number" ? s.idle_days : 0,
      last_activity: typeof s.last_activity === "string" ? s.last_activity : "",
    },
  };
}

const STATUS_META: Record<string, { label: string; className: string }> = {
  active: { label: "进行中", className: "border-emerald-500/50 bg-emerald-500/10 text-emerald-600" },
  paused: { label: "已暂停", className: "border-amber-500/50 bg-amber-500/10 text-amber-600" },
  completed: { label: "已完成", className: "border-sky-500/50 bg-sky-500/10 text-sky-600" },
  archived: { label: "已归档", className: "border-muted-foreground/40 bg-muted/30 text-muted-foreground" },
};

const STATUS_FILTERS = [
  { value: "", label: "全部" },
  { value: "active", label: "进行中" },
  { value: "paused", label: "已暂停" },
  { value: "completed", label: "已完成" },
  { value: "archived", label: "已归档" },
];

// 闲置阈值（天）：超过即高亮提醒（Owner 今日视图「哪个项目闲置了」的口径）。
const IDLE_WARN_DAYS = 7;

export default function ProjectsPage() {
  const [projects, setProjects] = React.useState<PersonalProjectRow[]>([]);
  const [loading, setLoading] = React.useState(true);
  const [error, setError] = React.useState("");
  const [statusFilter, setStatusFilter] = React.useState("");
  const [sortBy, setSortBy] = React.useState<"updated" | "idle">("updated");
  const [createOpen, setCreateOpen] = React.useState(false);
  const [createName, setCreateName] = React.useState("");
  const [createDesc, setCreateDesc] = React.useState("");
  const [submitting, setSubmitting] = React.useState(false);
  const [patchingID, setPatchingID] = React.useState(0);

  const load = React.useCallback(async () => {
    setLoading(true);
    setError("");
    try {
      const r = await http<{ projects: unknown[] }>("/personal/projects");
      setProjects(r.projects.map(normalizeProject).filter((p): p is PersonalProjectRow => p !== null));
    } catch (e) {
      const msg =
        e instanceof ApiError ? `加载失败（HTTP ${e.status}）：${e.message}` : `加载失败：${(e as Error).message}`;
      setError(msg);
    } finally {
      setLoading(false);
    }
  }, []);

  React.useEffect(() => {
    void load();
  }, [load]);

  const createProject = async () => {
    if (!createName.trim()) {
      toast.error("项目名必填");
      return;
    }
    setSubmitting(true);
    try {
      await http("/personal/projects", {
        method: "POST",
        body: JSON.stringify({ name: createName.trim(), description: createDesc.trim() }),
      });
      toast.success("项目已创建");
      setCreateOpen(false);
      setCreateName("");
      setCreateDesc("");
      await load();
    } catch (e) {
      const msg =
        e instanceof ApiError ? `创建失败（HTTP ${e.status}）：${e.message}` : `创建失败：${(e as Error).message}`;
      toast.error(msg);
    } finally {
      setSubmitting(false);
    }
  };

  const patchStatus = async (id: number, status: string) => {
    setPatchingID(id);
    try {
      await http(`/personal/projects/${id}`, { method: "PATCH", body: JSON.stringify({ status }) });
      toast.success("状态已更新");
      await load();
    } catch (e) {
      const msg =
        e instanceof ApiError ? `更新失败（HTTP ${e.status}）：${e.message}` : `更新失败：${(e as Error).message}`;
      toast.error(msg);
    } finally {
      setPatchingID(0);
    }
  };

  const filtered = projects.filter((p) => !statusFilter || p.status === statusFilter);
  const sorted = sortBy === "idle" ? [...filtered].sort((a, b) => b.stats.idle_days - a.stats.idle_days) : filtered; // API 默认按 updated_at 降序 = 最近更新

  const firstLoad = loading && !error && projects.length === 0;

  return (
    /* 视口绑定（0.17.88）：页面不再被长列表拉长，项目网格区内滚；外层 wrapper
       已有 padding，页面级 p-* 系重复双内缩，随本收口一并去掉（同 assets 模式）。 */
    <div className="flex h-[calc(100vh-6rem)] min-h-0 flex-col gap-4">
      <div>
        <PersonalNav current="projects" />
      </div>
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <h1 className="font-semibold text-xl">渗透测试项目</h1>
          <p className="text-muted-foreground text-sm">
            Owner 的项目追踪面：每个渗透测试项目在跑什么、目标达成多少、哪个闲置了。 项目与目标不再散落在任务列表里。
          </p>
        </div>
        <div className="flex items-center gap-2">
          <Button size="sm" variant="outline" onClick={() => void load()} disabled={loading}>
            {loading ? <Loader2Icon className="animate-spin" /> : <RefreshCwIcon />}
            刷新
          </Button>
          <Button size="sm" onClick={() => setCreateOpen(true)}>
            <PlusIcon />
            新建项目
          </Button>
        </div>
      </div>

      <div className="flex flex-wrap items-center gap-2">
        {STATUS_FILTERS.map((f) => (
          <Button
            key={f.value}
            size="sm"
            variant={statusFilter === f.value ? "default" : "outline"}
            onClick={() => setStatusFilter(f.value)}
          >
            {f.label}
          </Button>
        ))}
        <div className="ml-auto flex items-center gap-2">
          <Button size="sm" variant={sortBy === "updated" ? "secondary" : "ghost"} onClick={() => setSortBy("updated")}>
            最近更新
          </Button>
          <Button size="sm" variant={sortBy === "idle" ? "secondary" : "ghost"} onClick={() => setSortBy("idle")}>
            闲置最久
          </Button>
        </div>
      </div>

      {firstLoad && (
        <Card>
          <CardContent className="flex items-center justify-center gap-2 py-12 text-muted-foreground text-sm">
            <Loader2Icon className="animate-spin" />
            加载中…
          </CardContent>
        </Card>
      )}

      {error && (
        <Card className="border-destructive/40">
          <CardContent className="flex flex-col items-center gap-3 py-12 text-center">
            <div className="text-destructive text-sm">{error}</div>
            <Button size="sm" variant="outline" onClick={() => void load()}>
              重试
            </Button>
          </CardContent>
        </Card>
      )}

      {!firstLoad && !error && sorted.length === 0 && (
        <Card>
          <CardContent className="flex flex-col items-center gap-2 py-12 text-muted-foreground text-sm">
            <FolderKanbanIcon className="size-6" />
            没有符合条件的渗透测试项目
          </CardContent>
        </Card>
      )}

      {/* 项目网格视口内滚动（0.17.88） */}
      <div className="grid min-h-0 flex-1 gap-3 overflow-y-auto pr-1 md:grid-cols-2 xl:grid-cols-3">
        {sorted.map((p) => {
          const meta = STATUS_META[p.status] ?? STATUS_META.active;
          const idle = p.stats.idle_days >= IDLE_WARN_DAYS && (p.status === "active" || p.status === "paused");
          return (
            <Card key={p.id} className={cn(idle && "border-amber-500/40")}>
              <CardContent className="flex flex-col gap-3">
                <div className="flex items-start justify-between gap-2">
                  <div className="min-w-0">
                    <div className="truncate font-medium" title={p.name}>
                      {p.name}
                    </div>
                    <div className="truncate text-muted-foreground text-xs" title={p.description}>
                      {p.description || "无描述"}
                    </div>
                  </div>
                  <Badge className={meta.className}>{meta.label}</Badge>
                </div>
                <div className="grid grid-cols-2 gap-x-3 gap-y-1 text-xs">
                  <span className="text-muted-foreground">
                    目标达成{" "}
                    <span className="font-medium text-foreground">
                      {p.objectives_met}/{p.objectives_total}
                    </span>
                  </span>
                  <span className="text-muted-foreground">
                    进行中任务 <span className="font-medium text-foreground">{p.stats.running_tasks}</span>
                  </span>
                  <span className="text-muted-foreground">
                    阻塞{" "}
                    <span className={cn("font-medium", p.stats.blocked_tasks > 0 && "text-destructive")}>
                      {p.stats.blocked_tasks}
                    </span>
                  </span>
                  <span className="text-muted-foreground">
                    闲置 <span className={cn("font-medium", idle && "text-amber-600")}>{p.stats.idle_days} 天</span>
                  </span>
                </div>
                <div className="flex items-center gap-2">
                  {p.status === "active" && (
                    <Button
                      size="sm"
                      variant="outline"
                      disabled={patchingID === p.id}
                      onClick={() => void patchStatus(p.id, "paused")}
                    >
                      暂停
                    </Button>
                  )}
                  {p.status === "paused" && (
                    <Button
                      size="sm"
                      variant="outline"
                      disabled={patchingID === p.id}
                      onClick={() => void patchStatus(p.id, "active")}
                    >
                      恢复
                    </Button>
                  )}
                  {(p.status === "active" || p.status === "paused") && (
                    <Button
                      size="sm"
                      variant="ghost"
                      disabled={patchingID === p.id}
                      onClick={() => void patchStatus(p.id, "completed")}
                    >
                      标记完成
                    </Button>
                  )}
                  {p.status !== "archived" && (
                    <Button
                      size="sm"
                      variant="ghost"
                      disabled={patchingID === p.id}
                      onClick={() => void patchStatus(p.id, "archived")}
                    >
                      归档
                    </Button>
                  )}
                </div>
              </CardContent>
            </Card>
          );
        })}
      </div>

      <Dialog open={createOpen} onOpenChange={setCreateOpen}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>新建渗透测试项目</DialogTitle>
            <DialogDescription>项目是 Owner 上下文的顶层容器：目标、委派与偏好都挂在项目下。</DialogDescription>
          </DialogHeader>
          <div className="flex flex-col gap-3">
            <div className="flex flex-col gap-1.5">
              <Label htmlFor="project-name">项目名（必填）</Label>
              <Input
                id="project-name"
                value={createName}
                onChange={(e) => setCreateName(e.target.value)}
                placeholder="如『某业务系统 Web 渗透』"
              />
            </div>
            <div className="flex flex-col gap-1.5">
              <Label htmlFor="project-desc">描述</Label>
              <Textarea
                id="project-desc"
                value={createDesc}
                onChange={(e) => setCreateDesc(e.target.value)}
                placeholder="授权范围、目标边界、交付口径…"
                rows={3}
              />
            </div>
          </div>
          <DialogFooter>
            <Button variant="outline" onClick={() => setCreateOpen(false)} disabled={submitting}>
              取消
            </Button>
            <Button onClick={() => void createProject()} disabled={submitting || !createName.trim()}>
              {submitting ? <Loader2Icon className="animate-spin" /> : null}
              创建
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </div>
  );
}
