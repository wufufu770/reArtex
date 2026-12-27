"use client";

import * as React from "react";

import Link from "next/link";

import { ArrowUpRightIcon, BugIcon, ChevronDownIcon, ChevronRightIcon, DownloadIcon, SearchIcon } from "lucide-react";
import { toast } from "sonner";

import { FindingRetestDialog } from "@/components/finding-retest-dialog";
import { StatusBadge } from "@/components/status-badge";
import { TablePagination } from "@/components/table-pagination";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { Checkbox } from "@/components/ui/checkbox";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Field, FieldDescription, FieldGroup, FieldLabel } from "@/components/ui/field";
import { InputGroup, InputGroupAddon, InputGroupInput } from "@/components/ui/input-group";
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover";
import { RadioGroup, RadioGroupItem } from "@/components/ui/radio-group";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Spinner } from "@/components/ui/spinner";
import { Tabs, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { Textarea } from "@/components/ui/textarea";
import { ToggleGroup, ToggleGroupItem } from "@/components/ui/toggle-group";
import { api } from "@/lib/api";
import { getLocalStorageValue, setLocalStorageValue } from "@/lib/local-storage.client";
import { statusMeta } from "@/lib/status";
import type {
  ActiveFindingRetest,
  Finding,
  FindingAssetNode,
  FindingGroup,
  FindingStats,
  FindingStatus,
  FindingTaskOption,
  Severity,
} from "@/lib/types";
import { cn } from "@/lib/utils";
import { visibleSetInterval } from "@/lib/visible-interval";

import { AssetTree, assetPathOf } from "./_components/asset-tree";
import { FindingStatsCards } from "./_components/finding-stats";
import { FindingsCards } from "./_components/findings-cards";
import {
  FINDING_STATUSES,
  type FindingEdit,
  type FindingReport,
  FindingsTable,
  findingRowKey,
  fmtTime,
  isSameFinding,
  SEVERITIES,
  UNASSIGNED_TASK,
} from "./_components/findings-table";

const FINDING_LIST_PREFERENCE_KEY = "artex_finding_list_preferences";

// 平铺/资产视图的呈现形态:cards = 横向滑动卡片流(默认);table = 原表格。
// 独立记忆在 "findings.view",与上面的列表偏好分开。
type FindingsLayout = "cards" | "table";

const FINDINGS_LAYOUT_KEY = "findings.view";

// 列表视图:flat = 跨任务平铺大表(默认);grouped = 按任务分组折叠;
// asset = 左侧资产树 + 右侧该子树下的发现。
type FindingView = "flat" | "grouped" | "asset";

const FINDING_VIEWS: FindingView[] = ["flat", "grouped", "asset"];

// 资产树的一次性快照。与另外两个视图不同,资产视图不轮询:进入视图、改筛选、
// 或本页改动了发现之后才重新查询。
interface AssetTreeState {
  nodes: FindingAssetNode[];
  findingTotal: number;
  truncated: boolean;
  droppedKinds: string[];
  loaded: boolean;
  loading: boolean;
}

const EMPTY_ASSET_TREE: AssetTreeState = {
  nodes: [],
  findingTotal: 0,
  truncated: false,
  droppedKinds: [],
  loaded: false,
  loading: false,
};

// 分组视图里每个已展开任务组自带一份分页状态,彼此独立。
interface GroupFindingsState {
  items: Finding[];
  total: number;
  page: number;
  pageSize: number;
  loaded: boolean;
  loading: boolean;
  failed: boolean;
}

// 平铺视图的页码单独放 state(而非塞进快照),筛选一变就能连带重置并触发重新加载。
interface FlatFindingsState {
  items: Finding[];
  total: number;
  loaded: boolean;
  loading: boolean;
  failed: boolean;
}

const EMPTY_FLAT_STATE: FlatFindingsState = { items: [], total: 0, loaded: false, loading: false, failed: false };

function findingGroupKey(group: FindingGroup) {
  return group.task_id === null ? UNASSIGNED_TASK : String(group.task_id);
}

const EMPTY_STATS: FindingStats = {
  total: 0,
  pending: 0,
  critical: 0,
  high: 0,
  medium: 0,
  low: 0,
  info: 0,
  vulnclasses: [],
  tasks: [],
};

export default function FindingsPage() {
  const [view, setView] = React.useState<FindingView>("flat");
  const [layout, setLayout] = React.useState<FindingsLayout>("cards");
  const [severity, setSeverity] = React.useState<"all" | Severity>("all");
  const [status, setStatus] = React.useState<"all" | FindingStatus>("all");
  const [vulnclass, setVulnclass] = React.useState<string>("all");
  const [task, setTask] = React.useState<string>("all");
  const [sort, setSort] = React.useState<"severity" | "time">("severity");
  const [search, setSearch] = React.useState("");
  const [query, setQuery] = React.useState("");
  const [expanded, setExpanded] = React.useState<string | null>(null);
  const [flat, setFlat] = React.useState<FlatFindingsState>(EMPTY_FLAT_STATE);
  const [flatPage, setFlatPage] = React.useState(1);
  const [flatPageSize, setFlatPageSize] = React.useState(20);
  const [assetTree, setAssetTree] = React.useState<AssetTreeState>(EMPTY_ASSET_TREE);
  const [assetScope, setAssetScope] = React.useState<string | null>(null);
  const [groups, setGroups] = React.useState<FindingGroup[]>([]);
  const [groupTotal, setGroupTotal] = React.useState(0);
  const [expandedGroups, setExpandedGroups] = React.useState<Set<string>>(() => new Set());
  const [groupFindings, setGroupFindings] = React.useState<Record<string, GroupFindingsState>>({});
  const [total, setTotal] = React.useState(0);
  const [stats, setStats] = React.useState<FindingStats>(EMPTY_STATS);
  const [statsLoaded, setStatsLoaded] = React.useState(false);
  const [statsFailed, setStatsFailed] = React.useState(false);
  const [groupsFailed, setGroupsFailed] = React.useState(false);
  // 各读面持久错误态（按面汇总）：轮询/重试成功才清错，失败保留上次成功快照但不给确定性空态结论。
  const [surfaceErrors, setSurfaceErrors] = React.useState<Record<string, string>>({});
  const [retrying, setRetrying] = React.useState(false);
  const setSurfaceError = React.useCallback((surface: string, message: string | null) => {
    setSurfaceErrors((current) => {
      if (message === null) {
        if (!(surface in current)) return current;
        const next = { ...current };
        delete next[surface];
        return next;
      }
      if (current[surface] === message) return current;
      return { ...current, [surface]: message };
    });
  }, []);
  const loadError = React.useMemo(() => {
    const labels: Record<string, string> = {
      flat: "发现列表",
      groups: "任务分组",
      stats: "统计汇总",
      assetTree: "资产树",
    };
    const parts = Object.entries(surfaceErrors).map(([surface, message]) => {
      const label = labels[surface] ?? (surface.startsWith("group:") ? "组内发现" : surface);
      return `${label}读取失败：${message}`;
    });
    return parts.length ? parts.join("；") : null;
  }, [surfaceErrors]);
  const [preferencesHydrated, setPreferencesHydrated] = React.useState(false);
  // 存量重评（E1-7）：两段式——dry-run 只列候选，确认后才 apply 落库。
  const [rerateCands, setRerateCands] = React.useState<number | null>(null);
  const [rerating, setRerating] = React.useState(false);
  const [page, setPage] = React.useState(1);
  const [pageSize, setPageSize] = React.useState(10);
  const [deepenFinding, setDeepenFinding] = React.useState<Finding | null>(null);
  const [retestFinding, setRetestFinding] = React.useState<Finding | null>(null);
  const [activeRetests, setActiveRetests] = React.useState<Record<string, ActiveFindingRetest>>({});
  const activeRetestFingerprint = Object.values(activeRetests)
    .map((item) => item.id)
    .join(",");
  const retestRefreshVersion = React.useRef(0);
  const [deepenDescription, setDeepenDescription] = React.useState("");
  const [deepening, setDeepening] = React.useState(false);
  const filterFingerprint = JSON.stringify([severity, status, vulnclass, task, sort, query]);
  const activeFilterFingerprint = React.useRef(filterFingerprint);
  activeFilterFingerprint.current = filterFingerprint;

  // 一个轻量请求覆盖所有行/视图，避免逐行拉取完整复测历史；等待上一轮完成再轮询。
  React.useEffect(() => {
    let disposed = false;
    let failed = false;
    let timer: ReturnType<typeof setTimeout>;
    async function refreshRetests() {
      const version = retestRefreshVersion.current;
      try {
        const rows = await api.activeFindingRetests();
        if (disposed || version !== retestRefreshVersion.current) return;
        setActiveRetests(Object.fromEntries(rows.map((item) => [item.finding_id, item])));
        failed = false;
      } catch (error) {
        if (!disposed && !failed) toast.error(`加载复测状态失败：${(error as Error).message}`);
        failed = true;
      } finally {
        if (!disposed) timer = setTimeout(() => void refreshRetests(), 3000);
      }
    }
    void refreshRetests();
    return () => {
      disposed = true;
      clearTimeout(timer);
    };
  }, []);

  React.useEffect(() => {
    const raw = getLocalStorageValue(FINDING_LIST_PREFERENCE_KEY);
    if (raw) {
      try {
        const parsed = JSON.parse(raw) as {
          view?: unknown;
          severity?: unknown;
          status?: unknown;
          vulnclass?: unknown;
          task?: unknown;
          sort?: unknown;
        };
        if (FINDING_VIEWS.includes(parsed.view as FindingView)) setView(parsed.view as FindingView);
        if (parsed.severity === "all" || SEVERITIES.includes(parsed.severity as Severity)) {
          setSeverity(parsed.severity as "all" | Severity);
        }
        if (parsed.status === "all" || FINDING_STATUSES.includes(parsed.status as FindingStatus)) {
          setStatus(parsed.status as "all" | FindingStatus);
        }
        if (typeof parsed.vulnclass === "string" && parsed.vulnclass) setVulnclass(parsed.vulnclass);
        if (typeof parsed.task === "string" && parsed.task) setTask(parsed.task);
        if (parsed.sort === "severity" || parsed.sort === "time") setSort(parsed.sort);
      } catch {
        // Ignore malformed or legacy preferences and retain the defaults.
      }
    }
    setPreferencesHydrated(true);
  }, []);

  React.useEffect(() => {
    if (!preferencesHydrated) return;
    setLocalStorageValue(
      FINDING_LIST_PREFERENCE_KEY,
      JSON.stringify({ view, severity, status, vulnclass, task, sort }),
    );
  }, [preferencesHydrated, severity, sort, status, task, view, vulnclass]);

  // 卡片/表格布局的记忆:水合一次,之后每次变化都写回。
  React.useEffect(() => {
    const raw = getLocalStorageValue(FINDINGS_LAYOUT_KEY);
    if (raw === "cards" || raw === "table") setLayout(raw);
  }, []);

  React.useEffect(() => {
    setLocalStorageValue(FINDINGS_LAYOUT_KEY, layout);
  }, [layout]);

  React.useEffect(() => {
    const timer = window.setTimeout(() => setQuery(search.trim()), 300);
    return () => window.clearTimeout(timer);
  }, [search]);

  // setFindings 同时改写两个视图缓存里的同一条发现,切换视图不会看到过期状态。
  const setFindings = React.useCallback((update: (current: Finding[]) => Finding[]) => {
    setFlat((current) => ({ ...current, items: update(current.items) }));
    setGroupFindings((current) => {
      const next: Record<string, GroupFindingsState> = {};
      for (const [key, state] of Object.entries(current)) {
        next[key] = { ...state, items: update(state.items) };
      }
      return next;
    });
  }, []);

  // 勾选导出:按 finding_id(独立表 id)记选中项,跨页保留。
  const [selectedIds, setSelectedIds] = React.useState<Set<string>>(() => new Set());
  // 导出弹窗状态:范围(当前筛选/全部/选中) × 格式(md 单文件/md 分文件 zip/csv/json)。
  const [exportOpen, setExportOpen] = React.useState(false);
  const [exportScope, setExportScope] = React.useState<"filtered" | "all" | "selected">("filtered");
  const [exportFormat, setExportFormat] = React.useState<
    "md-single" | "md-zip" | "csv" | "json" | "txt" | "sarif" | "html" | "doc" | "pdf"
  >("md-single");
  const [exporting, setExporting] = React.useState(false);

  const toggleSelected = React.useCallback((id: string, checked: boolean) => {
    setSelectedIds((prev) => {
      const next = new Set(prev);
      if (checked) next.add(id);
      else next.delete(id);
      return next;
    });
  }, []);

  const toggleSelectedPage = React.useCallback((ids: string[], checked: boolean) => {
    setSelectedIds((prev) => {
      const next = new Set(prev);
      for (const id of ids) {
        if (checked) next.add(id);
        else next.delete(id);
      }
      return next;
    });
  }, []);

  // 打开导出弹窗时,若有勾选项则默认范围切到「选中」,否则「当前筛选」。
  function openExport() {
    setExportScope(selectedIds.size > 0 ? "selected" : "filtered");
    setExportOpen(true);
  }

  async function doExport() {
    setExporting(true);
    try {
      await api.exportFindings({
        format: exportFormat,
        scope: exportScope,
        filters: { severity, status, vulnclass, task, query, sort },
        ids: [...selectedIds],
      });
      setExportOpen(false);
      toast.success("已开始下载导出文件");
    } catch (e) {
      toast.error(`导出失败：${(e as Error).message}`);
    } finally {
      setExporting(false);
    }
  }

  const flatRequest = React.useRef(0);
  const assetTreeRequest = React.useRef(0);
  const groupRequests = React.useRef<Record<string, number>>({});
  const groupsRequest = React.useRef(0);
  const flatStateRef = React.useRef(flat);
  const expandedGroupsRef = React.useRef(expandedGroups);
  const groupFindingsRef = React.useRef(groupFindings);
  const visibleGroupKeysRef = React.useRef<Set<string>>(new Set());
  flatStateRef.current = flat;
  expandedGroupsRef.current = expandedGroups;
  groupFindingsRef.current = groupFindings;
  visibleGroupKeysRef.current = new Set(groups.map(findingGroupKey));

  // 资产视图右侧列表 = 平铺列表 + 选中子树的筛选,所以两个视图共用一份列表状态。
  const activeAssetScope = view === "asset" ? assetScope : null;

  // loadFlat 拉取平铺视图的当前页;task 筛选交给后端,与分组视图共用同一批筛选条件。
  const loadFlat = React.useCallback(async () => {
    const requestFilter = filterFingerprint;
    if (activeFilterFingerprint.current !== requestFilter) return;
    const request = ++flatRequest.current;
    setFlat((current) => ({ ...current, loading: true }));
    try {
      const result = await api.findingsPage({
        page: flatPage,
        pageSize: flatPageSize,
        severity,
        status,
        vulnclass,
        task,
        query,
        sort,
        assetScope: activeAssetScope ?? undefined,
      });
      if (request !== flatRequest.current || activeFilterFingerprint.current !== requestFilter) return;
      setSurfaceError("flat", null);
      setFlat({ items: result.items, total: result.total, loaded: true, loading: false, failed: false });
    } catch (e) {
      if (request !== flatRequest.current || activeFilterFingerprint.current !== requestFilter) return;
      // Polling keeps the last successful snapshot visible, but records an explicit error.
      setSurfaceError("flat", (e as Error).message || "请求失败");
      setFlat((current) => ({ ...current, loading: false, failed: true }));
    }
  }, [
    activeAssetScope,
    filterFingerprint,
    flatPage,
    flatPageSize,
    severity,
    status,
    vulnclass,
    task,
    query,
    setSurfaceError,
    sort,
  ]);

  // loadAssetTree 取整棵资产树。树不随选中节点变化(否则选一下就塌成一条链),
  // 所以这里不带 assetScope。
  const loadAssetTree = React.useCallback(async () => {
    const requestFilter = filterFingerprint;
    if (activeFilterFingerprint.current !== requestFilter) return;
    const request = ++assetTreeRequest.current;
    setAssetTree((current) => ({ ...current, loading: true }));
    try {
      const result = await api.findingAssetTree({ severity, status, vulnclass, task, query, sort });
      if (request !== assetTreeRequest.current || activeFilterFingerprint.current !== requestFilter) return;
      setSurfaceError("assetTree", null);
      setAssetTree({
        nodes: result.nodes ?? [],
        findingTotal: result.finding_total ?? 0,
        truncated: Boolean(result.truncated),
        droppedKinds: result.dropped_kinds ?? [],
        loaded: true,
        loading: false,
      });
    } catch (e) {
      if (request !== assetTreeRequest.current || activeFilterFingerprint.current !== requestFilter) return;
      const message = (e as Error).message || "请求失败";
      setSurfaceError("assetTree", message);
      setAssetTree((current) => ({ ...current, loading: false }));
      toast.error(`资产树加载失败：${message}`);
    }
  }, [filterFingerprint, severity, status, vulnclass, task, query, setSurfaceError, sort]);

  const refreshGroups = React.useCallback(async () => {
    const requestFilter = filterFingerprint;
    if (activeFilterFingerprint.current !== requestFilter) return;
    const request = ++groupsRequest.current;
    try {
      const result = await api.findingGroups({
        page,
        pageSize,
        severity,
        status,
        vulnclass,
        task,
        query,
        sort,
      });
      if (request !== groupsRequest.current || activeFilterFingerprint.current !== requestFilter) return;
      setSurfaceError("groups", null);
      setGroupsFailed(false);
      setGroups(result.items);
      setGroupTotal(result.total);
      setTotal(result.finding_total);
    } catch (e) {
      if (request !== groupsRequest.current || activeFilterFingerprint.current !== requestFilter) return;
      // Polling keeps the last successful snapshot visible, but records an explicit error.
      setSurfaceError("groups", (e as Error).message || "请求失败");
      setGroupsFailed(true);
    }
  }, [filterFingerprint, page, pageSize, severity, status, vulnclass, task, query, setSurfaceError, sort]);

  const loadGroup = React.useCallback(
    async (key: string, groupPage: number, groupPageSize: number) => {
      const request = (groupRequests.current[key] ?? 0) + 1;
      const requestFilter = filterFingerprint;
      if (activeFilterFingerprint.current !== requestFilter) return;
      groupRequests.current[key] = request;
      setGroupFindings((current) => ({
        ...current,
        [key]: {
          items: current[key]?.items ?? [],
          total: current[key]?.total ?? 0,
          page: groupPage,
          pageSize: groupPageSize,
          loaded: current[key]?.loaded ?? false,
          loading: true,
          failed: current[key]?.failed ?? false,
        },
      }));
      try {
        const result = await api.findingsPage({
          page: groupPage,
          pageSize: groupPageSize,
          severity,
          status,
          vulnclass,
          task: key,
          query,
          sort,
        });
        if (groupRequests.current[key] !== request || activeFilterFingerprint.current !== requestFilter) return;
        setSurfaceError(`group:${key}`, null);
        setGroupFindings((current) => ({
          ...current,
          [key]: {
            items: result.items,
            total: result.total,
            page: result.page,
            pageSize: result.page_size,
            loaded: true,
            loading: false,
            failed: false,
          },
        }));
      } catch (e) {
        if (groupRequests.current[key] !== request || activeFilterFingerprint.current !== requestFilter) return;
        setSurfaceError(`group:${key}`, (e as Error).message || "请求失败");
        setGroupFindings((current) => ({
          ...current,
          [key]: {
            ...(current[key] ?? {
              items: [],
              total: 0,
              page: groupPage,
              pageSize: groupPageSize,
              loaded: false,
            }),
            loading: false,
            failed: true,
          },
        }));
      }
    },
    [filterFingerprint, severity, status, vulnclass, query, setSurfaceError, sort],
  );

  React.useEffect(() => {
    for (const [key, state] of Object.entries(groupFindings)) {
      if (!state.loaded || state.loading) continue;
      const lastPage = Math.max(1, Math.ceil(state.total / state.pageSize));
      if (state.page > lastPage) void loadGroup(key, lastPage, state.pageSize);
    }
  }, [groupFindings, loadGroup]);

  const toggleGroup = React.useCallback(
    (key: string) => {
      const opening = !expandedGroups.has(key);
      const next = new Set(expandedGroups);
      if (opening) next.add(key);
      else next.delete(key);
      setExpandedGroups(next);
      const state = groupFindings[key];
      if (opening && !state?.loaded && !state?.loading) {
        void loadGroup(key, state?.page ?? 1, state?.pageSize ?? 10);
      }
    },
    [expandedGroups, groupFindings, loadGroup],
  );

  // 行内改动后刷新当前视图:平铺视图重拉当前页,分组视图刷组头 + 该发现所在的组。
  const refreshAfterMutation = React.useCallback(
    (finding: Finding, removed = false) => {
      if (view === "asset") {
        // 资产视图不轮询,所以改完要顺带把树的计数也重新算一次。
        void loadFlat();
        void loadAssetTree();
        return;
      }
      if (view === "flat") {
        // 删空最后一页时,页码由越界修正 effect 回退并连带重新加载。
        void loadFlat();
        return;
      }
      void refreshGroups();
      const key = finding.task_id ?? UNASSIGNED_TASK;
      const state = groupFindingsRef.current[key];
      if (state?.loaded) {
        const nextTotal = Math.max(0, state.total - (removed ? 1 : 0));
        const lastPage = Math.max(1, Math.ceil(nextTotal / state.pageSize));
        void loadGroup(key, Math.min(state.page, lastPage), state.pageSize);
      }
    },
    [loadAssetTree, loadFlat, loadGroup, refreshGroups, view],
  );

  // Reset every view's pagination and expansion when a shared finding filter changes.
  React.useEffect(() => {
    void filterFingerprint;
    setPage(1);
    setExpanded(null);
    setExpandedGroups(new Set());
    setGroupFindings({});
    setGroupsFailed(false);
    setFlatPage(1);
    setFlat(EMPTY_FLAT_STATE);
    // 筛选变了树也会变,原先选中的节点可能已经不在树里,退回「全部资产」。
    setAssetScope(null);
    setAssetTree(EMPTY_ASSET_TREE);
    // 旧筛选下的列表/分组错误不再适用；统计汇总与资产树各自随轮询/重拉清错。
    setSurfaceErrors((current) =>
      Object.fromEntries(Object.entries(current).filter(([surface]) => surface === "stats" || surface === "assetTree")),
    );
  }, [filterFingerprint]);

  // 换资产节点等于换了一份结果集,回到第一页。
  React.useEffect(() => {
    void assetScope;
    setFlatPage(1);
  }, [assetScope]);

  // 资产树只在进入视图 / 筛选变化时查一次(以及本页改动发现后由
  // refreshAfterMutation 主动重拉),不做轮询。
  React.useEffect(() => {
    if (!preferencesHydrated || view !== "asset") return;
    void activeRetestFingerprint; // 复测结束可能改变状态筛选下的资产计数。
    void loadAssetTree();
  }, [activeRetestFingerprint, loadAssetTree, preferencesHydrated, view]);

  // 只轮询当前视图:平铺视图刷当前页,分组视图刷组头与每个已展开的组(其分页彼此独立)。
  // 资产视图只查一次(见下面的 return),它的左树是导航结构,没必要每 5 秒重算。
  // 等偏好水合后再发首个请求,否则会先按默认视图/筛选白拉一次。
  React.useEffect(() => {
    if (!preferencesHydrated) return;
    void activeRetestFingerprint; // 包括不定时轮询的资产视图，也在复测结束后刷新处置状态。
    const refresh = () => {
      if (view === "flat" || view === "asset") {
        if (!flatStateRef.current.loading) void loadFlat();
        return;
      }
      void refreshGroups();
      for (const key of expandedGroupsRef.current) {
        if (!visibleGroupKeysRef.current.has(key)) continue;
        const state = groupFindingsRef.current[key];
        if (state?.loaded && !state.loading) void loadGroup(key, state.page, state.pageSize);
      }
    };
    refresh();
    if (view === "asset") return;
    const timer = visibleSetInterval(refresh, 5000);
    return () => timer();
  }, [activeRetestFingerprint, loadFlat, loadGroup, preferencesHydrated, refreshGroups, view]);

  React.useEffect(() => {
    const lastPage = Math.max(1, Math.ceil(groupTotal / pageSize));
    if (page > lastPage) setPage(lastPage);
  }, [groupTotal, page, pageSize]);

  React.useEffect(() => {
    if (!flat.loaded) return;
    const lastPage = Math.max(1, Math.ceil(flat.total / flatPageSize));
    if (flatPage > lastPage) setFlatPage(lastPage);
  }, [flat.loaded, flat.total, flatPage, flatPageSize]);

  // Whole-table aggregates (stat cards + vuln-class options) — independent of the
  // current page, so they stay exact. 失败留持久错误态，不把全 0 当成统计结论。
  const statsRequest = React.useRef(0);
  const loadStats = React.useCallback(async () => {
    const request = ++statsRequest.current;
    try {
      const s = await api.findingStats();
      if (request !== statsRequest.current) return;
      setStats(s);
      setStatsLoaded(true);
      setStatsFailed(false);
      setSurfaceError("stats", null);
    } catch (e) {
      if (request !== statsRequest.current) return;
      setStatsFailed(true);
      setSurfaceError("stats", (e as Error).message || "请求失败");
    }
  }, [setSurfaceError]);

  React.useEffect(() => {
    void loadStats();
    const t = visibleSetInterval(() => void loadStats(), 5000);
    return () => t();
  }, [loadStats]);

  // 错误横幅的「重试」：重拉所有曾失败的读面（含不轮询的资产树与已折叠分组）及当前视图/统计。
  const retryLoads = React.useCallback(async () => {
    setRetrying(true);
    try {
      const failed = new Set(Object.keys(surfaceErrors));
      const groupKeys = Array.from(
        new Set([
          ...(view === "grouped"
            ? Array.from(expandedGroupsRef.current).filter((key) => visibleGroupKeysRef.current.has(key))
            : []),
          ...Array.from(failed)
            .filter((surface) => surface.startsWith("group:"))
            .map((surface) => surface.slice("group:".length)),
        ]),
      );
      await Promise.allSettled([
        view === "grouped" ? refreshGroups() : loadFlat(),
        loadStats(),
        loadAssetTree(),
        ...(failed.has("groups") && view !== "grouped" ? [refreshGroups()] : []),
        ...(failed.has("flat") && view === "grouped" ? [loadFlat()] : []),
        ...groupKeys.map((key) => {
          const state = groupFindingsRef.current[key];
          return loadGroup(key, state?.page ?? 1, state?.pageSize ?? 10);
        }),
      ]);
    } finally {
      setRetrying(false);
    }
  }, [loadAssetTree, loadFlat, loadGroup, loadStats, refreshGroups, surfaceErrors, view]);

  React.useEffect(() => {
    if (!statsLoaded) return;
    if (vulnclass !== "all" && !stats.vulnclasses.includes(vulnclass)) setVulnclass("all");
    if (task !== "all") {
      // task 可为逗号分隔的多任务 id（含 UNASSIGNED_TASK 哨兵）：逐项校验，
      // 只剔除已失效 id，保留仍合法的多选；全部失效才退回 "all"。
      const validIds = new Set((stats.tasks ?? []).map((option) => String(option.id)));
      const kept = Array.from(
        new Set(
          task
            .split(",")
            .map((id) => id.trim())
            .filter((id) => id === UNASSIGNED_TASK || validIds.has(id)),
        ),
      );
      const next = kept.length === 0 ? "all" : kept.join(",");
      if (next !== task) setTask(next);
    }
  }, [stats, statsLoaded, task, vulnclass]);

  // updateStatus optimistically flips one finding's triage state, reverting on error.
  const updateStatus = React.useCallback(
    async (f: Finding, next: FindingStatus) => {
      if (!f.finding_id || next === f.status) return;
      const prev = f.status;
      setFindings((cur) => cur.map((x) => (isSameFinding(x, f) ? { ...x, status: next } : x)));
      try {
        await api.setFindingStatus(f.finding_id, next);
        toast.success(`已标记为「${statusMeta("finding", next).label}」`);
        // refresh stat cards (pending count) and drop the row if it no longer matches the status filter
        void loadStats();
        if (status !== "all" && next !== status) {
          setFindings((cur) => cur.filter((x) => !isSameFinding(x, f)));
          setTotal((t) => Math.max(0, t - 1));
          setFlat((cur) => ({ ...cur, total: Math.max(0, cur.total - 1) }));
        }
        refreshAfterMutation(f);
      } catch (e) {
        setFindings((cur) => cur.map((x) => (isSameFinding(x, f) ? { ...x, status: prev } : x)));
        toast.error(`更新失败：${(e as Error).message}`);
      }
    },
    [loadStats, refreshAfterMutation, setFindings, status],
  );

  // 行内展开的详细报告缓存按全局稳定行键存。report 是大段 Markdown,列表查询不带它,
  // 故展开时才按 finding_id 单独拉取一次;done 且文本为空 = 该漏洞暂无报告。
  const [reports, setReports] = React.useState<Record<string, FindingReport>>({});

  // 行内可编辑缓冲:当前展开行的名称/类别/严重等级,展开时用该行数据初始化,收起清空。
  // 单行展开,故一份缓冲即可。
  const [edit, setEdit] = React.useState<FindingEdit | null>(null);
  const [saving, setSaving] = React.useState(false);

  // toggle 展开/收起一行;新展开时初始化编辑缓冲,并(尚未取过时)按 finding_id 拉一次报告缓存。
  const toggleRow = React.useCallback(
    (f: Finding) => {
      const key = findingRowKey(f);
      const willOpen = expanded !== key;
      setExpanded(willOpen ? key : null);
      if (!willOpen) {
        setEdit(null);
        return;
      }
      setEdit({ name: f.name ?? "", vulnclass: f.vulnclass, severity: f.severity });
      if (!f.finding_id || reports[key]) return;
      const fid = f.finding_id;
      setReports((r) => ({ ...r, [key]: { status: "loading", text: "" } }));
      api
        .getFinding(fid)
        .then((full) => setReports((r) => ({ ...r, [key]: { status: "done", text: full.report ?? "" } })))
        .catch(() => setReports((r) => ({ ...r, [key]: { status: "error", text: "" } })));
    },
    [expanded, reports],
  );

  // saveEdit 保存当前展开行的名称/类别/严重等级,回写本地列表并刷新统计(类别下拉/严重计数可能变)。
  const saveEdit = React.useCallback(
    async (f: Finding) => {
      if (!f.finding_id || !edit) return;
      setSaving(true);
      try {
        const updated = await api.updateFinding(f.finding_id, {
          name: edit.name.trim(),
          vulnclass: edit.vulnclass.trim(),
          severity: edit.severity,
        });
        setFindings((cur) =>
          cur.map((x) =>
            isSameFinding(x, f)
              ? { ...x, name: updated.name, vulnclass: updated.vulnclass, severity: updated.severity }
              : x,
          ),
        );
        toast.success("已保存");
        void loadStats();
        refreshAfterMutation(f);
      } catch (e) {
        toast.error(`保存失败：${(e as Error).message}`);
      } finally {
        setSaving(false);
      }
    },
    [edit, loadStats, refreshAfterMutation, setFindings],
  );

  // runRerate 存量重评（E1-7）：确定性规则出候选（severity 乱值/纯信息泄露虚高），
  // 第一段 dry-run 只读，第二段 apply 才落库——改判级是人做决定。
  const runRerate = async (apply: boolean) => {
    setRerating(true);
    try {
      const r = await api.findingsRerate(null, apply);
      if (!apply) {
        setRerateCands(r.count);
        toast.success(r.count > 0 ? `重评候选 ${r.count} 条（未落库，确认后应用）` : "无重评候选");
      } else {
        toast.success(`已应用改判 ${r.applied}/${r.count} 条`);
        setRerateCands(null);
        void loadFlat();
        // 资产视图无轮询，改判后需主动重算资产树计数（失败由 loadAssetTree 自行提示）。
        void loadAssetTree();
        void loadStats();
      }
    } catch (e) {
      toast.error(`重评失败：${(e as Error).message}`);
    } finally {
      setRerating(false);
    }
  };

  // deleteFinding 删除一个漏洞(需二次确认):删成功后从列表移除、收起行、刷新统计。
  const deleteFinding = React.useCallback(
    async (f: Finding) => {
      if (!f.finding_id) return;
      try {
        await api.deleteFinding(f.finding_id);
        setFindings((cur) => cur.filter((x) => !isSameFinding(x, f)));
        setSelectedIds((current) => {
          const next = new Set(current);
          next.delete(f.finding_id as string);
          return next;
        });
        setTotal((t) => Math.max(0, t - 1));
        setFlat((cur) => ({ ...cur, total: Math.max(0, cur.total - 1) }));
        const rowKey = findingRowKey(f);
        setExpanded((cur) => (cur === rowKey ? null : cur));
        toast.success("已删除漏洞");
        void loadStats();
        refreshAfterMutation(f, true);
      } catch (e) {
        toast.error(`删除失败：${(e as Error).message}`);
      }
    },
    [loadStats, refreshAfterMutation, setFindings],
  );

  const openDeepen = React.useCallback((f: Finding) => {
    setDeepenFinding(f);
    setDeepenDescription("");
  }, []);

  async function submitDeepen() {
    if (!deepenFinding?.finding_id || !deepenDescription.trim() || deepening) return;
    setDeepening(true);
    try {
      const result = await api.deepenFinding(deepenFinding.finding_id, deepenDescription.trim());
      toast.success(
        result.queued
          ? `深入意图 #${result.intent_id} 已进入任务队列`
          : `已创建高优先级 Worker 意图 #${result.intent_id}`,
      );
      refreshAfterMutation(deepenFinding);
      setDeepenFinding(null);
      setDeepenDescription("");
    } catch (error) {
      toast.error(`提交失败：${(error as Error).message}`);
    } finally {
      setDeepening(false);
    }
  }

  // 统计卡已提取为 <FindingStatsCards stats={stats} />（0.14.8 G1 温和拆分试点，
  // 零行为变化；页文件的后续拆分按同款粒度分批推进）。

  // 导出弹窗里「当前筛选」的条数:两个视图的筛选一致,只是统计口径来源不同。
  // 平铺与资产视图共用 flat 列表状态,分组视图的口径来自组接口的 finding_total。
  const filteredTotal = view === "grouped" ? total : flat.total;
  const assetPath = React.useMemo(
    () => (view === "asset" ? assetPathOf(assetTree.nodes, assetScope) : []),
    [assetScope, assetTree.nodes, view],
  );

  const rowProps = {
    selectedIds,
    onToggleSelected: toggleSelected,
    onToggleSelectedPage: toggleSelectedPage,
    expandedKey: expanded,
    onToggleRow: toggleRow,
    reports,
    edit,
    onEditChange: setEdit,
    saving,
    onSave: saveEdit,
    onStatusChange: updateStatus,
    onRetest: setRetestFinding,
    activeRetests,
    onDeepen: openDeepen,
    onDelete: deleteFinding,
  };

  // 平铺视图与资产视图右侧是同一份列表 + 同一份分页,只是筛选条件不同;
  // 卡片流与表格消费同一页数据,差异只在行渲染。
  const flatListBody =
    layout === "cards" ? (
      <FindingsCards
        items={flat.items}
        activeRetests={activeRetests}
        onRetest={setRetestFinding}
        onDeepen={openDeepen}
        failed={flat.failed}
      />
    ) : (
      <FindingsTable items={flat.items} selectAllLabel="选择当前页全部" failed={flat.failed} {...rowProps} />
    );

  const flatListCard = (
    /* 视口绑定（0.17.88）：列表区卡内滚动，分页钉在滚动区下方不随之滚走。 */
    <Card className="flex min-h-0 flex-1 flex-col gap-0 overflow-hidden py-0">
      <CardContent className="flex min-h-0 flex-1 flex-col px-0">
        {flat.loading && !flat.loaded ? (
          <div className="flex min-h-36 items-center justify-center">
            <Spinner />
          </div>
        ) : (
          <>
            {flat.failed && flat.items.length > 0 && (
              <p className="text-muted-foreground border-b px-4 py-1.5 text-xs">
                读取失败，以下为上次成功读取的快照，状态未知
              </p>
            )}
            <div className="min-h-0 flex-1 overflow-auto">{flatListBody}</div>
            <TablePagination
              page={flatPage}
              pageSize={flatPageSize}
              total={flat.total}
              onPageChange={setFlatPage}
              onPageSizeChange={(nextSize) => {
                setFlatPageSize(nextSize);
                setFlatPage(1);
              }}
              pageSizeOptions={[10, 20, 50, 100]}
            />
          </>
        )}
      </CardContent>
    </Card>
  );

  return (
    /* 视口绑定（0.17.88）：页面不再被长列表拉长，各视图列表区内滚（同 assets 模式）。 */
    <div className="flex h-[calc(100vh-6rem)] min-h-0 flex-col gap-4 md:gap-6">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h1 className="font-semibold text-xl tracking-tight">发现</h1>
          <p className="text-muted-foreground text-sm">跨任务漏洞汇总</p>
        </div>
        {rerateCands !== null && rerateCands > 0 ? (
          <Button
            size="sm"
            variant="destructive"
            className="h-8 text-xs"
            disabled={rerating}
            onClick={() => runRerate(true)}
          >
            应用改判（{rerateCands} 条）
          </Button>
        ) : (
          <Button
            size="sm"
            variant="outline"
            className="h-8 text-xs"
            disabled={rerating}
            onClick={() => runRerate(false)}
          >
            {rerating ? "评估中…" : "存量重评"}
          </Button>
        )}
        <Tabs value={view} onValueChange={(v) => setView(v as FindingView)}>
          <TabsList>
            <TabsTrigger value="flat">全部发现</TabsTrigger>
            <TabsTrigger value="grouped">按任务分组</TabsTrigger>
            <TabsTrigger value="asset">按资产</TabsTrigger>
          </TabsList>
        </Tabs>
      </div>
      <div className="flex min-h-0 flex-1 flex-col gap-4 md:gap-6">
        <FindingStatsCards stats={stats} failed={statsFailed} />
        {loadError && (
          <div
            role="alert"
            className="flex flex-wrap items-center justify-between gap-2 rounded-md border border-destructive/40 bg-destructive/10 px-3 py-2 text-destructive text-xs"
          >
            <span>
              {loadError}
              {statsFailed || flat.failed || groupsFailed ? "；失败时保留上次成功快照，状态未知" : ""}
            </span>
            <Button
              size="sm"
              variant="outline"
              className="h-7 text-xs"
              disabled={retrying}
              onClick={() => void retryLoads()}
            >
              {retrying ? "重试中…" : "重试"}
            </Button>
          </div>
        )}

        <div className="flex flex-wrap items-center gap-2">
          <InputGroup className="w-full sm:w-72">
            <InputGroupInput
              type="search"
              value={search}
              onChange={(event) => setSearch(event.target.value)}
              placeholder="检索漏洞内容"
              aria-label="检索漏洞内容"
            />
            <InputGroupAddon>
              <SearchIcon aria-hidden="true" />
            </InputGroupAddon>
          </InputGroup>

          <ToggleGroup
            type="single"
            value={severity}
            onValueChange={(value) => value && setSeverity(value as "all" | Severity)}
            variant="outline"
            size="sm"
            spacing={0}
          >
            {(
              [
                ["all", "全部"],
                ["critical", "严重"],
                ["high", "高危"],
                ["medium", "中危"],
                ["low", "低危"],
                ["info", "信息"],
              ] as const
            ).map(([val, label]) => (
              <ToggleGroupItem key={val} value={val} aria-label={`按${label}等级筛选`}>
                {label}
              </ToggleGroupItem>
            ))}
          </ToggleGroup>

          <Select value={status} onValueChange={(v) => setStatus(v as "all" | FindingStatus)}>
            <SelectTrigger size="sm" className="w-32">
              <SelectValue placeholder="状态" />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="all">全部状态</SelectItem>
              {FINDING_STATUSES.map((st) => (
                <SelectItem key={st} value={st}>
                  {statusMeta("finding", st).label}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>

          <Select value={vulnclass} onValueChange={setVulnclass}>
            <SelectTrigger size="sm" className="w-40">
              <SelectValue placeholder="漏洞类型" />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="all">全部类型</SelectItem>
              {stats.vulnclasses.map((vc) => (
                <SelectItem key={vc} value={vc}>
                  {vc}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>

          {/* 0.15.43 多任务合并筛选：多选任务（逗号串传后端，where 支持多值 OR） */}
          <TaskMultiSelect task={task} setTask={setTask} tasks={stats.tasks ?? []} />

          <Select value={sort} onValueChange={(v) => setSort(v as "severity" | "time")}>
            <SelectTrigger size="sm" className="w-36">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="severity">按严重度</SelectItem>
              <SelectItem value="time">按时间</SelectItem>
            </SelectContent>
          </Select>

          {/* 卡片/表格切换:只对平铺与资产视图生效,分组视图维持表格。 */}
          {(view === "flat" || view === "asset") && (
            <ToggleGroup
              type="single"
              value={layout}
              onValueChange={(v) => v && setLayout(v as FindingsLayout)}
              variant="outline"
              size="sm"
              spacing={0}
            >
              <ToggleGroupItem value="cards" aria-label="切换为卡片视图">
                卡片
              </ToggleGroupItem>
              <ToggleGroupItem value="table" aria-label="切换为表格视图">
                表格
              </ToggleGroupItem>
            </ToggleGroup>
          )}

          <div className="ml-auto flex items-center gap-3">
            {selectedIds.size > 0 && (
              <span className="text-muted-foreground text-xs tabular-nums">已选 {selectedIds.size} 条</span>
            )}
            <Button size="sm" variant="outline" onClick={openExport}>
              <DownloadIcon /> 导出
            </Button>
          </div>
        </div>

        {view === "flat" && flatListCard}

        {view === "asset" && (
          <div className="grid min-h-0 flex-1 items-start gap-4 lg:grid-cols-[20rem_minmax(0,1fr)] xl:grid-cols-[24rem_minmax(0,1fr)]">
            <Card className="gap-0 py-3 lg:sticky lg:top-4">
              <CardContent className="flex flex-col px-3">
                {assetTree.loading && !assetTree.loaded ? (
                  <div className="flex min-h-36 items-center justify-center">
                    <Spinner />
                  </div>
                ) : (
                  <AssetTree
                    nodes={assetTree.nodes}
                    selected={assetScope}
                    onSelect={setAssetScope}
                    loading={assetTree.loading}
                    truncated={assetTree.truncated}
                    droppedKinds={assetTree.droppedKinds}
                    findingTotal={assetTree.findingTotal}
                    onRefresh={() => void loadAssetTree()}
                  />
                )}
              </CardContent>
            </Card>
            <div className="flex min-h-0 min-w-0 flex-col gap-2">
              <div className="flex min-w-0 flex-wrap items-center gap-1 text-muted-foreground text-sm">
                <button
                  type="button"
                  className={cn("hover:text-foreground", assetScope === null && "font-medium text-foreground")}
                  onClick={() => setAssetScope(null)}
                >
                  全部资产
                </button>
                {assetPath.map((node) => (
                  <React.Fragment key={node.key}>
                    <ChevronRightIcon className="size-3.5 shrink-0" aria-hidden="true" />
                    <button
                      type="button"
                      className={cn(
                        "max-w-[16rem] truncate hover:text-foreground",
                        node.key === assetScope && "font-medium text-foreground",
                      )}
                      title={node.label}
                      onClick={() => setAssetScope(node.key)}
                    >
                      {node.display}
                    </button>
                  </React.Fragment>
                ))}
                <span className="ml-auto shrink-0 text-xs tabular-nums">共 {flat.failed ? "—" : flat.total} 条</span>
              </div>
              {flatListCard}
            </div>
          </div>
        )}

        {view === "grouped" && (
          /* 分组视图（0.17.88）：组列表整体视口内滚动，组内分页随内容流、
             外层分页钉在下方，两层分页都保持可达。 */
          <div className="flex min-h-0 flex-1 flex-col gap-3">
            <div className="min-h-0 flex-1 space-y-3 overflow-y-auto pr-1">
              {groups.map((group) => {
                const key = findingGroupKey(group);
                const groupOpen = expandedGroups.has(key);
                const state = groupFindings[key] ?? {
                  items: [],
                  total: group.count,
                  page: 1,
                  pageSize: 10,
                  loaded: false,
                  loading: false,
                  failed: false,
                };
                return (
                  <Card key={key} className="gap-0 py-0">
                    <CardHeader className="px-4 py-3">
                      <div className="flex min-w-0 flex-wrap items-center gap-3">
                        <button
                          type="button"
                          className="flex min-w-0 flex-1 items-center gap-3 text-left"
                          aria-expanded={groupOpen}
                          onClick={() => toggleGroup(key)}
                        >
                          <ChevronRightIcon
                            className={cn(
                              "size-4 shrink-0 text-muted-foreground transition-transform",
                              groupOpen && "rotate-90",
                            )}
                          />
                          <div className="flex min-w-0 flex-col gap-1">
                            <CardTitle className="truncate text-sm">
                              {group.task_id === null
                                ? "未关联 / 任务已删除"
                                : group.task_name
                                  ? `${group.task_name}（任务 #${group.task_id}）`
                                  : `任务 #${group.task_id}`}
                            </CardTitle>
                            <CardDescription className="truncate" title={group.task_description}>
                              {group.task_description || "来源任务不可用"}
                            </CardDescription>
                          </div>
                        </button>
                        <div className="flex flex-wrap items-center gap-2">
                          {group.task_status && <StatusBadge domain="task" value={group.task_status} dot />}
                          {SEVERITIES.map((level) => {
                            const count = group[level];
                            if (count === 0) return null;
                            return (
                              <span key={level} className="inline-flex items-center gap-1">
                                <StatusBadge domain="severity" value={level} dot />
                                <span className="text-muted-foreground text-xs tabular-nums">{count}</span>
                              </span>
                            );
                          })}
                          <span className="text-muted-foreground text-xs tabular-nums">
                            {fmtTime(group.last_found_at)}
                          </span>
                          {group.task_id !== null && (
                            <Button size="icon-sm" variant="ghost" asChild>
                              <Link
                                href={`/function/tasks/detail?id=${group.task_id}`}
                                aria-label={`查看任务 #${group.task_id}`}
                              >
                                <ArrowUpRightIcon />
                              </Link>
                            </Button>
                          )}
                        </div>
                      </div>
                    </CardHeader>
                    {groupOpen && (
                      <CardContent className="px-0">
                        {state.loading && !state.loaded ? (
                          <div className="flex min-h-36 items-center justify-center">
                            <Spinner />
                          </div>
                        ) : (
                          <>
                            <FindingsTable
                              items={state.items}
                              selectAllLabel="选择本组当前页全部"
                              failed={state.failed}
                              {...rowProps}
                            />
                            <TablePagination
                              page={state.page}
                              pageSize={state.pageSize}
                              total={state.total}
                              onPageChange={(nextPage) => void loadGroup(key, nextPage, state.pageSize)}
                              onPageSizeChange={(nextSize) => void loadGroup(key, 1, nextSize)}
                            />
                          </>
                        )}
                      </CardContent>
                    )}
                  </Card>
                );
              })}
              {groups.length === 0 && groupsFailed && (
                <Card>
                  <CardContent className="py-12 text-center text-muted-foreground text-sm">
                    读取失败，状态未知，请点击上方「重试」
                  </CardContent>
                </Card>
              )}
              {groups.length === 0 && !groupsFailed && (
                <Card>
                  <CardContent className="py-12 text-center text-muted-foreground text-sm">
                    没有匹配的发现。
                  </CardContent>
                </Card>
              )}
            </div>
            <TablePagination
              page={page}
              pageSize={pageSize}
              total={groupTotal}
              onPageChange={setPage}
              onPageSizeChange={(nextPageSize) => {
                setPageSize(nextPageSize);
                setPage(1);
              }}
              pageSizeOptions={[5, 10, 20]}
            />
          </div>
        )}
      </div>

      {retestFinding?.finding_id ? (
        <FindingRetestDialog
          key={retestFinding.finding_id}
          findingId={retestFinding.finding_id}
          findingName={retestFinding.name || retestFinding.vulnclass || retestFinding.summary}
          onStarted={(retest) => {
            const findingId = retestFinding.finding_id;
            if (!findingId || retest.conversation_id == null || !["pending", "running"].includes(retest.status)) return;
            retestRefreshVersion.current++;
            const active: ActiveFindingRetest = {
              id: retest.id,
              finding_id: findingId,
              conversation_id: retest.conversation_id,
              status: retest.status === "pending" ? "pending" : "running",
            };
            setActiveRetests((current) => ({ ...current, [findingId]: active }));
          }}
          onClose={() => setRetestFinding(null)}
        />
      ) : null}

      <Dialog
        open={deepenFinding !== null}
        onOpenChange={(open) => {
          if (open || deepening) return;
          setDeepenFinding(null);
          setDeepenDescription("");
        }}
      >
        <DialogContent>
          <DialogHeader>
            <DialogTitle>深入利用漏洞</DialogTitle>
            <DialogDescription className="break-words">
              将在原任务 #{deepenFinding?.task_id} 中创建优先级 10 的 Worker 意图，基于当前漏洞开展二次验证：
              {deepenFinding?.name || deepenFinding?.vulnclass || deepenFinding?.summary}
            </DialogDescription>
          </DialogHeader>
          <FieldGroup>
            <Field>
              <FieldLabel htmlFor="finding-deepen-description">利用描述</FieldLabel>
              <Textarea
                id="finding-deepen-description"
                value={deepenDescription}
                onChange={(event) => setDeepenDescription(event.target.value)}
                maxLength={4000}
                placeholder="描述需要验证的利用路径、边界条件、目标或期望证据"
                disabled={deepening}
              />
              <FieldDescription className="flex justify-between gap-3">
                <span>新意图会继承该漏洞的资产锚点。</span>
                <span className="shrink-0 tabular-nums">{deepenDescription.length} / 4000</span>
              </FieldDescription>
            </Field>
          </FieldGroup>
          <DialogFooter>
            <Button
              variant="outline"
              onClick={() => {
                setDeepenFinding(null);
                setDeepenDescription("");
              }}
              disabled={deepening}
            >
              取消
            </Button>
            <Button onClick={submitDeepen} disabled={deepening || !deepenDescription.trim()}>
              {deepening && <Spinner data-icon="inline-start" />}
              创建深入意图
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <Dialog open={exportOpen} onOpenChange={setExportOpen}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>导出发现</DialogTitle>
            <DialogDescription>选择导出范围与格式,生成后浏览器会自动下载。</DialogDescription>
          </DialogHeader>

          <div className="flex flex-col gap-5 py-1">
            <div className="flex flex-col gap-2">
              <span className="text-muted-foreground text-xs">导出范围</span>
              <RadioGroup value={exportScope} onValueChange={(v) => setExportScope(v as typeof exportScope)}>
                <label htmlFor="export-scope-filtered" className="flex items-center gap-2 text-sm">
                  <RadioGroupItem id="export-scope-filtered" value="filtered" /> 导出当前筛选结果（共 {filteredTotal}{" "}
                  条）
                </label>
                <label htmlFor="export-scope-all" className="flex items-center gap-2 text-sm">
                  <RadioGroupItem id="export-scope-all" value="all" /> 导出全部
                </label>
                <label
                  htmlFor="export-scope-selected"
                  className={cn("flex items-center gap-2 text-sm", selectedIds.size === 0 && "text-muted-foreground")}
                >
                  <RadioGroupItem id="export-scope-selected" value="selected" disabled={selectedIds.size === 0} />
                  导出勾选的 {selectedIds.size} 条
                </label>
              </RadioGroup>
            </div>

            <div className="flex flex-col gap-2">
              <span className="text-muted-foreground text-xs">导出格式</span>
              <RadioGroup value={exportFormat} onValueChange={(v) => setExportFormat(v as typeof exportFormat)}>
                <label htmlFor="export-format-md-single" className="flex items-center gap-2 text-sm">
                  <RadioGroupItem id="export-format-md-single" value="md-single" /> Markdown 汇总报告（单个 .md 文件）
                </label>
                <label htmlFor="export-format-md-zip" className="flex items-center gap-2 text-sm">
                  <RadioGroupItem id="export-format-md-zip" value="md-zip" /> Markdown 分文件（一漏洞一 .md,打包 .zip）
                </label>
                <label htmlFor="export-format-csv" className="flex items-center gap-2 text-sm">
                  <RadioGroupItem id="export-format-csv" value="csv" /> CSV 表格（.csv）
                </label>
                <label htmlFor="export-format-json" className="flex items-center gap-2 text-sm">
                  <RadioGroupItem id="export-format-json" value="json" /> JSON（.json）
                </label>
                {/* 0.15.36 导出补全：TXT/SARIF/HTML；0.15.43 收尾：DOC/打印即 PDF */}
                <label htmlFor="export-format-txt" className="flex items-center gap-2 text-sm">
                  <RadioGroupItem id="export-format-txt" value="txt" /> 纯文本（.txt，邮件/工单形态）
                </label>
                <label htmlFor="export-format-sarif" className="flex items-center gap-2 text-sm">
                  <RadioGroupItem id="export-format-sarif" value="sarif" /> SARIF 2.1.0（.sarif.json，GitHub/VS Code）
                </label>
                <label htmlFor="export-format-html" className="flex items-center gap-2 text-sm">
                  <RadioGroupItem id="export-format-html" value="html" /> HTML 报告（.html）
                </label>
                <label htmlFor="export-format-doc" className="flex items-center gap-2 text-sm">
                  <RadioGroupItem id="export-format-doc" value="doc" /> Word 文档（.doc，可直接编辑）
                </label>
                <label htmlFor="export-format-pdf" className="flex items-center gap-2 text-sm">
                  <RadioGroupItem id="export-format-pdf" value="pdf" /> PDF（打开后自动唤起打印，另存为 PDF）
                </label>
              </RadioGroup>
            </div>
          </div>

          <DialogFooter>
            <Button variant="outline" onClick={() => setExportOpen(false)} disabled={exporting}>
              取消
            </Button>
            <Button onClick={doExport} disabled={exporting || (exportScope === "selected" && selectedIds.size === 0)}>
              <DownloadIcon /> {exporting ? "导出中…" : "导出"}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </div>
  );
}

// TaskMultiSelect 是任务筛选的多选面板（0.15.43 多任务合并导出）：
// task 状态值 = "all"（不筛选）或逗号分隔任务 id 串（含 UNASSIGNED_TASK 哨兵），
// 直传后端 where() 的多值 OR——UI 多选，传输层零新协议。
function TaskMultiSelect({
  task,
  setTask,
  tasks,
}: {
  task: string;
  setTask: (v: string) => void;
  tasks: FindingTaskOption[];
}) {
  const [open, setOpen] = React.useState(false);
  const selected = React.useMemo(() => new Set(task === "all" ? [] : task.split(",")), [task]);
  const label = React.useMemo(() => {
    if (task === "all" || selected.size === 0) return "全部任务";
    if (selected.size === 1) {
      const only = [...selected][0];
      if (only === UNASSIGNED_TASK) return "未关联 / 任务已删除";
      const t = tasks.find((x) => String(x.id) === only);
      if (t) return t.name || t.description || `任务 #${only}`;
      return `任务 #${only}`;
    }
    return `已选 ${selected.size} 个任务（合并）`;
  }, [task, selected, tasks]);

  const toggle = (id: string) => {
    const next = new Set(selected);
    if (next.has(id)) {
      next.delete(id);
    } else {
      next.add(id);
    }
    setTask(next.size === 0 ? "all" : [...next].join(","));
  };

  return (
    <Popover open={open} onOpenChange={setOpen}>
      <PopoverTrigger asChild>
        <Button variant="outline" size="sm" className="w-48 justify-between font-normal">
          <span className="min-w-0 truncate" title={label}>
            {label}
          </span>
          <ChevronDownIcon className="size-3.5 shrink-0 opacity-50" />
        </Button>
      </PopoverTrigger>
      <PopoverContent align="start" className="max-h-80 w-72 overflow-auto p-1">
        <label
          htmlFor="task-sel-all"
          className="flex cursor-pointer items-center gap-2 rounded px-2 py-1.5 text-sm hover:bg-muted"
        >
          <Checkbox
            id="task-sel-all"
            checked={task === "all"}
            onCheckedChange={() => setTask("all")}
            aria-label="全部任务"
          />
          全部任务 / 清空多选
        </label>
        <label
          htmlFor="task-sel-unassigned"
          className="flex cursor-pointer items-center gap-2 rounded px-2 py-1.5 text-sm hover:bg-muted"
        >
          <Checkbox
            id="task-sel-unassigned"
            checked={selected.has(UNASSIGNED_TASK)}
            onCheckedChange={() => toggle(UNASSIGNED_TASK)}
            aria-label="未关联任务"
          />
          未关联 / 任务已删除
        </label>
        {tasks.map((t) => {
          const id = String(t.id);
          const name = t.name || t.description || `任务 #${id}（已删除）`;
          return (
            <label
              key={id}
              htmlFor={`task-sel-${id}`}
              className="flex cursor-pointer items-center gap-2 rounded px-2 py-1.5 text-sm hover:bg-muted"
            >
              <Checkbox
                id={`task-sel-${id}`}
                checked={selected.has(id)}
                onCheckedChange={() => toggle(id)}
                aria-label={name}
              />
              <span className="min-w-0 flex-1 truncate" title={name}>
                {name}
              </span>
              <span className="inline-flex items-center gap-1 text-muted-foreground tabular-nums">
                <BugIcon className="size-3.5" aria-hidden="true" />
                {t.count}
              </span>
            </label>
          );
        })}
      </PopoverContent>
    </Popover>
  );
}
