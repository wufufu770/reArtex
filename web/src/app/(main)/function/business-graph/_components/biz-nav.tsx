import Link from "next/link";

import { Tabs, TabsList, TabsTrigger } from "@/components/ui/tabs";

// BizNav 是业务建模两个面之间的页签导航（0.17.86 重复面合并：建模图与其
// 「差异面板」子面此前是两个侧边栏入口，合一为「业务建模」一项）。
export function BizNav({ current }: { current: "graph" | "diffs" }) {
  const items = [
    { value: "graph", label: "建模图", href: "/function/business-graph" },
    { value: "diffs", label: "差异面板", href: "/function/business-graph/diffs" },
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
