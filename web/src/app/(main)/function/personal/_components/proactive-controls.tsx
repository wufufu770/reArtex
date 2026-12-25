"use client";

// PA-DUET-6 主动工作暂停开关与预算联动（并入今日视图，不新增导航项）：
//   - 暂停位 / 每日 Brief 开关 / check-in 间隔走 GET+PUT /personal/controls；
//   - 预算 ≥100% 联动只暂停主动晨报/check-in 并在页面提示，不停止任务
//     （停任务由 H-05 负责，与预算占比卡的「仅提示不停任务」口径一致）；
//   - 读取失败显示「读取失败」，不伪装成未暂停或未配置。

import * as React from "react";

import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { NativeSelect, NativeSelectOption } from "@/components/ui/native-select";
import { Switch } from "@/components/ui/switch";
import { ApiError, http } from "@/lib/api";

export type PersonalControls = {
  proactive_paused: boolean;
  brief_enabled: boolean;
  checkin_interval_hours: number;
  budget_paused: boolean;
  priority_policy: string;
};

const CHECKIN_OPTIONS = [2, 4, 8, 12, 24];

function errText(e: unknown): string {
  return e instanceof ApiError ? `HTTP ${e.status}：${e.message}` : (e as Error).message;
}

export function ProactiveControls({
  onControlsChange,
}: {
  onControlsChange?: (controls: PersonalControls) => void;
} = {}) {
  const [controls, setControls] = React.useState<PersonalControls | null>(null);
  const [loadError, setLoadError] = React.useState("");
  const [saveError, setSaveError] = React.useState("");
  const [saving, setSaving] = React.useState(false);
  const mountedRef = React.useRef(true);

  React.useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

  const load = React.useCallback(async () => {
    try {
      const r = await http<PersonalControls>("/personal/controls");
      if (!mountedRef.current) return;
      setControls(r);
      onControlsChange?.(r);
      setLoadError("");
    } catch (e) {
      if (!mountedRef.current) return;
      setControls(null);
      setLoadError(errText(e));
    }
  }, [onControlsChange]);

  React.useEffect(() => {
    void load();
  }, [load]);

  const update = React.useCallback(
    async (patch: Partial<PersonalControls>) => {
      setSaving(true);
      try {
        const r = await http<{ ok: boolean; controls: PersonalControls }>("/personal/controls", {
          method: "PUT",
          body: JSON.stringify(patch),
        });
        if (!mountedRef.current) return;
        setControls(r.controls);
        onControlsChange?.(r.controls);
        setSaveError("");
        toast.success("主动工作控制已保存");
      } catch (e) {
        const msg = errText(e);
        if (!mountedRef.current) return;
        setSaveError(msg);
        toast.error(`保存失败：${msg}`);
      } finally {
        if (mountedRef.current) setSaving(false);
      }
    },
    [onControlsChange],
  );

  const effectivePaused = controls ? controls.proactive_paused || controls.budget_paused : false;

  return (
    <Card className="mt-4">
      <CardHeader className="flex flex-row flex-wrap items-center justify-between gap-2 pb-2">
        <div>
          <CardTitle className="text-base">主动工作暂停与预算联动</CardTitle>
          <p className="text-muted-foreground text-xs">
            暂停后调度器不再产生新的主动事件；恢复不补发历史窗口。预算 ≥100% 时仅暂停晨报 / check-in，不停止任务。
          </p>
        </div>
        <Button size="sm" variant="outline" onClick={() => void load()} disabled={saving}>
          重新读取
        </Button>
      </CardHeader>
      <CardContent className="flex flex-col gap-3 text-sm">
        {loadError && <div className="text-destructive">读取失败：{loadError}</div>}
        {saveError && <div className="text-destructive">保存失败，当前为未保存旧值：{saveError}</div>}
        {!loadError && controls === null && <div className="text-muted-foreground">加载中…</div>}
        {controls && (
          <>
            <div className="flex flex-wrap items-center justify-between gap-2">
              <div>
                <div className="font-medium">主动工作暂停</div>
                <div className="text-muted-foreground text-xs">
                  打开后主动提醒与每日 Brief 全部刹车（settings: personal_proactive_paused）
                </div>
              </div>
              <div className="flex items-center gap-2">
                <Badge variant={effectivePaused ? "destructive" : "outline"}>
                  {effectivePaused ? "已暂停" : "运行中"}
                </Badge>
                <Switch
                  checked={controls.proactive_paused}
                  disabled={saving}
                  onCheckedChange={(v) => void update({ proactive_paused: v })}
                  aria-label="主动工作暂停开关"
                />
              </div>
            </div>

            <div className="flex flex-wrap items-center justify-between gap-2">
              <div>
                <div className="flex items-center gap-2 font-medium">
                  每日 Brief 开关
                  <Badge variant={controls.brief_enabled ? "outline" : "secondary"}>
                    {controls.brief_enabled ? "今日视图展示" : "已关闭 · 今日视图不展示"}
                  </Badge>
                </div>
                <div className="text-muted-foreground text-xs">确定性每日简报（按 priority_policy 排序，零 LLM）</div>
              </div>
              <Switch
                checked={controls.brief_enabled}
                disabled={saving}
                onCheckedChange={(v) => void update({ brief_enabled: v })}
                aria-label="每日 Brief 开关"
              />
            </div>

            <div className="flex flex-wrap items-center justify-between gap-2">
              <div>
                <div className="font-medium">check-in 间隔（小时）</div>
                <div className="text-muted-foreground text-xs">
                  主动签到节奏（settings: personal_checkin_interval_hours）
                </div>
              </div>
              <NativeSelect
                size="sm"
                value={String(controls.checkin_interval_hours)}
                disabled={saving}
                onChange={(e) => void update({ checkin_interval_hours: Number(e.target.value) })}
                aria-label="check-in 间隔"
              >
                {CHECKIN_OPTIONS.map((h) => (
                  <NativeSelectOption key={h} value={String(h)}>
                    {h} 小时
                  </NativeSelectOption>
                ))}
              </NativeSelect>
            </div>

            <div className="flex flex-wrap items-center gap-2 rounded-md border bg-muted/20 px-3 py-2 text-xs">
              <Badge variant={controls.budget_paused ? "destructive" : "outline"}>
                {controls.budget_paused ? "预算 ≥100% · 主动面已联动暂停" : "预算未触顶"}
              </Badge>
              <span className="text-muted-foreground">
                当前优先级策略：{controls.priority_policy} · 预算联动只暂停晨报 / check-in，不停任务。
              </span>
            </div>
          </>
        )}
      </CardContent>
    </Card>
  );
}
