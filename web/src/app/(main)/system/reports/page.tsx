"use client";

import * as React from "react";

import {
  ArchiveIcon,
  ArchiveRestoreIcon,
  DownloadIcon,
  FileTextIcon,
  ImageIcon,
  PencilIcon,
  PlusIcon,
  SaveIcon,
  SettingsIcon,
  SparklesIcon,
  Trash2Icon,
  UploadIcon,
} from "lucide-react";
import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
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
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { NativeSelect } from "@/components/ui/native-select";
import { Sheet, SheetContent, SheetDescription, SheetHeader, SheetTitle } from "@/components/ui/sheet";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { Textarea } from "@/components/ui/textarea";
import { api } from "@/lib/api";
import type {
  Finding,
  ReportCandidate,
  ReportFull,
  ReportMeta,
  ReportSettings,
  ReportTemplate,
  Task,
} from "@/lib/types";
import { visibleSetInterval } from "@/lib/visible-interval";

// fmtBytes 报告体积的人话（列表列）。
function fmtBytes(n: number): string {
  if (n < 1024) return `${n} B`;
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`;
  return `${(n / 1024 / 1024).toFixed(2)} MB`;
}

// fmtTime 更新时间的人话。
function fmtTime(s: string): string {
  const d = new Date(s);
  return Number.isNaN(d.getTime()) ? s : d.toLocaleString("zh-CN", { hour12: false });
}

// RC-1 发现勾选以 findings 表行 id（finding_id）为句柄，与后端 finding_ids 校验同口径。
function findingKey(f: Finding): string {
  return f.finding_id ?? "";
}
function isConfirmed(f: Finding): boolean {
  return f.status === "confirmed";
}
// GET /api/exploration/findings?task= 会追加继承来源任务的发现，其 finding_id 属于源任务；
// reportGenerate 的 finding_ids 只认 findings.task_id = 当前任务，继承发现绝不参与本报告。
function isInherited(f: Finding): boolean {
  return f.inherited === true;
}
function isOwnTaskFinding(f: Finding, task: string): boolean {
  if (isInherited(f)) return false;
  return !f.task_id || String(f.task_id) === String(task);
}
// F-05：只有平台生成初稿带 reartex:report 系统标签才允许合并导出（后端 409 fail-closed）。
const REPORT_SYSTEM_TAG = "reartex:report";
function hasSystemTag(r: ReportMeta): boolean {
  return (r.tags ?? "")
    .split(",")
    .map((t) => t.trim())
    .includes(REPORT_SYSTEM_TAG);
}

// ReportsPage 是报告中心：最终报告统一管理——点击直接展示、实时编辑、下载导出。
// 正文存库（不占工作空间）；下载从库出（与工作空间下载同体验，.md 附件）。
export default function ReportsPage() {
  const [reports, setReports] = React.useState<ReportMeta[]>([]);
  const [loaded, setLoaded] = React.useState(false);
  const [reportsError, setReportsError] = React.useState("");

  // 编辑器状态：打开时持有整篇 + 标题/标签草稿。
  const [editing, setEditing] = React.useState<ReportFull | null>(null);
  const [draftTitle, setDraftTitle] = React.useState("");
  const [draftTags, setDraftTags] = React.useState("");
  const [draftContent, setDraftContent] = React.useState("");
  const [saving, setSaving] = React.useState(false);

  // 导入状态。
  const [importOpen, setImportOpen] = React.useState(false);
  const [candidates, setCandidates] = React.useState<ReportCandidate[]>([]);
  const [importLoaded, setImportLoaded] = React.useState(false);
  const [importError, setImportError] = React.useState("");
  const [importing, setImporting] = React.useState("");

  // RC-1 「生成报告」Dialog：任务 → 默认仅已确认发现全选 → 生成。
  // 确定性拼装初稿，终审人工；F-07 可选 Markdown 模板。
  const [genOpen, setGenOpen] = React.useState(false);
  const [tasks, setTasks] = React.useState<Task[]>([]);
  const [selTask, setSelTask] = React.useState("");
  const [genTitle, setGenTitle] = React.useState("");
  const [genClient, setGenClient] = React.useState("");
  const [genLocale, setGenLocale] = React.useState("zh-CN");
  const [genFormat, setGenFormat] = React.useState("md");
  const [genTemplateID, setGenTemplateID] = React.useState("");
  const [templates, setTemplates] = React.useState<ReportTemplate[]>([]);
  const [taskFindings, setTaskFindings] = React.useState<Finding[]>([]);
  const [selFindings, setSelFindings] = React.useState<Set<string>>(new Set());
  const [showAllFindings, setShowAllFindings] = React.useState(false);
  const [loadingFindings, setLoadingFindings] = React.useState(false);
  const [generating, setGenerating] = React.useState(false);
  const [genStatus, setGenStatus] = React.useState("");
  const [genResult, setGenResult] = React.useState<ReportFull | null>(null);
  const pollRef = React.useRef<(() => void) | null>(null);
  // 生成/轮询令牌：超时或关弹窗后使在途请求失效，不再回写状态。
  const generationTokenRef = React.useRef(0);
  // 列表加载序号：丢弃迟到的旧响应，避免覆盖最新筛选结果。
  const loadSeqRef = React.useRef(0);
  // 组件存活与出具方设置/导入候选的请求序号：旧失败不覆盖新成功态，卸载不 setState。
  const aliveRef = React.useRef(true);
  const templatesSeqRef = React.useRef(0);
  const settingsSeqRef = React.useRef(0);
  const importSeqRef = React.useRef(0);
  React.useEffect(() => {
    aliveRef.current = true;
    return () => {
      aliveRef.current = false;
    };
  }, []);

  // RC-2 出具方设置（单例）与命名预设模板 CRUD。
  const [settings, setSettings] = React.useState<ReportSettings | null>(null);
  const [settingsError, setSettingsError] = React.useState("");
  const [setCompany, setSetCompany] = React.useState("");
  const [setCompanyEN, setSetCompanyEN] = React.useState("");
  const [setPersonnel, setSetPersonnel] = React.useState("[]");
  const [setCVSS, setSetCVSS] = React.useState("3.1");
  const [logoVersion, setLogoVersion] = React.useState(0);
  const [savingSettings, setSavingSettings] = React.useState(false);
  const [uploadingLogo, setUploadingLogo] = React.useState(false);
  const [tplOpen, setTplOpen] = React.useState(false);
  const [tplEditing, setTplEditing] = React.useState<ReportTemplate | null>(null);
  const [tplName, setTplName] = React.useState("");
  const [tplDesc, setTplDesc] = React.useState("");
  const [tplBody, setTplBody] = React.useState("");
  const [tplCompany, setTplCompany] = React.useState("");
  const [tplCompanyEN, setTplCompanyEN] = React.useState("");
  const [tplCVSS, setTplCVSS] = React.useState("");
  const [tplLocale, setTplLocale] = React.useState("");
  const [tplSaving, setTplSaving] = React.useState(false);
  const [templatesError, setTemplatesError] = React.useState("");
  // 破坏性操作的全局 busy 守卫（清除 Logo / 删模板 / 删报告 / 归档 / 还原）。
  const [destructiveBusy, setDestructiveBusy] = React.useState("");

  const clearPollTimer = React.useCallback(() => {
    if (pollRef.current) {
      pollRef.current();
      pollRef.current = null;
    }
  }, []);
  const stopPoll = React.useCallback(() => {
    clearPollTimer();
    generationTokenRef.current += 1;
  }, [clearPollTimer]);
  // 离页清理轮询 timer，避免在别的页面弹出生成结果。
  React.useEffect(() => () => stopPoll(), [stopPoll]);

  // selectableFindings 含继承发现用于展示与标注；ownFindings 才是可提交本报告的范围。
  const selectableFindings = React.useMemo(() => taskFindings.filter((f) => Boolean(f.finding_id)), [taskFindings]);
  const ownFindings = React.useMemo(
    () => selectableFindings.filter((f) => isOwnTaskFinding(f, selTask)),
    [selectableFindings, selTask],
  );
  const allFindingIDs = React.useMemo(() => ownFindings.map(findingKey), [ownFindings]);
  const visibleFindings = React.useMemo(
    () => (showAllFindings ? selectableFindings : selectableFindings.filter(isConfirmed)),
    [selectableFindings, showAllFindings],
  );
  const confirmedCount = React.useMemo(() => ownFindings.filter(isConfirmed).length, [ownFindings]);

  function openGenDialog() {
    setSelTask("");
    setGenTitle("");
    setGenClient("");
    setGenLocale("zh-CN");
    setGenFormat("md");
    setGenTemplateID("");
    setTaskFindings([]);
    setSelFindings(new Set());
    setShowAllFindings(false);
    setGenStatus("");
    setGenResult(null);
    api
      .tasks()
      .then((r) => setTasks(r.tasks))
      .catch((e) => toast.error(`读取任务列表失败：${(e as Error).message}`));
    setGenOpen(true);
  }

  // 选中任务后拉本任务发现：默认只列/全选已确认漏洞。
  React.useEffect(() => {
    if (!genOpen || !selTask) {
      setTaskFindings([]);
      setSelFindings(new Set());
      return;
    }
    let active = true;
    setLoadingFindings(true);
    api
      .findings(selTask)
      .then((fs) => {
        if (!active) return;
        setTaskFindings(fs);
        setSelFindings(
          new Set(
            fs.filter((f) => Boolean(f.finding_id) && isOwnTaskFinding(f, selTask) && isConfirmed(f)).map(findingKey),
          ),
        );
      })
      .catch((e) => {
        if (!active) return;
        setTaskFindings([]);
        setSelFindings(new Set());
        toast.error(`读取任务发现失败：${(e as Error).message}`);
      })
      .finally(() => {
        if (active) setLoadingFindings(false);
      });
    return () => {
      active = false;
    };
  }, [genOpen, selTask]);

  function toggleFinding(key: string) {
    if (selectableFindings.some((f) => findingKey(f) === key && isInherited(f))) return;
    setSelFindings((prev) => {
      const next = new Set(prev);
      if (next.has(key)) next.delete(key);
      else next.add(key);
      return next;
    });
  }

  function pollReport(reportId: number, token: number) {
    clearPollTimer();
    let n = 0;
    setGenStatus("生成中：等待报告落库…");
    pollRef.current = visibleSetInterval(() => {
      if (generationTokenRef.current !== token) {
        stopPoll();
        return;
      }
      n += 1;
      if (n > 20) {
        stopPoll();
        setGenerating(false);
        setGenStatus("等待超时，报告可能已落库，请刷新报告列表查看");
        load();
        return;
      }
      api
        .reportGet(reportId)
        .then((full) => {
          if (generationTokenRef.current !== token) return;
          stopPoll();
          setGenerating(false);
          setGenStatus("已生成");
          setGenResult(full);
          toast.success(`初稿已生成：「${full.title}」`);
          load();
        })
        .catch(() => {
          // 报告尚未可见，继续轮询；令牌校验在下一轮开头
        });
    }, 800);
  }

  function doGenerate() {
    if (!selTask || generating) return;
    const selectedIDs = ownFindings.filter((f) => selFindings.has(findingKey(f))).map(findingKey);
    // 严格子集才传 finding_ids；空/全选一律省略（后端按任务全量口径）。
    const isSubset = selectedIDs.length > 0 && selectedIDs.length < allFindingIDs.length;
    const token = ++generationTokenRef.current;
    setGenerating(true);
    setGenResult(null);
    api
      .reportGenerate(Number(selTask), {
        title: genTitle.trim() || undefined,
        client: genClient.trim() || undefined,
        locale: genLocale,
        format: genFormat,
        templateId: genTemplateID ? Number(genTemplateID) : undefined,
        confirmedOnly: !showAllFindings,
        findingIds: isSubset ? selectedIDs.map(Number) : undefined,
      })
      .then((r) => {
        if (generationTokenRef.current !== token) return;
        toast.success(`已提交生成（${r.findings} 条发现）`);
        pollReport(r.report_id, token);
      })
      .catch((e) => {
        if (generationTokenRef.current !== token) return;
        setGenerating(false);
        setGenStatus("");
        toast.error(`生成失败：${(e as Error).message}`);
      });
  }

  // 标签过滤（0.15.43 #8）：reartex:report 为系统标签（生成初稿自动打标，
  // forward-only——人工编辑不可移除）。
  const [tagFilter, setTagFilter] = React.useState("");
  // F-07：搜索（q 命中标题/正文）+ 归档视图 + 勾选合并导出 ZIP。
  const [searchQ, setSearchQ] = React.useState("");
  const [showArchived, setShowArchived] = React.useState(false);
  const [selected, setSelected] = React.useState<number[]>([]);
  const [includeDiag, setIncludeDiag] = React.useState(false);
  const [combining, setCombining] = React.useState(false);

  const load = React.useCallback(() => {
    const seq = ++loadSeqRef.current;
    const fresh = () => aliveRef.current && seq === loadSeqRef.current;
    setReportsError("");
    api
      .reports({ tag: tagFilter, q: searchQ, archived: showArchived })
      .then((items) => {
        if (!fresh()) return;
        setReports(items);
        setSelected((cur) => cur.filter((id) => items.some((r) => r.id === id)));
      })
      .catch((e) => {
        if (!fresh()) return;
        const msg = (e as Error).message || "读取报告列表失败";
        setReports([]);
        setSelected([]);
        setReportsError(msg);
        toast.error(`读取报告列表失败：${msg}`);
      })
      .finally(() => {
        if (fresh()) setLoaded(true);
      });
  }, [tagFilter, searchQ, showArchived]);

  React.useEffect(() => {
    load();
  }, [load]);

  // 模板列表（生成初稿的下拉 + 模板管理卡）：失败可见，不伪装成「暂无命名模板」。
  const loadTemplates = React.useCallback(() => {
    const seq = ++templatesSeqRef.current;
    const fresh = () => aliveRef.current && seq === templatesSeqRef.current;
    api
      .reportTemplates()
      .then((list) => {
        if (!fresh()) return;
        setTemplates(list);
        setTemplatesError("");
      })
      .catch((e) => {
        if (!fresh()) return;
        const msg = (e as Error).message || "读取命名模板失败";
        setTemplatesError(msg);
        toast.error(`读取命名模板失败：${msg}`);
      });
  }, []);
  React.useEffect(() => {
    loadTemplates();
  }, [loadTemplates]);

  // RC-2 出具方设置读取：失败显式留错并禁止保存，避免空默认表单覆盖后端既有配置。
  const loadSettings = React.useCallback(() => {
    const seq = ++settingsSeqRef.current;
    const fresh = () => aliveRef.current && seq === settingsSeqRef.current;
    api
      .reportSettings()
      .then((s) => {
        if (!fresh()) return;
        setSettings(s);
        setSettingsError("");
        setSetCompany(s.company_name ?? "");
        setSetCompanyEN(s.company_name_en ?? "");
        setSetPersonnel(JSON.stringify(s.personnel ?? [], null, 2));
        setSetCVSS(s.cvss_version || "3.1");
      })
      .catch((e) => {
        if (!fresh()) return;
        const msg = (e as Error).message || "读取出具方设置失败";
        setSettings(null);
        setSettingsError(msg);
        toast.error(`读取出具方设置失败：${msg}`);
      });
  }, []);
  React.useEffect(() => {
    loadSettings();
  }, [loadSettings]);

  function saveSettings() {
    // 读取失败时 settings 为 null，绝不把表单默认空值写回后端。
    if (!settings || settingsError) {
      toast.error("出具方设置尚未成功读取，请先重试读取再保存");
      return;
    }
    let personnel: unknown[];
    try {
      const parsed = JSON.parse(setPersonnel || "[]");
      if (!Array.isArray(parsed)) throw new Error("必须是数组");
      personnel = parsed;
    } catch {
      toast.error("出具人员必须是合法 JSON 数组");
      return;
    }
    setSavingSettings(true);
    api
      .saveReportSettings({
        company_name: setCompany.trim(),
        company_name_en: setCompanyEN.trim(),
        personnel,
        cvss_version: setCVSS.trim() || "3.1",
      })
      .then(() => {
        toast.success("出具方设置已保存");
        loadSettings();
      })
      .catch((e) => toast.error(`保存失败：${(e as Error).message}`))
      .finally(() => setSavingSettings(false));
  }

  function uploadLogo(file: File | undefined) {
    if (!file) return;
    if (!/\.png$/i.test(file.name)) {
      toast.error("Logo 仅支持 PNG 格式（DOCX 封面只嵌 PNG）");
      return;
    }
    if (file.size > 8 * 1024 * 1024) {
      toast.error("Logo 不得超过 8MB");
      return;
    }
    setUploadingLogo(true);
    api
      .uploadReportLogo(file)
      .then(() => {
        setLogoVersion((v) => v + 1);
        loadSettings();
        toast.success("Logo 已上传");
      })
      .catch((e) => toast.error(`Logo 上传失败：${(e as Error).message}`))
      .finally(() => setUploadingLogo(false));
  }

  function clearLogo() {
    if (destructiveBusy || uploadingLogo || savingSettings) return;
    setDestructiveBusy("clear-logo");
    api
      .clearReportLogo()
      .then(() => {
        setLogoVersion((v) => v + 1);
        loadSettings();
        toast.success("Logo 已清除");
      })
      .catch((e) => toast.error(`清除失败：${(e as Error).message}`))
      .finally(() => setDestructiveBusy(""));
  }

  function openTplDialog(t?: ReportTemplate) {
    setTplEditing(t ?? null);
    setTplName(t?.name ?? "");
    setTplDesc(t?.description ?? "");
    setTplBody(t?.body ?? "# {{title}}\n\n{{goal}}\n\n{{findings}}\n");
    setTplCompany(t?.company_name ?? "");
    setTplCompanyEN(t?.company_name_en ?? "");
    setTplCVSS(t?.cvss_version ?? "");
    setTplLocale(t?.locale ?? "");
    setTplOpen(true);
  }

  function saveTemplate() {
    if (!tplName.trim() || !tplBody.trim() || tplSaving) return;
    // 编辑时显式发送空串表达「清空该覆盖、回退单例设置」；省略字段会被后端当成「不改」。
    const meta = {
      company_name: tplCompany.trim(),
      company_name_en: tplCompanyEN.trim(),
      cvss_version: tplCVSS.trim(),
      locale: tplLocale,
    };
    setTplSaving(true);
    const req = tplEditing
      ? api.updateReportTemplate(tplEditing.id, { name: tplName.trim(), description: tplDesc, body: tplBody, ...meta })
      : api.saveReportTemplate(tplName.trim(), tplDesc, tplBody, meta);
    req
      .then(() => {
        toast.success(tplEditing ? "模板已更新" : "模板已保存");
        setTplOpen(false);
        loadTemplates();
      })
      .catch((e) => toast.error(`模板保存失败：${(e as Error).message}`))
      .finally(() => setTplSaving(false));
  }

  function deleteTemplate(t: ReportTemplate) {
    if (destructiveBusy || tplSaving) return;
    if (!window.confirm(`删除命名模板「${t.name}」？已生成的报告不受影响。`)) return;
    setDestructiveBusy(`tpl-delete-${t.id}`);
    api
      .deleteReportTemplate(t.id)
      .then(() => {
        toast.success("模板已删除");
        if (genTemplateID === String(t.id)) setGenTemplateID("");
        loadTemplates();
      })
      .catch((e) => toast.error(`删除失败：${(e as Error).message}`))
      .finally(() => setDestructiveBusy(""));
  }

  // 选模板自动预填 locale（模板 > 单例设置；显式语言选择仍可覆盖）。
  function onGenTemplateChange(id: string) {
    setGenTemplateID(id);
    const t = templates.find((x) => String(x.id) === id);
    if (t?.locale) setGenLocale(t.locale);
  }

  function openEditor(full: ReportFull) {
    setEditing(full);
    setDraftTitle(full.title);
    setDraftTags(full.tags);
    setDraftContent(full.content);
  }

  function openRow(r: ReportMeta) {
    api
      .reportGet(r.id)
      .then(openEditor)
      .catch((e) => toast.error((e as Error).message));
  }

  function openNew() {
    const title = window.prompt("报告标题：", "未命名报告");
    if (!title?.trim()) return;
    api
      .createReport(title.trim())
      .then((r) => {
        toast.success("已创建");
        load();
        // 回读/打开编辑器失败与创建失败分开报，避免把已创建误报为「创建失败」。
        api
          .reportGet(r.id)
          .then(openEditor)
          .catch((e) => toast.error(`已创建，但打开编辑器失败：${(e as Error).message}`));
      })
      .catch((e) => toast.error(`创建失败：${(e as Error).message}`));
  }

  function saveEdit() {
    if (!editing) return;
    setSaving(true);
    api
      .updateReport(editing.id, { title: draftTitle, content: draftContent, tags: draftTags })
      .then(() => {
        toast.success("已保存");
        setEditing(null);
        load();
      })
      .catch((e) => toast.error(`保存失败：${(e as Error).message}`))
      .finally(() => setSaving(false));
  }

  function download(r: ReportMeta) {
    api.reportDownload(r.id, r.title, r.format).catch((e) => toast.error((e as Error).message));
  }

  function remove(r: ReportMeta) {
    if (destructiveBusy) return;
    if (!window.confirm(`删除报告「${r.title}」？工作空间里的原始文件不受影响。`)) return;
    setDestructiveBusy(`report-remove-${r.id}`);
    api
      .deleteReport(r.id)
      .then(() => {
        toast.success("已删除");
        load();
      })
      .catch((e) => toast.error(`删除失败：${(e as Error).message}`))
      .finally(() => setDestructiveBusy(""));
  }

  // F-07：归档/还原（状态变更不删数据，归档视图 ?archived=1 可查）。
  function archiveRow(r: ReportMeta) {
    if (destructiveBusy) return;
    setDestructiveBusy(`report-archive-${r.id}`);
    api
      .archiveReport(r.id)
      .then(() => {
        toast.success("已归档（归档视图可查）");
        load();
      })
      .catch((e) => toast.error(`归档失败：${(e as Error).message}`))
      .finally(() => setDestructiveBusy(""));
  }

  function unarchiveRow(r: ReportMeta) {
    if (destructiveBusy) return;
    setDestructiveBusy(`report-unarchive-${r.id}`);
    api
      .unarchiveReport(r.id)
      .then(() => {
        toast.success("已还原");
        load();
      })
      .catch((e) => toast.error(`还原失败：${(e as Error).message}`))
      .finally(() => setDestructiveBusy(""));
  }

  function toggleSelect(id: number) {
    setSelected((cur) => (cur.includes(id) ? cur.filter((x) => x !== id) : [...cur, id]));
  }

  // F-05：只有带 reartex:report 系统标签的报告可合并；手工/导入件混入会被后端 409 全单拒绝。
  const combinableSelected = React.useMemo(
    () => selected.filter((id) => reports.some((r) => r.id === id && hasSystemTag(r))),
    [selected, reports],
  );
  const nonCombinableCount = selected.length - combinableSelected.length;
  const canCombine = combinableSelected.length >= 2 && nonCombinableCount === 0;

  // F-04/F-07：勾选 ≥2 份且全部带系统标签 → 合并导出 ZIP（.md + docx + manifest SHA-256）。
  function combineSelected() {
    if (!canCombine || combining) return;
    const ids = [...combinableSelected];
    setCombining(true);
    api
      .reportsCombineZip(ids, includeDiag)
      .then(() => toast.success(`已合并导出 ${ids.length} 份报告（ZIP + manifest）`))
      .catch((e) => toast.error((e as Error).message))
      .finally(() => setCombining(false));
  }

  function openImport() {
    const seq = ++importSeqRef.current;
    const fresh = () => aliveRef.current && seq === importSeqRef.current;
    setImportOpen(true);
    setImportLoaded(false);
    setImportError("");
    api
      .reportsDiscover()
      .then((items) => {
        if (!fresh()) return;
        setCandidates(items);
        setImportError("");
        setImportLoaded(true);
      })
      .catch((e) => {
        if (!fresh()) return;
        const msg = (e as Error).message || "未知错误";
        setImportError(msg);
        setImportLoaded(true);
        toast.error(`扫描工作空间失败：${msg}`);
      });
  }

  function doImport(c: ReportCandidate) {
    if (c.is_dir || importing) return;
    setImporting(c.path);
    api
      .importReport(c.path)
      .then((r) => {
        toast.success(`已导入「${r.title}」`);
        setImportOpen(false);
        load();
        // 回读/打开编辑器失败单独报，不误报为「导入失败」。
        api
          .reportGet(r.id)
          .then(openEditor)
          .catch((e) => toast.error(`已导入「${r.title}」，但打开编辑器失败：${(e as Error).message}`));
      })
      .catch((e) => toast.error(`导入失败：${(e as Error).message}`))
      .finally(() => setImporting(""));
  }

  // renderImportList 渲染导入候选（避开嵌套三元 lint：失败 / 扫描中 / 空态 / 列表各自 return）。
  function renderImportList(): React.ReactNode {
    if (importError) {
      return (
        <div className="flex flex-wrap items-center justify-center gap-2 py-8 text-destructive text-sm">
          <span>扫描工作空间失败：{importError}</span>
          <Button variant="outline" size="sm" onClick={openImport}>
            重试
          </Button>
        </div>
      );
    }
    if (!importLoaded) {
      return <p className="py-6 text-center text-muted-foreground text-sm">扫描中…</p>;
    }
    const files = candidates.filter((c) => !c.is_dir);
    if (files.length === 0) {
      return <p className="py-6 text-center text-muted-foreground text-sm">工作空间里没有找到可导入的报告文件。</p>;
    }
    return (
      <div className="flex flex-col gap-1.5">
        {files.map((c) => (
          <button
            key={c.path}
            type="button"
            disabled={importing === c.path}
            onClick={() => doImport(c)}
            className="flex items-center gap-2 rounded-md border px-2.5 py-1.5 text-left text-sm transition hover:bg-muted/50 disabled:opacity-50"
          >
            <FileTextIcon className="size-4 shrink-0 text-muted-foreground" />
            <span className="min-w-0 flex-1 truncate font-mono text-xs">{c.path}</span>
            <span className="shrink-0 text-muted-foreground text-xs tabular-nums">
              {c.size != null ? fmtBytes(c.size) : ""}
            </span>
          </button>
        ))}
      </div>
    );
  }

  // renderListBody 渲染列表（避开嵌套三元 lint：加载 / 失败 / 空态 / 列表各自 return）。
  function renderListBody(): React.ReactNode {
    if (!loaded) {
      return <p className="py-6 text-center text-muted-foreground text-sm">加载中…</p>;
    }
    if (reportsError) {
      return (
        <div className="flex flex-wrap items-center justify-center gap-2 py-8 text-destructive text-sm">
          <span>读取报告列表失败：{reportsError}</span>
          <Button variant="outline" size="sm" onClick={load}>
            重试
          </Button>
        </div>
      );
    }
    if (reports.length === 0) {
      return (
        <p className="py-8 text-center text-muted-foreground text-sm">
          {showArchived
            ? "归档视图为空——默认列表里点「归档」把报告移进来。"
            : "还没有报告——右上角「新建报告」或「从工作空间导入」把任务产出的报告收进来。"}
        </p>
      );
    }
    const allSelected = reports.length > 0 && reports.every((r) => selected.includes(r.id));
    // 列表限高滚动：页面不被拉长（0.17.88）
    return (
      <div className="max-h-[36rem] overflow-y-auto rounded-md border">
        <Table>
          <TableHeader className="sticky top-0 z-10 bg-card">
            <TableRow>
              <TableHead className="w-8">
                <Checkbox
                  aria-label="全选本页"
                  checked={allSelected}
                  onCheckedChange={(v) => setSelected(v === true ? reports.map((r) => r.id) : [])}
                />
              </TableHead>
              <TableHead>名称</TableHead>
              <TableHead className="w-20">格式</TableHead>
              <TableHead className="w-20">语言</TableHead>
              <TableHead className="w-24">大小</TableHead>
              <TableHead className="w-36">标签</TableHead>
              <TableHead className="hidden w-56 md:table-cell">来源</TableHead>
              <TableHead className="w-40">更新时间</TableHead>
              <TableHead className="w-36 text-right">操作</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {reports.map((r) => (
              <TableRow
                key={r.id}
                className="cursor-pointer hover:bg-muted/40"
                role="button"
                tabIndex={0}
                aria-label={`打开报告 ${r.title}`}
                onClick={() => openRow(r)}
                onKeyDown={(event) => {
                  if (event.target !== event.currentTarget || (event.key !== "Enter" && event.key !== " ")) return;
                  event.preventDefault();
                  openRow(r);
                }}
              >
                <TableCell onClick={(e) => e.stopPropagation()}>
                  <Checkbox
                    aria-label={`选中 ${r.title}`}
                    checked={selected.includes(r.id)}
                    title={hasSystemTag(r) ? undefined : `未带 ${REPORT_SYSTEM_TAG} 系统标签，不可参与合并导出`}
                    onCheckedChange={() => toggleSelect(r.id)}
                  />
                </TableCell>
                <TableCell className="font-medium">
                  <span className="flex items-center gap-2">
                    {r.archived_at ? (
                      <ArchiveIcon className="size-4 shrink-0 text-muted-foreground" />
                    ) : (
                      <FileTextIcon className="size-4 shrink-0 text-muted-foreground" />
                    )}
                    {r.title}
                  </span>
                </TableCell>
                <TableCell>
                  <Badge variant="outline" className="font-mono text-[10px] uppercase">
                    {r.format || "md"}
                  </Badge>
                </TableCell>
                <TableCell className="text-muted-foreground font-mono text-xs">{r.locale || "zh-CN"}</TableCell>
                <TableCell className="text-muted-foreground tabular-nums">
                  {fmtBytes(r.artifact_size || r.size)}
                </TableCell>
                <TableCell>
                  <span className="flex flex-wrap items-center gap-1">
                    {(r.tags ?? "")
                      .split(",")
                      .filter(Boolean)
                      .map((t) => (
                        <Badge
                          key={t}
                          variant={t === "reartex:report" ? "default" : "outline"}
                          className="font-mono text-[10px]"
                          title={t === "reartex:report" ? "系统标签（生成初稿自动打标，不可移除）" : undefined}
                        >
                          {t}
                        </Badge>
                      ))}
                  </span>
                </TableCell>
                <TableCell className="hidden md:table-cell">
                  {r.source_path ? (
                    <Badge variant="outline" className="max-w-48 truncate font-mono text-[10px]">
                      {r.source_path}
                    </Badge>
                  ) : (
                    <span className="text-muted-foreground text-xs">手工创建</span>
                  )}
                </TableCell>
                <TableCell className="text-muted-foreground text-xs tabular-nums">{fmtTime(r.updated_at)}</TableCell>
                <TableCell className="text-right">
                  {/* biome-ignore lint/a11y/noStaticElementInteractions: 行内操作区仅阻止冒泡，不做交互元素（与 system/mcp 页同款纪律） */}
                  <span
                    className="inline-flex items-center gap-1"
                    onClick={(e) => e.stopPropagation()}
                    onKeyDown={(e) => e.stopPropagation()}
                  >
                    <Button size="icon" variant="ghost" className="size-7" title="编辑" onClick={() => openRow(r)}>
                      <PencilIcon className="size-3.5" />
                    </Button>
                    <Button
                      size="icon"
                      variant="ghost"
                      className="size-7"
                      title={r.format === "docx" ? "下载 .docx" : "下载 .md"}
                      onClick={() => download(r)}
                    >
                      <DownloadIcon className="size-3.5" />
                    </Button>
                    {r.archived_at ? (
                      <Button
                        size="icon"
                        variant="ghost"
                        className="size-7"
                        title="还原到默认列表"
                        disabled={Boolean(destructiveBusy)}
                        onClick={() => unarchiveRow(r)}
                      >
                        <ArchiveRestoreIcon className="size-3.5" />
                      </Button>
                    ) : (
                      <Button
                        size="icon"
                        variant="ghost"
                        className="size-7"
                        title="归档（默认列表隐藏，归档视图可查，不删数据）"
                        disabled={Boolean(destructiveBusy)}
                        onClick={() => archiveRow(r)}
                      >
                        <ArchiveIcon className="size-3.5" />
                      </Button>
                    )}
                    <Button
                      size="icon"
                      variant="ghost"
                      className="size-7"
                      title="删除"
                      disabled={Boolean(destructiveBusy)}
                      onClick={() => remove(r)}
                    >
                      <Trash2Icon className="size-3.5 text-destructive" />
                    </Button>
                  </span>
                </TableCell>
              </TableRow>
            ))}
          </TableBody>
        </Table>
      </div>
    );
  }

  // renderTemplatesBody 渲染模板列表（避开嵌套三元 lint：失败 / 空 / 有数据三分支各走各的 return）。
  function renderTemplatesBody(): React.ReactNode {
    if (templatesError) {
      return (
        <div className="flex flex-wrap items-center justify-center gap-2 py-4 text-destructive text-sm">
          <span>读取命名模板失败：{templatesError}</span>
          <Button variant="outline" size="sm" className="h-7 text-xs" onClick={loadTemplates}>
            重试
          </Button>
        </div>
      );
    }
    if (templates.length === 0) {
      return <p className="py-4 text-center text-sm text-muted-foreground">暂无命名模板；可新建带出具方预设的模板。</p>;
    }
    return (
      <div className="max-h-72 overflow-y-auto rounded-md border">
        <Table>
          <TableHeader className="sticky top-0 z-10 bg-card">
            <TableRow>
              <TableHead>名称</TableHead>
              <TableHead className="w-24">语言</TableHead>
              <TableHead>出具方覆盖</TableHead>
              <TableHead className="w-20">CVSS</TableHead>
              <TableHead>说明</TableHead>
              <TableHead className="w-24 text-right">操作</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {templates.map((t) => (
              <TableRow key={t.id}>
                <TableCell className="font-medium">{t.name}</TableCell>
                <TableCell className="font-mono text-xs">{t.locale || "（跟随单例）"}</TableCell>
                <TableCell className="text-xs text-muted-foreground">
                  {t.company_name || t.company_name_en || "（跟随单例）"}
                </TableCell>
                <TableCell className="font-mono text-xs">{t.cvss_version || "—"}</TableCell>
                <TableCell className="max-w-64 truncate text-xs text-muted-foreground">{t.description}</TableCell>
                <TableCell className="text-right">
                  <Button
                    size="icon"
                    variant="ghost"
                    className="size-7"
                    title="编辑模板"
                    onClick={() => openTplDialog(t)}
                  >
                    <PencilIcon className="size-3.5" />
                  </Button>
                  <Button
                    size="icon"
                    variant="ghost"
                    className="size-7"
                    title="删除模板"
                    disabled={Boolean(destructiveBusy) || tplSaving}
                    onClick={() => deleteTemplate(t)}
                  >
                    <Trash2Icon className="size-3.5 text-destructive" />
                  </Button>
                </TableCell>
              </TableRow>
            ))}
          </TableBody>
        </Table>
      </div>
    );
  }

  return (
    <div className="flex flex-1 flex-col gap-4 md:gap-6">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <h1 className="font-semibold text-xl tracking-tight">报告中心</h1>
          <p className="text-muted-foreground text-sm">
            最终报告统一管理 · 确定性生成 .md / .docx · 出具方设置与命名模板均在下方卡片维护
          </p>
        </div>
        <Input
          className="h-8 w-44"
          aria-label="按标签过滤"
          placeholder="按标签过滤（如 reartex:report）"
          value={tagFilter}
          onChange={(e) => setTagFilter(e.target.value)}
          onBlur={() => load()}
          onKeyDown={(e) => {
            if (e.key === "Enter") load();
          }}
        />
        {/* F-07：搜索命中标题/正文；归档视图切换 */}
        <Input
          className="h-8 w-48"
          aria-label="搜索标题或正文"
          placeholder="搜索标题 / 正文…"
          value={searchQ}
          onChange={(e) => setSearchQ(e.target.value)}
          onBlur={() => load()}
          onKeyDown={(e) => {
            if (e.key === "Enter") load();
          }}
        />
        <Button
          variant={showArchived ? "default" : "outline"}
          className="h-8 text-xs"
          title={showArchived ? "正在看归档视图，点回默认列表" : "查看已归档报告"}
          onClick={() => {
            setShowArchived((v) => !v);
            setSelected([]);
          }}
        >
          <ArchiveIcon />
          {showArchived ? "归档视图" : "归档"}
        </Button>
        <div className="flex gap-2">
          {/* RC-1：任务 → 默认仅已确认发现全选 → 生成（Dialog 内完成，不新增导航项） */}
          <Button onClick={openGenDialog}>
            <SparklesIcon /> 生成报告
          </Button>
          <Button variant="outline" onClick={openImport}>
            <FileTextIcon /> 从工作空间导入
          </Button>
          <Button variant="outline" onClick={openNew}>
            <PlusIcon /> 新建报告
          </Button>
        </div>
      </div>

      <Card>
        <CardHeader className="gap-3">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <CardTitle className="text-base">
              {showArchived ? `归档视图（${reports.length}）` : `全部报告（${reports.length}）`}
            </CardTitle>
            {/* F-04/F-07/F-05：勾选 ≥2 份且全部带 reartex:report 系统标签方可合并导出 */}
            <div className="flex flex-wrap items-center gap-2">
              {nonCombinableCount > 0 && (
                <span className="text-amber-600 text-xs" role="status">
                  已选中有 {nonCombinableCount} 份未带 {REPORT_SYSTEM_TAG} 系统标签的手工/导入报告，不可参与合并
                </span>
              )}
              <label htmlFor="combine-diag" className="flex items-center gap-1.5 text-muted-foreground text-xs">
                <Checkbox id="combine-diag" checked={includeDiag} onCheckedChange={(v) => setIncludeDiag(v === true)} />
                附脱敏诊断包
              </label>
              <Button
                variant="outline"
                className="h-8 text-xs"
                disabled={!canCombine || combining}
                title={
                  selected.length < 2
                    ? "勾选至少 2 份报告"
                    : nonCombinableCount > 0
                      ? `已选中 ${nonCombinableCount} 份无 ${REPORT_SYSTEM_TAG} 标签的手工/导入报告，后端将拒绝合并`
                      : combinableSelected.length < 2
                        ? `至少勾选 2 份带 ${REPORT_SYSTEM_TAG} 标签的生成报告`
                        : "合并导出 ZIP（含每份 .md + docx + manifest SHA-256）"
                }
                onClick={combineSelected}
              >
                <DownloadIcon />
                {combining ? "打包中…" : `合并导出 ZIP（${combinableSelected.length}）`}
              </Button>
            </div>
          </div>
          <CardDescription>
            {showArchived
              ? "已归档的报告——「还原」后回到默认列表；内容与导出不受归档影响"
              : "按更新时间倒序 · 正文整篇存库，工作空间原始文件不受影响 · 勾选后可合并导出"}
          </CardDescription>
        </CardHeader>
        <CardContent>{renderListBody()}</CardContent>
      </Card>

      {/* RC-2：出具方设置（单例 CHECK(id=1)）+ Logo 上传/展示/清除 */}
      <Card>
        <CardHeader className="gap-2">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <CardTitle className="flex items-center gap-2 text-base">
              <SettingsIcon className="size-4" /> 出具方设置
            </CardTitle>
            <Button
              className="h-8 text-xs"
              disabled={savingSettings || !settings || Boolean(settingsError)}
              title={!settings || settingsError ? "请先成功读取出具方设置后再保存，以免覆盖既有配置" : undefined}
              onClick={saveSettings}
            >
              <SaveIcon className="size-3.5" /> {savingSettings ? "保存中…" : "保存设置"}
            </Button>
          </div>
          <CardDescription>
            全局单例；命名模板留空的字段回退这里 · Logo 仅允许 png，≤8MB（DOCX 封面只嵌 PNG），服务端做 realpath
            逃逸校验
          </CardDescription>
          {settingsError && (
            <div className="flex flex-wrap items-center gap-2 text-destructive text-sm">
              <span>读取出具方设置失败：{settingsError}；已禁用保存，以免默认空值覆盖既有配置</span>
              <Button variant="outline" size="sm" className="h-7 text-xs" onClick={loadSettings}>
                重试
              </Button>
            </div>
          )}
        </CardHeader>
        <CardContent className="grid gap-4 md:grid-cols-3">
          <div className="space-y-2">
            <Label htmlFor="set-company">出具方（中文）</Label>
            <Input id="set-company" value={setCompany} onChange={(e) => setSetCompany(e.target.value)} />
            <Label htmlFor="set-company-en">出具方（English）</Label>
            <Input
              id="set-company-en"
              value={setCompanyEN}
              onChange={(e) => setSetCompanyEN(e.target.value)}
              placeholder="Used for en-US cover metadata"
            />
            <Label htmlFor="set-cvss">CVSS 版本</Label>
            <NativeSelect
              id="set-cvss"
              className="w-full text-xs"
              value={setCVSS}
              onChange={(e) => setSetCVSS(e.target.value)}
            >
              <option value="3.1">3.1</option>
              <option value="4.0">4.0</option>
              <option value="3.0">3.0</option>
              <option value="2.0">2.0</option>
            </NativeSelect>
          </div>
          <div className="space-y-2">
            <Label htmlFor="set-personnel">出具人员（JSON 数组）</Label>
            <Textarea
              id="set-personnel"
              className="min-h-36 font-mono text-xs"
              value={setPersonnel}
              onChange={(e) => setSetPersonnel(e.target.value)}
              placeholder='[{"name":"张三","role":"渗透测试工程师","contact":"zhangsan@example.com"}]'
            />
          </div>
          <div className="space-y-2">
            <Label className="flex items-center gap-1.5">
              <ImageIcon className="size-3.5" /> 报告 Logo
            </Label>
            <div className="flex min-h-24 items-center justify-center rounded-md border bg-muted/20 p-3">
              {settings?.logo_path ? (
                // 受控相对路径 /api/report-settings/logo，带 Cache-Buster 刷新上传结果。
                // biome-ignore lint/performance/noImgElement: 动态上传图片由后端鉴权路径提供
                <img
                  src={`${api.reportLogoUrl()}?v=${logoVersion}`}
                  alt="报告出具方 Logo"
                  className="max-h-20 max-w-full object-contain"
                />
              ) : (
                <span className="text-xs text-muted-foreground">未上传 Logo</span>
              )}
            </div>
            <div className="flex items-center gap-2">
              <label className="inline-flex cursor-pointer items-center gap-1.5 rounded-md border px-2.5 py-1.5 text-xs hover:bg-muted/50">
                <UploadIcon className="size-3.5" /> {uploadingLogo ? "上传中…" : "上传 Logo"}
                <input
                  type="file"
                  accept=".png"
                  className="hidden"
                  disabled={uploadingLogo}
                  onChange={(e) => {
                    uploadLogo(e.target.files?.[0]);
                    e.target.value = "";
                  }}
                />
              </label>
              {settings?.logo_path && (
                <Button
                  variant="ghost"
                  size="sm"
                  className="h-7 text-xs"
                  disabled={Boolean(destructiveBusy) || uploadingLogo || savingSettings}
                  onClick={clearLogo}
                >
                  清除
                </Button>
              )}
            </div>
            <p className="text-[11px] text-muted-foreground">目前记录：{settings?.logo_path || "（无）"}</p>
          </div>
        </CardContent>
      </Card>

      {/* RC-2：命名预设模板（出具方元数据 + 默认语言），生成时优先级「模板 > 单例设置」 */}
      <Card>
        <CardHeader className="gap-2">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <CardTitle className="text-base">命名预设模板（{templates.length}）</CardTitle>
            <Button variant="outline" className="h-8 text-xs" onClick={() => openTplDialog()}>
              <PlusIcon className="size-3.5" /> 新建模板
            </Button>
          </div>
          <CardDescription>
            Markdown 模板含 {"{{title}} {{goal}} {{generated_at}} {{findings}}"} 等占位；
            选用模板时自动预填默认语言，元数据优先于单例出具方设置
          </CardDescription>
        </CardHeader>
        <CardContent>{renderTemplatesBody()}</CardContent>
      </Card>

      {/* 编辑/查看：标题 + 正文实时编辑，保存落库 */}
      <Sheet open={!!editing} onOpenChange={(o) => !o && setEditing(null)}>
        <SheetContent side="right" className="flex w-full flex-col gap-0 data-[side=right]:sm:max-w-3xl">
          <SheetHeader>
            <SheetTitle className="flex items-center gap-2">
              <FileTextIcon className="size-4" /> {editing?.source_path ? "查看 / 编辑报告" : "编辑报告"}
            </SheetTitle>
            <SheetDescription>实时编辑，保存即落库；下载导出为 .md（与工作空间下载同体验）</SheetDescription>
          </SheetHeader>
          <div className="flex min-h-0 flex-1 flex-col gap-3 p-4">
            <div className="grid gap-2">
              <Label htmlFor="report-title">标题</Label>
              <Input id="report-title" value={draftTitle} onChange={(e) => setDraftTitle(e.target.value)} />
            </div>
            <div className="grid gap-2">
              <Label htmlFor="report-tags">标签（逗号分隔）</Label>
              <Input
                id="report-tags"
                value={draftTags}
                onChange={(e) => setDraftTags(e.target.value)}
                placeholder="reartex:report 为系统标签，保存时自动保留"
              />
            </div>
            <div className="grid min-h-0 flex-1 gap-2">
              <Label htmlFor="report-content">正文（Markdown）</Label>
              <Textarea
                id="report-content"
                className="min-h-0 flex-1 resize-none font-mono text-sm leading-relaxed"
                value={draftContent}
                onChange={(e) => setDraftContent(e.target.value)}
              />
            </div>
            <div className="flex items-center justify-between">
              <span className="text-muted-foreground text-xs tabular-nums">{draftContent.length} 字符</span>
              <div className="flex gap-2">
                {editing && (
                  <Button
                    variant="outline"
                    onClick={() =>
                      api
                        .reportDownload(editing.id, draftTitle || editing.title, editing.format)
                        .catch((e) => toast.error((e as Error).message))
                    }
                  >
                    <DownloadIcon /> 下载 {editing.format === "docx" ? ".docx" : ".md"}
                  </Button>
                )}
                <Button onClick={saveEdit} disabled={saving || !draftTitle.trim()}>
                  {saving ? "保存中…" : "保存"}
                </Button>
              </div>
            </div>
          </div>
        </SheetContent>
      </Sheet>

      {/* 从工作空间导入：扫描 *.md/*.txt/*.html 候选，点文件即导入 */}
      <Sheet open={importOpen} onOpenChange={setImportOpen}>
        <SheetContent side="right" className="flex w-full flex-col gap-0 data-[side=right]:sm:max-w-xl">
          <SheetHeader>
            <SheetTitle>从工作空间导入报告</SheetTitle>
            <SheetDescription>
              扫描工作空间里的 .md / .txt / .html——点文件即拷贝正文入库（原文件留在原地不动）；导入件不带{" "}
              {REPORT_SYSTEM_TAG} 系统标签，不可参与合并导出
            </SheetDescription>
          </SheetHeader>
          <div className="min-h-0 flex-1 overflow-y-auto p-4">{renderImportList()}</div>
        </SheetContent>
      </Sheet>

      {/* RC-1：报告生成入口——任务下拉 + 默认仅已确认发现全选 + 语言/格式/标题/客户/模板 */}
      <Dialog
        open={genOpen}
        onOpenChange={(open) => {
          if (!open) {
            stopPoll();
            setGenerating(false);
          }
          setGenOpen(open);
        }}
      >
        <DialogContent className="max-h-[90vh] overflow-y-auto sm:max-w-2xl">
          <DialogHeader>
            <DialogTitle>生成报告</DialogTitle>
            <DialogDescription>
              按任务确定性拼装报告初稿；默认只列并全选「已确认」发现，终审仍由人工完成。
            </DialogDescription>
          </DialogHeader>
          <div className="flex flex-col gap-3 py-1">
            <div className="grid gap-3 sm:grid-cols-2">
              <div className="min-w-0 space-y-1.5">
                <Label htmlFor="gen-task">任务</Label>
                <NativeSelect
                  id="gen-task"
                  className="w-full text-xs"
                  value={selTask}
                  onChange={(e) => setSelTask(e.target.value)}
                >
                  <option value="">选择任务…</option>
                  {tasks.map((tk) => (
                    <option key={tk.id} value={tk.id}>
                      #{tk.id} · {tk.name || tk.description || "未命名任务"}
                    </option>
                  ))}
                </NativeSelect>
              </div>
              <div className="min-w-0 space-y-1.5">
                <Label htmlFor="gen-template">模板</Label>
                <NativeSelect
                  id="gen-template"
                  className="w-full text-xs"
                  value={genTemplateID}
                  onChange={(e) => onGenTemplateChange(e.target.value)}
                >
                  <option value="">默认确定性拼装</option>
                  {templates.map((t) => (
                    <option key={t.id} value={String(t.id)}>
                      模板：{t.name}
                      {t.locale ? `（${t.locale}）` : ""}
                    </option>
                  ))}
                </NativeSelect>
              </div>
              <div className="min-w-0 space-y-1.5">
                <Label htmlFor="gen-locale">语言</Label>
                <NativeSelect
                  id="gen-locale"
                  className="w-full text-xs"
                  value={genLocale}
                  onChange={(e) => setGenLocale(e.target.value)}
                >
                  <option value="zh-CN">简体中文</option>
                  <option value="zh-TW">繁體中文</option>
                  <option value="en-US">English</option>
                </NativeSelect>
              </div>
              <div className="min-w-0 space-y-1.5">
                <Label htmlFor="gen-format">格式</Label>
                <NativeSelect
                  id="gen-format"
                  className="w-full text-xs"
                  value={genFormat}
                  onChange={(e) => setGenFormat(e.target.value)}
                >
                  <option value="md">Markdown</option>
                  <option value="docx">Word (.docx)</option>
                </NativeSelect>
              </div>
              <div className="min-w-0 space-y-1.5">
                <Label htmlFor="gen-title">标题（可选）</Label>
                <Input
                  id="gen-title"
                  value={genTitle}
                  onChange={(e) => setGenTitle(e.target.value)}
                  placeholder="留空则按任务名自动生成"
                />
              </div>
              <div className="min-w-0 space-y-1.5">
                <Label htmlFor="gen-client">客户（可选）</Label>
                <Input
                  id="gen-client"
                  value={genClient}
                  onChange={(e) => setGenClient(e.target.value)}
                  placeholder="委托方 / 客户名称"
                />
              </div>
            </div>

            {genFormat === "docx" && (
              <div className="flex flex-col gap-1 rounded-md border bg-muted/30 px-3 py-2 text-[11px] text-muted-foreground">
                <p>
                  Word 输出只本地化确定性章节、表头、严重度/CVSS 标签与页眉页脚（zh-CN / zh-TW / en-US，含 PAGE +
                  NUMPAGES 域）； 中文 <code className="font-mono">findings.report</code>{" "}
                  与漏洞摘要正文保留源语言，不做机器翻译，结论以人工复核为准。
                </p>
                {genTemplateID && (
                  <p>
                    已选命名模板：模板正文仅用于 Markdown 正文与库内存储；Word (.docx)
                    产物按确定性本地化骨架生成，模板的出具方元数据与默认语言仍生效。
                  </p>
                )}
              </div>
            )}

            {selTask && (
              <div className="min-w-0 space-y-1.5">
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <span className="font-medium text-sm">纳入的发现</span>
                  <div className="flex flex-wrap items-center gap-2 text-xs text-muted-foreground">
                    <span className="tabular-nums">
                      已选 {selFindings.size} / {visibleFindings.length}
                    </span>
                    <Button
                      type="button"
                      variant="ghost"
                      size="sm"
                      className="h-6 px-1.5 text-xs"
                      onClick={() =>
                        setSelFindings(
                          new Set(visibleFindings.filter((f) => isOwnTaskFinding(f, selTask)).map(findingKey)),
                        )
                      }
                    >
                      全选
                    </Button>
                    <Button
                      type="button"
                      variant="ghost"
                      size="sm"
                      className="h-6 px-1.5 text-xs"
                      onClick={() => setSelFindings(new Set())}
                    >
                      全不选
                    </Button>
                    <Button
                      type="button"
                      variant="ghost"
                      size="sm"
                      className="h-6 px-1.5 text-xs"
                      onClick={() => {
                        const next = !showAllFindings;
                        setShowAllFindings(next);
                        // 切回「仅已确认」时恢复全选已确认，保持默认交付口径。
                        setSelFindings(
                          new Set(
                            selectableFindings
                              .filter((f) => isOwnTaskFinding(f, selTask) && (!next || isConfirmed(f)))
                              .map(findingKey),
                          ),
                        );
                      }}
                    >
                      {showAllFindings ? "仅已确认" : "显示全部"}
                    </Button>
                  </div>
                </div>
                {loadingFindings ? (
                  <p className="py-3 text-sm text-muted-foreground">加载发现中…</p>
                ) : selectableFindings.length === 0 ? (
                  <p className="py-3 text-sm text-muted-foreground">该任务暂无已登记漏洞发现。</p>
                ) : visibleFindings.length === 0 ? (
                  <p className="rounded-md border border-dashed py-5 text-center text-sm text-muted-foreground">
                    当前没有「已确认」发现；可点「显示全部」展开其他状态的发现。
                  </p>
                ) : (
                  <>
                    {!showAllFindings && confirmedCount < selectableFindings.length && (
                      <p className="text-[11px] text-muted-foreground">
                        仅列已确认 {confirmedCount} 条（共 {selectableFindings.length} 条发现）。
                      </p>
                    )}
                    {selectableFindings.length > ownFindings.length && (
                      <p className="text-[11px] text-muted-foreground">
                        含 {selectableFindings.length - ownFindings.length} 条来源任务继承发现，已标注且不参与本报告。
                      </p>
                    )}
                    <div className="max-h-56 divide-y overflow-y-auto rounded-md border">
                      {visibleFindings.map((f) => {
                        const key = findingKey(f);
                        const inherited = isInherited(f);
                        return (
                          <label
                            key={key}
                            htmlFor={`gen-finding-${key}`}
                            className={
                              inherited
                                ? "flex items-center gap-2.5 bg-muted/30 px-3 py-1.5 text-sm text-muted-foreground"
                                : "flex cursor-pointer items-center gap-2.5 px-3 py-1.5 text-sm hover:bg-muted/40"
                            }
                          >
                            <Checkbox
                              id={`gen-finding-${key}`}
                              checked={!inherited && selFindings.has(key)}
                              disabled={inherited}
                              onCheckedChange={() => toggleFinding(key)}
                            />
                            <Badge variant="outline" className="shrink-0 font-mono text-[10px] uppercase">
                              {f.severity}
                            </Badge>
                            <span className="min-w-0 flex-1 truncate" title={f.name || f.vulnclass || f.summary}>
                              {f.name || f.vulnclass || f.summary}
                            </span>
                            {inherited && (
                              <Badge variant="secondary" className="shrink-0 text-[10px]">
                                继承，不参与本报告
                              </Badge>
                            )}
                            <span className="shrink-0 text-muted-foreground text-xs">{f.status}</span>
                          </label>
                        );
                      })}
                    </div>
                  </>
                )}
                {taskFindings.length > selectableFindings.length && (
                  <p className="text-[11px] text-muted-foreground">
                    有 {taskFindings.length - selectableFindings.length} 条旧节点缺少独立漏洞记录 ID，无法单独勾选。
                  </p>
                )}
              </div>
            )}

            {genStatus && (
              <div className="rounded-md border bg-muted/30 px-3 py-2 text-xs">
                <span className="font-medium">{genStatus}</span>
                {genResult && (
                  <span className="ml-2">
                    「{genResult.title}」· {genResult.content.length} 字符
                    <Button
                      type="button"
                      variant="link"
                      size="sm"
                      className="ml-2 h-auto p-0 text-xs"
                      onClick={() => {
                        setGenOpen(false);
                        openEditor(genResult);
                      }}
                    >
                      打开编辑
                    </Button>
                  </span>
                )}
              </div>
            )}
          </div>
          <DialogFooter>
            <Button variant="outline" disabled={generating} onClick={() => setGenOpen(false)}>
              关闭
            </Button>
            <Button
              onClick={doGenerate}
              disabled={!selTask || generating || (allFindingIDs.length > 0 && selFindings.size === 0)}
            >
              <SparklesIcon /> {generating ? "生成中…" : "生成"}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* RC-2：命名模板 CRUD Dialog（出具方元数据与默认语言） */}
      <Dialog open={tplOpen} onOpenChange={setTplOpen}>
        <DialogContent className="max-h-[90vh] overflow-y-auto sm:max-w-2xl">
          <DialogHeader>
            <DialogTitle>{tplEditing ? "编辑命名模板" : "新建命名模板"}</DialogTitle>
            <DialogDescription>
              模板正文为 Markdown，支持{" "}
              {
                "{{title}} {{goal}} {{generated_at}} {{task_status}} {{severity_counts}} {{findings}} {{findings_count}} {{diffs_count}} {{gaps_count}} {{reproduction}}"
              }{" "}
              占位；留空的元数据回退出具方单例设置。
            </DialogDescription>
          </DialogHeader>
          <div className="flex flex-col gap-3 py-1">
            <div className="grid gap-3 sm:grid-cols-2">
              <div className="space-y-1.5">
                <Label htmlFor="tpl-name">模板名（唯一）</Label>
                <Input id="tpl-name" value={tplName} onChange={(e) => setTplName(e.target.value)} />
              </div>
              <div className="space-y-1.5">
                <Label htmlFor="tpl-locale">默认语言</Label>
                <NativeSelect
                  id="tpl-locale"
                  className="w-full text-xs"
                  value={tplLocale}
                  onChange={(e) => setTplLocale(e.target.value)}
                >
                  <option value="">跟随单例 / 用户选择</option>
                  <option value="zh-CN">简体中文 (zh-CN)</option>
                  <option value="zh-TW">繁體中文 (zh-TW)</option>
                  <option value="en-US">English (en-US)</option>
                </NativeSelect>
              </div>
              <div className="space-y-1.5">
                <Label htmlFor="tpl-company">出具方（中文，可选覆盖）</Label>
                <Input id="tpl-company" value={tplCompany} onChange={(e) => setTplCompany(e.target.value)} />
              </div>
              <div className="space-y-1.5">
                <Label htmlFor="tpl-company-en">出具方（English，可选覆盖）</Label>
                <Input id="tpl-company-en" value={tplCompanyEN} onChange={(e) => setTplCompanyEN(e.target.value)} />
              </div>
              <div className="space-y-1.5">
                <Label htmlFor="tpl-cvss">CVSS 版本（可选覆盖）</Label>
                <NativeSelect
                  id="tpl-cvss"
                  className="w-full text-xs"
                  value={tplCVSS}
                  onChange={(e) => setTplCVSS(e.target.value)}
                >
                  <option value="">跟随单例</option>
                  <option value="3.1">3.1</option>
                  <option value="4.0">4.0</option>
                  <option value="3.0">3.0</option>
                  <option value="2.0">2.0</option>
                </NativeSelect>
              </div>
              <div className="space-y-1.5">
                <Label htmlFor="tpl-desc">说明</Label>
                <Input id="tpl-desc" value={tplDesc} onChange={(e) => setTplDesc(e.target.value)} />
              </div>
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="tpl-body">模板正文（Markdown）</Label>
              <Textarea
                id="tpl-body"
                className="min-h-52 font-mono text-xs"
                value={tplBody}
                onChange={(e) => setTplBody(e.target.value)}
              />
            </div>
          </div>
          <DialogFooter>
            <Button variant="outline" onClick={() => setTplOpen(false)}>
              取消
            </Button>
            <Button onClick={saveTemplate} disabled={!tplName.trim() || !tplBody.trim() || tplSaving}>
              {tplSaving ? "保存中…" : "保存模板"}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </div>
  );
}
