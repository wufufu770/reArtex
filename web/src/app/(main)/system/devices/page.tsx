"use client";

// K-10（0.15.236）设备测试页：设备登记 + 能力调用 + 抓包会话。
// 卡面要求：未 root 的 Android / 未越狱的 iOS 设备**置灰并标注原因**，
// 不可发起能力调用；能力调用（shell/文件/抓包/调试/应用信息）每次带
// device_id + task_id，服务端逐次审计。无真机环境下调用结果是
// fail-closed 的显式报错（工具未安装），页面如实展示——不粉饰。
import * as React from "react";

import { Loader2Icon, PlusIcon, SmartphoneIcon, Trash2Icon, WifiOffIcon } from "lucide-react";
import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card } from "@/components/ui/card";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { api } from "@/lib/api";
import type { DeviceCapture, DeviceRow } from "@/lib/types";
import { cn } from "@/lib/utils";

const PLATFORM_LABEL: Record<string, string> = { android: "Android", ios: "iOS" };

// targetPlaceholder 是能力调用目标输入框的按能力占位文案。
function targetPlaceholder(cap: string): string {
  if (cap === "file_list") return "设备内路径（须在 scope 内）";
  if (cap === "shell") return "shell 命令（白名单内）";
  if (cap === "capture_stop") return "抓包会话 id";
  return "包名 / bundle id（须在 scope 内）";
}

function fmtTime(ts: string) {
  return new Date(ts).toLocaleString("zh-CN", {
    month: "2-digit",
    day: "2-digit",
    hour: "2-digit",
    minute: "2-digit",
  });
}

