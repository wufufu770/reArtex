import sidebarConfig from "@/navigation/sidebar/sidebar.config.json";
import type { NavGroup, NavMainItem } from "@/navigation/sidebar/sidebar-items";

// 侧边栏入口可见性（配置面）。
//
// 目录本身（id / url / icon）仍是代码里的唯一事实源（sidebar-items.ts）；本模块
// 只叠加「显示哪些入口」这一层配置，两个来源：
//
//   1. 部署级：web/src/navigation/sidebar/sidebar.config.json 的 hidden 数组。
//      运维不改代码就能藏掉本部署用不到的入口；构建期静态注入（静态导出下没有
//      运行时配置面）。默认空数组 = 与改造前逐字节一致。
//   2. 用户级：localStorage（与 sidebar-order 的排序同款先例——纯前端偏好，不入
//      后端库、不随账号同步）。
//
// 生效集合 = 部署级 ∪ 用户级。**只减不增**：配置只能隐藏目录里已有的入口，
// 不能凭空造出目录之外的 url（那等于绕过路由表造新页面）。
//
// 与排序（sidebar-order.ts）的关系：排序存的是「全部条目的相对序」，隐藏只是
// 渲染时过滤——所以取消隐藏后条目回到它原来的位置，不会被甩到组末。

export const SIDEBAR_HIDDEN_KEY = "artex_sidebar_hidden";
export const SIDEBAR_HIDDEN_EVENT = "artex:sidebar-hidden-changed";

function normalizeIds(raw: unknown): string[] {
  if (!Array.isArray(raw)) return [];
  const out: string[] = [];
  for (const v of raw) {
    if (typeof v !== "string") continue;
    const id = v.trim();
    if (id === "" || out.includes(id)) continue;
    out.push(id);
  }
  return out;
}

/** 部署级默认隐藏集合（sidebar.config.json）。读不到/形状不对一律空 = 不隐藏。 */
export function deployHiddenSidebarIds(): string[] {
  return normalizeIds((sidebarConfig as { hidden?: unknown }).hidden);
}

export function loadSidebarHidden(): string[] {
  if (typeof window === "undefined") return [];
  try {
    const raw = window.localStorage.getItem(SIDEBAR_HIDDEN_KEY);
    if (!raw) return [];
    return normalizeIds(JSON.parse(raw));
  } catch {
    return []; // 坏数据当没存过：默认全显示永远兜底
  }
}

export function saveSidebarHidden(ids: readonly string[]): void {
  if (typeof window === "undefined") return;
  try {
    window.localStorage.setItem(SIDEBAR_HIDDEN_KEY, JSON.stringify([...new Set(ids)]));
  } catch {
    /* 存不下不阻断导航 */
  }
  window.dispatchEvent(new CustomEvent(SIDEBAR_HIDDEN_EVENT));
}

/** 恢复全部显示（清用户级；部署级隐藏项仍然隐藏——那是部署决定，不是用户偏好）。 */
export function resetSidebarHidden(): void {
  if (typeof window === "undefined") return;
  try {
    window.localStorage.removeItem(SIDEBAR_HIDDEN_KEY);
  } catch {
    /* ignore */
  }
  window.dispatchEvent(new CustomEvent(SIDEBAR_HIDDEN_EVENT));
}

/** 生效隐藏集合 = 部署级 ∪ 用户级。 */
export function effectiveSidebarHidden(userHidden: readonly string[]): Set<string> {
  return new Set([...deployHiddenSidebarIds(), ...userHidden]);
}

/**
 * applySidebarVisibility 过滤掉被隐藏的入口；子项（subItems）同规则；过滤后为空
 * 的分组整组不渲染（否则会留下一个只有标题的空组）。
 */
export function applySidebarVisibility(groups: readonly NavGroup[], hidden: ReadonlySet<string>): NavGroup[] {
  const out: NavGroup[] = [];
  for (const group of groups) {
    const items: NavMainItem[] = [];
    for (const item of group.items) {
      if (hidden.has(item.id)) continue;
      if (item.subItems?.length) {
        const subItems = item.subItems.filter((sub) => !hidden.has(sub.id));
        if (subItems.length === 0) continue;
        items.push({ ...item, subItems });
        continue;
      }
      items.push(item);
    }
    if (items.length === 0) continue;
    out.push({ ...group, items });
  }
  return out;
}
