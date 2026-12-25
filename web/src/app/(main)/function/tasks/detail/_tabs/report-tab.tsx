"use client";

import * as React from "react";

import { CheckIcon, CircleAlertIcon, CopyIcon, FileTextIcon, RefreshCwIcon } from "lucide-react";
import { toast } from "sonner";

import { Markdown } from "@/components/markdown";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { api } from "@/lib/api";
import { copyText } from "@/lib/utils";

export function ReportTab({ taskId }: { taskId: string }) {
  const [report, setReport] = React.useState<string>("");
  const [loading, setLoading] = React.useState(true);
  const [error, setError] = React.useState<string>("");
  const [copied, setCopied] = React.useState(false);
  const seqRef = React.useRef(0);

  const load = React.useCallback((id: string) => {
    const seq = ++seqRef.current;
    setLoading(true);
    setError("");
    api
      .report(id)
      .then((text) => {
        if (seq === seqRef.current) {
          setReport(text);
          setError("");
        }
      })
      .catch((e: unknown) => {
        if (seq === seqRef.current) {
          setReport("");
          setError(e instanceof Error ? e.message : "读取报告失败");
        }
      })
      .finally(() => {
        if (seq === seqRef.current) setLoading(false);
      });
  }, []);

  React.useEffect(() => {
    load(taskId);
    return () => {
      seqRef.current += 1;
    };
  }, [taskId, load]);

  async function copy() {
    if (!report) return;
    const ok = await copyText(report);
    if (ok) {
      setCopied(true);
      toast.success("已复制 Markdown");
      setTimeout(() => setCopied(false), 1500);
    } else {
      toast.error("复制失败，请手动选择文本复制");
    }
  }

  let content: React.ReactNode;
  if (loading) {
    content = (
      <div className="flex flex-col items-center justify-center gap-2 rounded-md border border-dashed py-16 text-muted-foreground text-sm">
        <FileTextIcon className="size-8 opacity-40" />
        加载中…
      </div>
    );
  } else if (error) {
    content = (
      <div
        role="alert"
        className="flex flex-col items-center justify-center gap-2 rounded-md border border-destructive/40 bg-destructive/5 py-16 text-sm"
      >
        <CircleAlertIcon className="size-8 text-destructive/70" />
        <p className="font-medium text-destructive">报告加载失败</p>
        <p className="max-w-md text-center text-muted-foreground text-xs">{error}</p>
        <Button size="sm" variant="outline" onClick={() => load(taskId)}>
          <RefreshCwIcon /> 重试
        </Button>
      </div>
    );
  } else if (report) {
    content = (
      <div className="max-h-[60vh] overflow-auto rounded-md border bg-muted/20 p-4">
        <Markdown text={report} />
      </div>
    );
  } else {
    content = (
      <div className="flex flex-col items-center justify-center gap-2 rounded-md border border-dashed py-16 text-muted-foreground text-sm">
        <FileTextIcon className="size-8 opacity-40" />
        暂无报告
      </div>
    );
  }

  return (
    <Card>
      <CardHeader className="flex-row items-center justify-between">
        <CardTitle className="flex items-center gap-2 text-sm">
          <FileTextIcon className="size-4" /> 渗透测试报告（Markdown）
        </CardTitle>
        <div className="flex gap-2">
          {report && (
            <Button size="sm" variant="outline" onClick={copy}>
              {copied ? <CheckIcon /> : <CopyIcon />} 复制
            </Button>
          )}
        </div>
      </CardHeader>
      <CardContent>{content}</CardContent>
    </Card>
  );
}
