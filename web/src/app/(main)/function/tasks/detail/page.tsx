"use client";

import * as React from "react";

import Link from "next/link";
import { useRouter, useSearchParams } from "next/navigation";

import {
  ArchiveIcon,
  ArrowLeftIcon,
  BrainIcon,
  CheckIcon,
  CircleAlertIcon,
  PauseIcon,
  PlayIcon,
  RefreshCwIcon,
  Undo2Icon,
} from "lucide-react";
import { toast } from "sonner";

import { StatusBadge } from "@/components/status-badge";
import { TaskLLMProfileChain } from "@/components/task-llm-profile-chain";
import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert";
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
  AlertDialogTrigger,
} from "@/components/ui/alert-dialog";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import {
  Popover,
  PopoverContent,
  PopoverDescription,
  PopoverHeader,
  PopoverTitle,
  PopoverTrigger,
} from "@/components/ui/popover";
import { Separator } from "@/components/ui/separator";
import { SidebarTrigger } from "@/components/ui/sidebar";
import { Spinner } from "@/components/ui/spinner";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip";
import { ApiError, api } from "@/lib/api";
import type { InterceptApprovalRow, LLMProfile, Task } from "@/lib/types";
import { visibleSetInterval } from "@/lib/visible-interval";

import { AssetsTab } from "./_tabs/assets-tab";
import { BizTab } from "./_tabs/biz-tab";
import { BroadcastTab } from "./_tabs/broadcast-tab";
import { CoverageGraphTab } from "./_tabs/coverage-graph-tab";
import { FindingsTab } from "./_tabs/findings-tab";
import { GovernanceTab } from "./_tabs/governance-tab";
import { GraphTab } from "./_tabs/graph-tab";
import { InterceptTab } from "./_tabs/intercept-tab";
import { OverviewTab } from "./_tabs/overview-tab";
import { ReportTab } from "./_tabs/report-tab";
import { RetestsTab } from "./_tabs/retests-tab";
import { SessionsTab } from "./_tabs/sessions-tab";

const TABS = [
  { value: "sessions", label: "会话" },
  { value: "overview", label: "总览" },
  { value: "graph", label: "探索链路" },
  { value: "broadcast", label: "播报板" },
  { value: "findings", label: "发现" },
  { value: "retests", label: "复测" },
  { value: "assets", label: "测试资产" },
  { value: "coverage", label: "资产覆盖图" },
  { value: "biz", label: "业务建模" },
  { value: "governance", label: "治理" },
  { value: "intercept", label: "拦截审批" },
  { value: "report", label: "报告" },
];

function taskProfileIDs(task: Task): string[] {
  if (task.llm_profile_ids && task.llm_profile_ids.length > 0) {
    return task.llm_profile_ids.map(String);
  }
  return task.llm_profile_id ? [String(task.llm_profile_id)] : [];
}

