// Real backend client. /api/* is proxied to the Go backend (next.config rewrites).
// Returns the domain types in lib/types.ts. Shapes match the backend handlers;
// a few fields the backend serializes differently (e.g. created_at as a unix int)
// are passed through and formatted at the call site.

import type { ChatMention } from "@/lib/chat-mentions";
import { MOCK } from "@/lib/mock/enabled";
import { mockHandle } from "@/lib/mock/handler";
import type {
  Session,
  SessionCreateInput,
  SessionMember,
  SessionMessage,
  SessionMessageInput,
  SessionPatchInput,
  SessionRole,
} from "@/lib/session-types";
import type {
  ActiveFindingRetest,
  Activity,
  Agent,
  AgentDetail,
  AgentTrigger,
  AmberMemoryHit,
  AmberMemoryItem,
  ArchiveBatchItem,
  AskTimeoutConfig,
  AskTimeoutConfigUpdate,
  Asset,
  AssetInterceptRule,
  AssetInterceptRuleInput,
  Audit,
  AuditChainVerification,
  AuditEventsPage,
  BatchCategoryItem,
  BatchControlItem,
  BizDiffRow,
  BizGraphData,
  ChatAttachment,
  CommandRecord,
  Company,
  CompanyScopeMutation,
  CompanyScopeRule,
  Conversation,
  ConvTokenSummary,
  CoverageAssetRefs,
  CoverageGap,
  CoverageGraphData,
  DeleteTaskOptions,
  DeleteTaskResult,
  DeviceCapture,
  DeviceRow,
  Edge,
  EdgeCoverage,
  EdgeMethodology,
  EdgeTaskOverview,
  EgressGovernanceState,
  EvidenceBodyPreview,
  ExplorationNodePage,
  ExplorationNodeQuery,
  Finding,
  FindingAssetTree,
  FindingDeepenResponse,
  FindingGroupsPage,
  FindingQuery,
  FindingRetest,
  FindingStats,
  FindingStatus,
  FindingsPage,
  FindingTraffic,
  FindingTrafficDetail,
  IntentAsset,
  IntentConflict,
  InterceptApprovalFilter,
  InterceptApprovalRow,
  InterceptDetail,
  InterceptPending,
  InterceptRule,
  JudgeConfig,
  JudgeUsage,
  LegacyNode,
  LLMCheckResult,
  LLMModelMeta,
  LLMPoolStatus,
  LLMProfile,
  LLMRecordDetail,
  LLMRecordItem,
  LLMRetryOverride,
  LLMRetryPolicy,
  LLMTask,
  LLMVendorPreset,
  LoopMetrics,
  MCPServer,
  MCPTool,
  MemoryEntry,
  MiniappAuditResult,
  MiniprogramArtifact,
  MiniprogramAudit,
  MiniprogramToken,
  MissingSkill,
  MitmFlowsPage,
  MitmStatus,
  ModelTokenStat,
  NotificationChannel,
  NotificationDelivery,
  NotificationFilter,
  NotificationMeta,
  NotifyTeamRoute,
  NotifyTeamsOverview,
  ReplayFlow,
  ReportCandidate,
  ReportFull,
  ReportMeta,
  ReportSettings,
  ReportTemplate,
  RerateCandidate,
  RoleModelView,
  SelfEvolveStatus,
  SessionTokenUsage,
  Settings,
  Severity,
  ShadowDiff,
  SkillCall,
  SkillItem,
  SodCategory,
  SodCategoryAction,
  SodCategoryFallback,
  SodCategorySuggestion,
  SodCircuit,
  SodDecision,
  SodFeed,
  SodHookChain,
  SodManualOverrideRow,
  SodMergedGateMode,
  SodReviewItem,
  SSProject,
  SSTask,
  Stats,
  Strategy,
  StrategyDecision,
  StrategyDetail,
  StrategyPinDecision,
  StrategyPinQueue,
  StrategyProposal,
  StrategyProposalDecision,
  StrategyState,
  Task,
  TaskArchive,
  TaskArchivePage,
  TaskAssetMutation,
  TaskAssetScopeMutation,
  TaskCategory,
  TaskConstraint,
  TaskEscalationProposal,
  TaskGoal,
  TaskGovernance,
  TaskLLMResolutions,
  TaskNode,
  TaskScopeRow,
  TaskTemplate,
  ThinkingCapability,
  TokenTotal,
  TokenUsage,
  Tool,
  ToolStat,
  TrafficDetail,
  TrafficEvidenceRef,
  TrafficEvidenceRole,
  TrafficHost,
  TrafficResp,
  TrafficStorageStatus,
  UpdateCheck,
  UsageStats,
  VetoExport,
  WebfuzzReplayResult,
  WorkspaceFile,
  WorkspaceListing,
} from "@/lib/types";

function getToken(): string | null {
  if (typeof window === "undefined") return null;
  return localStorage.getItem("artex_token");
}

// ApiError 带 HTTP 状态码。
//
// 为什么需要它：有的后端用 404 表达「这个东西存在但没配置」，而不是「读不到」。
// 没有状态码时只能靠错误文案猜，猜错就把「没配」报成「挂了」。
export class ApiError extends Error {
  readonly status: number;

  constructor(status: number, message: string) {
    super(message);
    this.name = "ApiError";
    this.status = status;
  }
}

// httpRequest 统一 /api/* 的鉴权与错误解析（401 跳登录、非 2xx 抛 ApiError 带后端 error 文案）。
// http() 与非 JSON 响应下载（如 reportDownload）共用这条链，避免各自手写 fetch 漏鉴权/吞错误。
export async function httpRequest(path: string, init?: RequestInit): Promise<Response> {
  const token = getToken();
  const r = await fetch(`/api${path}`, {
    ...init,
    headers: {
      ...(init?.body ? { "Content-Type": "application/json" } : {}),
      ...(token ? { Authorization: `Bearer ${token}` } : {}),
      ...(init?.headers as Record<string, string> | undefined),
    },
  });
  if (r.status === 401) {
    const onLogin = typeof window !== "undefined" && window.location.pathname === "/login";
    if (typeof window !== "undefined" && !onLogin) {
      localStorage.removeItem("artex_token");
      const secure = typeof window !== "undefined" && window.location.protocol === "https:" ? "; Secure" : "";
      // biome-ignore lint/suspicious/noDocumentCookie: 登出时清理 artex_token cookie
      document.cookie = `artex_token=; path=/; max-age=0; SameSite=Lax${secure}`;
      window.location.href = "/login";
    }
    // 登录页的 401 表示用户名/密码错误；必须用 ApiError 让调用方按状态码分流，
    // 且不得在当前 /login 自重定向重载抹掉错误态。
    throw new ApiError(401, onLogin ? "用户名或密码错误" : "未授权");
  }
  if (!r.ok) {
    const fallback = `${init?.method ?? "GET"} ${path}: ${r.status}`;
    let message = fallback;
    try {
      const payload = (await r.json()) as { error?: unknown };
      if (typeof payload.error === "string" && payload.error.trim()) {
        message = payload.error.trim();
      }
    } catch {
      // Keep the status-based fallback for empty or non-JSON error responses.
    }
    throw new ApiError(r.status, message);
  }
  return r;
}

export async function http<T>(path: string, init?: RequestInit): Promise<T> {
  if (MOCK) return mockHandle<T>(init?.method ?? "GET", path, init?.body ?? null);
  const r = await httpRequest(path, init);
  if (r.status === 204) return undefined as T;
  return r.json();
}

// 超限正文在 /api/traffic/exchange 与项目 flow 详情里只留 8 KiB 预览，
// 末尾附 "…[truncated] @blob sha256:<hash> (len=...)"。完整正文需凭 hash 走 blob 端点。
const BLOB_MARKER_RE = /@blob sha256:([0-9a-f]{64})/i;
// 浏览器单次完整取回上限：避免把几十 MiB 的 blob 一次性塞进 DOM 或内存。
export const BLOB_FETCH_LIMIT = 64 * 1024 * 1024;

export function extractBlobHash(raw: string | null | undefined): string | null {
  const m = BLOB_MARKER_RE.exec(raw ?? "");
  return m ? m[1] : null;
}

// 把「首行 + 头 + 空行 + 预览正文 + @blob 指针」的截断报文还原成「头 + 完整正文」。
export function replaceTruncatedBody(raw: string, fullBody: string): string {
  const nl = raw.includes("\r\n") ? "\r\n" : "\n";
  const lines = raw.split(/\r?\n/);
  const separator = lines.indexOf("");
  const head = separator >= 0 ? `${lines.slice(0, separator + 1).join(nl)}${nl}` : "";
  return `${head}${fullBody}`;
}

async function fetchBlob(path: string, hash: string, taskId: number): Promise<Blob> {
  const r = await httpRequest(`${path}?hash=${encodeURIComponent(hash)}&task_id=${encodeURIComponent(String(taskId))}`);
  const declared = Number(r.headers.get("Content-Length"));
  const limitMiB = BLOB_FETCH_LIMIT / 1024 / 1024;
  if (Number.isFinite(declared) && declared > BLOB_FETCH_LIMIT) {
    throw new Error(`完整正文 ${(declared / 1024 / 1024).toFixed(1)} MiB 超过浏览器 ${limitMiB} MiB 上限`);
  }
  const blob = await r.blob();
  if (blob.size > BLOB_FETCH_LIMIT) {
    throw new Error(`完整正文 ${(blob.size / 1024 / 1024).toFixed(1)} MiB 超过浏览器 ${limitMiB} MiB 上限`);
  }
  return blob;
}

// sseUrl builds a URL for Server-Sent Events streams.
//
// Production (static export / Docker): the Go backend serves the web UI *and* the
// SSE streams on the same port, so we default to a same-origin (relative) URL.
// This is what makes reverse-proxy deploys work: a page loaded from
// https://<domain>/ connects to https://<domain>/api/..., which the proxy forwards
// to the backend — no need to expose :8787 publicly. Hardcoding :8787 here used to
// break exactly that (https://<domain>:8787/... is unreachable when only 443 is open).
//
// Dev (next dev): SSE must NOT go through the Next.js `/api` rewrite — that proxy
// buffers the streamed response, so event frames never reach the browser (the
// EventSource opens but receives 0 messages). So in dev only we connect straight
// to the Go backend on :8787, whose CORS is open.
//
// Override either default with NEXT_PUBLIC_SSE_BASE (set it to "" to force same-origin).
// 凭据绝不进 ?token= query（会落访问日志、Referer 与浏览器历史）：同源生产由
// EventSource 自动携带 lib/auth.ts 写入的 artex_token cookie，后端 extractToken
// 已支持该 cookie。保留跨源 NEXT_PUBLIC_SSE_BASE / dev :8787 仅作兼容路径，
// 风险：EventSource 不能自定义头，跨源不发 cookie（后端 CORS 为 * 且无
// Allow-Credentials），因此该路径会 401；请通过同源反向代理接入，勿用 query token 绕过。
// mockReport returns a canned Markdown report for the demo.
function mockReport(_task?: string): string {
  return `# ARTEX 渗透测试报告 — Acme Corp

## 概览
- 范围：acme.com（含 www / admin / api / shop / vpn 子域）
- 已确认发现：6 项（高危 3 · 中危 3 · 低危 2）
- 引擎模式：exploring

## 关键发现
1. **[高] 后台默认口令** admin.acme.com admin/admin123 → 可完全接管后台。
2. **[高] SQL 注入** www.acme.com/search?q= → 可读取 acme_prod 库。
3. **[高] IDOR** api.acme.com/v1/orders?id= → 可越权读取他人订单（含手机号/地址）。
4. **[中] 反射型 XSS**、**暴露 .git 源码**、**登录无速率限制**。

## 建议
- 后台强制改密 + 启用 MFA、封禁默认口令。
- search 接口参数化查询、输出编码。
- API 增加对象级授权校验（IDOR）、更换强 JWT 密钥。

> （demo）本报告由 mock 数据生成，仅用于界面演示。`;
}

export function sseUrl(path: string): string {
  const base =
    process.env.NEXT_PUBLIC_SSE_BASE ??
    (process.env.NODE_ENV !== "production" && typeof window !== "undefined"
      ? `${window.location.protocol}//${window.location.hostname}:8787`
      : "");
  return `${base}${path}`;
}

const get = <T>(p: string) => http<T>(p);
const post = <T>(p: string, body?: unknown) =>
  http<T>(p, { method: "POST", body: body ? JSON.stringify(body) : undefined });
const put = <T>(p: string, body?: unknown) =>
  http<T>(p, { method: "PUT", body: body ? JSON.stringify(body) : undefined });
const patch = <T>(p: string, body?: unknown) =>
  http<T>(p, { method: "PATCH", body: body ? JSON.stringify(body) : undefined });
const del = <T>(p: string, body?: unknown) =>
  http<T>(p, { method: "DELETE", body: body ? JSON.stringify(body) : undefined });

// Go serializes nil slices as JSON null — coerce to [].
const arr = <T>(x: T[] | null | undefined): T[] => x ?? [];
const tq = (task?: string, sep: "?" | "&" = "?") => (task ? `${sep}task=${encodeURIComponent(task)}` : "");

// findingFilterParams 把发现页的筛选条件序列化成 query string。列表 / 分组 /
// 资产树 / 导出共用同一份,新增筛选项只改这里(后端也只解析这一份)。
function findingFilterParams(q: Omit<FindingQuery, "page" | "pageSize">): URLSearchParams {
  const p = new URLSearchParams();
  if (q.severity && q.severity !== "all") p.set("severity", q.severity);
  if (q.status && q.status !== "all") p.set("status", q.status);
  if (q.vulnclass && q.vulnclass !== "all") p.set("vulnclass", q.vulnclass);
  if (q.task && q.task !== "all") p.set("task_id", q.task); // 0.15.43：逗号多值 = 多任务合并（后端 where 支持）
  if (q.query?.trim()) p.set("q", q.query.trim());
  if (q.sort) p.set("sort", q.sort);
  if (q.assetScope) p.set("asset_scope", q.assetScope);
  return p;
}

function interceptPageQuery(page: number, size: number, filter: InterceptApprovalFilter) {
  const query = new URLSearchParams({ page: String(page), size: String(size) });
  if (filter.status) query.set("status", filter.status);
  if (filter.decision_source) query.set("decision_source", filter.decision_source);
  if (filter.decision_kind) query.set("decision_kind", filter.decision_kind);
  return query.toString();
}

// RC-1 报告生成选项；findingIds 仅在严格子集时传（空/全选省略）。
export type ReportGenerateOptions = {
  title?: string;
  templateId?: number;
  findingIds?: number[];
  confirmedOnly?: boolean;
  locale?: string;
  format?: string;
  client?: string;
};

// ---- 后端已实现能力的前端类型（与 server/ 对应 handler 逐字段核对）----
export type ControlCenterActionReceipt = {
  ok: boolean;
  task_id: string;
  action: string;
  actor: string;
  audit_id?: string;
  audit_recorded: boolean;
};

export type ControlCenterProfileReceipt = {
  ok?: boolean;
  task_id?: string;
  level?: string;
  version?: number;
  error?: string;
  current_level?: string;
  current_version?: number;
};

export type FindingRenderImage = {
  id: number;
  finding_id: number;
  kind: "annotation" | "attachment_page" | string;
  side: string;
  snapshot_id: string;
  summary: string;
  hash: string;
  width: number;
  height: number;
  size: number;
  page: number;
  source_name: string;
  created_at: string;
};

export type FindingAnnotationWireItem = {
  side?: string;
  from?: number;
  to?: number;
  text?: string;
  json?: string;
};

export type FindingAnnotationRequest = {
  snapshot_id: string;
  side: "request" | "response";
  summary?: string;
  step_index?: number;
  annotations?: FindingAnnotationWireItem[];
};

export type FindingAttachmentItem = {
  id: number;
  task_id?: number | null;
  finding_id: number;
  name: string;
  sha256: string;
  size: number;
  kind: string;
  converted: boolean;
  convert_error?: string;
  created_at: string;
  pages?: FindingRenderImage[];
};

export type MonitorRepoItem = {
  id: number;
  repo_url: string;
  branch: string;
  github_base_url: string;
  auth_ref: string;
  enabled: boolean;
  last_seen_sha: string;
  created_by: string;
  created_at: string;
};

