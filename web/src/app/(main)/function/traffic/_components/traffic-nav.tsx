import Link from "next/link";

import { Tabs, TabsList, TabsTrigger } from "@/components/ui/tabs";

// TrafficNav 是流量与代理三个面之间的页签导航（0.17.86 重复面合并：
// 流量记录（证据浏览）/MITM 代理与 CA/WebFuzz 工作台 三入口合一）。
export function TrafficNav({ current }: { current: "traffic" | "mitm" | "webfuzz" }) {
  const items = [
    { value: "traffic", label: "流量记录", href: "/function/traffic" },
    { value: "mitm", label: "代理与 CA", href: "/mitm" },
    { value: "webfuzz", label: "WebFuzz 工作台", href: "/mitm/webfuzz" },
  ] as const;

  return (
    <Tabs value={current}>
      <TabsList variant="default" className="min-w-max">
        {items.map((it) => (
          <TabsTrigger key={it.value} value={it.value} asChild>
            <Link href={it.href}>{it.label}</Link>
          </TabsTrigger>
        ))}
      </TabsList>
    </Tabs>
  );
}
