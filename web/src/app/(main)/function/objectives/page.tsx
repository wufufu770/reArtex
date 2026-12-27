"use client";

// J-02（0.15.220）目标追踪页：目标列表 + 判定标准展示 + 人工状态流转。
// met 不是随手可点：先调 POST /api/personal/objectives/{id}/evaluate 判定
// （C-05 goal_met 闸门口径），不满足即报错、不写库；服务端 PATCH met 会重跑
// 同一判定，前端提示只是第一道门。unmet / abandoned 是人工保守方向，直接流转。

import * as React from "react";

import { ListChecksIcon, Loader2Icon, PlusIcon, RefreshCwIcon } from "lucide-react";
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

// ── 契约类型（与 db.PersonalObjective / server/personal_api.go 对齐）─────────

type PersonalObjectiveRow = {
  id: number;
  project_id: number;
  title: string;
  criterion: string;
  status: string; // open | met | unmet | abandoned（库 CHECK 兜底）
  created_at: string;
  updated_at: string;
};

type PersonalProjectBrief = {
  id: number;
  name: string;
  status: string;
};

function normalizeObjective(raw: unknown): PersonalObjectiveRow | null {
  const o = (raw ?? {}) as Partial<PersonalObjectiveRow>;
  if (typeof o.id !== "number" || typeof o.project_id !== "number" || typeof o.title !== "string" || !o.title) {
    return null;
  }
  return {
    id: o.id,
    project_id: o.project_id,
    title: o.title,
    criterion: typeof o.criterion === "string" ? o.criterion : "",
    status: typeof o.status === "string" ? o.status : "open",
    created_at: typeof o.created_at === "string" ? o.created_at : "",
    updated_at: typeof o.updated_at === "string" ? o.updated_at : "",
  };
}

const OBJ_STATUS_META: Record<string, { label: string; className: string }> = {
  open: { label: "进行中", className: "border-sky-500/50 bg-sky-500/10 text-sky-600" },
  met: { label: "已达成", className: "border-emerald-500/50 bg-emerald-500/10 text-emerald-600" },
  unmet: { label: "未达成", className: "border-destructive/50 bg-destructive/10 text-destructive" },
  abandoned: { label: "已放弃", className: "border-muted-foreground/40 bg-muted/30 text-muted-foreground" },
};

const OBJ_FILTERS = [
  { value: "", label: "全部" },
  { value: "open", label: "进行中" },
  { value: "met", label: "已达成" },
  { value: "unmet", label: "未达成" },
  { value: "abandoned", label: "已放弃" },
];

type MetCheck = { satisfied: boolean; reason: string };