function TaskLLMControl({ task, profiles, onUpdated }: { task: Task; profiles: LLMProfile[]; onUpdated: () => void }) {
  const [open, setOpen] = React.useState(false);
  const [profileIDs, setProfileIDs] = React.useState<string[]>(() => taskProfileIDs(task));
  const [activeProfileID, setActiveProfileID] = React.useState(
    task.active_llm_profile_id ? String(task.active_llm_profile_id) : (taskProfileIDs(task)[0] ?? ""),
  );
  const [saving, setSaving] = React.useState(false);
  const popoverContentRef = React.useRef<HTMLDivElement>(null);

  const chain = taskProfileIDs(task);
  const exhausted = task.llm_failover_state === "chain_exhausted";
  // 任何状态都可以改链,终态也不例外:任务结束后主 Agent 对话仍走这条链,
  // 链上模型出问题时必须能换掉,否则已完成任务就没法继续交互。
  const terminal = ["done", "failed", "timeout"].includes(task.status);
  // A null active profile on an exhausted, non-empty chain is a persisted end
  // cursor. Keep the status display honest; choosing the first profile is only
  // the editor's reset draft and does not mean it is currently active.
  let activeID = chain[0] ?? "";
  if (exhausted) activeID = "";
  if (task.active_llm_profile_id) activeID = String(task.active_llm_profile_id);
  const activeProfile = profiles.find((profile) => profile.id === activeID);
  const currentLabel = exhausted
    ? "配置链已耗尽"
    : (activeProfile?.name ?? (activeID ? `配置 #${activeID}` : "跟随默认配置"));
  const activeIndex = chain.indexOf(activeID);
  const backupCount = activeIndex >= 0 ? Math.max(0, chain.length - activeIndex - 1) : 0;
  const currentTitle = [currentLabel, activeProfile?.model, backupCount > 0 ? `${backupCount} 个备用` : ""]
    .filter(Boolean)
    .join(" · ");
  let editorDescription = "调整顺序或当前配置后，将从下一次 LLM 调用开始生效。";
  if (terminal) editorDescription = "任务已结束，改动只影响后续的主 Agent 对话。";
  let saveLabel = "保存";
  if (exhausted) saveLabel = "保存并重置";
  if (saving) saveLabel = "保存中";

  const syncDraft = React.useCallback(() => {
    const next = taskProfileIDs(task);
    setProfileIDs(next);
    setActiveProfileID(task.active_llm_profile_id ? String(task.active_llm_profile_id) : (next[0] ?? ""));
  }, [task]);

  const handleOpenChange = (next: boolean) => {
    setOpen(next);
    if (next) syncDraft();
  };

  const handleProfileIDsChange = (next: string[]) => {
    setProfileIDs(next);
    setActiveProfileID((current) => (next.includes(current) ? current : (next[0] ?? "")));
  };

  const save = async () => {
    setSaving(true);
    try {
      const result = await api.updateTaskLLMProfiles(
        task.id,
        profileIDs.map(Number),
        activeProfileID ? Number(activeProfileID) : undefined,
      );
      if (result.switch_event) {
        toast.info(result.switch_event.summary, { id: `task-${task.id}-llm-${result.switch_event.seq}` });
      } else {
        toast.success(
          result.reopened_intents > 0
            ? `LLM 配置已更新，并恢复 ${result.reopened_intents} 条额度阻塞意图`
            : "LLM 配置已更新",
        );
      }
      setOpen(false);
      onUpdated();
    } catch (error) {
      toast.error(`更新失败：${(error as Error).message}`);
    } finally {
      setSaving(false);
    }
  };

  return (
    <Popover open={open} onOpenChange={handleOpenChange}>
      <PopoverTrigger asChild>
        <Button
          size="sm"
          variant={exhausted ? "destructive" : "outline"}
          aria-label="查看或切换任务 LLM 配置"
          title={currentTitle}
        >
          <BrainIcon data-icon="inline-start" />
          <span className="hidden max-w-36 truncate lg:inline">{currentLabel}</span>
          {backupCount > 0 && <span className="hidden text-muted-foreground xl:inline">+{backupCount}</span>}
        </Button>
      </PopoverTrigger>
      <PopoverContent ref={popoverContentRef} align="start" className="w-[min(28rem,calc(100vw-2rem))] gap-4 p-4">
        <PopoverHeader>
          <PopoverTitle>任务 LLM 配置链</PopoverTitle>
          <PopoverDescription>{editorDescription}</PopoverDescription>
        </PopoverHeader>

        {exhausted && (
          <Alert variant="destructive">
            <CircleAlertIcon />
            <AlertTitle>配置链额度已耗尽</AlertTitle>
            <AlertDescription>
              {task.llm_failover_reason ?? "所有已选配置均被判定为额度不足。保存配置链可重置故障状态。"}
            </AlertDescription>
          </Alert>
        )}

        <TaskLLMProfileChain
          profiles={profiles}
          value={profileIDs}
          onValueChange={handleProfileIDsChange}
          activeProfileId={activeProfileID}
          onActiveProfileChange={setActiveProfileID}
          inputId="task-llm-profiles"
          disabled={saving}
          portalContainer={popoverContentRef}
        />

        <div className="flex justify-end gap-2">
          <Button type="button" variant="outline" size="sm" onClick={() => setOpen(false)}>
            关闭
          </Button>
          <Button type="button" size="sm" onClick={save} disabled={saving}>
            {saving && <Spinner data-icon="inline-start" />}
            {saveLabel}
          </Button>
        </div>
      </PopoverContent>
    </Popover>
  );
}

