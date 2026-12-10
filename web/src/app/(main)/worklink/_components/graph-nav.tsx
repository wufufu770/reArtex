import Link from "next/link";

import { Tabs, TabsList, TabsTrigger } from "@/components/ui/tabs";

// GraphNav 是链路图谱两个面之间的页签导航（0.17.86 重复面合并：工作链接
// （会话/任务/探索/发现/资产聚合图）与传承图（血缘链路）同属图谱类，合一）。
export function GraphNav({ current }: { current: "worklink" | "legacy" }) {
  const items = [
    { value: "worklink", label: "工作链接", href: "/worklink" },
    { value: "legacy", label: "传承图", href: "/legacy" },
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