export default function ObjectivesPage() {
  const [projects, setProjects] = React.useState<PersonalProjectBrief[]>([]);
  const [projectID, setProjectID] = React.useState(0);
  const [objectives, setObjectives] = React.useState<PersonalObjectiveRow[]>([]);
  const [loading, setLoading] = React.useState(true);
  const [error, setError] = React.useState("");
  const [statusFilter, setStatusFilter] = React.useState("");
  const [busyID, setBusyID] = React.useState(0);
  const [createOpen, setCreateOpen] = React.useState(false);
  const [newTitle, setNewTitle] = React.useState("");
  const [newCriterion, setNewCriterion] = React.useState("");
  const [submitting, setSubmitting] = React.useState(false);

  // 项目切换与卸载后作废旧请求，避免旧项目响应覆盖新视图与 mutations 用错 project_id。
  const projectIDRef = React.useRef(0);
  const projectSeqRef = React.useRef(0);
  const projectsSeqRef = React.useRef(0);
  const initSeqRef = React.useRef(0);
  const aliveRef = React.useRef(true);

  React.useEffect(() => {
    aliveRef.current = true;
    return () => {
      aliveRef.current = false;
      projectSeqRef.current += 1;
      projectsSeqRef.current += 1;
      initSeqRef.current += 1;
    };
  }, []);

  const loadProjects = React.useCallback(async () => {
    const seq = ++projectsSeqRef.current;
    const r = await http<{ projects: unknown[] }>("/personal/projects");
    const briefs = r.projects
      .map((raw) => {
        const p = (raw ?? {}) as Partial<PersonalProjectBrief>;
        if (typeof p.id !== "number" || typeof p.name !== "string") return null;
        return {
          id: p.id,
          name: p.name,
          status: typeof p.status === "string" ? p.status : "active",
        } satisfies PersonalProjectBrief;
      })
      .filter((p): p is PersonalProjectBrief => p !== null);
    if (!aliveRef.current || seq !== projectsSeqRef.current) return briefs;
    setProjects(briefs);
    return briefs;
  }, []);

  const loadProject = React.useCallback(async (pid: number) => {
    const seq = ++projectSeqRef.current;
    setLoading(true);
    setError("");
    try {
      if (!pid) {
        setObjectives([]);
        return;
      }
      const r = await http<{ objectives: unknown[] }>(
        `/personal/objectives?project_id=${encodeURIComponent(String(pid))}`,
      );
      if (!aliveRef.current || seq !== projectSeqRef.current || pid !== projectIDRef.current) return;
      setObjectives(r.objectives.map(normalizeObjective).filter((o): o is PersonalObjectiveRow => o !== null));
    } catch (e) {
      if (!aliveRef.current || seq !== projectSeqRef.current || pid !== projectIDRef.current) return;
      const msg =
        e instanceof ApiError ? `加载失败（HTTP ${e.status}）：${e.message}` : `加载失败：${(e as Error).message}`;
      setError(msg);
    } finally {
      if (aliveRef.current && seq === projectSeqRef.current) setLoading(false);
    }
  }, []);

  React.useEffect(() => {
    const seq = ++initSeqRef.current;
    void (async () => {
      try {
        const briefs = await loadProjects();
        if (!aliveRef.current || seq !== initSeqRef.current) return;
        if (briefs.length > 0) {
          projectIDRef.current = briefs[0].id;
          setProjectID(briefs[0].id);
          await loadProject(briefs[0].id);
        } else {
          setObjectives([]);
          setLoading(false);
        }
      } catch (e) {
        if (!aliveRef.current || seq !== initSeqRef.current) return;
        const msg =
          e instanceof ApiError ? `加载失败（HTTP ${e.status}）：${e.message}` : `加载失败：${(e as Error).message}`;
        setError(msg);
        setLoading(false);
      }
    })();
  }, [loadProjects, loadProject]);

  const switchProject = async (pid: number) => {
    initSeqRef.current += 1;
    projectIDRef.current = pid;
    setProjectID(pid);
    setObjectives([]);
    await loadProject(pid);
  };

  const patchStatus = async (o: PersonalObjectiveRow, status: string) => {
    setBusyID(o.id);
    try {
      if (status === "met") {
        // 先判定（dry-run），不满足就停在提示、不写库；服务端还有第二道闸。
        const check = await http<MetCheck>(`/personal/objectives/${o.id}/evaluate`, { method: "POST" });
        if (!check.satisfied) {
          toast.error(`不能标已达成：${check.reason}`);
          return;
        }
      }
      await http(`/personal/objectives/${o.id}`, { method: "PATCH", body: JSON.stringify({ status }) });
      toast.success(status === "met" ? "目标已达成（判定通过）" : "状态已更新");
      await loadProject(projectIDRef.current);
    } catch (e) {
      const msg =
        e instanceof ApiError ? `流转失败（HTTP ${e.status}）：${e.message}` : `流转失败：${(e as Error).message}`;
      toast.error(msg);
    } finally {
      setBusyID(0);
    }
  };

  const createObjective = async () => {
    const pid = projectIDRef.current;
    if (!pid) {
      toast.error("先选择一个渗透测试项目");
      return;
    }
    if (!newTitle.trim()) {
      toast.error("目标标题必填");
      return;
    }
    if (!newCriterion.trim()) {
      toast.error("criterion 必填（目标必须有可验证的判定标准）");
      return;
    }
    setSubmitting(true);
    try {
      await http("/personal/objectives", {
        method: "POST",
        body: JSON.stringify({ project_id: pid, title: newTitle.trim(), criterion: newCriterion.trim() }),
      });
      toast.success("目标已创建");
      setCreateOpen(false);
      setNewTitle("");
      setNewCriterion("");
      await loadProject(projectIDRef.current);
    } catch (e) {
      const msg =
        e instanceof ApiError ? `创建失败（HTTP ${e.status}）：${e.message}` : `创建失败：${(e as Error).message}`;
      toast.error(msg);
    } finally {
      setSubmitting(false);
    }
  };

  const projectName = (pid: number) => projects.find((p) => p.id === pid)?.name ?? `项目 ${pid}`;
  const filtered = objectives.filter((o) => !statusFilter || o.status === statusFilter);
  const firstLoad = loading && !error && objectives.length === 0 && projectID !== 0;

  return (
    /* 视口绑定（0.17.88）：页面不再被长列表拉长，目标列表区内滚；外层 wrapper
       已有 padding，页面级 p-* 系重复双内缩，随本收口一并去掉（同 assets 模式）。 */
    <div className="flex h-[calc(100vh-6rem)] min-h-0 flex-col gap-4">
      <div>
        <PersonalNav current="objectives" />
      </div>
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <h1 className="font-semibold text-xl">渗透测试目标</h1>
          <p className="text-muted-foreground text-sm">
            目标挂在项目下，criterion 是可验证的判定标准。「已达成」必须过判定（关联任务的可核验目标全部达成），
            模型不能直接改状态。
          </p>
        </div>
        <div className="flex items-center gap-2">
          <Button
            size="sm"
            variant="outline"
            onClick={() => void loadProject(projectIDRef.current)}
            disabled={loading || !projectID}
          >
            {loading ? <Loader2Icon className="animate-spin" /> : <RefreshCwIcon />}
            刷新
          </Button>
          <Button size="sm" onClick={() => setCreateOpen(true)} disabled={!projectID}>
            <PlusIcon />
            新建目标
          </Button>
        </div>
      </div>

      <div className="flex flex-wrap items-center gap-2">
        <span className="text-muted-foreground text-xs">项目</span>
        <select
          aria-label="选择渗透测试项目"
          className="h-8 rounded-md border bg-transparent px-2 text-sm"
          value={projectID || ""}
          onChange={(e) => void switchProject(Number(e.target.value))}
        >
          {projects.length === 0 && <option value="">（暂无渗透测试项目）</option>}
          {projects.map((p) => (
            <option key={p.id} value={p.id}>
              {p.name}
            </option>
          ))}
        </select>
        <div className="ml-4 flex items-center gap-2">
          {OBJ_FILTERS.map((f) => (
            <Button
              key={f.value}
              size="sm"
              variant={statusFilter === f.value ? "default" : "outline"}
              onClick={() => setStatusFilter(f.value)}
            >
              {f.label}
            </Button>
          ))}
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
            <Button size="sm" variant="outline" onClick={() => void loadProject(projectID)}>
              重试
            </Button>
          </CardContent>
        </Card>
      )}

      {!firstLoad && !error && filtered.length === 0 && (
        <Card>
          <CardContent className="flex flex-col items-center gap-2 py-12 text-muted-foreground text-sm">
            <ListChecksIcon className="size-6" />
            {projectID === 0 ? "先在上方选择一个渗透测试项目" : "该项目暂无符合条件的目标"}
          </CardContent>
        </Card>
      )}

      {/* 目标列表视口内滚动（0.17.88） */}
      <div className="flex min-h-0 flex-1 flex-col gap-3 overflow-y-auto pr-1">
        {filtered.map((o) => {
          const meta = OBJ_STATUS_META[o.status] ?? OBJ_STATUS_META.open;
          return (
            <Card key={o.id}>
              <CardContent className="flex flex-col gap-2">
                <div className="flex flex-wrap items-start justify-between gap-2">
                  <div className="min-w-0 flex-1">
                    <div className="flex items-center gap-2">
                      <span className="truncate font-medium" title={o.title}>
                        {o.title}
                      </span>
                      <Badge className={meta.className}>{meta.label}</Badge>
                    </div>
                    <div className="mt-1 text-muted-foreground text-xs">
                      所属项目：{projectName(o.project_id)} · 判定标准：
                      <span className={cn(o.criterion ? "text-foreground" : "text-destructive")}>
                        {o.criterion || "（缺失——不可标已达成）"}
                      </span>
                    </div>
                  </div>
                  <div className="flex flex-wrap items-center gap-2">
                    {o.status !== "met" && (
                      <Button
                        size="sm"
                        variant="outline"
                        disabled={busyID === o.id}
                        onClick={() => void patchStatus(o, "met")}
                      >
                        标已达成
                      </Button>
                    )}
                    {o.status !== "unmet" && o.status !== "open" && (
                      <Button
                        size="sm"
                        variant="ghost"
                        disabled={busyID === o.id}
                        onClick={() => void patchStatus(o, "unmet")}
                      >
                        标未达成
                      </Button>
                    )}
                    {o.status !== "abandoned" && (
                      <Button
                        size="sm"
                        variant="ghost"
                        disabled={busyID === o.id}
                        onClick={() => void patchStatus(o, "abandoned")}
                      >
                        放弃
                      </Button>
                    )}
                    {o.status !== "open" && (
                      <Button
                        size="sm"
                        variant="ghost"
                        disabled={busyID === o.id}
                        onClick={() => void patchStatus(o, "open")}
                      >
                        重开
                      </Button>
                    )}
                  </div>
                </div>
              </CardContent>
            </Card>
          );
        })}
      </div>

      <Dialog open={createOpen} onOpenChange={setCreateOpen}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>新建目标</DialogTitle>
            <DialogDescription>
              目标挂在「{projectID ? projectName(projectID) : "—"}」下；判定标准必填——达成与否要能被核验。
            </DialogDescription>
          </DialogHeader>
          <div className="flex flex-col gap-3">
            <div className="flex flex-col gap-1.5">
              <Label htmlFor="objective-title">目标标题（必填）</Label>
              <Input
                id="objective-title"
                value={newTitle}
                onChange={(e) => setNewTitle(e.target.value)}
                placeholder="如『拿到域控凭据』"
              />
            </div>
            <div className="flex flex-col gap-1.5">
              <Label htmlFor="objective-criterion">判定标准 criterion（必填）</Label>
              <Textarea
                id="objective-criterion"
                value={newCriterion}
                onChange={(e) => setNewCriterion(e.target.value)}
                placeholder="如『域管凭据落库且复测确认』"
                rows={3}
              />
            </div>
          </div>
          <DialogFooter>
            <Button variant="outline" onClick={() => setCreateOpen(false)} disabled={submitting}>
              取消
            </Button>
            <Button
              onClick={() => void createObjective()}
              disabled={submitting || !newTitle.trim() || !newCriterion.trim()}
            >
              {submitting ? <Loader2Icon className="animate-spin" /> : null}
              创建
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </div>
  );
}
