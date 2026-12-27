"use client";

// K-03（0.15.229）MCP 与插件中心页：服务器列表（传输类型/启用/缓存工具数）
// + 每服务器工具清单（展开）+ 手动发现（复用既有发现/缓存路径，带审计）
// + 插件注册表（增删/启停）+ 插件前端内嵌挂载点（iframe 只加载本站同源相对
// 路径——服务端 Save 前硬校验 + /frontend 加载门双保险，拒绝外链）。

import * as React from "react";

import { Loader2Icon, PlusIcon, RefreshCwIcon, Trash2Icon } from "lucide-react";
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
import { ApiError, http } from "@/lib/api";

import { McpNav } from "../system/mcp/_components/mcp-nav";

type CenterServer = {
  id: number;
  name: string;
  transport: string;
  url?: string;
  command?: string;
  enabled: boolean;
  tools?: string[];
  tool_count: number;
};

// 字段名对齐服务端 db.MCPTool 的 JSON 标签（name/description）。
type MCPTool = { name: string; description: string };

type MCPPlugin = {
  id: number;
  name: string;
  version: string;
  server_id: number;
  frontend_entry: string;
  enabled: boolean;
};

// 站内同源相对路径判定（客户端双保险；服务端 Save 与 /frontend 端点同规则硬校验）。
function sameOriginEntry(entry: string): boolean {
  const e = entry.trim();
  if (!e.startsWith("/") || e.startsWith("//") || e.includes("..") || e.includes("\\")) return false;
  // WHATWG URL 会剥离 \r/\n 等控制字符（/\n/evil.com → https://evil.com/），一律拒绝。
  // biome-ignore lint/suspicious/noControlCharactersInRegex: 安全校验必须显式覆盖全部 ASCII 控制字符
  if (/[\x00-\x1f\x7f]/.test(e)) return false;
  // SSR/无 window 时保守拒绝，不做同源复判。
  if (typeof window === "undefined") return false;
  try {
    return new URL(e, window.location.origin).origin === window.location.origin;
  } catch {
    return false;
  }
}

function errMsg(e: unknown): string {
  return e instanceof ApiError ? `HTTP ${e.status}：${e.message}` : (e as Error).message;
}

// 工具清单三态（加载中/空/有）——用 && 条件分摊，不写链式三元。
function ToolsList({ loading, tools }: { loading: boolean; tools: MCPTool[] }) {
  return (
    <div className="mt-2 max-h-64 overflow-y-auto rounded border bg-muted/20 p-2">
      {loading && <p className="text-muted-foreground text-xs">加载中…</p>}
      {!loading && tools.length === 0 && (
        <p className="text-muted-foreground text-xs">还没有缓存工具——点「发现」重新拉取。</p>
      )}
      {!loading &&
        tools.length > 0 &&
        tools.map((t) => (
          <div key={t.name} className="flex items-baseline gap-2 py-0.5">
            <span className="font-mono text-xs">{t.name}</span>
            <span className="truncate text-muted-foreground text-xs">{t.description}</span>
          </div>
        ))}
    </div>
  );
}