function TaskDetailInner() {
  const router = useRouter();
  const searchParams = useSearchParams();
  const id = searchParams.get("id") ?? "";
  const [task, setTask] = React.useState<Task | null>(null);
  const [paused, setPaused] = React.useState(false);
  // 软截止可见化（0.15.42 A3）：旧版 drain 只表现为「卡住」，用户无从分辨。
  const [drained, setDrained] = React.useState(false);
  const [loaded, setLoaded] = React.useState(false);
  const [loadError, setLoadError] = React.useState<string | null>(null);
  const [tab, setTab] = React.useState("sessions");
  // 待办拦截项只在此处轮询一次，页面角标与会话 Tab 的待办提示共享同一份数据。
  // 快照按 id 绑定：切换任务当帧即视为空状态，杜绝上一任务数量/待办标记残留。
  const [interceptState, setInterceptState] = React.useState<{
    id: string;
    rows: InterceptApprovalRow[];
    error: string;
  }>({ id, rows: [], error: "" });
  const pendingIntercepts = interceptState.id === id ? interceptState.rows : [];
  const interceptErr = interceptState.id === id ? interceptState.error : "";
  const interceptPendingCount = pendingIntercepts.length;
  const interceptSeqRef = React.useRef(0);
  const [interceptTick, setInterceptTick] = React.useState(0);
  const [openExceptionCount, setOpenExceptionCount] = React.useState(0);
  const [openExceptionErr, setOpenExceptionErr] = React.useState("");
  const [exceptionTick, setExceptionTick] = React.useState(0);
  const exceptionErrToasted = React.useRef(false);
  const [profiles, setProfiles] = React.useState<LLMProfile[]>([]);
  const [profilesErr, setProfilesErr] = React.useState("");
  const [profilesTick, setProfilesTick] = React.useState(0);
  const [archiving, setArchiving] = React.useState(false);

  // biome-ignore lint/correctness/useExhaustiveDependencies: profilesTick 是显式重试触发器
  React.useEffect(() => {
    let alive = true;
    api
      .llmProfiles()
      .then((r) => {
        if (!alive) return;
        setProfiles(r);
        setProfilesErr("");
      })
      .catch((e) => {
        if (!alive) return;
        setProfiles([]);
        setProfilesErr(e instanceof Error ? e.message : String(e));
      });
    return () => {
      alive = false;
    };
  }, [profilesTick]);

  // D-12-W3：未处理异常角标（open 计数）。读取失败保留上次成功计数并显式报错，不伪装成「0 个异常」。
  // biome-ignore lint/correctness/useExhaustiveDependencies: exceptionTick 是显式重试触发器
  React.useEffect(() => {
    if (!id) {
      setOpenExceptionCount(0);
      setOpenExceptionErr("");
      exceptionErrToasted.current = false;
      return;
    }
    let active = true;
    api
      .controlCenterExceptions(id)
      .then((res) => {
        if (!active) return;
        setOpenExceptionCount(res?.total ?? 0);
        setOpenExceptionErr("");
        exceptionErrToasted.current = false;
      })
      .catch((e: unknown) => {
        if (!active) return;
        const msg = e instanceof Error ? e.message : String(e);
        setOpenExceptionErr(msg);
        // 首错 toast 一次；重试失败只更新角标上的错误态与提示。
        if (!exceptionErrToasted.current) {
          exceptionErrToasted.current = true;
          toast.error(`读取待处理异常失败：${msg}`);
        }
      });
    return () => {
      active = false;
    };
  }, [id, exceptionTick]);

  // 读失败记持久错误态并标注「拦截读取失败，状态未知」，不保留/冒充 0 或上一任务数量。
  // biome-ignore lint/correctness/useExhaustiveDependencies: interceptTick 是显式重试触发器
  React.useEffect(() => {
    if (!id) return;
    const seq = ++interceptSeqRef.current;
    let alive = true;
    const load = () =>
      api
        .interceptTask(id)
        .then((rows) => {
          if (!alive || interceptSeqRef.current !== seq) return;
          setInterceptState({ id, rows: rows.filter((r) => r.status === "pending"), error: "" });
        })
        .catch((e: unknown) => {
          if (!alive || interceptSeqRef.current !== seq) return;
          const msg = e instanceof Error ? e.message : String(e);
          setInterceptState({ id, rows: [], error: msg });
        });
    void load();
    const t = visibleSetInterval(load, 5000);
    return () => {
      alive = false;
      t();
    };
  }, [id, interceptTick]);

  const taskLoadInFlight = React.useRef<string | null>(null);
  const load = React.useCallback(() => {
    if (!id) {
      setTask(null);
      setLoaded(true);
      setLoadError(null);
      return;
    }
    if (taskLoadInFlight.current === id) return;
    taskLoadInFlight.current = id;
    setLoadError(null);
    Promise.all([api.task(id), api.stats(id).catch(() => null)])
      .then(([task, s]) => {
        if (taskLoadInFlight.current !== id) return;
        const base = { ...task };
        const at = s?.active_task;
        if (at) {
          base.in_flight = at.in_flight;
          base.goals_total = at.goals_total;
          base.goals_met = at.goals_met;
          base.engine_mode = s?.engine_mode ?? at.engine_mode;
          base.paused = at.paused;
          base.drained = at.drained;
        }
        setTask(base);
        setPaused(at?.paused ?? base.paused ?? false);
        setDrained(at?.drained ?? base.drained ?? false);
        setLoaded(true);
      })
      .catch((error: unknown) => {
        if (taskLoadInFlight.current !== id) return;
        if (error instanceof ApiError && error.status === 404) {
          // 只有 404 才表示任务确实已被删除、归档或不存在。
          setTask(null);
          setLoaded(true);
          setLoadError(null);
          return;
        }
        // 500/网络故障是加载失败，不是「任务不存在」：保留上次成功渲染的任务，
        // 首次进入时展示显式错误态与重试入口。
        setLoadError(
          error instanceof ApiError
            ? `HTTP ${error.status}：${error.message}`
            : (error as Error)?.message || String(error),
        );
      })
      .finally(() => {
        if (taskLoadInFlight.current === id) {
          taskLoadInFlight.current = null;
        }
      });
  }, [id]);
  React.useEffect(() => {
    load();
    const timer = visibleSetInterval(load, 5000);
    return () => timer();
  }, [load]);

  async function togglePause() {
    if (task && ["done", "failed", "timeout"].includes(task.status)) return;
    const next = !paused;
    try {
      const r = await api.controlTask(id, next ? "pause" : "resume");
      setPaused(next);
      if (next) {
        toast.success("已暂停探索");
        return;
      }
      // F1（方案 v9.2 §3.5）：恢复成功时后端带回 blocked 意图数。没有这个提示，
      // 恢复后 planner 只派新方向、blocked 尾巴原地不动，任务看着在跑实则空转
      // （2026-11-08 任务 #1 现场：18 个 blocked 意图无人认领）。一键带重跑。
      if ((r.blocked_intents ?? 0) > 0) {
        toast.success(`已恢复探索（发现 ${r.blocked_intents} 个被拦意图）`, {
          duration: 12000,
          action: {
            label: `重跑 ${r.blocked_intents} 个被拦意图`,
            onClick: () => {
              api
                .rerunBlocked(id)
                .then(() => toast.success("已重开全部被拦意图，等待 worker 认领"))
                .catch((e) => toast.error(`重跑失败：${(e as Error).message}`));
            },
          },
        });
      } else {
        toast.success("已恢复探索");
      }
    } catch (e) {
      // 409（终态/已暂停/删除中）等失败必须可见——此前静默，点了没反应也无从排查。
      toast.error(`操作失败：${(e as Error).message}`);
    }
  }

  // 解除软截止（0.15.42 A3）：人工直连 drain 移除——「软截止卡死」场景的
  // 确定性出口（旧版唯一解除通道是 auto 的 task_drain 工具，而监督环又对
  // drained 任务永久跳过，除重启外无解）。
  async function resumeDispatch() {
    if (!task) return;
    try {
      await api.taskDrain(task.id, false);
      toast.success("已恢复派发（planner/worker 会重新认领意图）");
      load();
    } catch (e) {
      toast.error(`恢复失败：${(e as Error).message}`);
    }
  }

  // C7：人工有序收尾（走完整 settle 时序，非硬杀）。
  const [settling, setSettling] = React.useState(false);
  async function settleOrderly() {
    if (!task || terminal) return;
    if (!window.confirm("有序收尾该任务？将停止派发新意图、等在跑 worker 收尾后判定终态（非硬取消）。")) return;
    setSettling(true);
    try {
      await api.settleTask(id);
      toast.success("已触发有序收尾：任务将走完整收尾时序");
      load();
    } catch (e) {
      toast.error(`收尾失败：${(e as Error).message}`);
    } finally {
      setSettling(false);
    }
  }

  async function archiveTask() {
    if (!task || archiving) return;
    setArchiving(true);
    try {
      await api.archiveTask(task.id);
      toast.success("任务已加入归档队列");
      router.push("/function/tasks");
    } catch (error) {
      toast.error(`归档失败：${(error as Error).message}`);
      setArchiving(false);
    }
  }

  if (!task) {
    if (loadError) {
      return (
        <div className="flex flex-1 flex-col items-center justify-center gap-3 p-10 text-center">
          <p className="text-destructive">
            加载任务 {id} 失败：{loadError}
          </p>
          <div className="flex items-center gap-2">
            <Button variant="outline" onClick={() => load()}>
              <RefreshCwIcon data-icon="inline-start" /> 重试
            </Button>
            <Button asChild variant="outline">
              <Link href="/function/tasks">
                <ArrowLeftIcon /> 返回任务列表
              </Link>
            </Button>
          </div>
        </div>
      );
    }
    return (
      <div className="flex flex-1 flex-col items-center justify-center gap-3 p-10 text-center">
        <p className="text-muted-foreground">{loaded ? `任务 ${id} 已被删除、归档或不存在` : "加载中…"}</p>
        {loaded && (
          <Button asChild variant="outline">
            <Link href="/function/tasks">
              <ArrowLeftIcon /> 返回任务列表
            </Link>
          </Button>
        )}
      </div>
    );
  }

  const completed = task.status === "done";
  const terminal = ["done", "failed", "timeout"].includes(task.status);
  const archiveLifecycleEligible = terminal || paused || task.status === "paused";
  const canArchive = archiveLifecycleEligible && !task.archive_blocked_by_task_id;
  let archiveDisabledReason = task.queued ? "排队中的任务必须先暂停" : "运行中的任务必须先暂停";
  if (archiveLifecycleEligible && task.archive_blocked_by_task_id) {
    archiveDisabledReason = `任务被未归档任务 #${task.archive_blocked_by_task_id} 直接继承，请先归档依赖任务`;
  }
  const engineMode = paused ? "paused" : (task.engine_mode ?? "idle");
  let controlVariant: "default" | "secondary" | "outline" = "outline";
  let controlIcon = <PauseIcon data-icon="inline-start" />;
  let controlLabel = "暂停";
  if (terminal) {
    controlVariant = "secondary";
    controlIcon = <CheckIcon data-icon="inline-start" />;
    controlLabel = completed ? "已完成" : "已结束";
  } else if (paused) {
    controlVariant = "default";
    controlIcon = <PlayIcon data-icon="inline-start" />;
    controlLabel = "恢复";
  }
  const archiveTrigger = (
    <Button
      size="icon-sm"
      variant="ghost"
      disabled={!canArchive || archiving}
      aria-label={canArchive ? "归档任务" : archiveDisabledReason}
    >
      {archiving ? <Spinner /> : <ArchiveIcon />}
    </Button>
  );

  return (
    <Tabs value={tab} onValueChange={setTab} className="flex flex-1 flex-col gap-0">
      {/* Top fixed area */}
      <header className="sticky top-0 z-10 flex flex-col gap-2 border-b bg-background/95 px-4 py-2.5 backdrop-blur lg:px-6">
        <div className="flex items-center gap-2">
          <SidebarTrigger className="-ml-1" />
          <Button asChild variant="ghost" size="icon" className="size-7">
            <Link href="/function/tasks">
              <ArrowLeftIcon />
            </Link>
          </Button>
          <h1 className="min-w-0 flex-1 truncate font-semibold text-sm" title={task.name || task.description}>
            {task.name || task.description}
          </h1>
          <code className="hidden rounded bg-muted px-1.5 py-0.5 font-mono text-muted-foreground text-xs sm:inline">
            {task.id}
          </code>
          <Separator orientation="vertical" className="mx-1 hidden h-4 sm:block" />
          <TaskLLMControl task={task} profiles={profiles} onUpdated={load} />
          <StatusBadge domain={terminal ? "task" : "engine"} value={terminal ? task.status : engineMode} dot />
          {openExceptionErr && (
            <Badge
              variant="outline"
              className="gap-1 border-destructive/40 text-destructive"
              title={`读取待处理异常失败：${openExceptionErr}；计数为上次成功读取的结果，不代表 0 个异常`}
            >
              <CircleAlertIcon className="size-3" />
              异常数读取失败
              <button type="button" className="underline" onClick={() => setExceptionTick((n) => n + 1)}>
                重试
              </button>
            </Badge>
          )}
          {openExceptionCount > 0 ? (
            <Link href="/control-center">
              <Badge variant="destructive" className="cursor-pointer">
                {openExceptionCount} 个待处理异常
              </Badge>
            </Link>
          ) : null}
          {interceptErr && (
            <Badge
              variant="outline"
              className="gap-1 border-destructive/40 text-destructive"
              title={`拦截读取失败，状态未知：${interceptErr}`}
            >
              <CircleAlertIcon className="size-3" />
              拦截读取失败，状态未知
              <button type="button" className="underline" onClick={() => setInterceptTick((n) => n + 1)}>
                重试
              </button>
            </Badge>
          )}
          {/* 软截止可见化（0.15.42 A3）：徽章 + 一键恢复派发 */}
          {drained && !terminal && (
            <>
              <Badge variant="secondary" className="border-amber-500/40 text-amber-600 dark:text-amber-400">
                软截止中
              </Badge>
              <Button size="sm" variant="outline" onClick={() => void resumeDispatch()}>
                <Undo2Icon data-icon="inline-start" /> 恢复派发
              </Button>
            </>
          )}
          {canArchive ? (
            <AlertDialog>
              <AlertDialogTrigger asChild>{archiveTrigger}</AlertDialogTrigger>
              <AlertDialogContent>
                <AlertDialogHeader>
                  <AlertDialogTitle>归档任务 #{task.id}？</AlertDialogTitle>
                  <AlertDialogDescription>
                    任务图谱、关联记录、独占资产与流量、工作文件和 LLM
                    历史将压缩到冷存储。归档完成后可在任务列表的“已归档”页还原。
                  </AlertDialogDescription>
                </AlertDialogHeader>
                <AlertDialogFooter>
                  <AlertDialogCancel>取消</AlertDialogCancel>
                  <AlertDialogAction onClick={() => void archiveTask()}>确认归档</AlertDialogAction>
                </AlertDialogFooter>
              </AlertDialogContent>
            </AlertDialog>
          ) : (
            <Tooltip>
              <TooltipTrigger asChild>
                <span className="inline-flex">{archiveTrigger}</span>
              </TooltipTrigger>
              <TooltipContent>{archiveDisabledReason}</TooltipContent>
            </Tooltip>
          )}
          <Button size="sm" variant={controlVariant} onClick={togglePause} disabled={terminal}>
            {controlIcon}
            {controlLabel}
          </Button>
          {!terminal && (
            <Button size="sm" variant="outline" onClick={() => void settleOrderly()} disabled={settling}>
              {settling ? <Spinner /> : null}
              有序收尾
            </Button>
          )}
        </div>
        {profilesErr && (
          <Alert variant="destructive" className="py-2">
            <CircleAlertIcon />
            <AlertTitle className="text-sm">LLM 配置链列表加载失败</AlertTitle>
            <AlertDescription className="flex flex-wrap items-center gap-2 text-xs">
              <span>{profilesErr}；当前配置选择可能不完整，不代表任务未绑定配置。</span>
              <Button size="sm" variant="outline" onClick={() => setProfilesTick((n) => n + 1)}>
                <RefreshCwIcon data-icon="inline-start" /> 重试
              </Button>
            </AlertDescription>
          </Alert>
        )}
        {loadError && (
          <Alert variant="destructive" className="py-2">
            <CircleAlertIcon />
            <AlertTitle className="text-sm">刷新任务状态失败</AlertTitle>
            <AlertDescription className="flex flex-wrap items-center gap-2 text-xs">
              <span>{loadError}；当前展示上次成功读取的状态。</span>
              <Button size="sm" variant="outline" onClick={() => load()}>
                <RefreshCwIcon data-icon="inline-start" /> 重试
              </Button>
            </AlertDescription>
          </Alert>
        )}
        <p className="truncate text-muted-foreground text-xs">{task.goal}</p>
        {/* H1：scope 未配置横幅——seed 解析不出目标时任务会以空范围跑，必须显性可见。
            一键登记入口 = 资产 tab（在那里挂资产/关联公司范围，登记后后端自动消横幅）。 */}
        {task.scope_configured === false && (
          <Alert className="py-2">
            <CircleAlertIcon />
            <AlertTitle className="text-sm">scope 未配置</AlertTitle>
            <AlertDescription className="text-xs">
              创建任务时未能从描述/目标解析出目标资产，任务正在以空范围运行（多数动作会被范围闸拦下）。
              前往「资产」页登记资产或关联公司范围，登记后横幅自动消除。
            </AlertDescription>
          </Alert>
        )}
        {/* Tabs */}
        <div className="no-scrollbar min-w-0 overflow-x-auto">
          <TabsList variant="default" className="min-w-max">
            {TABS.map((t) => (
              <TabsTrigger key={t.value} value={t.value}>
                {t.label}
                {t.value === "intercept" && !interceptErr && interceptPendingCount > 0 && (
                  <span className="ml-1.5 inline-flex h-4 min-w-[16px] items-center justify-center rounded-full bg-amber-500 px-1 font-semibold text-[10px] text-white leading-none">
                    {interceptPendingCount > 99 ? "99+" : interceptPendingCount}
                  </span>
                )}
              </TabsTrigger>
            ))}
          </TabsList>
        </div>
      </header>

      {/* Tab content */}
      <div className="flex-1 p-4 lg:p-6">
        <TabsContent value="sessions" className="mt-0">
          <SessionsTab taskId={id} pendingIntercepts={pendingIntercepts} />
        </TabsContent>
        <TabsContent value="overview" className="mt-0">
          <OverviewTab key={id ?? ""} taskId={id} />
        </TabsContent>
        <TabsContent value="graph" className="mt-0">
          <GraphTab key={id ?? ""} taskId={id} />
        </TabsContent>
        <TabsContent value="broadcast" className="mt-0">
          <BroadcastTab key={id ?? ""} taskId={id} />
        </TabsContent>
        <TabsContent value="findings" className="mt-0">
          <FindingsTab key={id ?? ""} taskId={id} />
        </TabsContent>
        <TabsContent value="retests" className="mt-0">
          <RetestsTab key={id ?? ""} taskId={id} />
        </TabsContent>
        <TabsContent value="assets" className="mt-0">
          <AssetsTab key={id ?? ""} taskId={id} />
        </TabsContent>
        <TabsContent value="coverage" className="mt-0">
          <CoverageGraphTab taskId={id} coverageEnabled={task?.coverage_enabled !== false} />
        </TabsContent>
        <TabsContent value="biz" className="mt-0">
          <BizTab taskId={id} />
        </TabsContent>
        <TabsContent value="governance" className="mt-0">
          <GovernanceTab key={id} taskId={id} />
        </TabsContent>
        <TabsContent value="intercept" className="mt-0">
          <InterceptTab taskId={id} />
        </TabsContent>
        <TabsContent value="report" className="mt-0">
          <ReportTab taskId={id} />
        </TabsContent>
      </div>
    </Tabs>
  );
}

// useSearchParams must sit under a Suspense boundary for static export.
export default function TaskDetailPage() {
  return (
    <React.Suspense fallback={null}>
      <TaskDetailInner />
    </React.Suspense>
  );
}
