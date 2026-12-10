import Link from "next/link";

import { Tabs, TabsList, TabsTrigger } from "@/components/ui/tabs";

// PersonalNav 是 Personal Agent 四个面之间的页签导航（0.17.86 重复面合并：
// 今日视图/渗透项目/项目目标/委派监控 四入口合一——J-02 三面+委派本就同属
// Owner 工作台，侧边栏四行收成一行）。
export function PersonalNav({ current }: { current: "today" | "projects" | "objectives" | "delegations" }) {
  const items = [
    { value: "today", label: "今日视图", href: "/function/personal" },
    { value: "projects", label: "渗透项目", href: "/function/projects" },
    { value: "objectives", label: "项目目标", href: "/function/objectives" },
    { value: "delegations", label: "委派监控", href: "/function/delegations" },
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