export default function MCPCenterPage() {
  const [servers, setServers] = React.useState<CenterServer[]>([]);
  const [plugins, setPlugins] = React.useState<MCPPlugin[]>([]);
  const [loading, setLoading] = React.useState(true);
  const [expanded, setExpanded] = React.useState<number>(0);
  const [tools, setTools] = React.useState<MCPTool[]>([]);
  const [toolsLoading, setToolsLoading] = React.useState(false);
  const toolsReqRef = React.useRef(0);
  const [discovering, setDiscovering] = React.useState(0);
  const [mounted, setMounted] = React.useState<MCPPlugin | null>(null);
  const [mountedSrc, setMountedSrc] = React.useState("");
  const [addOpen, setAddOpen] = React.useState(false);
  const [form, setForm] = React.useState({ name: "", version: "", server_id: "", frontend_entry: "" });
  const [saving, setSaving] = React.useState(false);
  const [deleteTarget, setDeleteTarget] = React.useState<MCPPlugin | null>(null);

  const load = React.useCallback(async () => {
    setLoading(true);
    try {
      const r = await http<{ servers: CenterServer[]; plugins: MCPPlugin[] }>("/mcp/center");
      setServers(Array.isArray(r.servers) ? r.servers : []);
      setPlugins(Array.isArray(r.plugins) ? r.plugins : []);
    } catch (e) {
      toast.error(`加载失败：${errMsg(e)}`);
    } finally {
      setLoading(false);
    }
  }, []);

  React.useEffect(() => {
    void load();
  }, [load]);

  const openTools = async (id: number) => {
    const seq = ++toolsReqRef.current;
    if (expanded === id) {
      setExpanded(0);
      setTools([]);
      setToolsLoading(false);
      return;
    }
    setExpanded(id);
    setTools([]);
    setToolsLoading(true);
    try {
      const r = await http<{ tools: MCPTool[] }>(`/mcp/${id}/tools`);
      if (seq !== toolsReqRef.current) return;
      setTools(Array.isArray(r.tools) ? r.tools : []);
    } catch (e) {
      if (seq !== toolsReqRef.current) return;
      toast.error(`工具清单加载失败：${errMsg(e)}`);
    } finally {
      if (seq === toolsReqRef.current) setToolsLoading(false);
    }
  };

  const discover = async (s: CenterServer) => {
    setDiscovering(s.id);
    try {
      const r = await http<{ ok: boolean; tools?: MCPTool[] }>(`/mcp/servers/${s.id}/discover`, { method: "POST" });
      toast.success(`发现完成：${(r.tools ?? []).length} 个工具`);
      await load();
    } catch (e) {
      toast.error(`发现失败：${errMsg(e)}`);
    } finally {
      setDiscovering(0);
    }
  };

  const mountPlugin = async (p: MCPPlugin) => {
    try {
      // 加载门：服务端校验启用态与入口合法性后才回入口路径。
      const r = await http<{ entry: string }>(`/mcp/plugins/${p.id}/frontend`);
      if (!sameOriginEntry(r.entry)) {
        toast.error("前端入口不是站内同源相对路径——已拒绝挂载");
        return;
      }
      setMounted(p);
      setMountedSrc(r.entry);
    } catch (e) {
      toast.error(`加载门拒绝：${errMsg(e)}`);
    }
  };

  const savePlugin = async () => {
    if (form.name.trim() === "") {
      toast.error("name 必填");
      return;
    }
    setSaving(true);
    try {
      await http("/mcp/plugins", {
        method: "POST",
        body: JSON.stringify({
          name: form.name.trim(),
          version: form.version.trim(),
          server_id: Number(form.server_id) || 0,
          frontend_entry: form.frontend_entry.trim(),
          enabled: true,
        }),
      });
      toast.success("插件已保存");
      setAddOpen(false);
      setForm({ name: "", version: "", server_id: "", frontend_entry: "" });
      await load();
    } catch (e) {
      toast.error(`保存失败：${errMsg(e)}`);
    } finally {
      setSaving(false);
    }
  };

  const togglePlugin = async (p: MCPPlugin) => {
    try {
      await http("/mcp/plugins", {
        method: "POST",
        body: JSON.stringify({
          name: p.name,
          version: p.version,
          server_id: p.server_id,
          frontend_entry: p.frontend_entry,
          enabled: !p.enabled,
        }),
      });
      // 停用一个正开着的插件 → 收起它的页面（「停用状态的插件前端不渲染」）。
      if (p.enabled && mounted?.id === p.id) {
        setMounted(null);
        setMountedSrc("");
      }
      await load();
    } catch (e) {
      toast.error(`启停失败：${errMsg(e)}`);
    }
  };

  const deletePlugin = async () => {
    if (deleteTarget === null) return;
    try {
      await http(`/mcp/plugins/${deleteTarget.id}`, { method: "DELETE" });
      toast.success(`插件「${deleteTarget.name}」已删除`);
      setDeleteTarget(null);
      if (mounted?.id === deleteTarget.id) {
        setMounted(null);
        setMountedSrc("");
      }
      await load();
    } catch (e) {
      toast.error(`删除失败：${errMsg(e)}`);
    }
  };

  const serverName = (id: number) => servers.find((s) => s.id === id)?.name ?? "";

  return (
    <div className="space-y-6 p-4 md:p-6">
      <div className="mb-4">
        <McpNav current="plugins" />
      </div>
      <header>
        <h1 className="font-semibold text-xl">MCP 与插件中心</h1>
        <p className="text-muted-foreground text-sm">
          三种传输（HTTP/SSE/stdio）的 MCP 服务器统一注册、发现、启停；MCP
          工具调用仍走既有安全管道（审批/SoD/审计不新增旁路）。
          插件自带前端页在本页内嵌展示——只加载本站同源相对路径，外链与穿越一律拒绝。
        </p>
      </header>

      {loading && (
        <div className="flex items-center gap-2 py-6 text-muted-foreground text-sm">
          <Loader2Icon className="size-4 animate-spin" /> 加载中…
        </div>
      )}

      {!loading && (
        <Card>
          <CardContent className="pt-4">
            <h2 className="mb-3 font-semibold text-base">MCP 服务器（{servers.length}）</h2>
            {servers.length === 0 && (
              <p className="py-4 text-muted-foreground text-sm">
                还没有注册 MCP 服务器——到「系统 → MCP」页添加（HTTP/SSE/stdio）。
              </p>
            )}
            <div className="space-y-2">
              {servers.map((s) => (
                <div key={s.id} className="rounded-md border px-3 py-2 text-sm">
                  <div className="flex flex-wrap items-center gap-x-4 gap-y-1">
                    <span className="font-medium">{s.name}</span>
                    <Badge variant="outline" className="text-[11px]">
                      {s.transport}
                    </Badge>
                    {s.enabled ? (
                      <Badge variant="outline" className="border-emerald-500/50 bg-emerald-500/10 text-emerald-600">
                        启用
                      </Badge>
                    ) : (
                      <Badge variant="outline" className="border-muted-foreground/40 bg-muted/30 text-muted-foreground">
                        停用
                      </Badge>
                    )}
                    <span className="text-muted-foreground">{s.tool_count} 个缓存工具</span>
                    {s.command && <span className="font-mono text-muted-foreground text-xs">{s.command}</span>}
                    {s.url && <span className="font-mono text-muted-foreground text-xs">{s.url}</span>}
                    <div className="ml-auto flex items-center gap-1">
                      <Button size="sm" variant="ghost" onClick={() => void openTools(s.id)}>
                        {expanded === s.id ? "收起工具" : "工具清单"}
                      </Button>
                      <Button size="sm" variant="outline" disabled={discovering !== 0} onClick={() => void discover(s)}>
                        {discovering === s.id ? (
                          <Loader2Icon className="mr-1 size-3 animate-spin" />
                        ) : (
                          <RefreshCwIcon className="mr-1 size-3" />
                        )}
                        发现
                      </Button>
                    </div>
                  </div>
                  {expanded === s.id && <ToolsList loading={toolsLoading} tools={tools} />}
                </div>
              ))}
            </div>
          </CardContent>
        </Card>
      )}

      <Card>
        <CardContent className="pt-4">
          <div className="mb-3 flex items-center justify-between">
            <h2 className="font-semibold text-base">插件（{plugins.length}）</h2>
            <Button size="sm" variant="outline" onClick={() => setAddOpen(true)}>
              <PlusIcon className="mr-1 size-4" />
              注册插件
            </Button>
          </div>
          {plugins.length === 0 && (
            <p className="py-4 text-muted-foreground text-sm">
              还没有注册插件。前端入口只允许站内相对路径（如 /plugins/hello/index.html——仓库自带示例页）。
            </p>
          )}
          <div className="space-y-2">
            {plugins.map((p) => (
              <div
                key={p.id}
                className="flex flex-wrap items-center gap-x-4 gap-y-1 rounded-md border px-3 py-2 text-sm"
              >
                <span className="font-medium">{p.name}</span>
                {p.version && <span className="font-mono text-muted-foreground text-xs">v{p.version}</span>}
                {p.server_id > 0 && (
                  <span className="text-muted-foreground text-xs">宿主：{serverName(p.server_id)}</span>
                )}
                {p.frontend_entry && (
                  <span className="font-mono text-muted-foreground text-xs">{p.frontend_entry}</span>
                )}
                {p.enabled ? (
                  <Badge variant="outline" className="border-emerald-500/50 bg-emerald-500/10 text-emerald-600">
                    启用
                  </Badge>
                ) : (
                  <Badge variant="outline" className="border-muted-foreground/40 bg-muted/30 text-muted-foreground">
                    停用
                  </Badge>
                )}
                <div className="ml-auto flex items-center gap-1">
                  {p.frontend_entry && (
                    <Button size="sm" variant="ghost" disabled={!p.enabled} onClick={() => void mountPlugin(p)}>
                      打开页面
                    </Button>
                  )}
                  <Button size="sm" variant="ghost" onClick={() => void togglePlugin(p)}>
                    {p.enabled ? "停用" : "启用"}
                  </Button>
                  <Button size="sm" variant="ghost" className="text-destructive" onClick={() => setDeleteTarget(p)}>
                    <Trash2Icon className="size-3" />
                  </Button>
                </div>
              </div>
            ))}
          </div>
          {mounted !== null && sameOriginEntry(mountedSrc) && (
            <div className="mt-4 rounded-md border p-3">
              <div className="mb-2 flex items-center justify-between">
                <span className="font-medium text-sm">
                  插件页面：{mounted.name}
                  {mounted.version && <span className="text-muted-foreground text-xs">（v{mounted.version}）</span>}
                </span>
                <Button
                  size="sm"
                  variant="ghost"
                  onClick={() => {
                    setMounted(null);
                    setMountedSrc("");
                  }}
                >
                  关闭
                </Button>
              </div>
              {/*
                不加 sandbox：插件前端是随 web 包分发的第一方页面，与控制台同信任域
                （卡面的安全控制是「只允许本站同源相对路径、拒绝外链」，不存在上传/安装面）。
                同源文档配 allow-scripts+allow-same-origin 的 sandbox 可以自行摘掉——
                没有隔离却制造隔离的假象，浏览器也会每次告警。真隔离（不透明源）需要
                postMessage 桥接与 module 脚本的 CORS 头配套，属后续设计决策。
              */}
              <iframe src={mountedSrc} title={`插件 ${mounted.name}`} className="h-[480px] w-full rounded border" />
            </div>
          )}
        </CardContent>
      </Card>

      <Dialog open={addOpen} onOpenChange={setAddOpen}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>注册插件</DialogTitle>
            <DialogDescription>
              前端入口只允许本站同源相对路径（以 / 开头）：http(s) 外链、协议相对 {"//"}
              外链与 .. 穿越一律被拒。 停用状态的插件前端不渲染；stdio 命令白名单由 MCP 服务器侧把关。
            </DialogDescription>
          </DialogHeader>
          <div className="space-y-3">
            <div className="space-y-1">
              <label className="font-medium text-sm" htmlFor="mcp-plugin-name">
                名称
              </label>
              <Input
                id="mcp-plugin-name"
                value={form.name}
                onChange={(e) => setForm({ ...form, name: e.target.value })}
                placeholder="hello"
              />
            </div>
            <div className="space-y-1">
              <label className="font-medium text-sm" htmlFor="mcp-plugin-version">
                版本（可空）
              </label>
              <Input
                id="mcp-plugin-version"
                value={form.version}
                onChange={(e) => setForm({ ...form, version: e.target.value })}
                placeholder="0.1.0"
              />
            </div>
            <div className="space-y-1">
              <label className="font-medium text-sm" htmlFor="mcp-plugin-server">
                归属 MCP 服务器（可空）
              </label>
              <select
                id="mcp-plugin-server"
                value={form.server_id}
                onChange={(e) => setForm({ ...form, server_id: e.target.value })}
                className="h-9 w-full rounded-md border bg-background px-2 text-sm"
              >
                <option value="">（无）</option>
                {servers.map((s) => (
                  <option key={s.id} value={String(s.id)}>
                    {s.name}
                  </option>
                ))}
              </select>
            </div>
            <div className="space-y-1">
              <label className="font-medium text-sm" htmlFor="mcp-plugin-entry">
                前端入口（站内相对路径，可空）
              </label>
              <Input
                id="mcp-plugin-entry"
                value={form.frontend_entry}
                onChange={(e) => setForm({ ...form, frontend_entry: e.target.value })}
                placeholder="/plugins/hello/index.html"
                className="font-mono text-xs"
              />
            </div>
          </div>
          <DialogFooter>
            <Button variant="outline" onClick={() => setAddOpen(false)}>
              取消
            </Button>
            <Button disabled={saving} onClick={() => void savePlugin()}>
              {saving && <Loader2Icon className="mr-1 size-4 animate-spin" />}
              保存
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <Dialog open={deleteTarget !== null} onOpenChange={(v) => !v && setDeleteTarget(null)}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>删除插件「{deleteTarget?.name}」？</DialogTitle>
            <DialogDescription>仅删除注册行；宿主 MCP 服务器与其工具不受影响。</DialogDescription>
          </DialogHeader>
          <DialogFooter>
            <Button variant="outline" onClick={() => setDeleteTarget(null)}>
              取消
            </Button>
            <Button variant="destructive" onClick={() => void deletePlugin()}>
              删除
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </div>
  );
}
