import Link from "next/link";

import { Tabs, TabsList, TabsTrigger } from "@/components/ui/tabs";

// InterceptNav 是拦截中心三个面之间的页签导航（0.17.86 重复面合并：
// 拦截规则/资产拦截/审批记录 三入口合一，侧边栏只留「拦截中心」一项）。
//
// 页签用链接而不是本地状态（strategy-nav 同款理由）：每一面都得有自己的地址，
// 「这条审批记录」的链接要能单独发给别人。
export function InterceptNav({ current }: { current: "rules" | "assets" | "approvals" }) {
  const items = [
    { value: "rules", label: "拦截规则", href: "/system/intercept" },
    { value: "assets", label: "资产拦截", href: "/system/intercept/assets" },
    { value: "approvals", label: "审批记录", href: "/system/intercept/approvals" },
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