export default function DevicesPage() {
  const [devices, setDevices] = React.useState<DeviceRow[] | null>(null);
  const [devicesErr, setDevicesErr] = React.useState("");
  const [regOpen, setRegOpen] = React.useState(false);
  const [regID, setRegID] = React.useState("");
  const [regPlatform, setRegPlatform] = React.useState("android");
  const [regRooted, setRegRooted] = React.useState(false);
  const [regScope, setRegScope] = React.useState("");
  const [regOS, setRegOS] = React.useState("");
  const [saving, setSaving] = React.useState(false);

  // 能力调用对话框状态。
  const [callDevice, setCallDevice] = React.useState<DeviceRow | null>(null);
  const [callCap, setCallCap] = React.useState("file_list");
  const [callTarget, setCallTarget] = React.useState("");
  const [callTaskID, setCallTaskID] = React.useState("");
  const [callResult, setCallResult] = React.useState<string>("");

  // 抓包会话查看（最近一次查看的设备）。
  const [captures, setCaptures] = React.useState<DeviceCapture[]>([]);
  const [capturesFor, setCapturesFor] = React.useState<string>("");
  const [capturesErr, setCapturesErr] = React.useState("");
  const capturesSeqRef = React.useRef(0);

  // 在途保护：能力调用与撤销登记不可并发重复提交，避免结果互相覆盖。
  const [calling, setCalling] = React.useState(false);
  const callingRef = React.useRef(false);
  const [deletingIds, setDeletingIds] = React.useState<string[]>([]);
  const deletingRef = React.useRef<Set<string>>(new Set());

  // 请求序号：登记/撤销后触发的刷新若先返回，初始慢响应不得覆盖它。
  const devicesSeqRef = React.useRef(0);
  const load = React.useCallback(async () => {
    const seq = ++devicesSeqRef.current;
    try {
      const rows = await api.devices();
      if (seq !== devicesSeqRef.current) return;
      setDevices(rows);
      setDevicesErr("");
    } catch (e) {
      if (seq !== devicesSeqRef.current) return;
      const msg = e instanceof Error ? e.message : String(e);
      toast.error(`设备列表加载失败: ${msg}`);
      // 读取失败保留上次成功快照，不伪装成「暂无已登记设备」
      setDevicesErr(msg);
    }
  }, []);

  React.useEffect(() => {
    void load();
    return () => {
      devicesSeqRef.current += 1;
      capturesSeqRef.current += 1;
    };
  }, [load]);

  const register = async () => {
    if (!regID.trim()) {
      toast.error("设备 id 不能为空");
      return;
    }
    setSaving(true);
    try {
      await api.registerDevice({
        id: regID.trim(),
        platform: regPlatform,
        rooted: regRooted,
        scope: regScope.trim(),
        os_version: regOS.trim(),
      });
      toast.success(`设备 ${regID.trim()} 已登记`);
      setRegOpen(false);
      setRegID("");
      setRegScope("");
      setRegOS("");
      setRegRooted(false);
      await load();
    } catch (e) {
      toast.error(`登记失败: ${e instanceof Error ? e.message : String(e)}`);
    } finally {
      setSaving(false);
    }
  };

  const unregister = async (dev: DeviceRow) => {
    if (deletingRef.current.has(dev.id)) {
      toast.warning(`设备 ${dev.id} 正在撤销登记，请稍候`);
      return;
    }
    deletingRef.current.add(dev.id);
    setDeletingIds([...deletingRef.current]);
    try {
      await api.deleteDevice(dev.id);
      toast.success(`设备 ${dev.id} 已撤销登记`);
      await load();
    } catch (e) {
      toast.error(`撤销失败: ${e instanceof Error ? e.message : String(e)}`);
    } finally {
      deletingRef.current.delete(dev.id);
      setDeletingIds([...deletingRef.current]);
    }
  };

  const loadCaptures = React.useCallback(async (devId: string) => {
    const seq = ++capturesSeqRef.current;
    setCapturesFor(devId);
    try {
      const rows = await api.deviceCaptures(devId);
      if (seq !== capturesSeqRef.current) return;
      setCaptures(rows);
      setCapturesErr("");
    } catch (e) {
      if (seq !== capturesSeqRef.current) return;
      // 读失败保留上次成功快照并显式留错，不伪装成「没有抓包会话」。
      setCapturesErr(e instanceof Error ? e.message : String(e));
      toast.error(`读取抓包会话失败: ${e instanceof Error ? e.message : String(e)}`);
    }
  }, []);

  const retryCaptures = React.useCallback(() => {
    const id = callDevice?.id ?? capturesFor;
    if (id) void loadCaptures(id);
  }, [callDevice, capturesFor, loadCaptures]);

  const openCall = async (dev: DeviceRow) => {
    setCallDevice(dev);
    setCallCap("file_list");
    setCallTarget("");
    setCallTaskID("");
    setCallResult("");
    setCaptures([]);
    setCapturesErr("");
    await loadCaptures(dev.id);
  };

  const call = async () => {
    if (!callDevice) return;
    if (callingRef.current) {
      toast.warning("调用执行中，请稍候");
      return;
    }
    callingRef.current = true;
    setCalling(true);
    const taskID = Number(callTaskID) || 0;
    const body: Record<string, unknown> = { capability: callCap, task_id: taskID };
    if (callCap === "shell" || callCap === "capture_stop") body.command = callTarget;
    if (callCap === "file_list") body.path = callTarget;
    if (callCap === "app_info" || callCap === "debug") body.bundle = callTarget;
    try {
      const res = await api.deviceCall(callDevice.id, body as never);
      setCallResult(JSON.stringify(res, null, 2));
      toast.success("调用成功（已记审计）");
      await load();
    } catch (e) {
      const msg = e instanceof Error ? e.message : String(e);
      setCallResult(`调用被拒绝/失败: ${msg}`);
      toast.error(`调用未执行: ${msg}`);
    } finally {
      callingRef.current = false;
      setCalling(false);
    }
  };

  return (
    <div className="space-y-6 p-4">
      <div className="flex items-center justify-between">
        <div>
          <h1 className="font-semibold text-xl">设备测试</h1>
          <p className="text-muted-foreground text-sm">
            Android / iOS 授权应用测试：登记后才能调用能力；未 root / 未越狱设备置灰且不可调用（不降级偷跑）。
          </p>
        </div>
        <Button onClick={() => setRegOpen(true)}>
          <PlusIcon className="mr-1 size-4" /> 登记设备
        </Button>
      </div>

      {devicesErr && (
        <div className="flex flex-wrap items-center justify-between gap-2 rounded-md border border-destructive/40 bg-destructive/10 px-3 py-2 text-destructive text-xs">
          <span>设备列表读取失败：{devicesErr}（保留上次结果）</span>
          <Button size="sm" variant="outline" onClick={() => void load()}>
            重试
          </Button>
        </div>
      )}

      <Card className="p-0">
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>设备 id</TableHead>
              <TableHead>平台</TableHead>
              <TableHead>root / 越狱</TableHead>
              <TableHead>系统版本</TableHead>
              <TableHead>在线</TableHead>
              <TableHead>授权 scope</TableHead>
              <TableHead>登记时间</TableHead>
              <TableHead className="text-right">操作</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {(devices ?? []).map((dev) => {
              const gated = !dev.rooted; // 未 root/未越狱 → 置灰不可调用
              return (
                <TableRow
                  key={dev.id}
                  data-device-id={dev.id}
                  className={cn(gated && "opacity-50", !dev.online && !gated && "opacity-80")}
                >
                  <TableCell className="font-mono">{dev.id}</TableCell>
                  <TableCell>{PLATFORM_LABEL[dev.platform] ?? dev.platform}</TableCell>
                  <TableCell>
                    {dev.rooted ? (
                      <Badge className="bg-emerald-600 text-white">
                        {dev.platform === "ios" ? "已越狱" : "已 root"}
                      </Badge>
                    ) : (
                      <Badge variant="secondary" data-testid="device-not-rooted">
                        <WifiOffIcon className="mr-1 size-3" />
                        {dev.platform === "ios" ? "未越狱——不可调用" : "未 root——不可调用"}
                      </Badge>
                    )}
                  </TableCell>
                  <TableCell>{dev.os_version || "—"}</TableCell>
                  <TableCell>{dev.online ? "在线" : "离线"}</TableCell>
                  <TableCell className="max-w-72 truncate font-mono text-xs" title={dev.scope}>
                    {dev.scope || "（未授权任何范围）"}
                  </TableCell>
                  <TableCell className="text-xs">{fmtTime(dev.registered_at)}</TableCell>
                  <TableCell className="text-right">
                    <Button
                      size="sm"
                      data-testid="device-call-btn"
                      disabled={gated}
                      title={
                        gated
                          ? `${dev.platform === "ios" ? "未越狱" : "未 root"}：前置条件不满足，不可建任务/调用（不降级偷跑）`
                          : "发起能力调用"
                      }
                      onClick={() => void openCall(dev)}
                    >
                      能力调用
                    </Button>
                    <Button
                      size="sm"
                      variant="ghost"
                      className="ml-1 text-destructive"
                      disabled={deletingIds.includes(dev.id)}
                      title={deletingIds.includes(dev.id) ? "正在撤销登记，请稍候" : "撤销登记（抓包会话一并清理）"}
                      onClick={() => void unregister(dev)}
                    >
                      <Trash2Icon className="size-4" />
                    </Button>
                  </TableCell>
                </TableRow>
              );
            })}
            {devices !== null && devices.length === 0 && !devicesErr && (
              <TableRow>
                <TableCell colSpan={8} className="py-8 text-center text-muted-foreground text-sm">
                  暂无已登记设备。登记由 operator 完成（设备 id、平台、root/越狱状态、授权 scope）。
                </TableCell>
              </TableRow>
            )}
          </TableBody>
        </Table>
      </Card>

      {/* 登记对话框 */}
      <Dialog open={regOpen} onOpenChange={setRegOpen}>
        <DialogContent data-testid="device-register-dialog">
          <DialogHeader>
            <DialogTitle>登记设备</DialogTitle>
            <DialogDescription>
              设备 id 是 adb serial / iOS UDID；root / 越狱状态为 operator 申报，未申报设备的能力调用会被明确拒绝。
            </DialogDescription>
          </DialogHeader>
          <div className="space-y-3">
            <Input
              placeholder="设备 id（adb serial / UDID）"
              value={regID}
              onChange={(e) => setRegID(e.target.value)}
              data-testid="device-id-input"
            />
            <Select value={regPlatform} onValueChange={setRegPlatform}>
              <SelectTrigger data-testid="device-platform-select">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="android">Android</SelectItem>
                <SelectItem value="ios">iOS</SelectItem>
              </SelectContent>
            </Select>
            <label className="flex items-center gap-2 text-sm" data-testid="device-rooted-check">
              <input type="checkbox" checked={regRooted} onChange={(e) => setRegRooted(e.target.checked)} />已 root
              {regPlatform === "ios" ? "（已越狱）" : ""}——申报不实由 operator 负责，调用前可再次核验
            </label>
            <Input placeholder="系统版本（如 14 / 17.4）" value={regOS} onChange={(e) => setRegOS(e.target.value)} />
            <Input
              placeholder="授权 scope：逗号分隔；/ 开头为路径前缀，其余为包名（如 /data/data/com.a, com.a）"
              value={regScope}
              onChange={(e) => setRegScope(e.target.value)}
              data-testid="device-scope-input"
            />
          </div>
          <DialogFooter>
            <Button onClick={() => void register()} disabled={saving} data-testid="device-register-confirm">
              {saving ? <Loader2Icon className="size-4 animate-spin" /> : <SmartphoneIcon className="mr-1 size-4" />}
              登记
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* 能力调用对话框 */}
      <Dialog open={callDevice !== null} onOpenChange={(o) => !o && setCallDevice(null)}>
        <DialogContent data-testid="device-call-dialog" className="max-w-2xl">
          <DialogHeader>
            <DialogTitle>
              能力调用 — {callDevice?.id}（{PLATFORM_LABEL[callDevice?.platform ?? ""] ?? ""}）
            </DialogTitle>
            <DialogDescription>
              每次调用携带设备 id 与任务 id 并写入审计链；scope 外的路径/包名在服务端被拒绝。
            </DialogDescription>
          </DialogHeader>
          <div className="grid grid-cols-2 gap-3">
            <Select value={callCap} onValueChange={setCallCap}>
              <SelectTrigger data-testid="device-capability-select">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="file_list">文件列表（device_file_list）</SelectItem>
                <SelectItem value="shell">Shell（device_shell）</SelectItem>
                <SelectItem value="capture_start">抓包启动（device_capture）</SelectItem>
                <SelectItem value="capture_stop">抓包停止</SelectItem>
                <SelectItem value="app_info">应用信息</SelectItem>
                <SelectItem value="debug">应用调试</SelectItem>
              </SelectContent>
            </Select>
            <Input
              placeholder={targetPlaceholder(callCap)}
              value={callTarget}
              onChange={(e) => setCallTarget(e.target.value)}
              data-testid="device-call-target"
            />
            <Input
              placeholder="关联任务 id（可空）"
              value={callTaskID}
              onChange={(e) => setCallTaskID(e.target.value)}
              data-testid="device-call-task"
            />
            <Button onClick={() => void call()} disabled={calling} data-testid="device-call-run">
              {calling && <Loader2Icon className="mr-1 size-4 animate-spin" />}
              执行
            </Button>
          </div>
          {callResult && (
            <pre className="mt-3 max-h-60 overflow-auto rounded bg-muted p-2 text-xs" data-testid="device-call-result">
              {callResult}
            </pre>
          )}
          {capturesFor === callDevice?.id && capturesErr && (
            <div className="mt-2 flex flex-wrap items-center justify-between gap-2 rounded-md border border-destructive/40 bg-destructive/10 px-2 py-1.5 text-destructive text-xs">
              <span>
                抓包会话读取失败：{capturesErr}
                {captures.length > 0 ? "（保留上次结果）" : ""}
              </span>
              <Button size="sm" variant="outline" onClick={retryCaptures}>
                重试
              </Button>
            </div>
          )}
          {capturesFor === callDevice?.id && captures.length > 0 && (
            <div className="mt-2 text-muted-foreground text-xs">
              抓包会话：
              {captures.map((c) => (
                <span key={c.id} className="mr-2 font-mono">
                  {c.id.slice(0, 8)}…[{c.status}]{c.pcap_path ? `→ ${c.pcap_path}` : ""}
                </span>
              ))}
            </div>
          )}
          <DialogFooter>
            <Button variant="outline" onClick={() => setCallDevice(null)}>
              关闭
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </div>
  );
}
