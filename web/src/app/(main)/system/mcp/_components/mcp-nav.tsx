import Link from "next/link";

import { Tabs, TabsList, TabsTrigger } from "@/components/ui/tabs";

// McpNav 是 MCP 中心两个面之间的页签导航（0.17.86 重复面合并：MCP 服务配置
// 与 MCP 插件中心此前是两个侧边栏入口，同属 MCP，合一为「MCP 中心」一项）。
export function McpNav({ current }: { current: "servers" | "plugins" }) {
  const items = [
    { value: "servers", label: "服务配置", href: "/system/mcp" },
    { value: "plugins", label: "插件中心", href: "/mcp" },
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