export const api = {
  // 后端应用版本号（release 时由 ldflags 注入，默认 "dev"）。
  health: () => get<{ ok: boolean; service: string; version: string }>("/health"),

  // ---- auth ----
  authStatus: () => get<{ initialized: boolean }>("/auth/status"),
  login: (username: string, password: string) => post<{ token: string }>("/auth/login", { username, password }),
  initPassword: (password: string) => post<{ token: string }>("/auth/init", { password }),
  changePassword: (oldPassword: string, newPassword: string) =>
    post<{ ok: boolean }>("/auth/change-password", { old_password: oldPassword, new_password: newPassword }),

  // ---- tasks ----
  tasks: (filter?: { difficulty?: string; grade?: string }) => {
    const query = new URLSearchParams();
    if (filter?.difficulty && filter.difficulty !== "all") query.set("difficulty", filter.difficulty);
    if (filter?.grade && filter.grade !== "all") query.set("grade", filter.grade);
    const qs = query.toString();
    return get<{ tasks: Task[]; active: string }>(`/tasks${qs ? `?${qs}` : ""}`).then((r) => ({
      tasks: arr(r.tasks),
      active: r.active ?? "",
    }));
  },
  task: (id: string) => get<Task>(`/tasks/${encodeURIComponent(id)}`),
  // J-05（0.15.223）：进度/结果总结——GET 读面 + PATCH 人工编辑文案。
  taskSummary: (id: string) =>
    get<{
      task_id: number;
      status: string;
      terminal: boolean;
      progress?: {
        plan_total: number;
        plan_completed: number;
        findings_total: number;
        findings_pending: number;
        findings_confirmed: number;
        findings_by_severity: Record<string, number> | null;
        delegation_blocked: boolean;
        budget: { used: number; limit: number; used_pct: number };
      } | null;
      result?: {
        grade: string;
        grade_summary: string;
        goals_met: number;
        goals_total: number;
        findings_total: number;
        findings_verified: number;
        top_severity: string;
        top_impact: number;
        retest_reproduced: number;
        retest_fixed: number;
        retest_inconclusive: number;
      } | null;
      headline: string;
      llm_rejected: boolean;
      edited_by: string;
    }>(`/tasks/${encodeURIComponent(id)}/summary`),
  editTaskSummary: (id: string, headline: string) => patch(`/tasks/${encodeURIComponent(id)}/summary`, { headline }),
  createTask: (input: {
    name?: string;
    categoryId?: number;
    description: string;
    goal: string;
    llmProfileIds?: number[];
    sourceTaskIds?: string[];
    companyIds?: number[];
    timeoutSeconds?: number;
    seedFirstIntent?: boolean;
    planHeartbeatSeconds?: number;
    coverageEnabled?: boolean;
    interceptRules?: AssetInterceptRuleInput[];
    difficulty?: string; // 执行档位（0.15.17）：auto=文本启发式判定
    mode?: string;
    taskExecutionMode?: string; // 资源模式覆盖；空=跟随难度。不是上面的 mode
    engagementProfile?: string; // 任务授权面（0.15.26）：默认 authorized_active
    executionDepth?: string; // AUTO 执行深度（AUTO-06）；空=省略=AUTO 判定，给值=用户锁定
    executionTopology?: string; // AUTO 执行拓扑；空=省略=AUTO 解析，给值=用户锁定
  }) =>
    post<Task>("/tasks", {
      name: input.name ?? "",
      category_id: input.categoryId ?? null,
      description: input.description,
      goal: input.goal,
      llm_profile_ids: input.llmProfileIds ?? [],
      source_task_ids: input.sourceTaskIds ?? [],
      company_ids: input.companyIds ?? [],
      timeout_seconds: input.timeoutSeconds ?? 0,
      seed_first_intent: input.seedFirstIntent ?? false,
      plan_heartbeat_seconds: input.planHeartbeatSeconds ?? 0, // 0 = 后端归一到默认 600(10min)
      coverage_enabled: input.coverageEnabled ?? true, // 默认开;false=关闭资产覆盖度功能
      intercept_rules: input.interceptRules ?? [], // 任务级资产拦截规则
      difficulty: input.difficulty ?? "", // auto=后端文本启发式判定
      mode: input.mode ?? "",
      task_execution_mode: input.taskExecutionMode ?? "",
      engagement_profile: input.engagementProfile ?? "", // 省略=authorized_active
      // AUTO 档位（AUTO-06 契约）：省略字段=交 AUTO 判定；空串不发，
      // 发 "" 会被后端按非法值 400，绝不能把「交判定」写显式值。
      ...(input.executionDepth ? { execution_depth: input.executionDepth } : {}),
      ...(input.executionTopology ? { execution_topology: input.executionTopology } : {}),
    }),
  patchTaskExecutionMode: (id: string, mode: string) => patch<Task>(`/tasks/${id}`, { task_execution_mode: mode }),
  taskCategories: () => get<{ categories: TaskCategory[] }>("/task-categories").then((r) => arr(r.categories)),
  renameTask: (id: string, name: string) => patch<Task>(`/tasks/${id}`, { name }),
  pinTask: (id: string, pinned: boolean) => patch<Task>(`/tasks/${id}`, { pinned }),
  createTaskCategory: (name: string) => post<TaskCategory>("/task-categories", { name }),
  renameTaskCategory: (id: number, name: string) => patch<TaskCategory>(`/task-categories/${id}`, { name }),
  deleteTaskCategory: (id: number) => del<{ deleted: number }>(`/task-categories/${id}`),
  updateTaskCategory: (taskId: string, categoryId?: number) =>
    patch<Task>(`/tasks/${taskId}/category`, { category_id: categoryId ?? null }),
  // categoryId 省略/undefined = 移出分类（后端收到 null）
  updateTasksCategory: (taskIds: string[], categoryId?: number) =>
    post<{ items: BatchCategoryItem[]; category: TaskCategory | null }>("/tasks/category/batch", {
      task_ids: taskIds,
      category_id: categoryId ?? null,
    }),
  taskTemplates: () => get<{ templates: TaskTemplate[] }>("/task-templates").then((r) => arr(r.templates)),
  createTaskTemplate: (
    input: Pick<TaskTemplate, "name" | "description" | "goal" | "category_id" | "intercept_rules">,
  ) => post<TaskTemplate>("/task-templates", input),
  updateTaskTemplate: (
    id: number,
    input: Partial<Pick<TaskTemplate, "name" | "description" | "goal" | "category_id" | "intercept_rules">>,
  ) => patch<TaskTemplate>(`/task-templates/${id}`, input),
  deleteTaskTemplate: (id: number) => del<{ deleted: number }>(`/task-templates/${id}`),
  updateTaskLLMProfiles: (id: string, llmProfileIds: number[], activeLLMProfileId?: number) =>
    put<{
      id: string;
      llm_profile_ids: number[];
      active_llm_profile_id?: number;
      llm_failover_state: string;
      reopened_intents: number;
      switch_event?: Activity;
    }>(`/tasks/${id}/llm`, {
      llm_profile_ids: llmProfileIds,
      active_llm_profile_id: activeLLMProfileId ?? null,
    }),
  deleteTask: (id: string, options: DeleteTaskOptions) => del<DeleteTaskResult>(`/tasks/${id}`, options),
  // C7 人工有序收尾：走完整 settle 时序落终态（区别于硬 cancel）。
  settleTask: (id: string) => post<{ ok: boolean }>(`/tasks/${id}/settle`, {}),
  // 软截止人工直连面（0.15.42 A2a）：drain=true 停派新意图；false 恢复派发。
  // 旧版唯一解除通道是 auto 的 task_drain 工具，而监督环又跳过 drained 任务
  // ——一旦 drain 除重启外无解（v0.15.11 实锤）。本端点是确定性人工出口。
  taskDrain: (id: string, drain: boolean, reason?: string) =>
    post<{ ok: boolean; task_id: string; drained: boolean }>(`/tasks/${id}/drain`, { drain, reason }),
  controlTask: (id: string, action: "pause" | "resume") =>
    post<{ id: string; paused: boolean; queued: boolean; status: string; blocked_intents?: number }>(
      `/tasks/${id}/control`,
      { action },
    ),
  controlTasksBatch: (taskIds: string[], action: "pause" | "resume") =>
    post<{ items: BatchControlItem[] }>("/tasks/control/batch", { task_ids: taskIds, action }),
  deleteTasksBatch: (taskIds: string[], options?: Partial<DeleteTaskOptions>) =>
    post<{ items: { id: string; ok: boolean; error?: string; result?: DeleteTaskResult }[] }>("/tasks/delete/batch", {
      task_ids: taskIds,
      ...(options ?? {}),
    }),
  taskArchives: (input?: { page?: number; size?: number; q?: string; state?: string }) => {
    const query = new URLSearchParams();
    query.set("page", String(input?.page ?? 1));
    query.set("size", String(input?.size ?? 20));
    if (input?.q) query.set("q", input.q);
    if (input?.state) query.set("state", input.state);
    return get<TaskArchivePage>(`/task-archives?${query.toString()}`).then((response) => ({
      ...response,
      items: arr(response.items),
    }));
  },
  taskArchive: (id: number) => get<TaskArchive>(`/task-archives/${id}`),
  archiveTask: (id: string) => post<TaskArchive>(`/tasks/${id}/archive`),
  archiveTasks: (taskIds: string[]) =>
    post<{ items: ArchiveBatchItem[] }>("/tasks/archive/batch", { task_ids: taskIds }),
  restoreTaskArchive: (id: number) => post<TaskArchive>(`/task-archives/${id}/restore`),
  restoreTaskArchives: (archiveIds: number[]) =>
    post<{ items: ArchiveBatchItem[] }>("/task-archives/restore/batch", { archive_ids: archiveIds }),
  deleteTaskArchive: (id: number) => del<TaskArchive>(`/task-archives/${id}`),
  deleteTaskArchives: (archiveIds: number[]) =>
    post<{ items: ArchiveBatchItem[] }>("/task-archives/delete/batch", { archive_ids: archiveIds }),
  controlIntent: (
    taskId: string,
    intentId: string,
    action: "pause" | "resume" | "cancel",
    reason?: string,
    // cancel 专用:soft(默认,假删除,意图置 deleted + 记删除原因)| hard(真删除,级联移除独占子孙)。
    mode?: "soft" | "hard",
  ) =>
    post<{
      id: number;
      state: "paused" | "open" | "deleted" | "";
      deleted?: { intents: number; facts: number; findings: number; activities: number };
    }>(`/tasks/${taskId}/intents/${intentId}/control`, { action, reason: reason ?? "", mode: mode ?? "soft" }),
  sendWorkerMessage: (taskId: string, intentId: string, message: string, requestId: string) =>
    post<{
      id: number;
      state: "running";
      accepted: true;
      request_id: string;
    }>(`/tasks/${taskId}/intents/${intentId}/messages`, { message, request_id: requestId }),
  // 三档干预（0.15.16）：运行中的意图免暂停直达。steer=下一个动作前改道（默认）；
  // barge_in=立即打断当前执行并自动续跑；follow_up=本轮收尾时注入，不打断节奏。
  taskSteer: (taskId: string, intentId: string, message: string, mode: "steer" | "barge_in" | "follow_up") =>
    post<{ ok: boolean; task_id: string; intent_id: number; mode: string }>(`/tasks/${taskId}/steer`, {
      intent_id: Number(intentId),
      message,
      mode,
    }),
  // 执行档位（0.15.17）：难度×模式矩阵，只调请求级推理强度与资源帽（缓存安全，
  // system/tools 不动）。difficulty/mode 传 auto 按任务书文本自动判定。
  executionProfile: (taskId: string) =>
    get<{
      profile: {
        difficulty: string;
        mode: string;
        reasoning_effort: string;
        context_window_cap_k: number;
        hard_token_budget: number;
      };
      auto_scaling: boolean;
      engagement_profile: string; // 任务授权面（0.15.26）：authorized_active|passive_recon|strict_manual
      options: { difficulties: string[]; modes: string[]; engagement_profiles: string[] };
    }>(`/tasks/${taskId}/execution-profile`),
  patchExecutionProfile: (taskId: string, body: { difficulty?: string; mode?: string; engagement_profile?: string }) =>
    patch<{
      ok: boolean;
      task_id: string;
      profile: { difficulty: string; mode: string; reasoning_effort: string };
      engagement_profile: string;
    }>(`/tasks/${taskId}/execution-profile`, body),
  // 运行档位（D-03-W3，0.15.144）：治理裁决档 L1/L2/L3——动作自动/升级人工/直接
  // 拒绝的口径，与执行档位（上面 execution-profile，请求级推理强度）不同面。
  // 乐观锁：改档必须带 version（GET 读当前版本）；409 回带 current_*。
  // flag（run_profile_l2l3_enabled）关时 L2/L3 只落库留审计，effective_level 恒 L1。
  runProfile: (taskId: string) =>
    get<{
      task_id: string;
      level: string;
      version: number;
      is_default: boolean;
      flag_enabled: boolean;
      effective_level: string;
      created_by: string;
      updated_by: string;
      budget_tokens?: number;
      max_concurrency?: number;
    }>(`/tasks/${taskId}/profile`),
  setRunProfile: (taskId: string, body: { level: string; version: number }) =>
    post<{
      ok: boolean;
      task_id: string;
      old_level: string;
      level: string;
      version: number;
      flag_enabled: boolean;
      effective_level: string;
      current_level?: string;
      current_version?: number;
      error?: string;
    }>(`/tasks/${taskId}/profile`, body),
  taskLLMResolution: (id: string) => get<TaskLLMResolutions>(`/tasks/${id}/llm/resolution`),
  // 重跑一条没跑成功的意图(blocked/exhausted/stopped)：置回 open，worker 会重新认领、从头再跑。
  rerunIntent: (taskId: string, intentId: string) =>
    post<{ id: string; reopened: number }>(`/tasks/${taskId}/intents/${intentId}/rerun`),
  // 批量重跑本任务全部 blocked 意图（一次网络/LLM 断连导致多条 blocked 时一键全部重试）。
  rerunBlocked: (taskId: string) => post<{ id: string; reopened: number }>(`/tasks/${taskId}/intents/rerun-blocked`),
  // ---- stats ----
  stats: (task?: string) => get<Stats>(`/stats${tq(task)}`),
  // 资产测试覆盖度(粗估，供参考)：范围内资产被 fact 碰过的占比 + 按类型的 总数/已测。
  taskCoverage: (id: string) =>
    get<{
      enabled: boolean; // 资产覆盖度功能是否开启；false 时其余字段为零值
      scope_rows: number;
      denominator: number;
      tested: number;
      pct: number | null;
      by_type: { type: string; total: number; tested: number }[];
    }>(`/tasks/${id}/coverage`),
  // 资产覆盖图：范围内全部资产 + 连接用的根域名/公司节点，含 tested/in_scope。
  taskCoverageGraph: (id: string) => get<CoverageGraphData>(`/tasks/${id}/coverage-graph`),
  // ---- 业务建模（第三张图）× 偏锋探索（合并施工）----
  // 业务图（按公司；task_id 可选=按任务范围读）。
  bizGraph: (companyID: number, taskID?: number, layer?: string) =>
    get<BizGraphData>(
      `/business-graph?company_id=${companyID}${taskID ? `&task_id=${taskID}` : ""}${layer ? `&layer=${layer}` : ""}`,
    ),
  // L-05（0.15.243）业务建模图一键导出 OpenAPI 3.0（yaml 默认/json）。JWT 不能
  // 挂在下载链接上——fetch+blob+anchor（与 mitmDownloadCA 同手法）；文件名
  // reartex-openapi-<公司>-<日期>.<ext>。
  bizOpenAPIExport: async (companyID: number, taskID: number | undefined, format: "yaml" | "json") => {
    const token = getToken();
    const q = new URLSearchParams({ company_id: String(companyID), format });
    if (taskID) q.set("task_id", String(taskID));
    const r = await fetch(`/api/business-graph/export?${q.toString()}`, {
      headers: token ? { Authorization: `Bearer ${token}` } : {},
    });
    if (!r.ok) throw new Error(`OpenAPI 导出失败: ${r.status}`);
    const blob = await r.blob();
    const objUrl = URL.createObjectURL(blob);
    const a = document.createElement("a");
    a.href = objUrl;
    const date = new Date().toISOString().slice(0, 10);
    a.download = `reartex-openapi-${companyID}-${date}.${format}`;
    document.body.appendChild(a);
    a.click();
    a.remove();
    URL.revokeObjectURL(objUrl);
  },
  // 双层差异清单（0.14.4：wstg/stride 前缀筛选 + offset 分页 + suggest_close
  // 建议关差——派生意图产生了 confirmed 高危 finding）。
  bizDiffs: (params: {
    company_id?: number;
    task_id?: number;
    status?: string;
    severity?: string;
    wstg?: string;
    stride?: string;
    offset?: number;
    limit?: number;
  }) => {
    const q = new URLSearchParams();
    if (params.company_id) q.set("company_id", String(params.company_id));
    if (params.task_id) q.set("task_id", String(params.task_id));
    if (params.status) q.set("status", params.status);
    if (params.severity) q.set("severity", params.severity);
    if (params.wstg) q.set("wstg", params.wstg);
    if (params.stride) q.set("stride", params.stride);
    if (params.offset) q.set("offset", String(params.offset));
    if (params.limit) q.set("limit", String(params.limit));
    return get<{ diffs: BizDiffRow[]; total: number; offset: number }>(`/business-graph/diffs?${q.toString()}`);
  },
  // 人工裁决一条差异（confirmed/false_positive/open），写审计链。
  bizDiffDecision: (diffID: number, status: string, reason: string) =>
    post<{ ok: boolean }>(`/business-graph/diffs/${diffID}/decision`, { status, reason }),
  // 批量人工裁决（0.14.4）：一次审计落账；逐条容错（failed 回传）。
  bizDiffBatchDecision: (ids: number[], status: string, reason: string) =>
    post<{ ok: boolean; applied: number[]; failed: number[] }>("/business-graph/diffs/batch-decision", {
      ids,
      status,
      reason,
    }),
  // 任务维度的业务图 + 摘要（任务详情 tab 用）。
  taskBizGraph: (id: string) =>
    get<BizGraphData & { summary: { design_nodes: number; behavior_nodes: number; open_diffs: number } }>(
      `/tasks/${id}/biz-graph`,
    ),
  // 偏锋格点覆盖与判据进度 + stop_reason 统计（M8 评测口径数据源）。
  taskEdgeCoverage: (id: string) =>
    get<EdgeCoverage & { stop_stats: Record<string, number> }>(`/tasks/${id}/edge-coverage`),
  // 小程序 token 池（清单面：标签+指纹，无凭据内容）。
  mpTokens: (taskId: number, appId?: string) =>
    get<{ tokens: MiniprogramToken[] }>(`/miniprogram/tokens?task_id=${taskId}${appId ? `&app_id=${appId}` : ""}`),
  // 保存/轮换 token（有主密钥走加密，无则明文过渡列；encrypted 如实回传）。
  mpTokenSave: (p: { task_id: number; app_id: string; label: string; value: string; scope?: string }) =>
    post<{ ok: boolean; fingerprint: string; encrypted?: boolean }>("/miniprogram/tokens", p),
  // 主密钥配置状态（0.13.2 加密告知面：未配置时 token 池明文落库）。
  mpEncryptionStatus: () => get<{ master_key_configured: boolean }>("/miniprogram/encryption"),
  // 删除 token。
  mpTokenDelete: (id: number) => del<{ ok: boolean }>(`/miniprogram/tokens/${id}`),
  // 记忆治理（X4+X2：host-only；promote 先过三门评估，409=缺哪门的确定性清单）。
  memoryEntries: (state = "", limit = 50, offset = 0) =>
    get<{ entries: MemoryEntry[]; total: number; limit: number; offset: number }>(
      `/memory/entries?state=${encodeURIComponent(state)}&limit=${limit}&offset=${offset}`,
    ),
  memoryPromote: (id: number, actor: string, reason: string) =>
    post<{ ok: boolean }>(`/memory/entries/${id}/promote`, { actor, reason }),
  memoryRetire: (id: number, actor: string, reason: string) =>
    post<{ ok: boolean }>(`/memory/entries/${id}/retire`, { actor, reason }),
  // 意图冲突仲裁（0.14.1/0.14.2：检测确定性 + arbiter 调研判定；重开=人工覆盖
  // 或新事实，理由必填写审计链）。
  intentConflicts: (taskId: string, state = "") =>
    get<{ conflicts: IntentConflict[]; total: number }>(
      `/intents/conflicts?task_id=${taskId}${state ? `&state=${state}` : ""}`,
    ),
  intentConflictReopen: (id: number, reason: string) =>
    post<{ ok: boolean }>(`/intents/conflicts/${id}/reopen`, { reason }),
  // 覆盖缺口（0.14.3：链接到任务但无 open 意图锚的资产；对账在调度器重扫轮）。
  coverageGaps: (taskId: string, state = "") =>
    get<{ gaps: CoverageGap[]; total: number }>(`/tasks/${taskId}/gaps${state ? `?state=${state}` : ""}`),
  coverageGapClose: (taskId: string, gid: number, reason: string) =>
    post<{ ok: boolean }>(`/tasks/${taskId}/gaps/${gid}/close`, { reason }),
  // 报告生成器（0.14.5 批次四：确定性拼装初稿；终审人工）。
  // F-07（0.15.182）：templateId 指定 Markdown 模板，渲染失败服务端回退默认拼装。
  // RC-1：可选 finding_ids / confirmed_only / locale / format（locale/format 仅透传，
  // 由后端接收但暂不落库）；保留旧版位置参数调用 (taskId, title?, templateId?)。
  reportGenerate: (taskId: number, options?: string | ReportGenerateOptions, legacyTemplateId?: number) => {
    const o: ReportGenerateOptions =
      typeof options === "string" ? { title: options, templateId: legacyTemplateId } : (options ?? {});
    return post<{
      ok: boolean;
      report_id: number;
      title: string;
      findings: number;
      diffs: number;
      template_rendered?: boolean;
      format?: string;
      locale?: string;
      artifact_sha256?: string;
    }>("/reports/generate", {
      task_id: taskId,
      title: o.title ?? "",
      ...(o.templateId ? { template_id: o.templateId } : {}),
      ...(o.findingIds?.length ? { finding_ids: o.findingIds } : {}),
      ...(o.confirmedOnly ? { confirmed_only: true } : {}),
      ...(o.locale ? { locale: o.locale } : {}),
      ...(o.format ? { format: o.format } : {}),
      ...(o.client ? { client: o.client } : {}),
    });
  },
  // 存量重评（E1-7：确定性规则出候选；默认 dry-run，apply=true 才落库）。
  findingsRerate: (taskId: number | null, apply: boolean) =>
    post<{ items: RerateCandidate[]; count: number; applied: number; apply: boolean }>("/exploration/findings/rerate", {
      task_id: taskId,
      apply,
    }),
  // 全任务 token 总量（W9，按探索聚合）与调度循环指标（M3）。
  llmTotals: () =>
    get<{
      totals: Record<
        string,
        {
          worker?: string;
          input_tokens: number;
          output_tokens: number;
          cache_read_tokens?: number;
          cache_write_tokens?: number;
        }
      >;
    }>("/llm/totals"),
  loopMetrics: () => get<LoopMetrics>("/metrics/loop"),
  // 解包产物目录（artifacts/miniprogram/）。
  mpArtifacts: () => get<{ apps: MiniprogramArtifact[] }>("/miniprogram/artifacts"),
  // K-11（0.15.237）小程序解包+八类静态审计。OSV 是唯一出网步（osv 显式
  // 开启才走；失败在结果 osv_error 如实透出，不谎报「无漏洞」）。
  mpUnpack: (appId: string, data: Blob) =>
    http<{ app_id: string; files: string[] }>(`/miniprogram/unpack?app_id=${encodeURIComponent(appId)}`, {
      method: "POST",
      body: data,
      headers: { "Content-Type": "application/octet-stream" },
    }),
  mpAudit: (app_id: string, osv: boolean) =>
    post<{ id: number; result: MiniappAuditResult }>(`/miniprogram/audit`, { app_id, osv }),
  mpAudits: (appId: string) =>
    get<{ audits: MiniprogramAudit[] }>(`/miniprogram/audits?app_id=${encodeURIComponent(appId)}`),
  // 运行时地址（内嵌浏览器面板的数据面；部署配置，agent 不可改）。
  mpRuntime: () => get<{ url: string }>("/miniprogram/runtime"),
  mpRuntimeSet: (url: string) => put<{ ok: boolean }>("/miniprogram/runtime", { url }),
  // 任务级宿主授权集合（桌面控制闸门第五分支的判定依据）。
  taskHostTargets: (id: string) => get<{ targets: string[] }>(`/tasks/${id}/host-targets`),
  taskSetHostTargets: (id: string, targets: string[]) => put<{ ok: boolean }>(`/tasks/${id}/host-targets`, { targets }),
  // 方法论注册表（偏锋总览页）。
  edgeMethodologies: () => get<{ methodologies: EdgeMethodology[] }>("/edge/methodologies"),
  // 偏锋任务总览（判据进度 + stop 统计）。
  edgeTasks: () => get<{ tasks: EdgeTaskOverview[] }>("/edge/tasks"),
  // 偏锋运行交互（0.15.2：直接布置任务 + 人工停止；与 edge_run 工具同宿主链）。
  edgeRun: (goal: string, description: string, methodologyId?: string) =>
    post<{ ok: boolean; task_id: number; run_id: number }>("/edge/run", {
      goal,
      description,
      methodology_id: methodologyId ?? "",
    }),
  edgeStop: (taskId: string | number) => post<{ ok: boolean; run_id: number }>(`/edge/tasks/${taskId}/stop`, {}),
  // 方法论配置（0.14.7/0.15.2：内置=启停/排序覆盖；custom=全量）。
  edgeMethodologyPut: (id: string, body: Partial<EdgeMethodology> & { enabled: boolean; priority: number }) =>
    put<{ ok: boolean; source: string }>(`/edge/methodologies/${id}`, { id, ...body }),
  edgeMethodologyDelete: (id: string) => del<{ ok: boolean; restored_default?: boolean }>(`/edge/methodologies/${id}`),
  // 方法论配置导出/导入（偏锋方法论页）：导出内置全量+自定义 JSON，导入逐条过注册期校验。
  edgeMethodologiesExport: () =>
    get<{ methodologies: EdgeMethodology[]; version: number }>("/edge/methodologies/export"),
  edgeMethodologiesImport: (methodologies: EdgeMethodology[]) =>
    post<{ ok: boolean; applied: string[]; rejected: string[] }>("/edge/methodologies/import", { methodologies }),
  // 全局 llm_usage 聚合（仪表盘新版 token 视图）：按 profile 总量 + 按天分桶。
  usageStats: (days = 365) => get<UsageStats>(`/tokens/usage?days=${days}`),
  // ---- 目标管理（总览）----
  // 本任务全部目标（text/vulnclass/state）。
  taskGoals: (id: string) =>
    get<{ goals: TaskGoal[] | null }>(`/tasks/${id}/goals`).then((response) => ({ goals: arr(response.goals) })),
  // 人工新增目标：写入图谱并通知 planner、复活任务。
  addGoal: (id: string, text: string, vulnclass?: string) =>
    post<TaskGoal>(`/tasks/${id}/goals`, { text, vulnclass: vulnclass ?? "" }),
  // 人工修改目标文本（及 vulnclass）：通知 planner「由 old 变为 new」、复活任务。
  updateGoal: (id: string, goalId: string, text: string, vulnclass?: string) =>
    patch<TaskGoal>(`/tasks/${id}/goals/${goalId}`, { text, vulnclass: vulnclass ?? "" }),
  // 人工删除目标（硬删除）：通知 planner，删除不复活任务。
  deleteGoal: (id: string, goalId: string) => del<{ ok: boolean }>(`/tasks/${id}/goals/${goalId}`),

  // ---- 操作约束管理（总览）----
  // 本任务全部操作约束（allow/deny）。
  taskConstraints: (id: string) =>
    get<{ constraints: TaskConstraint[] | null }>(`/tasks/${id}/constraints`).then((response) => ({
      constraints: arr(response.constraints),
    })),
  // 新增约束（不通知 planner，下一轮规划自然读到）。
  addConstraint: (id: string, text: string, kind: TaskConstraint["kind"]) =>
    post<TaskConstraint>(`/tasks/${id}/constraints`, { text, kind }),
  // 修改约束（文本 + allow/deny）。
  updateConstraint: (id: string, constraintId: string, text: string, kind: TaskConstraint["kind"]) =>
    patch<TaskConstraint>(`/tasks/${id}/constraints/${constraintId}`, { text, kind }),
  // 删除约束。
  deleteConstraint: (id: string, constraintId: string) =>
    del<{ ok: boolean }>(`/tasks/${id}/constraints/${constraintId}`),

  // ---- 任务级资产拦截/允许规则（总览）----
  taskInterceptRules: (id: string) =>
    get<{ rules: AssetInterceptRule[] | null }>(`/tasks/${id}/intercept-rules`).then((r) => arr(r.rules)),
  createTaskInterceptRule: (id: string, rule: AssetInterceptRuleInput) =>
    post<AssetInterceptRule>(`/tasks/${id}/intercept-rules`, rule),
  updateTaskInterceptRule: (id: string, ruleId: number, rule: AssetInterceptRuleInput) =>
    put<AssetInterceptRule>(`/tasks/${id}/intercept-rules/${ruleId}`, rule),
  deleteTaskInterceptRule: (id: string, ruleId: number) =>
    del<{ deleted: boolean }>(`/tasks/${id}/intercept-rules/${ruleId}`),
  toggleTaskInterceptRule: (id: string, ruleId: number, enabled: boolean) =>
    post<{ ok: boolean; enabled: boolean }>(`/tasks/${id}/intercept-rules/${ruleId}/toggle`, { enabled }),

  // 本任务测试范围列表（含继承自来源任务的范围）。
  taskScope: (id: string) => get<{ scope: TaskScopeRow[] }>(`/tasks/${id}/scope`),
  // 手动新增一条测试范围（kind=company/root_domain/subdomain/ip/cidr）。
  addTaskScope: (id: string, kind: string, value: string, reason?: string) =>
    post<TaskScopeRow>(`/tasks/${id}/scope`, { kind, value, reason }),
  // 删除本任务的一条测试范围。
  deleteTaskScope: (id: string, scopeId: number) => del<{ ok: boolean }>(`/tasks/${id}/scope/${scopeId}`),
  // 某资产在本任务里关联的意图 / 事实 / 发现（覆盖图节点抽屉用）。
  taskAssetRefs: (id: string, assetId: number) => get<CoverageAssetRefs>(`/tasks/${id}/asset-refs?asset_id=${assetId}`),

  // ---- workspace file manager (workDir) ----
  workspaceList: (path = "") => get<WorkspaceListing>(`/workspace/list?path=${encodeURIComponent(path)}`),
  workspaceRead: (path: string) => get<WorkspaceFile>(`/workspace/read?path=${encodeURIComponent(path)}`),
  workspaceWrite: (path: string, content: string) =>
    post<{ ok: boolean; path: string }>(`/workspace/write`, { path, content }),
  workspaceMkdir: (path: string) => post<{ ok: boolean; path: string }>(`/workspace/mkdir`, { path }),
  workspaceDelete: (path: string) => del<{ ok: boolean }>(`/workspace/delete?path=${encodeURIComponent(path)}`),
  workspaceUpload: async (dir: string, files: File[]) => {
    if (MOCK) return { uploaded: files.length };
    const fd = new FormData();
    for (const f of files) fd.append("file", f);
    const token = getToken();
    const r = await fetch(`/api/workspace/upload?path=${encodeURIComponent(dir)}`, {
      method: "POST",
      headers: { ...(token ? { Authorization: `Bearer ${token}` } : {}) },
      body: fd,
    });
    if (!r.ok) throw new Error(`上传失败: ${r.status}`);
    return r.json() as Promise<{ uploaded: number }>;
  },
  workspaceDownload: async (path: string) => {
    let blob: Blob;
    if (MOCK) {
      blob = new Blob([`（demo）${path} 的下载内容示例。`], { type: "text/plain" });
    } else {
      const token = getToken();
      const r = await fetch(`/api/workspace/download?path=${encodeURIComponent(path)}`, {
        headers: { ...(token ? { Authorization: `Bearer ${token}` } : {}) },
      });
      if (!r.ok) throw new Error(`下载失败: ${r.status}`);
      blob = await r.blob();
    }
    const objUrl = URL.createObjectURL(blob);
    const a = document.createElement("a");
    a.href = objUrl;
    a.download = path.split("/").pop() || "download";
    document.body.appendChild(a);
    a.click();
    a.remove();
    URL.revokeObjectURL(objUrl);
  },

  // ---- 报告中心（/system/reports）----
  // F-07（0.15.182）：搜索筛选 q/date_from/date_to（YYYY-MM-DD）+ archived 归档视图
  // （默认只列未归档）+ tag 标签过滤（0.15.43 #8）。
  reports: (opts?: { tag?: string; q?: string; date_from?: string; date_to?: string; archived?: boolean }) => {
    const qs = new URLSearchParams();
    if (opts?.tag?.trim()) qs.set("tag", opts.tag.trim());
    if (opts?.q?.trim()) qs.set("q", opts.q.trim());
    if (opts?.date_from) qs.set("date_from", opts.date_from);
    if (opts?.date_to) qs.set("date_to", opts.date_to);
    if (opts?.archived) qs.set("archived", "1");
    const s = qs.toString();
    return get<{ reports: ReportMeta[]; count: number }>(`/reports${s ? `?${s}` : ""}`).then((r) => r.reports ?? []);
  },
  reportGet: (id: number) => get<ReportFull>(`/reports/${id}`),
  createReport: (title: string, content = "") => post<{ id: number }>("/reports", { title, content }),
  updateReport: (id: number, patch: { title?: string; content?: string; tags?: string }) =>
    put<{ ok: boolean }>(`/reports/${id}`, patch),
  deleteReport: (id: number) => del<{ ok: boolean }>(`/reports/${id}`),
  archiveReport: (id: number) => post<{ ok: boolean }>(`/reports/${id}/archive`),
  unarchiveReport: (id: number) => del<{ ok: boolean }>(`/reports/${id}/archive`),
  // F-04/F-07：合并导出 ZIP（每份 .md + docx 成员 + 可选脱敏诊断包 + manifest SHA-256）。
  reportsCombineZip: async (ids: number[], includeDiagnostic = false) => {
    const token = getToken();
    const r = await fetch(`/api/reports/combine`, {
      method: "POST",
      headers: { "Content-Type": "application/json", ...(token ? { Authorization: `Bearer ${token}` } : {}) },
      body: JSON.stringify({ ids, mode: "zip", format: "docx", include_diagnostic: includeDiagnostic }),
    });
    if (!r.ok) {
      let msg = `合并导出失败: ${r.status}`;
      try {
        msg = (await r.json())?.error ?? msg;
      } catch {
        // 非 JSON 错误体就用状态码
      }
      throw new Error(msg);
    }
    const blob = await r.blob();
    const objUrl = URL.createObjectURL(blob);
    const a = document.createElement("a");
    a.href = objUrl;
    a.download = `reports-combine-${new Date().toISOString().slice(0, 10)}.zip`;
    document.body.appendChild(a);
    a.click();
    a.remove();
    URL.revokeObjectURL(objUrl);
  },
  // RC-2：出具方设置（单例）+ Logo 上传/展示/清除。
  reportSettings: () => get<ReportSettings>("/report-settings"),
  saveReportSettings: (patch: {
    company_name?: string;
    company_name_en?: string;
    personnel?: unknown[];
    cvss_version?: string;
  }) => put<{ ok: boolean; settings: ReportSettings }>("/report-settings", patch),
  uploadReportLogo: async (file: File) => {
    const token = getToken();
    const form = new FormData();
    form.append("file", file);
    const r = await fetch("/api/report-settings/logo", {
      method: "POST",
      headers: { ...(token ? { Authorization: `Bearer ${token}` } : {}) },
      body: form,
    });
    if (!r.ok) {
      let msg = `Logo 上传失败: ${r.status}`;
      try {
        msg = (await r.json())?.error ?? msg;
      } catch {
        // 非 JSON 错误体直接用状态码
      }
      throw new Error(msg);
    }
    return r.json() as Promise<{ ok: boolean; logo_path: string; url: string }>;
  },
  clearReportLogo: () => del<{ ok: boolean }>("/report-settings/logo"),
  reportLogoUrl: () => "/api/report-settings/logo",

  // 报告模板（F-07）：Markdown 模板 + {{变量}} 占位；RC-2 可空出具方元数据。
  reportTemplates: () =>
    get<{ templates: ReportTemplate[]; count: number }>("/report-templates").then((r) => r.templates ?? []),
  saveReportTemplate: (
    name: string,
    description: string,
    body: string,
    meta?: {
      company_name?: string;
      company_name_en?: string;
      logo_path?: string;
      personnel_json?: string;
      cvss_version?: string;
      locale?: string;
    },
  ) => post<{ id: number }>("/report-templates", { name, description, body, ...(meta ?? {}) }),
  updateReportTemplate: (
    id: number,
    patch: Partial<
      Pick<
        ReportTemplate,
        | "name"
        | "description"
        | "body"
        | "company_name"
        | "company_name_en"
        | "logo_path"
        | "personnel_json"
        | "cvss_version"
        | "locale"
      >
    >,
  ) => put<{ ok: boolean }>(`/report-templates/${id}`, patch),
  deleteReportTemplate: (id: number) => del<{ ok: boolean }>(`/report-templates/${id}`),
  reportsDiscover: () =>
    get<{ items: ReportCandidate[]; count: number }>("/reports/discover").then((r) => r.items ?? []),
  importReport: (path: string) => post<{ id: number; title: string }>("/reports/import", { path }),
  // RC-3：按报告记录的格式返回 .md / .docx（服务端校验产物 SHA-256 与 MIME）。
  // 复用 http() 的鉴权与错误信息链（httpRequest），失败可见后端 error 文案。
  reportDownload: async (id: number, title: string, format?: string) => {
    let blob: Blob;
    if (MOCK) {
      blob = new Blob([`（demo）报告 #${id} 的下载示例。`], { type: "text/markdown; charset=utf-8" });
    } else {
      const r = await httpRequest(`/reports/${id}/download`);
      blob = await r.blob();
    }
    const objUrl = URL.createObjectURL(blob);
    const a = document.createElement("a");
    a.href = objUrl;
    a.download = `${title || "report"}.${format === "docx" ? "docx" : "md"}`;
    document.body.appendChild(a);
    a.click();
    a.remove();
    URL.revokeObjectURL(objUrl);
  },

  // ---- assets ----
  // Server-side paginated: pass limit/offset, get back the page + full match total.
  assets: (type = "", limit = 50, offset = 0) =>
    get<{ count: number; total: number; assets: Asset[] }>(`/assets?type=${type}&limit=${limit}&offset=${offset}`).then(
      (r) => ({ assets: r?.assets ?? [], total: r?.total ?? r?.count ?? 0 }),
    ),
  searchAssets: (dsl: string, type = "", limit = 50, offset = 0) =>
    get<{ count: number; total: number; assets: Asset[] }>(
      `/assets?dsl=${encodeURIComponent(dsl)}${type ? `&type=${encodeURIComponent(type)}` : ""}&limit=${limit}&offset=${offset}`,
    ).then((r) => ({ assets: r?.assets ?? [], total: r?.total ?? r?.count ?? 0 })),
  assetCounts: (taskId = "") =>
    get<Record<string, number>>(`/assets/counts${taskId ? `?task_id=${encodeURIComponent(taskId)}` : ""}`),
  deleteAssets: (ids: number[]) =>
    http<{ deleted: number }>("/assets", { method: "DELETE", body: JSON.stringify({ ids }) }),
  // task-scoped view of the same endpoint — server-side paginated like `assets`
  taskAssets: (taskId: string, type = "", limit = 50, offset = 0) =>
    get<{ count: number; total: number; assets: Asset[] }>(
      `/assets?task_id=${encodeURIComponent(taskId)}&type=${encodeURIComponent(type)}&limit=${limit}&offset=${offset}`,
    ).then((r) => ({ assets: r?.assets ?? [], total: r?.total ?? r?.count ?? 0 })),
  // DSL search scoped to a task — the backend forces the task_id filter, so it
  // always stays within that task's assets (same DSL grammar as `searchAssets`).
  searchTaskAssets: (taskId: string, dsl: string, type = "", limit = 50, offset = 0) =>
    get<{ count: number; total: number; assets: Asset[] }>(
      `/assets?task_id=${encodeURIComponent(taskId)}&dsl=${encodeURIComponent(dsl)}&type=${encodeURIComponent(type)}&limit=${limit}&offset=${offset}`,
    ).then((r) => ({ assets: r?.assets ?? [], total: r?.total ?? r?.count ?? 0 })),
  registerTaskAssetScopes: (taskId: string, scope: CompanyScopeRule[]) =>
    post<TaskAssetScopeMutation>(`/tasks/${taskId}/assets`, { scope }),
  detachTaskAsset: (taskId: string, assetId: number) => del<{ detached: number }>(`/tasks/${taskId}/assets/${assetId}`),
  taskIntentAssets: (taskId: string) =>
    get<{ assets: IntentAsset[] }>(`/tasks/${taskId}/intent-assets`).then((r) => arr(r.assets)),
  // ---- companies (企业 + 资产范围；归属唯一来源) ----
  companies: () => get<Company[]>("/companies").then(arr),
  createCompany: (name: string, scope: CompanyScopeRule[]) =>
    post<{ id: number; created: boolean; scope_added?: number; scope_invalid?: number; scope_errors?: string[] }>(
      "/companies",
      {
        name,
        scope,
      },
    ),
  addCompanyScope: (id: number, scope: CompanyScopeRule[], reason = "") =>
    post<CompanyScopeMutation>(`/companies/${id}/scope`, {
      scope,
      reason,
    }),
  updateCompanyScope: (id: number, scope: CompanyScopeRule[], reason = "") =>
    post<CompanyScopeMutation>(`/companies/${id}/scope`, {
      scope,
      reason,
      reset: true,
    }),
  deleteCompany: (id: number, deleteAssets = false) =>
    http<{ deleted: number; assets_deleted: number }>(`/companies/${id}`, {
      method: "DELETE",
      body: JSON.stringify({ delete_assets: deleteAssets }),
    }),
  // 按企业资产范围重新计算资产归属（企业管理页「重新归属资产」）。
  reattributeCompanies: () => post<{ ok: boolean }>("/companies/reattribute", {}),

  // ---- 委派扩范围审批（写入审计链，POST delegations 的审批门读这条记录）----
  approveDelegationScope: (input: { project_id: number; task_id: number; reason: string }) =>
    post<{ ok: boolean }>("/personal/delegations/approve-scope", input),

  // ---- exploration (per task) ----
  findings: (task?: string) => get<Finding[]>(`/exploration/findings${tq(task)}`).then(arr),
  findingsPage: (q: FindingQuery) => {
    const p = findingFilterParams(q);
    p.set("page", String(q.page));
    p.set("limit", String(q.pageSize));
    return get<FindingsPage>(`/exploration/findings?${p.toString()}`);
  },
  findingGroups: (q: FindingQuery) => {
    const p = findingFilterParams(q);
    p.set("page", String(q.page));
    p.set("limit", String(q.pageSize));
    return get<FindingGroupsPage>(`/exploration/findings/groups?${p.toString()}`);
  },
  // findingAssetTree 取「按资产」视图的左侧树:只含有发现的资产及其祖先,
  // 节点带子树聚合计数。不分页——树是导航结构,一次取完。
  findingAssetTree: (q: Omit<FindingQuery, "page" | "pageSize">) =>
    get<FindingAssetTree>(`/exploration/findings/asset-tree?${findingFilterParams(q).toString()}`),
  findingStats: () => get<FindingStats>("/exploration/findings/stats"),
  // exportFindings 触发发现页导出并下载文件。scope=selected 时传 ids(finding_id 列表);
  // scope=filtered 时传当前筛选(沿用 FindingQuery 的筛选字段);scope=all 忽略筛选。
  exportFindings: async (opts: {
    format: "md-single" | "md-zip" | "csv" | "json" | "txt" | "sarif" | "html" | "doc" | "pdf";
    scope: "filtered" | "all" | "selected";
    filters?: Omit<FindingQuery, "page" | "pageSize">;
    ids?: string[];
  }) => {
    const p = new URLSearchParams({ format: opts.format, scope: opts.scope });
    if (opts.scope === "selected") {
      p.set("ids", (opts.ids ?? []).join(","));
    } else if (opts.scope === "filtered" && opts.filters) {
      for (const [k, v] of findingFilterParams(opts.filters)) p.set(k, v);
    }
    const token = getToken();
    const r = await fetch(`/api/exploration/findings/export?${p.toString()}`, {
      headers: token ? { Authorization: `Bearer ${token}` } : {},
    });
    if (!r.ok) throw new Error(`export: ${r.status}`);
    const blob = await r.blob();
    // 文件名优先取后端 Content-Disposition,取不到则用默认名。
    const disp = r.headers.get("Content-Disposition") ?? "";
    const m = disp.match(/filename="?([^"]+)"?/);
    const filename = m?.[1] ?? `findings-export`;
    const url = URL.createObjectURL(blob);
    const a = document.createElement("a");
    a.href = url;
    a.download = filename;
    document.body.appendChild(a);
    a.click();
    a.remove();
    URL.revokeObjectURL(url);
  },
  // exportFindingDocx 把单个漏洞的 Markdown 详细报告导出为 Word（0.15.29，后端
  // 纯标准库 docx 生成器）。带认证头 + blob 下载（与 exportFindings 同款模式）。
  exportFindingDocx: async (findingId: string | number) => {
    const token = getToken();
    const r = await fetch(`/api/exploration/findings/${encodeURIComponent(findingId)}/report.docx`, {
      headers: token ? { Authorization: `Bearer ${token}` } : {},
    });
    if (!r.ok) {
      if (r.status === 404) throw new Error("该漏洞还没有报告");
      throw new Error(`export docx: ${r.status}`);
    }
    const blob = await r.blob();
    const disp = r.headers.get("Content-Disposition") ?? "";
    const m = disp.match(/filename="?([^"]+)"?/);
    const filename = m?.[1] ?? `finding-${findingId}-report.docx`;
    const url = URL.createObjectURL(blob);
    const a = document.createElement("a");
    a.href = url;
    a.download = filename;
    document.body.appendChild(a);
    a.click();
    a.remove();
    URL.revokeObjectURL(url);
  },
  getFinding: (id: string, contextTaskId?: string) =>
    get<Finding>(
      `/exploration/findings/${encodeURIComponent(id)}${contextTaskId ? `?context_task=${encodeURIComponent(contextTaskId)}` : ""}`,
    ),
  findingTraffic: (id: string, contextTask?: string) =>
    get<FindingTraffic>(
      `/exploration/findings/${encodeURIComponent(id)}/traffic${contextTask ? `?context_task=${encodeURIComponent(contextTask)}` : ""}`,
    ),
  bindFindingTraffic: (id: string, traffic_refs: TrafficEvidenceRef[], contextTask?: string) =>
    post<FindingTraffic>(
      `/exploration/findings/${encodeURIComponent(id)}/traffic${contextTask ? `?context_task=${encodeURIComponent(contextTask)}` : ""}`,
      { traffic_refs },
    ),
  editFindingTraffic: (
    id: string,
    bindingId: string,
    version: number,
    fields: { role: TrafficEvidenceRole; note: string; step_index?: number },
    contextTask?: string,
  ) =>
    patch<FindingTraffic>(
      `/exploration/findings/${encodeURIComponent(id)}/traffic/${encodeURIComponent(bindingId)}${contextTask ? `?context_task=${encodeURIComponent(contextTask)}` : ""}`,
      { version, ...fields },
    ),
  removeFindingTraffic: (id: string, bindingId: string, version: number, contextTask?: string) =>
    del<FindingTraffic>(
      `/exploration/findings/${encodeURIComponent(id)}/traffic/${encodeURIComponent(bindingId)}${contextTask ? `?context_task=${encodeURIComponent(contextTask)}` : ""}`,
      { version },
    ),
  orderFindingTraffic: (id: string, binding_ids: string[], version: number, contextTask?: string) =>
    http<FindingTraffic>(
      `/exploration/findings/${encodeURIComponent(id)}/traffic/order${contextTask ? `?context_task=${encodeURIComponent(contextTask)}` : ""}`,
      { method: "PUT", body: JSON.stringify({ binding_ids, version }) },
    ),
  findingTrafficDetail: (id: string, bindingId: string, contextTask?: string) =>
    get<FindingTrafficDetail>(
      `/exploration/findings/${encodeURIComponent(id)}/traffic/${encodeURIComponent(bindingId)}${contextTask ? `?context_task=${encodeURIComponent(contextTask)}` : ""}`,
    ),
  findingTrafficBody: (
    id: string,
    bindingId: string,
    side: "request" | "response",
    offset: number,
    contextTask?: string,
  ) =>
    get<EvidenceBodyPreview>(
      `/exploration/findings/${encodeURIComponent(id)}/traffic/${encodeURIComponent(bindingId)}/body?side=${side}&offset=${offset}${contextTask ? `&context_task=${encodeURIComponent(contextTask)}` : ""}`,
    ),
  downloadFindingTrafficBody: async (
    id: string,
    bindingId: string,
    side: "request" | "response",
    contextTask?: string,
  ) => {
    const token = getToken();
    const response = await fetch(
      `/api/exploration/findings/${encodeURIComponent(id)}/traffic/${encodeURIComponent(bindingId)}/body?side=${side}&download=1${contextTask ? `&context_task=${encodeURIComponent(contextTask)}` : ""}`,
      { headers: token ? { Authorization: `Bearer ${token}` } : {} },
    );
    if (!response.ok) {
      const error = await response.json().catch(() => ({ error: "下载失败" }));
      throw new Error(error.error ?? "下载失败");
    }
    const blob = await response.blob();
    const url = URL.createObjectURL(blob);
    const a = document.createElement("a");
    a.href = url;
    a.download = `evidence-${bindingId}-${side}.bin`;
    a.click();
    setTimeout(() => URL.revokeObjectURL(url), 1000);
  },
  // 漏洞链路:该漏洞节点回溯到任务初始节点的子图(节点 + 关系)。
  findingLineage: (id: string) =>
    get<{ nodes: TaskNode[]; edges: Edge[] }>(`/exploration/findings/${encodeURIComponent(id)}/lineage`),
  setFindingStatus: (id: string, status: FindingStatus) =>
    patch<Finding>(`/exploration/findings/${encodeURIComponent(id)}`, { status }),
  setFindingSeverity: (id: string, severity: Severity) =>
    patch<Finding>(`/exploration/findings/${encodeURIComponent(id)}`, { severity }),
  // 一次保存漏洞的名称/类别/严重等级(发现列表行内编辑用),只传出现的字段。
  updateFinding: (
    id: string,
    fields: { name?: string; vulnclass?: string; severity?: Severity; status?: FindingStatus },
  ) => patch<Finding>(`/exploration/findings/${encodeURIComponent(id)}`, fields),
  // 删除漏洞:移除 findings 记录 + 来源探索节点(从发现列表/任务发现 Tab/探索图一并消失)。
  deleteFinding: (id: string) =>
    del<{ deleted: boolean; id: number }>(`/exploration/findings/${encodeURIComponent(id)}`),
  findingRetests: (id: string) =>
    get<{ retests: FindingRetest[] }>(`/exploration/findings/${encodeURIComponent(id)}/retests`).then((r) =>
      arr(r.retests),
    ),
  activeFindingRetests: () =>
    get<{ retests: ActiveFindingRetest[] }>("/exploration/findings/retests/active").then((r) => arr(r.retests)),
  startFindingRetest: (id: string, notes: string) =>
    post<{ retest: FindingRetest; created: boolean }>(`/exploration/findings/${encodeURIComponent(id)}/retests`, {
      notes,
    }),
  deepenFinding: (id: string, description: string) =>
    post<FindingDeepenResponse>(`/exploration/findings/${encodeURIComponent(id)}/deepen`, { description }),
  intents: (task?: string) => get<TaskNode[]>(`/exploration/intents${tq(task)}`).then(arr),
  tokenStats: (task?: string) =>
    get<{ workers: TokenUsage[]; sessions: SessionTokenUsage[]; total: TokenTotal }>(
      `/exploration/tokens${tq(task)}`,
    ).then((r) => ({
      workers: arr(r.workers),
      sessions: arr(r.sessions),
      total: r.total,
    })),
  conversationTokens: () =>
    get<ConvTokenSummary[]>("/tokens/conversations")
      .then(arr)
      .catch(() => [] as ConvTokenSummary[]),
  explorationGraph: (task?: string) => get<{ nodes: TaskNode[]; edges: Edge[] }>(`/exploration/graph${tq(task)}`),
  // 播报板:服务端按创建顺序分页的探索节点(默认最新在前)。
  explorationNodes: (task: string, query: ExplorationNodeQuery = {}) => {
    const q = new URLSearchParams();
    if (task) q.set("task", task);
    q.set("page", String(query.page ?? 1));
    q.set("size", String(query.size ?? 20));
    if (query.kinds?.length) q.set("kind", query.kinds.join(","));
    if (query.states?.length) q.set("state", query.states.join(","));
    if (query.q?.trim()) q.set("q", query.q.trim());
    if (query.order === "asc") q.set("order", "asc");
    return get<ExplorationNodePage>(`/exploration/nodes?${q.toString()}`).then((r) => ({
      items: arr(r.items),
      total: r.total ?? 0,
      page: r.page ?? 1,
      size: r.size ?? query.size ?? 20,
      edges: arr(r.edges),
      refs: r.refs ?? {},
      assets: r.assets ?? {},
    }));
  },
  activity: (task?: string, opts?: { intent?: string; since?: number; limit?: number }) => {
    const q = new URLSearchParams();
    if (task) q.set("task", task);
    if (opts?.intent) q.set("intent", opts.intent);
    if (opts?.since) q.set("since", String(opts.since));
    if (opts?.limit) q.set("limit", String(opts.limit));
    return get<{ items: Activity[]; cursor: number }>(`/exploration/activity?${q.toString()}`).then((r) => ({
      items: arr(r.items),
      cursor: r.cursor ?? 0,
    }));
  },
  activityDetail: (id: number, task?: string) => get<{ detail: string }>(`/exploration/activity/${id}${tq(task)}`),
  // Reverse-paginated session history. session = "main" | "plan" | "intent:<id>".
  // before=0 → latest page; before=<id> → the older page ending before that id.
  // snapshotCursor is the TASK-level max id at query time — open the task SSE at
  // since=snapshotCursor so history (id≤cursor) and the live tail (id>cursor) meet
  // gap-free. hasMore = still-older steps exist (drives scroll-up loading).
  activityHistory: (task: string, session: string, before = 0, limit = 200) => {
    const q = new URLSearchParams({ session, limit: String(limit) });
    if (task) q.set("task", task);
    if (before > 0) q.set("before", String(before));
    return get<{ items: Activity[]; snapshot_cursor: number; earliest_cursor: number; has_more: boolean }>(
      `/exploration/activity/history?${q.toString()}`,
    ).then((r) => ({
      items: arr(r.items),
      snapshotCursor: r.snapshot_cursor ?? 0,
      earliestCursor: r.earliest_cursor ?? 0,
      hasMore: !!r.has_more,
    }));
  },
  // Paged worker (intent) session list — reaches past the legacy fixed 300 cap.
  // before=0 → newest page; before=<id> → older page. has_more = older intents exist.
  intentsPage: (task: string, before = 0, limit = 300) => {
    const q = new URLSearchParams({ limit: String(limit) });
    if (task) q.set("task", task);
    q.set("before", String(before > 0 ? before : 0));
    q.set("page", "1"); // marker so the backend returns the paged {items,has_more} shape
    return get<{ items: TaskNode[]; has_more: boolean }>(`/exploration/intents?${q.toString()}`).then((r) => ({
      items: arr(r.items),
      hasMore: !!r.has_more,
    }));
  },

  // Main-agent conversation segments of a task. Each segment is a resettable session
  // (clean transcript/context) over the same task; `current` is the writable one.
  mainSessions: (task: string) =>
    get<{ sessions: { seq: number; created_at: string }[]; current: number }>(
      `/exploration/main-sessions${tq(task)}`,
    ).then((r) => ({ sessions: arr(r.sessions), current: r.current ?? 0 })),
  // Start a fresh main-agent session segment (does not touch the task's graph/assets/goal).
  newMainSession: (task: string) =>
    post<{ seq: number; created_at: string; current: number }>(`/exploration/main-session/new${tq(task)}`),

  // ---- traffic / audit / report / chat ----
  traffic: (
    page = 0,
    size = 100,
    host = "",
    method = "",
    q = "",
    opts: {
      body?: string;
      path?: string;
      status?: string;
      respMin?: string;
      respMax?: string;
      sort?: string;
      order?: string;
    } = {},
  ) =>
    get<TrafficResp>(
      `/traffic?page=${page}&size=${size}` +
        (host ? `&host=${encodeURIComponent(host)}` : "") +
        (method && method !== "all" ? `&method=${encodeURIComponent(method)}` : "") +
        (q ? `&q=${encodeURIComponent(q)}` : "") +
        (opts.body ? `&body=${encodeURIComponent(opts.body)}` : "") +
        (opts.path ? `&path=${encodeURIComponent(opts.path)}` : "") +
        (opts.status && opts.status !== "all" ? `&status=${encodeURIComponent(opts.status)}` : "") +
        (opts.respMin ? `&resp_min=${encodeURIComponent(opts.respMin)}` : "") +
        (opts.respMax ? `&resp_max=${encodeURIComponent(opts.respMax)}` : "") +
        (opts.sort ? `&sort=${encodeURIComponent(opts.sort)}` : "") +
        (opts.order ? `&order=${encodeURIComponent(opts.order)}` : ""),
    ),
  trafficExchange: (id: string) => get<TrafficDetail>(`/traffic/exchange?id=${encodeURIComponent(id)}`),
  // 溢出正文完整取回：从 exchange 对应侧读 @blob 指针，再走 GET /api/traffic/blob?hash=。
  // side 决定解析 req 还是 resp；返回原始字节 Blob，调用方按需 text() 或直接下载。
  trafficBlob: async (id: string, side: "request" | "response"): Promise<{ hash: string; blob: Blob }> => {
    const detail = await get<TrafficDetail>(`/traffic/exchange?id=${encodeURIComponent(id)}`);
    const hash = extractBlobHash(side === "request" ? detail.req : detail.resp);
    if (!hash) throw new Error("该侧正文没有 @blob 指针，无需取回完整正文");
    if (!detail.task_id) throw new Error("该条流量没有任务归属，禁止下载正文");
    const blob = await fetchBlob("/traffic/blob", hash, detail.task_id);
    return { hash, blob };
  },
  trafficHosts: () => get<{ hosts: TrafficHost[] }>(`/traffic/hosts`),
  trafficDeleteHost: (host: string) => del<{ deleted: number }>(`/traffic?host=${encodeURIComponent(host)}`),
  trafficDeleteHosts: (hosts: string[]) => del<{ deleted: number }>(`/traffic/hosts`, { hosts }),
  // Purges every exchange and compacts the index; `reclaimed` is the bytes of
  // index handed back to the filesystem. Evidence bound to findings is kept.
  trafficDeleteAll: () => del<{ deleted: number; reclaimed: number }>(`/traffic/all`),
  // K-08（0.15.234）索引库空间回收面：状态只读（auto_vacuum/freelist/文件字节数/
  // 上次后台回收计数），人工压实（老库一次性转增量回收）返回前后对照。
  trafficStorage: () => get<TrafficStorageStatus>(`/traffic/storage`),
  trafficCompact: () => post<{ before: TrafficStorageStatus; after: TrafficStorageStatus }>(`/traffic/compact`),
  // K-09（0.15.235）六角色模型分配：视图（含回退与调用点状态）、绑定、解绑（回退默认）。
  roleModels: () => get<{ roles: RoleModelView[] }>(`/llm/role-models`),
  setRoleModel: (role: string, profile_name: string) =>
    put<{ role: string; profile_name: string; call_point: string; note: string }>(`/llm/role-models/${role}`, {
      profile_name,
    }),
  deleteRoleModel: (role: string) => del<{ role: string; fallback: boolean }>(`/llm/role-models/${role}`),
  // K-10（0.15.236）设备测试：登记/列表/撤登记/能力调用（device_test 面，
  // 每次调用带 device_id + task_id 并入审计）/抓包会话列表。
  devices: () => get<DeviceRow[]>(`/devices`),
  registerDevice: (body: { id: string; platform: string; rooted: boolean; scope: string; os_version: string }) =>
    post<DeviceRow>(`/devices`, body),
  deleteDevice: (id: string) => del<{ deleted: string }>(`/devices/${encodeURIComponent(id)}`),
  deviceCall: (
    id: string,
    body: { task_id?: number; capability: string; command?: string; path?: string; bundle?: string },
  ) => post<Record<string, unknown>>(`/devices/${encodeURIComponent(id)}/call`, body),
  deviceCaptures: (id: string) => get<DeviceCapture[]>(`/devices/${encodeURIComponent(id)}/captures`),

  // ---- app settings (runtime toggles) ----
  settings: () => get<Settings>(`/settings`),
  setSettings: (patch: Partial<Settings>) => put<Settings>(`/settings`, patch),

  // ---- 自进化（RSI）可见面（0.15.41，只读：Amber 记忆库 + Veto 测评导出）----
  selfEvolveStatus: () => get<SelfEvolveStatus>(`/self-evolve/status`),
  amberItems: (limit = 50) => get<{ items: AmberMemoryItem[] }>(`/self-evolve/amber/items?limit=${limit}`),
  amberQuarantine: () => get<{ scope: string; items: AmberMemoryItem[] }>(`/self-evolve/amber/quarantine`),
  amberMemorySearch: (q: string, k = 10) =>
    get<{ hits: AmberMemoryHit[] }>(`/self-evolve/amber/search?q=${encodeURIComponent(q)}&k=${k}`),
  vetoExports: () => get<{ exports: VetoExport[] }>(`/self-evolve/veto/exports`),
  // 出网治理状态：未覆盖通道清单由后端给定，前端不复制也不兜底成空数组
  // （空数组 = 没有未覆盖通道，兜底会把「读不到」说成「都管住了」）。
  egressGovernance: () => get<EgressGovernanceState>(`/settings/egress-governance`),
  // Run a real "test" search with the given (or saved) config to verify it works.
  testWebSearch: (patch: {
    web_search_backend?: string;
    web_search_proxy?: string;
    brave_search_api_key?: string;
    tavily_search_api_key?: string;
  }) => post<{ ok: boolean; error?: string; count?: number; backend?: string }>(`/settings/web-search/test`, patch),

  // ---- 漏洞 IM 推送 ----
  // 渠道是多实例资源（同一类型可配多个机器人、各有过滤规则），因此独立成组，
  // 不塞进扁平的 settings 键值里。
  notifyMeta: () => get<NotificationMeta>(`/notify/meta`),
  notifyChannels: () => get<{ channels: NotificationChannel[] }>(`/notify/channels`).then((r) => arr(r.channels)),
  notifyCreateChannel: (payload: {
    name: string;
    kind: string;
    enabled?: boolean;
    mode?: string;
    config: Record<string, unknown>;
    filter?: NotificationFilter;
    rate_per_min?: number;
  }) => post<{ id: number }>(`/notify/channels`, payload),
  // PATCH 语义：只提交要改的字段。config 里的掩码值原样回传即表示「保持原值」。
  notifyUpdateChannel: (
    id: number,
    payload: {
      name?: string;
      kind?: string;
      enabled?: boolean;
      mode?: string;
      config?: Record<string, unknown>;
      filter?: NotificationFilter;
      rate_per_min?: number;
    },
  ) => patch<{ id: number }>(`/notify/channels/${id}`, payload),
  notifyDeleteChannel: (id: number) => del<{ ok: boolean }>(`/notify/channels/${id}`),
  // 同步发一条测试消息；失败时后端会把渠道的原始错误回传，供排查配置。
  notifyTestChannel: (id: number) => post<{ ok: boolean; latency_ms: number }>(`/notify/channels/${id}/test`),
  notifyDeliveries: (q: { channelId?: number; state?: string; page?: number; pageSize?: number } = {}) => {
    const p = new URLSearchParams();
    if (q.channelId) p.set("channel_id", String(q.channelId));
    if (q.state) p.set("state", q.state);
    p.set("page", String(q.page ?? 1));
    p.set("page_size", String(q.pageSize ?? 50));
    return get<{ deliveries: NotificationDelivery[]; total: number; page: number; page_size: number }>(
      `/notify/deliveries?${p.toString()}`,
    ).then((r) => ({ ...r, deliveries: arr(r.deliveries) }));
  },
  notifyRetryDelivery: (id: number) => post<{ ok: boolean }>(`/notify/deliveries/${id}/retry`),
  // L-03 团队路由矩阵：群组与「事件类型 × 渠道」路由。
  notifyTeams: () => get<NotifyTeamsOverview>(`/notify/teams`),
  notifyCreateTeam: (name: string, note: string) => post<{ id: number }>(`/notify/teams`, { name, note }),
  notifyDeleteTeam: (id: number) => del<{ ok: boolean }>(`/notify/teams/${id}`),
  notifyPutTeamRoutes: (id: number, routes: { event_kind: string; channel_id: number; enabled: boolean }[]) =>
    put<{ routes: NotifyTeamRoute[] }>(`/notify/teams/${id}/routes`, { routes }),

  // ---- MITM 中心 + WebFuzz 发包工作台（L-04，0.15.242）----
  // 项目精简列表（本页与工作台的项目选择器用；聚合字段不取）。
  personalProjects: () =>
    get<{ projects: { id: number; name: string; status: string }[] }>("/personal/projects").then((r) =>
      arr(r.projects),
    ),
  mitmStatus: (projectId: number) => get<MitmStatus>(`/mitm/projects/${projectId}`),
  mitmStart: (projectId: number) => post<MitmStatus>(`/mitm/projects/${projectId}/start`),
  mitmStop: (projectId: number) => post<{ project_id: number; running: boolean }>(`/mitm/projects/${projectId}/stop`),
  mitmFlows: (projectId: number, host = "", page = 0, size = 20) => {
    const p = new URLSearchParams({ page: String(page), size: String(size) });
    if (host.trim()) p.set("host", host.trim());
    return get<MitmFlowsPage>(`/mitm/projects/${projectId}/flows?${p.toString()}`).then((r) => ({
      ...r,
      items: arr(r.items),
    }));
  },
  mitmFlowDetail: (projectId: number, id: string) =>
    get<{ req: string; resp: string; task_id: number }>(`/mitm/projects/${projectId}/flow?id=${encodeURIComponent(id)}`),
  // 项目级 blob 取回（口径同 GET /api/traffic/blob，强制 (task_id, blob_hash) 归属）。
  mitmFlowBlob: (projectId: number, hash: string, taskId: number) =>
    fetchBlob(`/mitm/projects/${projectId}/blob`, hash, taskId),
  // CA 证书下载（只有公钥；私钥没有对应端点）：fetch+blob 触发浏览器保存。
  mitmDownloadCA: async (projectId: number) => {
    const token = getToken();
    const r = await fetch(`/api/mitm/projects/${projectId}/ca.pem`, {
      headers: token ? { Authorization: `Bearer ${token}` } : {},
    });
    if (!r.ok) throw new Error(`CA 证书下载失败: ${r.status}`);
    const blob = await r.blob();
    const objUrl = URL.createObjectURL(blob);
    const a = document.createElement("a");
    a.href = objUrl;
    a.download = "mitmproxy-ca-cert.pem";
    document.body.appendChild(a);
    a.click();
    a.remove();
    URL.revokeObjectURL(objUrl);
  },
  // flowId 是来源流量 exchanges.id：后端据此还原来源协议（https→CONNECT/CA），
  // 纯手写包留空。必须从 MITM「发到 WebFuzz」携带并原样回传，否则 HTTPS 会按 http 重放。
  webfuzzReplay: (projectId: number, request: string, flowId?: string) =>
    post<WebfuzzReplayResult>("/webfuzz/replay", {
      project_id: projectId,
      flow_id: flowId ?? "",
      request,
    }),
  webfuzzReplays: (projectId: number) =>
    get<{ items: ReplayFlow[] }>(`/webfuzz/replays?project_id=${projectId}`).then((r) => ({
      items: arr(r.items),
    })),
  webfuzzCapture: (replayId: number) =>
    post<{ capture_png: string; url: string }>(`/webfuzz/replays/${replayId}/capture`),
  // 证据图下载：PNG 端点要 JWT，img src 带不了头 → fetch+objectURL。
  webfuzzCaptureImage: async (replayId: number): Promise<string> => {
    const token = getToken();
    const r = await fetch(`/api/webfuzz/replays/${replayId}/capture.png`, {
      headers: token ? { Authorization: `Bearer ${token}` } : {},
    });
    if (!r.ok) throw new Error(`证据图读取失败: ${r.status}`);
    return URL.createObjectURL(await r.blob());
  },
  report: async (task?: string) => {
    if (MOCK) return mockReport(task);
    const token = getToken();
    const r = await fetch(`/api/report${tq(task)}`, {
      headers: token ? { Authorization: `Bearer ${token}` } : {},
    });
    if (!r.ok) throw new Error(`report: ${r.status}`);
    return r.text();
  },
  chatMentions: (kind: string, query: string, signal?: AbortSignal, cursor = "") =>
    http<{ items: ChatMention[]; next_cursor?: string }>(
      `/chat/mentions?${new URLSearchParams({ kind, q: query, cursor })}`,
      { signal },
    ),
  chat: (message: string, task?: string, attachments?: ChatAttachment[], seg?: number) =>
    post<{ reply: string; mode: string }>(`/chat${tq(task)}`, { message, attachments, seg }),
  chatStatus: (taskId: string) => get<{ running: boolean }>(`/tasks/${taskId}/chat/status`),
  // 方式1 文件上传:落到会话/任务工作目录 uploads/，返回可供 agent Read 的相对路径。
  chatUpload: async (scope: "task" | "session" | "staging", id: string, files: File[]) => {
    if (MOCK)
      return {
        attachments: files.map((f) => ({
          name: f.name,
          path: `uploads/${f.name}`,
          size: f.size,
          abs: `/mock/${f.name}`,
        })),
      };
    const fd = new FormData();
    for (const f of files) fd.append("file", f);
    const token = getToken();
    // 会话/任务 id 白名单（0.13.3：与服务端 safeChatID 同口径）——id 在进 URL
    // 前过严格校验：非法字符直接本地拒绝（后端还有同一道闸；这里是前端先手）。
    if (!/^[A-Za-z0-9_-]+$/.test(id)) throw new Error(`非法上传目标 id：${id.slice(0, 32)}`);
    const qs = new URLSearchParams({ scope, id });
    const r = await fetch(`/api/chat/upload?${qs.toString()}`, {
      method: "POST",
      headers: { ...(token ? { Authorization: `Bearer ${token}` } : {}) },
      body: fd,
    });
    if (!r.ok) throw new Error(`上传失败: ${r.status} ${await r.text()}`);
    return r.json() as Promise<{ attachments: ChatAttachment[] }>;
  },
  stopChat: (taskId: string) => post<{ status: string }>(`/tasks/${taskId}/chat/stop`, {}),

  // ---- P2 分层经济 / P5 传承图 / P0 度量 ----
  rolePolicy: () => get<{ llm_role_policy: string }>("/settings").then((r) => r.llm_role_policy ?? ""),
  setRolePolicy: (llm_role_policy: string) => put<{ ok: boolean }>("/settings", { llm_role_policy }),
  legacyNodes: (state = "") =>
    get<{ nodes: LegacyNode[] | null }>(`/legacy/nodes${state ? `?state=${state}` : ""}`).then((r) => arr(r.nodes)),
  // 手动触发终局蒸馏（0.15.14）：蒸馏失败可重试 / 旧终态任务补蒸馏。后端 202
  // 异步执行（一次性可重入口在服务端按任务去重）；终态校验由后端做（409）。
  legacyDistill: (taskId: number | string) => post<{ ok: boolean; task_id: string }>(`/legacy/distill/${taskId}`),
  // F3 人工复核改判：对一条 deny/needs_review 裁决发放 call-precision 放行凭据。
  // Tier3 高危也可人工改判并全程留痕；仅删除/破坏动作与平台基线被后端 409 硬拦；
  // 同工具改判 ≥3 次响应带 suggest_trust_rule。
  sodDecisionReview: (id: number, body: { scope: "once" | "task"; reason?: string; operator?: string }) =>
    post<{
      ok: boolean;
      override_id: number;
      scope: string;
      override_count_same_tool: number;
      suggest_trust_rule: boolean;
    }>(`/sod/decisions/${id}/review`, body),
  // 人工改判历史（职责分离页复核历史过滤 + 决策账本页「最近改判」卡）。
  sodOverrides: (taskId?: number) =>
    get<{ overrides: SodManualOverrideRow[]; count: number }>(`/sod/overrides${taskId ? `?task_id=${taskId}` : ""}`),
  // 评审经验：accepted 可带 override+reason 越级（三门未过时后端 409 返回
  // missing_gates + override_required——手工 fetch 是为了把 409 body 里的
  // 结构化缺门明细透传给评审弹窗，通用 http 助手只保留 error 字符串）。
  reviewLegacyNode: async (
    id: number,
    state: "accepted" | "retired" | "draft",
    opts?: { override?: boolean; reason?: string },
  ) => {
    const token = getToken();
    const r = await fetch(`/api/legacy/nodes/${id}/review`, {
      method: "POST",
      headers: {
        "Content-Type": "application/json",
        ...(token ? { Authorization: `Bearer ${token}` } : {}),
      },
      body: JSON.stringify({
        state,
        reviewer: "sir",
        override: opts?.override ?? false,
        reason: opts?.reason ?? "",
      }),
    });
    const body = (await r.json().catch(() => ({}))) as {
      ok?: boolean;
      error?: string;
      missing_gates?: string[];
      override_required?: boolean;
    };
    if (!r.ok) {
      const err = new Error(body?.error || `评审失败(${r.status})`) as Error & {
        missing_gates?: string[];
        override_required?: boolean;
      };
      err.missing_gates = body?.missing_gates;
      err.override_required = body?.override_required;
      throw err;
    }
    return body;
  },
  // v0.10.1 三门自动评估明细（结构完整/历史复盘/实战证据）：评审页在 draft 卡
  // 上直接画三门徽章——「自动走流程，显示在这里」，不等点了接受才弹含糊的错。
  legacyGates: (id: number) =>
    get<{ pass: boolean; missing_gates: string[]; note: string }>(`/legacy/nodes/${id}/gates`),
  // 删除一条经验（draft/retired；accepted 后端 409）。操作者身份走 query（后端审计留人）。
  deleteLegacyNode: (id: number) => del<{ ok: boolean }>(`/legacy/nodes/${id}?operator=${encodeURIComponent("sir")}`),
  // ---- 策略库（L4）----
  // 策略列表。state 白名单："" | quarantined | active | retired | tombstone；
  // 越界后端回 400（"state 只能是 …"），所以这里只透传页面选出来的值。
  strategies: (state?: StrategyState) =>
    get<{ strategies: Strategy[] | null }>(`/strategies${state ? `?state=${encodeURIComponent(state)}` : ""}`).then(
      (r) => arr(r.strategies),
    ),
  // 策略详情：本体 + 证据链。404 = 策略不存在。
  strategy: (id: number) => get<StrategyDetail>(`/strategies/${id}`),
  // 提议列表。status 不传 = 只看待裁决的（后端默认就是 pending）。
  strategyProposals: (status?: string) =>
    get<{ proposals: StrategyProposal[] | null }>(
      `/strategy-proposals${status ? `?status=${encodeURIComponent(status)}` : ""}`,
    ).then((r) => arr(r.proposals)),
  // 裁决一条提议。⚠️ approved ≠ 生效：生效还要过 curator 的三条件。
  // reason / actor 都必填（后端缺一个就回 400），裁决进 audit_events 哈希链。
  decideStrategyProposal: (id: number, input: StrategyProposalDecision) =>
    post<{ ok: boolean; id: number; status: string }>(`/strategy-proposals/${id}/decide`, input),
  // 人工置位 / 解除 pin。pinned 必填（缺字段会被后端当成「解除唯一证人」），
  // reason / actor 也必填 —— 解 pin 是能断掉漏洞报告可复现性的动作。
  setStrategyPinned: (id: number, input: StrategyPinDecision) =>
    post<{ ok: boolean; id: number; pinned: boolean; changed: boolean; note?: string }>(`/strategies/${id}/pin`, input),
  // 人工退役。退役 ≠ 删除：后端写 state=retired + retired_reason，行与证据链都留着。
  retireStrategy: (id: number, input: StrategyDecision) =>
    post<{ ok: boolean; id: number; state: string }>(`/strategies/${id}/retire`, input),
  // pin 复审队列。⚠️ advisory_only：这个队列**只读**，绝不自动解 pin。
  strategyPinQueue: () =>
    get<{
      queue: Strategy[] | null;
      pinned_count: number;
      threshold: number;
      review_required: boolean;
      advisory_only: boolean;
    }>("/strategy-pin-queue").then((r): StrategyPinQueue => ({ ...r, queue: arr(r.queue) })),
  // 刷新 utility 物化视图（权威 utility 在视图里，策略表上的那一列只是缓存）。
  refreshStrategyUtility: () => post<{ ok: boolean }>("/strategies/refresh-utility", {}),
  // 摄入学习：报告/网页 URL 或粘贴的文本 → LLM 总结提炼 → 候选策略提议（进待裁决队列，
  // 不直接入库）。proposals=0 时 note 说明原因（如「素材中没有可沉淀的内容」）。
  strategyIngest: (body: { url?: string; text?: string }) =>
    post<{ ok: boolean; proposals: number; ids?: number[]; note?: string }>("/strategies/ingest", body),
  // 版本化编辑策略（name/summary/六元组 jsonb 列；jsonb 字段后端校验 JSON 合法性），
  // version = version+1。空 patch 后端回 400「没有可更新字段」。
  strategyEdit: (id: string | number, body: Record<string, unknown>) =>
    patch<{ ok: boolean; version: number }>(`/strategies/${id}`, body),
  // v0.9.17 注入拼装预览：把真正会进 agent 上下文的两块注入文本（策略摘要块 +
  // 经验块）原样取回。task_id 可选——给了 = 该任务的真实快照；不给 = active 池全量。
  strategyAssembled: (opts?: { taskId?: number; goal?: string }) => {
    const q = new URLSearchParams();
    if (opts?.taskId !== undefined && Number.isFinite(opts.taskId)) q.set("task_id", String(opts.taskId));
    if (opts?.goal) q.set("goal", opts.goal);
    const suffix = q.toString();
    return get<{
      strategies_block: string;
      legacy_block: string;
      entries: { strategy_id: number; name: string; summary: string; version: number; utility: number }[] | null;
      note: string;
      advisory_only: boolean;
    }>(`/strategies/assembled${suffix ? `?${suffix}` : ""}`).then((r) => ({
      ...r,
      entries: arr(r.entries),
    }));
  },

  // ---- SoD 链（职责分离）----
  // 决策账本。task_id 是任务的**数字 id**（= Task.id 转数字，后端就是数字主键）。
  // ⚠️ 读不出来时后端回 500（fail closed）—— 前端不把失败读成「没有决策」。
  sodDecisions: (opts?: { taskId?: number; limit?: number }) => {
    const q = new URLSearchParams();
    if (opts?.taskId !== undefined && Number.isFinite(opts.taskId)) q.set("task_id", String(opts.taskId));
    if (opts?.limit) q.set("limit", String(opts.limit));
    const suffix = q.toString();
    return get<{
      decisions: SodDecision[] | null;
      count: number;
      limit: number;
      tier_note: string;
    }>(`/sod/decisions${suffix ? `?${suffix}` : ""}`).then((r) => ({
      decisions: arr(r.decisions),
      count: r.count ?? 0,
      limit: r.limit ?? 0,
      tier_note: r.tier_note ?? "",
    }));
  },
  // 对抗复核队列。⚠️ advisory_only：这张队列交给 redteam 证伪，**不是**人工
  // 审批队列（人工审批走 intercept_pending），本页不提供任何裁决动作。
  sodReviewQueue: (opts?: { taskId?: number; limit?: number }) => {
    const q = new URLSearchParams();
    if (opts?.taskId !== undefined && Number.isFinite(opts.taskId)) q.set("task_id", String(opts.taskId));
    if (opts?.limit) q.set("limit", String(opts.limit));
    const suffix = q.toString();
    return get<{
      queue: SodReviewItem[] | null;
      count: number;
      limit: number;
      status: string;
      advisory_only: boolean;
      human_approval_queue: boolean;
      consumer: string;
      purpose: string;
      note: string;
    }>(`/sod/review-queue${suffix ? `?${suffix}` : ""}`).then((r) => ({
      queue: arr(r.queue),
      count: r.count ?? 0,
      limit: r.limit ?? 0,
      status: r.status ?? "",
      advisory_only: r.advisory_only !== false,
      human_approval_queue: r.human_approval_queue === true,
      consumer: r.consumer ?? "",
      purpose: r.purpose ?? "",
      note: r.note ?? "",
    }));
  },
  // 全部工具的熔断状态。列表只含「出过事」的工具（没出事的没有行）。
  sodCircuits: () =>
    get<{ circuits: SodCircuit[] | null; count: number; states: Record<string, number>; note: string }>(
      "/sod/circuit",
    ).then((r) => ({
      circuits: arr(r.circuits),
      count: r.count ?? 0,
      states: r.states ?? {},
      note: r.note ?? "",
    })),
  // 单个工具的熔断状态。没有行 ⇒ closed（还没出过事），不是「查不到」。
  sodCircuit: (toolKey: string) =>
    get<{ circuit: SodCircuit }>(`/sod/circuit/${encodeURIComponent(toolKey)}`).then((r) => r.circuit),

  // ---- 拦截种类 / auditor 建议队列 / 影子对照（方案 v4.1 §2/§3/§11-G1）----
  // 种类表（含停用与锁定行）。version 是表版本号：任何 CRUD 都会 bump，链侧缓存
  // 靠它失效；UI 只透传展示。
  sodCategories: () =>
    get<{ categories: SodCategory[] | null; version: string }>("/sod/categories").then((r) => ({
      categories: arr(r.categories),
      version: r.version ?? "",
    })),
  // 新建种类（custom 正则）。400=参数不合法；409=pattern 含锁定基线特征却想配成 pass——绕道不认。
  createSodCategory: (body: {
    name: string;
    kind?: string;
    pattern: string;
    action: SodCategoryAction;
    cap_per_task: number;
    fallback: SodCategoryFallback;
    priority: number;
    reason: string;
    created_by: string;
  }) => post<{ ok: boolean; category: SodCategory }>("/sod/categories", body),
  // 部分更新（动作/上限/兜底/启停/优先级/理由任选）。锁定行改动作后端 409，原文透传给 toast。
  updateSodCategory: (
    id: number,
    body: {
      action?: SodCategoryAction;
      cap_per_task?: number;
      fallback?: SodCategoryFallback;
      enabled?: boolean;
      priority?: number;
      reason?: string;
    },
  ) => post<{ ok: boolean; category: SodCategory }>(`/sod/categories/${id}`, body),
  // 删除种类。409 = 锁定基线行，不可删。
  deleteSodCategory: (id: number) => del<{ ok: boolean }>(`/sod/categories/${id}`),
  // auditor 的种类建议。status=pending 只看待裁决的；不传 = 全部。
  sodCategorySuggestions: (status?: string) =>
    get<{ suggestions: SodCategorySuggestion[] | null }>(
      `/sod/category-suggestions${status ? `?status=${encodeURIComponent(status)}` : ""}`,
    ).then((r) => arr(r.suggestions)),
  // 裁决一条建议：adopted=落成种类行（裁量经验沉淀为确定性规则）/ dismissed=忽略。
  decideSodCategorySuggestion: (id: number, decision: "adopted" | "dismissed", operator: string) =>
    post<{ ok: boolean; adopted: boolean }>(`/sod/category-suggestions/${id}/decide`, { decision, operator }),
  // 撤销采纳：删除采纳时落成的回链种类，把建议放回 pending。removed_category =
  // 是否真的删了一个种类（false = 种类已不在——可能被手动删过——只把建议放回）。
  revokeSodCategorySuggestion: (id: number, operator: string) =>
    post<{ ok: boolean; removed_category: boolean }>(`/sod/category-suggestions/${id}/revoke`, { operator }),
  // 影子对照：近期新旧链裁决差异（倒序，limit 后端截到 500）+ 当前合并闸 mode。
  sodShadowDiffs: (limit = 100) =>
    get<{ diffs: ShadowDiff[] | null; mode: SodMergedGateMode }>(`/sod/shadow?limit=${limit}`).then((r) => ({
      diffs: arr(r.diffs),
      mode: r.mode ?? "off",
    })),
  // 合并闸三态开关：off（旧链）/ shadow（灰度对照）/ enforce（新链接管）。推进与回退都走它。
  sodMergedGate: () => get<{ mode: SodMergedGateMode }>("/sod/merged-gate").then((r) => r.mode ?? "off"),
  setSodMergedGate: (mode: SodMergedGateMode, operator: string) =>
    post<{ ok: boolean; mode: SodMergedGateMode }>("/sod/merged-gate", { mode, operator }),

  // 裁决大屏聚合 feed（方案 v6 主题 A）：recent + pending + stats + mode 一次拉全，
  // 2s 轮询。决策动作不在这里——复用下面的 interceptDecide，不新开权限面。
  sodFeed: () => get<SodFeed>("/sod/feed"),

  // 任务治理聚合视图（方案 v10 §9 E1-6，只读）：本任务裁决流 + 人工改判凭据 +
  // 系统事件一次拉全，供任务详情「治理」tab。taskId 是任务的数字 id。
  sodGovernance: (taskId: string | number) =>
    get<TaskGovernance>(`/tasks/${taskId}/governance`).then((r) => ({
      ...r,
      decisions: arr(r.decisions),
      overrides: arr(r.overrides),
      system_events: arr(r.system_events),
    })),
  // 生效 hook 链的只读描述（E1-8）：可热改面 + 代码常量只读面。
  hookChain: () =>
    get<SodHookChain>("/sod/hookchain").then((r) => ({
      editable: arr(r.editable),
      readonly: arr(r.readonly),
    })),

  // 审计事件明细分页（方案 v10 §9 E1-8）：audit_events 哈希链逐条明细（倒序），
  // 与 /audit/chain 的链校验同源。append-only，页面上没有任何写入口。
  auditEvents: (page = 1, size = 50) =>
    get<AuditEventsPage>(`/audit/events?page=${page}&size=${size}`).then((r) => ({
      ...r,
      items: arr(r.items),
    })),

  // 审计链校验。⚠️ 断链是**结论**（200 + intact=false），不是接口坏了 ——
  // 所以这里不把 intact=false 当异常抛出去。
  auditChain: () => get<AuditChainVerification>("/audit/chain"),

  // ---- LLM ----
  testLLM: (
    provider: string,
    model: string,
    base_url: string,
    api_key: string,
    proxy = "",
    thinking_type = "",
    reasoning_effort = "",
    profile_id?: number,
    streaming = true, // 用该配置真实的收发模式来测，别让"流式能通、非流式不通"漏到会话里
    session_header_key = "", // 非空=测试请求也带该自定义会话头（值为一次性 session id）
  ) =>
    // reply = 模型实际回复(已截断);一个字都不回的配置后端直接判失败
    post<{ ok: boolean; error?: string; latency_ms?: number; model?: string; reply?: string }>("/llm/test", {
      provider,
      model,
      base_url,
      proxy,
      api_key,
      thinking_type,
      reasoning_effort,
      profile_id,
      streaming,
      session_header_key,
    }),
  llmProfiles: () => get<{ profiles: LLMProfile[] }>("/llm/profiles").then((r) => arr(r.profiles)),
  // 思考档位能力发现（方案 v9.2 批次 A）：注册表查询 + 逐档探测验证。
  thinkingLevels: (format: string, model: string) =>
    get<ThinkingCapability>(
      `/llm/thinking-levels?format=${encodeURIComponent(format)}&model=${encodeURIComponent(model)}`,
    ),
  thinkingProbe: (p: {
    provider: string;
    model: string;
    base_url: string;
    proxy?: string;
    api_key?: string;
    thinking_type?: string;
    reasoning_effort?: string;
    profile_id?: number;
    streaming?: boolean;
    session_header_key?: string;
    shape?: string; // effort|switch（省略=按注册表）
    levels: string[]; // 待探测档位（≤6，后端截断）
  }) =>
    post<{
      ok: boolean;
      error?: string;
      shape?: string;
      results: { level: string; ok: boolean; latency_ms?: number; reply?: string; error?: string }[];
    }>("/llm/thinking-probe", p),
  saveLLMProfile: (p: {
    id?: number; // omit/0 = create; set = update that profile
    name: string;
    format: string;
    model: string;
    models?: string[]; // E1 多模型：该 profile 可用模型列表（含默认模型）
    base_url?: string;
    base_urls?: string[]; // 网关候选地址：完整候选列表（第一项 = 主地址）；空数组 = 只用 base_url
    proxy?: string;
    api_key?: string; // blank on update keeps the existing key
    rate_per_second?: number;
    rate_per_minute?: number;
    context_window_k?: number;
    thinking_type?: string; // ""(不发送)|"disabled"|"enabled"
    reasoning_effort?: string; // ""(不发送)|"low"|"medium"|"high"|"xhigh"|"max"
    priority?: number; // 轮询顺位，越大越先用
    pool_exclude?: boolean; // true=不作为故障转移目标
    streaming?: boolean; // true(默认)=流式 | false=非流式
    max_tokens?: number; // 单次回复输出上限；0=不发送，由服务端默认值决定
    max_tokens_field?: string; // ""=max_tokens(默认) | "max_completion_tokens"（仅 openai 格式）
    session_header_key?: string; // 非空=每次请求带该 HTTP 头，头值=当前会话 session id；""=不发送
    retry?: LLMRetryOverride; // 本配置的重试覆盖；各项留 0 = 跟随全局重试策略
    require_cipher?: boolean; // K-06 向导保存带 true：无主密钥时后端拒绝明文落库（409）
  }) => post<{ id: number }>("/llm/profiles", p),
  deleteLLMProfile: (id: string) => del<{ deleted: number }>(`/llm/profiles/${id}`),
  activateLLMProfile: (id: string) => post<{ ok: boolean }>("/llm/profiles/active", { id: Number(id) }),
  // 轮询链的实际顺序 + 各配置的熔断状态。
  llmPool: () => get<LLMPoolStatus>("/llm/pool"),
  // 按有序 id 名单重写轮询链（数组顺序即链序；激活配置缺席时后端自动补首，
  // 名单外的非激活配置一律出链）。返回刷新后的链，所见即所存。
  saveLLMPoolMembers: (ids: string[]) =>
    post<LLMPoolStatus>("/llm/pool/members", { members: ids.map((id) => ({ id: Number(id) })) }),
  // 清除熔断，让下一次调用立刻重试该配置；不传 id = 全部清除。
  resetLLMPool: (id?: string) => post<LLMPoolStatus>("/llm/pool/reset", { id: id ? Number(id) : 0 }),
  // 全局重试策略（五层各自的次数+间隔）。全 0 = 全部走内置默认。
  llmRetryPolicy: () => get<LLMRetryPolicy>("/llm/retry-policy"),
  saveLLMRetryPolicy: (p: LLMRetryPolicy) => post<LLMRetryPolicy>("/llm/retry-policy", p),
  fetchLLMModels: (provider: string, base_url: string, api_key: string, proxy = "", profile_id?: number) =>
    post<{ ok: boolean; error?: string; models?: string[] }>("/llm/models", {
      provider,
      base_url,
      api_key,
      proxy,
      profile_id,
    }),
  // K-06（0.15.232）厂商预设注册表：向导第 1 步的厂商下拉与自动填充数据源。
  llmPresets: () => get<{ presets: LLMVendorPreset[]; count: number }>("/llm/presets"),
  // 模型元数据推断：窗口（0=未知，页面显示「未知」）与推理支持（unknown 不下结论）。
  llmModelMeta: (vendor: string, model: string) =>
    get<LLMModelMeta>(`/llm/model-meta?vendor=${encodeURIComponent(vendor)}&model=${encodeURIComponent(model)}`),
  // /check 连通分诊：真实探测一次，回 ok|dns|auth|model|quota|error。只用本次带来的
  // key（不回落已存配置），detail 不含凭据明文。向导第 3 步 ok 才允许保存。
  llmCheck: (p: {
    vendor?: string;
    model?: string;
    base_url?: string;
    format?: string;
    api_key: string;
    proxy?: string;
  }) => post<LLMCheckResult>("/llm/check", p),

  // ---- agents ----
  agents: () => get<{ agents: Agent[] }>("/agents").then((r) => arr(r.agents)),
  getAgent: (key: string) => get<AgentDetail>(`/agents/${key}`),
  createAgent: (key: string, name: string, description = "") => post<Agent>("/agents", { key, name, description }),
  deleteAgent: (key: string) => del<{ deleted: string }>(`/agents/${key}`),

  // ---- conversations (chat page) ----
  conversations: () => get<{ conversations: Conversation[] }>("/conversations").then((r) => arr(r.conversations)),
  createConversation: (agent_key: string, title = "", llm_profile_id?: number | null) =>
    post<Conversation>("/conversations", { agent_key, title, llm_profile_id: llm_profile_id ?? null }),
  renameConversation: (id: number, title: string) => patch<Conversation>(`/conversations/${id}`, { title }),
  // 单循环硬锁（0.15.44 #12）：开=本会话工具面剥 spawn_task（不可直接建任务）；
  // 升级走 propose_task_escalation 提议卡（人工批准才建任务）。
  conversationSingleLoop: (id: number, on: boolean) =>
    post<{ ok: boolean; single_loop: boolean; message: string }>(`/conversations/${id}/single-loop`, { on }),
  // 升级提议（任务页卡组）。
  taskEscalations: (status?: string) =>
    get<{ proposals: TaskEscalationProposal[]; count: number }>(
      `/task-escalations${status ? `?status=${encodeURIComponent(status)}` : ""}`,
    ).then((r) => r.proposals ?? []),
  taskEscalationDecide: (id: number, action: "approve" | "reject") =>
    post<{ ok: boolean; status: string; task_id?: string }>(`/task-escalations/${id}/decide`, { action }),
  pinConversation: (id: number, pinned: boolean) => patch<Conversation>(`/conversations/${id}`, { pinned }),
  updateConversationProfile: (id: number, llm_profile_id: number | null) =>
    patch<{ ok: boolean }>(`/conversations/${id}/profile`, { llm_profile_id }),
  deleteConversation: (id: number) => del<{ deleted: number }>(`/conversations/${id}`),
  // Incremental tail: steps after `since` (id ASC) — live poll + post-send fetch.
  conversationMessages: (id: number, since = 0) =>
    get<{ items: Activity[]; cursor: number; running: boolean }>(`/conversations/${id}/messages?since=${since}`).then(
      (r) => ({ items: arr(r.items), cursor: r.cursor ?? 0, running: !!r.running }),
    ),
  // Reverse pagination: the latest `limit` steps (before=0) or the page of older
  // steps ending before id `before`. hasMore = still-older steps exist.
  conversationHistory: (id: number, before = 0, limit = 200) => {
    const q = new URLSearchParams({ limit: String(limit) });
    if (before > 0) q.set("before", String(before));
    return get<{ items: Activity[]; cursor: number; running: boolean; hasMore: boolean }>(
      `/conversations/${id}/messages?${q.toString()}`,
    ).then((r) => ({ items: arr(r.items), cursor: r.cursor ?? 0, running: !!r.running, hasMore: !!r.hasMore }));
  },
  conversationMsgDetail: (id: number, seq: number) =>
    get<{ detail: string }>(`/conversations/${id}/messages/${seq}`).then((r) => r.detail ?? ""),
  sendConversationMessage: (id: number, message: string, attachments?: ChatAttachment[]) =>
    post<{ status: string }>(`/conversations/${id}/messages`, { message, attachments }),
  stopConversation: (id: number) => post<{ status: string }>(`/conversations/${id}/stop`, {}),

  // ---- sessions (chat page, session-based) ----
  //
  // 会话是第一类对象：一个 session 下可以有多个成员（agent），人在同一条消息流里
  // 与 agent 往来。旧的 /api/conversations 仍可用（兼容期），但新界面优先走这里。
  // 端点与形状见方案书 §4.5；类型定义在 lib/session-types.ts。
  sessions: () => get<{ sessions: Session[] }>("/sessions").then((r) => arr(r.sessions)),
  createSession: (input: SessionCreateInput) => post<Session>("/sessions", input),
  session: (id: number) => get<Session>(`/sessions/${id}`),
  updateSession: (id: number, input: SessionPatchInput) => patch<Session>(`/sessions/${id}`, input),
  deleteSession: (id: number) => del<{ deleted: number }>(`/sessions/${id}`),
  // 会话消息（含 agent 消息、收据条、线程）。since=0 取全部，之后按 id 增量拉。
  sessionMessages: (id: number, since = 0) =>
    get<{ items: SessionMessage[]; cursor: number; running: boolean }>(`/sessions/${id}/messages?since=${since}`).then(
      (r) => ({ items: arr(r.items), cursor: r.cursor ?? 0, running: !!r.running }),
    ),
  // 发言：@Agent名 路由由 to_agent 表达（空串 = 广播给全会话）。
  postSessionMessage: (id: number, input: SessionMessageInput) =>
    post<{ status: string }>(`/sessions/${id}/messages`, input),
  // 热加入：会话中随时加 agent（@ 未在席的 agent 时前端先调用它）。
  addSessionMember: (id: number, agent_key: string, role: SessionRole = "member") =>
    post<{ ok: boolean }>(`/sessions/${id}/members`, { agent_key, role }),
  // 退出：成员离席，历史消息归属不变。
  removeSessionMember: (id: number, agent_key: string) =>
    del<{ ok: boolean }>(`/sessions/${id}/members/${encodeURIComponent(agent_key)}`),
  // 更新成员在场状态（presence）：working / blocked(+eta,blocked_on) / listening / idle。
  updateSessionMemberPresence: (
    id: number,
    agent_key: string,
    input: { presence: string; eta_minutes?: number; blocked_on?: string },
  ) => patch<{ ok: boolean; member: SessionMember }>(`/sessions/${id}/members/${encodeURIComponent(agent_key)}`, input),
  // 成员状态（presence 三态）。
  sessionPresence: (id: number) =>
    get<{ presence: SessionMember[] }>(`/sessions/${id}/presence`).then((r) => arr(r.presence)),
  // 反查：某个工件关联了哪些会话（工件 → 会话方向）。

  saveAgentPrompt: (key: string, template: string, note = "") =>
    put<{ version: number }>(`/agents/${key}/prompt`, { template, note }),
  resetAgentPrompt: (key: string) => post<{ version: number }>(`/agents/${key}/prompt/reset`, {}),
  // 收尾提示词(超时/步数耗尽的 settlement 提示);prompt 空串=清除覆盖、用内置默认;
  // max_turns 省略则不动、传 0=用内置默认轮数
  saveAgentWrapup: (key: string, prompt: string, maxTurns?: number) =>
    put<{ ok: boolean }>(`/agents/${key}/wrapup`, { prompt, max_turns: maxTurns }),
  resetAgentWrapup: (key: string) =>
    post<{ ok: boolean; wrapup_default: string; wrapup_max_turns_default: number }>(`/agents/${key}/wrapup/reset`, {}),
  // 任务级超时收尾词(仅 worker/planner);prompt 空=清除、用内置默认
  saveAgentTaskTimeoutWrapup: (key: string, prompt: string, maxTurns?: number) =>
    put<{ ok: boolean }>(`/agents/${key}/wrapup/task-timeout`, { prompt, max_turns: maxTurns }),
  resetAgentTaskTimeoutWrapup: (key: string) =>
    post<{ ok: boolean; task_timeout_wrapup_default: string; task_timeout_wrapup_max_turns_default: number }>(
      `/agents/${key}/wrapup/task-timeout/reset`,
      {},
    ),
  // P3 triggers (仅自定义 agent)
  agentTriggers: (key: string) =>
    get<{ triggers: AgentTrigger[] }>(`/agents/${key}/triggers`).then((r) => arr(r.triggers)),
  createTrigger: (key: string, t: Omit<AgentTrigger, "id" | "agent_key" | "last_fire">) =>
    post<AgentTrigger>(`/agents/${key}/triggers`, t),
  updateTrigger: (id: number, t: Omit<AgentTrigger, "id" | "agent_key" | "last_fire">) =>
    patch<{ ok: boolean }>(`/triggers/${id}`, t),
  deleteTrigger: (id: number) => del<{ deleted: number }>(`/triggers/${id}`),
  saveAgentConfig: (
    key: string,
    patch: {
      llm_profile_id?: number | null; // number=绑定；null=解绑(跟随任务/全局)；缺省=不动
      max_turns?: number;
      run_seconds?: number;
      web_search?: boolean;
      interactive_shell?: boolean;
      trigger_run_mode?: "serial" | "parallel";
      trigger_merge_mode?: "by_task" | "all" | "none";
      trigger_max_parallel?: number;
      thinking_effort?: string; // ""=跟随绑定 profile 默认；"enabled"/"disabled"=开关；其余=effort 档位
    },
  ) => put<{ ok: boolean }>(`/agents/${key}/config`, patch),
  previewAgentPrompt: (key: string, template: string, sample?: Record<string, string>) =>
    post<{ rendered: string; error?: string }>(`/agents/${key}/prompt/preview`, { template, sample }),
  setAgentVisibility: (key: string, mcp: number[], skill: string[]) =>
    put<{ ok: boolean }>(`/agents/${key}/visibility`, { mcp, skill }),

  // ---- tools (内置工具目录) ----
  tools: () => get<{ tools: Tool[] }>("/tools").then((r) => arr(r.tools)),
  saveTool: (key: string, patch: Pick<Tool, "description" | "schema" | "agents" | "enabled">) =>
    put<{ ok: boolean }>(`/tools/${key}`, patch),
  resetTool: (key: string) => post<{ ok: boolean }>(`/tools/${key}/reset`, {}),
  // custom tools (自定义工具)
  createCustomTool: (
    t: Pick<Tool, "key" | "description" | "schema" | "agents" | "enabled" | "kind" | "exec" | "deferred">,
  ) => post<{ key: string }>("/tools/custom", t),
  updateCustomTool: (
    key: string,
    t: Pick<Tool, "description" | "schema" | "agents" | "enabled" | "kind" | "exec" | "deferred">,
  ) => put<{ ok: boolean }>(`/tools/custom/${key}`, t),
  deleteCustomTool: (key: string) => del<{ deleted: string }>(`/tools/custom/${key}`),
  testCustomTool: (body: { kind: string; exec: Record<string, unknown>; params: Record<string, unknown> }) =>
    post<{ output: string; is_error: boolean }>("/tools/custom/test", body),
  detectPython: () => post<{ python_interpreter: string }>("/settings/python/detect", {}),

  // ---- mcp ----
  mcpServers: () => get<{ servers: MCPServer[] }>("/mcp").then((r) => arr(r.servers)),
  // 卡面/列表脱敏读面（不回显 env 明文，语义同 ListMCP）。
  mcpCenterServers: () => get<{ servers: MCPServer[] }>("/mcp/servers").then((r) => arr(r.servers)),
  saveMcpServer: (m: Partial<MCPServer>) => post<{ id: number }>("/mcp", m),
  deleteMcpServer: (id: number) => del<{ deleted: number }>(`/mcp/${id}`),
  mcpTools: (id: number) => get<{ tools: MCPTool[] }>(`/mcp/${id}/tools`).then((r) => arr(r.tools)),
  refreshMcpServer: (id: number) => post<{ tools: MCPTool[] }>(`/mcp/${id}/refresh`, {}).then((r) => arr(r.tools)),

  // ---- 资产同步 (ScopeSentry 数据源) ----
  ssStatus: () =>
    get<{ exists: boolean; configured: boolean; enabled: boolean; reachable: boolean; url?: string; tools: string[] }>(
      "/sync/scopesentry/status",
    ),
  ssDatasource: (body: { url?: string; api_key?: string }) =>
    post<{ id: number; enabled: boolean }>("/sync/scopesentry/datasource", body),
  ssProjects: (page = 1, size = 50, search = "") =>
    get<{ projects: SSProject[]; tag: Record<string, number> }>(
      `/sync/scopesentry/projects?page=${page}&size=${size}${search ? `&search=${encodeURIComponent(search)}` : ""}`,
    ).then((r) => ({ projects: arr(r.projects), tag: r.tag ?? {} })),
  ssTasks: (page = 1, size = 50, search = "") =>
    get<{ tasks: SSTask[] }>(
      `/sync/scopesentry/tasks?page=${page}&size=${size}${search ? `&search=${encodeURIComponent(search)}` : ""}`,
    ).then((r) => arr(r.tasks)),
  ssSync: (body: {
    dimension: "project" | "task";
    targets: string[];
    asset_types: string[];
    create_company?: boolean;
    page_size?: number;
  }) =>
    post<{
      synced: Record<string, number>;
      companies: string[] | null;
      warnings: string[] | null;
      errors: string[] | null;
    }>("/sync/scopesentry/sync", body),

  // ---- skills (文件系统) ----
  skills: () => get<{ skills: SkillItem[] }>("/skills").then((r) => arr(r.skills)),
  createSkill: (s: {
    name: string;
    description: string;
    license?: string;
    compatibility?: string;
    mcps?: string[];
    instructions?: string;
  }) => post<{ name: string }>("/skills", s),
  // uploadSkill installs a skill from a .zip (multipart). Surfaces the backend
  // error text (e.g. 已存在 / 缺少 SKILL.md) so the UI can show a precise message.
  uploadSkill: async (file: File, overwrite = false): Promise<{ name: string; files: number }> => {
    if (MOCK) return { name: file.name.replace(/\.zip$/i, ""), files: 1 };
    const fd = new FormData();
    fd.append("file", file);
    const token = getToken();
    const r = await fetch(`/api/skills/upload${overwrite ? "?overwrite=true" : ""}`, {
      method: "POST",
      body: fd,
      headers: token ? { Authorization: `Bearer ${token}` } : {},
    });
    const body = await r.json().catch(() => ({}));
    if (!r.ok) throw new Error(body?.error || `上传失败(${r.status})`);
    return body;
  },
  deleteSkill: (name: string) => del<{ deleted: string }>(`/skills/${name}`),
  updateSkillMeta: (
    name: string,
    meta: { mcps?: string[]; description?: string; license?: string; compatibility?: string },
  ) => put<{ ok: boolean }>(`/skills/${name}/meta`, meta),
  createSkillDir: (skill: string, path: string) => post<{ dir: string }>(`/skills/${skill}/dirs`, { path }),

  readSkillFile: (name: string, file: string) =>
    get<{ content: string; file: string }>(`/skills/${name}/files/${file}`).then((r) => r.content),
  writeSkillFile: (name: string, file: string, content: string) =>
    put<{ ok: boolean }>(`/skills/${name}/files/${file}`, { content }),
  deleteSkillPath: (skill: string, path: string) => del<{ deleted: string }>(`/skills/${skill}/files/${path}`),
  skillUsage: (name: string, limit = 50) =>
    get<{ calls: SkillCall[] }>(`/skills/${name}/usage?limit=${limit}`).then((r) => arr(r.calls)),
  missingSkills: (limit = 20) =>
    get<{ missing: MissingSkill[] }>(`/skills/missing?limit=${limit}`).then((r) => arr(r.missing)),

  // ---- visibility (MCP resource side) ---- (agent ids are strings per spec)
  resourceVisibility: (kind: string, id: number) =>
    get<{ agents: string[] }>(`/visibility/${kind}/${id}`).then((r) => arr(r.agents)),
  toggleVisibility: (agentId: string, kind: string, resourceId: number, visible: boolean) =>
    post<{ ok: boolean }>("/visibility/toggle", { agent_id: agentId, kind, resource_id: resourceId, visible }),

  // ---- visibility (Skill，按名称) ----
  skillVisibility: (name: string) => get<{ agents: string[] }>(`/visibility/skill/${name}`).then((r) => arr(r.agents)),
  toggleSkillVisibility: (agentId: string, skillName: string, visible: boolean) =>
    post<{ ok: boolean }>("/visibility/skill/toggle", { agent_id: agentId, skill_name: skillName, visible }),

  // ---- intercept rules ----
  interceptRules: () => get<{ rules: InterceptRule[] }>("/intercept/rules").then((r) => arr(r.rules)),
  // F2 信任规则：allow 通路上的具名视图（^$ 锚定 + Tier3 拒绝 + 默认停用 + 上限 50）。
  trustRules: () =>
    get<{ rules: InterceptRule[]; count: number; max: number }>("/intercept/trust-rules").then((r) => arr(r.rules)),
  createTrustRule: (body: {
    tool: string;
    pattern: string;
    task_id?: number;
    reason?: string;
    operator?: string;
    confirm?: boolean;
  }) =>
    post<{ ok: boolean; rule?: InterceptRule; enabled?: boolean; suggest?: boolean }>("/intercept/trust-rules", body),
  previewTrustRule: (body: { tool: string; pattern: string; task_id?: number }) =>
    post<{ would_allow: number; scanned: number; window_days: number; samples: { id: number; preview: string }[] }>(
      "/intercept/trust-rules/preview",
      body,
    ),
  createInterceptRule: (rule: Omit<InterceptRule, "id" | "created_at" | "updated_at">) =>
    post<InterceptRule>("/intercept/rules", rule),
  updateInterceptRule: (id: number, rule: Omit<InterceptRule, "id" | "created_at" | "updated_at">) =>
    put<InterceptRule>(`/intercept/rules/${id}`, rule),
  deleteInterceptRule: (id: number) => del<{ deleted: number }>(`/intercept/rules/${id}`),
  toggleInterceptRule: (id: number, enabled: boolean) =>
    post<{ ok: boolean; enabled: boolean }>(`/intercept/rules/${id}/toggle`, { enabled }),

  // ---- asset intercept rules（资产拦截：全局黑名单） ----
  assetInterceptRules: () => get<{ rules: AssetInterceptRule[] }>("/asset-intercept/rules").then((r) => arr(r.rules)),
  createAssetInterceptRule: (rule: Pick<AssetInterceptRule, "enabled" | "kind" | "pattern" | "note">) =>
    post<AssetInterceptRule>("/asset-intercept/rules", rule),
  updateAssetInterceptRule: (id: number, rule: Pick<AssetInterceptRule, "enabled" | "kind" | "pattern" | "note">) =>
    put<AssetInterceptRule>(`/asset-intercept/rules/${id}`, rule),
  deleteAssetInterceptRule: (id: number) => del<{ deleted: number }>(`/asset-intercept/rules/${id}`),
  toggleAssetInterceptRule: (id: number, enabled: boolean) =>
    post<{ ok: boolean; enabled: boolean }>(`/asset-intercept/rules/${id}/toggle`, { enabled }),

  // ---- intercept pending (ask) ----
  interceptPending: () => get<{ pending: InterceptPending[] }>("/intercept/pending").then((r) => arr(r.pending)),
  interceptGetOne: (id: number) => get<InterceptPending>(`/intercept/pending/${id}`),
  // E1-5（方案 v10 §9）：批准时可选「同时放行本任务后续同类调用」——taskTool=true
  // 时 body 带 task_tool，签发 (task, tool, agent) 级通配凭据，随任务终态过期；
  // 基线类工具后端照旧拒绝签发（响应 task_tool_issued=false）。仅 allowed 有意义。
  interceptDecide: (id: number, decision: "allowed" | "denied", taskTool = false) =>
    post<{ ok: boolean; task_tool_issued?: boolean }>(`/intercept/pending/${id}/decide`, {
      decision,
      ...(taskTool ? { task_tool: true } : {}),
    }),
  interceptExecution: (id: number, conversationId?: number) =>
    get<import("@/lib/types").InterceptExecution>(
      `/intercept/history/${id}/execution${conversationId ? `?conversation=${conversationId}` : ""}`,
    ),
  interceptDetail: (id: number) => get<InterceptDetail>(`/intercept/history/${id}`),
  interceptHistoryPage: (page = 1, size = 20, filter: InterceptApprovalFilter = {}) =>
    get<{ items: InterceptApprovalRow[]; total?: number }>(
      `/intercept/history?${interceptPageQuery(page, size, filter)}`,
    ).then((r) => ({
      items: arr(r.items),
      total: r.total ?? r.items?.length ?? 0,
    })),
  interceptTask: (taskId: string) =>
    get<{ items: InterceptApprovalRow[] }>(`/intercept/task/${taskId}`).then((r) => arr(r.items)),
  interceptTaskPage: (taskId: string, page = 1, size = 20, filter: InterceptApprovalFilter = {}) =>
    get<{ items: InterceptApprovalRow[]; total?: number }>(
      `/intercept/task/${encodeURIComponent(taskId)}?${interceptPageQuery(page, size, filter)}`,
    ).then((r) => ({
      items: arr(r.items),
      total: r.total ?? r.items?.length ?? 0,
    })),

  // ---- intercept tool-config (全局工具拦截范围) ----
  interceptGetToolConfig: async (): Promise<{ enabled_tools: string[] }> => {
    if (MOCK) return { enabled_tools: ["bash"] };
    const token = getToken();
    const r = await fetch("/api/intercept/tool-config", {
      headers: token ? { Authorization: `Bearer ${token}` } : {},
    });
    if (!r.ok) throw new Error(await r.text());
    return r.json();
  },
  interceptSetToolConfig: async (enabledTools: string[]): Promise<void> => {
    if (MOCK) return;
    const token = getToken();
    const r = await fetch("/api/intercept/tool-config", {
      method: "PUT",
      headers: {
        "Content-Type": "application/json",
        ...(token ? { Authorization: `Bearer ${token}` } : {}),
      },
      body: JSON.stringify({ enabled_tools: enabledTools }),
    });
    if (!r.ok) throw new Error(await r.text());
  },

  // ---- intercept LLM judge (模型兜底审批,全局配置) ----
  interceptGetJudgeConfig: () => get<JudgeConfig>("/intercept/judge"),
  interceptSetJudgeConfig: (cfg: JudgeConfig) => put<{ ok: boolean }>("/intercept/judge", cfg),

  // ---- SD-7(0.18.37)：全通路 ask 超时 + auditor 故障兜底(搭在 judge 路由上) ----
  // GET 与 judge 配置同一条响应，这里只取 ask_timeout_config 段并做缺失保护：
  // 后端旧版本不返回该段时宁可报错，也不让页面静默显示一套假默认值。
  interceptGetAskTimeoutConfig: async (): Promise<AskTimeoutConfig> => {
    const cfg = await get<JudgeConfig>("/intercept/judge");
    if (!cfg.ask_timeout_config) throw new Error("后端未返回 ask_timeout_config(版本不匹配？)");
    return cfg.ask_timeout_config;
  },
  interceptSetAskTimeoutConfig: (cfg: AskTimeoutConfigUpdate) =>
    put<{ ok: boolean }>("/intercept/judge", { ask_timeout_config: cfg }),
  interceptJudgeUsage: (days = 30) => get<JudgeUsage>(`/intercept/judge/usage?days=${days}`),

  // ---- commands (tool execution history, any tool) ----
  commands: (params?: { task?: string; q?: string; status?: "error" | "ok"; page?: number; size?: number }) => {
    const sp = new URLSearchParams();
    if (params?.task) sp.set("task", params.task);
    if (params?.q) sp.set("q", params.q);
    if (params?.status) sp.set("status", params.status);
    sp.set("page", String(params?.page ?? 0));
    sp.set("size", String(params?.size ?? 50));
    return get<{ commands: CommandRecord[]; total: number }>(`/commands?${sp}`);
  },
  // 各工具调用次数；沿用列表的 task/q 筛选，统计的是整个结果集而非当前页。
  commandStats: (params?: { task?: string; q?: string }) => {
    const sp = new URLSearchParams();
    if (params?.task) sp.set("task", params.task);
    if (params?.q) sp.set("q", params.q);
    return get<{ stats: ToolStat[] }>(`/commands/stats?${sp}`);
  },

  // ---- LLM records ----
  llmRecords: (params?: { model?: string; session?: string; task?: string; page?: number; size?: number }) => {
    const sp = new URLSearchParams();
    if (params?.model) sp.set("model", params.model);
    if (params?.session) sp.set("session", params.session);
    if (params?.task) sp.set("task", params.task);
    if (params?.page !== undefined) sp.set("page", String(params.page));
    sp.set("size", String(params?.size ?? 50));
    return get<{ records: LLMRecordItem[]; total: number }>(`/llm/records?${sp}`);
  },
  llmRecordDetail: (id: number) => get<LLMRecordDetail>(`/llm/records/${id}`),
  // M3（方案 v10 §6 二期）：缓存命中率 + 分位延迟聚合（llm_records 派生）。
  // 模型单价表（0.15.14 暴露）：用量核算基准（每百万 token 单价，可运维编辑）。
  profilePrices: () =>
    get<{
      prices: {
        profile_name: string;
        currency: string;
        per_m_input: number;
        per_m_output: number;
        per_m_cache_read: number;
        per_m_cache_write?: number;
      }[];
    }>("/metrics/prices").then((r) => r.prices ?? []),
  saveProfilePrice: (p: {
    profile_name: string;
    currency: string;
    per_m_input: number;
    per_m_output: number;
    per_m_cache_read: number;
    per_m_cache_write?: number;
  }) => put<{ ok: boolean }>("/metrics/prices", p),
  llmStats: () =>
    get<{
      total_calls: number;
      errors: number;
      input_tokens: number;
      output_tokens: number;
      cache_read: number;
      cache_write: number;
      cache_hit_rate: number;
      latency_p50_ms: number;
      latency_p95_ms: number;
      by_worker: {
        worker: string;
        calls: number;
        p50_ms: number;
        p95_ms: number;
        input_tokens: number;
        cache_read: number;
        cache_hit_rate: number;
      }[];
    }>(`/llm/records/stats`),
  llmTasks: () => get<{ tasks: LLMTask[] }>(`/llm/records/tasks`),
  llmRecordsDeleteTask: (task: string) => del<{ deleted: number }>(`/llm/records?task=${encodeURIComponent(task)}`),
  // 按模型聚合本任务的 token 用量（来自常开的 llm_usage 计量账本，逐次调用精确，
  // per-agent 绑定 / 轮询 / 中断消耗都覆盖）。
  tokensByModel: (task: string) =>
    get<{ models: ModelTokenStat[] }>(`/llm/records/by-model?task=${encodeURIComponent(task)}`),

  // ---- 一键更新 ----
  // 检查以后端为准：下载是后端做的，浏览器能连 GitHub 而服务器连不上的情况很常见
  // （服务器在内网、代理只配在浏览器上），那时点更新必然失败。
  // 后端对 GitHub 的查询结果有 30 分钟缓存（未认证的 GitHub API 是 60 次/小时/IP，
  // 顶栏每次整页加载都会查一次，不缓存会很快耗光配额）。force=true 强制回源，
  // 留给用户显式点「检查更新」时用。
  checkUpdate: (force = false) => get<UpdateCheck>(`/update/check${force ? "?force=1" : ""}`),
  // 202 即返回，实际下载在后台跑，进度走 /api/update/stream。
  applyUpdate: () => post<{ ok: boolean; target: string }>(`/update/apply`),
  rollbackUpdate: () => post<{ ok: boolean }>(`/update/rollback`),

  // ---- 控制中心只读聚合（D-10-W1 / D-10-W2）----
  controlCenterSummary: (taskId: string) =>
    get<import("./types").ControlCenterSummary>(`/control-center/summary?task=${encodeURIComponent(taskId)}`),
  controlCenterDAG: (taskId: string, opts?: { before?: number; limit?: number; status?: string }) => {
    const p = new URLSearchParams();
    if (opts?.before && opts.before > 0) p.set("before", String(opts.before));
    if (opts?.limit && opts.limit > 0) p.set("limit", String(opts.limit));
    if (opts?.status) p.set("status", opts.status);
    const qs = p.toString();
    return get<import("./types").ControlCenterDAGPage>(
      `/control-center/tasks/${encodeURIComponent(taskId)}/dag${qs ? `?${qs}` : ""}`,
    );
  },
  controlCenterExceptions: (taskId: string) =>
    get<import("./types").ControlCenterExceptionList>(`/control-center/tasks/${encodeURIComponent(taskId)}/exceptions`),
  controlCenterResolveException: (taskId: string, exceptionId: number, action: string, note?: string) =>
    post<import("./types").ControlCenterExceptionResolveReceipt>(
      `/control-center/tasks/${encodeURIComponent(taskId)}/exceptions/${exceptionId}/resolve`,
      { action, note: note ?? "" },
    ),
  // 删除审批人工通道（AUTO-26；端点见 server/delete_approvals_api.go，
  // 全在 requireAuth 之内）。
  deleteApprovals: (status?: string) => {
    const qs = status && status !== "all" ? `?status=${encodeURIComponent(status)}` : "";
    return get<import("./delete-approvals").DeleteApprovalList>(`/delete-approvals${qs}`);
  },
  deleteApprovalApprove: (id: string) =>
    post<import("./delete-approvals").DeleteApprovalDecisionReceipt>(
      `/delete-approvals/${encodeURIComponent(id)}/approve`,
    ),
  deleteApprovalDeny: (id: string, reason: string) =>
    post<import("./delete-approvals").DeleteApprovalDecisionReceipt>(
      `/delete-approvals/${encodeURIComponent(id)}/deny`,
      { reason },
    ),

  // ---- 后端已实现能力的前端入口（API-PARITY-1 收敛）----
  // 资产文件导入：path 必须是工作区内文件（先经 chatUpload(scope=task) 落盘）。
  assetImportFile: (taskId: string | number, path: string) =>
    post<{ ok: boolean; imported: number; skipped: number; notes: string[] }>("/assets/import-file", {
      task_id: String(taskId),
      path,
    }),

  // 控制中心任务写操作（D-10-W3：暂停/恢复/人工中止/改运行档，均带审计回执）。
  controlCenterTaskPause: (taskId: string) =>
    post<ControlCenterActionReceipt>(`/control-center/tasks/${encodeURIComponent(taskId)}/pause`, {}),
  controlCenterTaskResume: (taskId: string) =>
    post<ControlCenterActionReceipt>(`/control-center/tasks/${encodeURIComponent(taskId)}/resume`, {}),
  controlCenterTaskAbort: (taskId: string) =>
    post<ControlCenterActionReceipt>(`/control-center/tasks/${encodeURIComponent(taskId)}/abort`, {}),
  // level=L1|L2|L3，version 为乐观锁当前版本（读面 /tasks/{id}/profile 或 run-profile）。
  controlCenterTaskProfile: (taskId: string, level: "L1" | "L2" | "L3", version: number) =>
    post<ControlCenterProfileReceipt>(`/control-center/tasks/${encodeURIComponent(taskId)}/profile`, {
      level,
      version,
    }),

  // 漏洞红框标注（F-08）：出图并入库 / 列标注图 / 下载 PNG。
  annotateFinding: (findingId: string | number, body: FindingAnnotationRequest) =>
    post<{ id?: number; hash?: string; side?: string; summary?: string }>(
      `/exploration/findings/${findingId}/annotate`,
      body,
    ),
  findingAnnotations: (findingId: string | number) =>
    get<FindingRenderImage[] | null>(`/exploration/findings/${findingId}/annotations`).then((r) => arr(r ?? [])),
  findingAnnotationImage: (findingId: string | number, imageId: string | number) =>
    httpRequest(`/api/exploration/findings/${findingId}/annotations/${imageId}`),

  // 漏洞证据附件（F-09）：multipart 上传（field=file，可选 caption/step_index）、列表、
  // 下载原件、删除、取页图 PNG。
  uploadFindingAttachment: async (
    findingId: string | number,
    file: File,
    opts?: { caption?: string; step_index?: number },
  ): Promise<FindingAttachmentItem> => {
    if (MOCK) {
      return {
        id: 1,
        finding_id: Number(findingId) || 1,
        name: file.name,
        sha256: "",
        size: file.size,
        kind: "image",
        converted: false,
        created_at: new Date().toISOString(),
      };
    }
    const fd = new FormData();
    fd.append("file", file);
    if (opts?.caption) fd.append("caption", opts.caption);
    if (opts?.step_index && opts.step_index > 0) fd.append("step_index", String(opts.step_index));
    const token = getToken();
    const r = await fetch(`/api/exploration/findings/${findingId}/attachments`, {
      method: "POST",
      body: fd,
      headers: token ? { Authorization: `Bearer ${token}` } : {},
    });
    if (!r.ok) {
      const body = (await r.json().catch(() => ({}))) as { error?: string };
      throw new ApiError(r.status, body.error || `上传失败（HTTP ${r.status}）`);
    }
    return r.json() as Promise<FindingAttachmentItem>;
  },
  findingAttachments: (findingId: string | number) =>
    get<FindingAttachmentItem[] | null>(`/exploration/findings/${findingId}/attachments`).then((r) => arr(r ?? [])),
  findingAttachmentFile: (findingId: string | number, attachmentId: string | number) =>
    httpRequest(`/api/exploration/findings/${findingId}/attachments/${attachmentId}`),
  deleteFindingAttachment: (findingId: string | number, attachmentId: string | number) =>
    del<{ status: string }>(`/exploration/findings/${findingId}/attachments/${attachmentId}`),
  findingAttachmentPage: (findingId: string | number, imageId: string | number) =>
    httpRequest(`/api/exploration/findings/${findingId}/attachments/pages/${imageId}`),

  // Monitor 仓库配置 CRUD（B-09C）。
  monitorRepos: () => get<{ repos: MonitorRepoItem[] | null; count: number }>("/monitor/repos"),
  monitorRepoUpsert: (body: {
    repo_url: string;
    branch: string;
    github_base_url?: string;
    auth_ref?: string;
    enabled?: boolean;
  }) => post<{ ok: boolean; repo: MonitorRepoItem }>("/monitor/repos", body),
  monitorRepo: (id: number) => get<MonitorRepoItem>(`/monitor/repos/${id}`),
  monitorRepoEnable: (id: number, enabled: boolean) =>
    patch<{ ok: boolean; id: number; enabled: boolean }>(`/monitor/repos/${id}`, { enabled }),
  monitorRepoDelete: (id: number) => del<{ ok: boolean }>(`/monitor/repos/${id}`),

  // 尖峰探索人工裁决：必须带 UI 标识头，否则后端 403。
  peakProposalDecide: (
    id: string,
    body: { action: "approve" | "edit_approve" | "reject"; title?: string; body?: string; repo?: string },
  ) =>
    http<{ ok: boolean; action: string; repo?: string; slug?: string }>(
      `/peak-search/proposals/${encodeURIComponent(id)}/decide`,
      { method: "POST", body: JSON.stringify(body), headers: { "X-Peak-Search-UI": "1" } },
    ),

  // Skill 文件清单与 operator 显式授信（A-02）。
  skillFiles: (name: string) =>
    get<{ files: string[] | null }>(`/skills/${encodeURIComponent(name)}/files`).then((r) => arr(r.files)),
  setSkillTrust: (name: string, tier: "trusted" | "untrusted", reason: string) =>
    post<{ ok: boolean; skill: string; tier: string }>(`/skills/${encodeURIComponent(name)}/trust`, { tier, reason }),

  // 策略人工复活（I-03：仅 retired 可复活，失败计数清零重计）。
  reviveStrategy: (id: number, actor: string) =>
    post<{ ok: boolean; id: number; state: string }>(`/strategies/${id}/revive`, { actor }),

  // 任务目标不可达标定/解除（reason 为空即解除）与终态任务重新评级。
  markGoalUnreachable: (taskId: string, goalId: string, reason: string) =>
    post<import("./types").TaskGoal>(
      `/tasks/${encodeURIComponent(taskId)}/goals/${encodeURIComponent(goalId)}/unreachable`,
      { reason },
    ),
  regradeTask: (taskId: string) => post<import("./types").Task>(`/tasks/${encodeURIComponent(taskId)}/regrade`, {}),
};
