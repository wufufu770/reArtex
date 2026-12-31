"use client";

import * as React from "react";

import {
  effectiveSidebarHidden,
  loadSidebarHidden,
  SIDEBAR_HIDDEN_EVENT,
  saveSidebarHidden,
} from "@/lib/sidebar-visibility";

export interface SidebarHiddenState {
  /** 用户级隐藏 id 列表（可编辑的那一份）。 */
  readonly userHidden: readonly string[];
  /** 生效集合（部署级 ∪ 用户级）——渲染与搜索按它过滤。 */
  readonly hidden: ReadonlySet<string>;
  readonly setUserHidden: (ids: readonly string[]) => void;
}

/**
 * useSidebarHidden 订阅侧边栏可见性配置。首帧恒为「未读存储」（SSR/静态导出与
 * 首次水合一致），挂载后读 localStorage——与 sidebar-order 的既有做法同款，
 * 不制造水合不匹配。
 */
export function useSidebarHidden(): SidebarHiddenState {
  const [userHidden, setUserHiddenState] = React.useState<string[]>([]);

  React.useEffect(() => {
    const reload = () => setUserHiddenState(loadSidebarHidden());
    reload();
    window.addEventListener(SIDEBAR_HIDDEN_EVENT, reload);
    return () => window.removeEventListener(SIDEBAR_HIDDEN_EVENT, reload);
  }, []);

  const hidden = React.useMemo(() => effectiveSidebarHidden(userHidden), [userHidden]);
  const setUserHidden = React.useCallback((ids: readonly string[]) => {
    saveSidebarHidden(ids); // 落存储 + 发事件；本 hook 靠事件回读
  }, []);

  return { userHidden, hidden, setUserHidden };
}
