import type { NavGroup, NavMainItem } from "@/navigation/sidebar/sidebar-items";

// 侧边栏自定义排序（0.17.87）：用户拖拽调整导航上下顺序，顺序存 localStorage
// （chat-send-mode 同款先例：纯前端偏好，不入后端库、不随账号同步）。
//
// 存储形状：{ [分组 id]: [item id 序列] }。版本更新新增的项不在序列里 ⇒ 按默认
// 序补在所在组末尾；被删掉的 id 自动失效（过滤掉）。跨组移动在保存时就把它从
// 原组序列移除 ⇒ 形状始终一致。
export const SIDEBAR_ORDER_KEY = "artex_sidebar_order";

export type SidebarOrderMap = Record<string, string[]>;

export function loadSidebarOrder(): SidebarOrderMap {
  if (typeof window === "undefined") return {};
  try {
    const raw = window.localStorage.getItem(SIDEBAR_ORDER_KEY);
    if (!raw) return {};
    const parsed: unknown = JSON.parse(raw);
    if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) return {};
    const out: SidebarOrderMap = {};
    for (const [k, v] of Object.entries(parsed as Record<string, unknown>)) {
      if (Array.isArray(v)) out[k] = v.filter((x): x is string => typeof x === "string");
    }
    return out;
  } catch {
    return {}; // 坏数据当没存过：默认序永远兜底
  }
}

export function saveSidebarOrder(order: SidebarOrderMap): void {
  if (typeof window === "undefined") return;
  try {
    window.localStorage.setItem(SIDEBAR_ORDER_KEY, JSON.stringify(order));
  } catch {
    /* 存不下不阻断导航 */
  }
}

// 恢复默认排序：清掉存储并发事件让侧栏立即重载默认序（布局控件用）。
export const SIDEBAR_ORDER_RESET_EVENT = "artex:sidebar-order-reset";

export function resetSidebarOrder(): void {
  if (typeof window === "undefined") return;
  try {
    window.localStorage.removeItem(SIDEBAR_ORDER_KEY);
  } catch {
    /* ignore */
  }
  window.dispatchEvent(new CustomEvent(SIDEBAR_ORDER_RESET_EVENT));
}

// applySidebarOrder 把用户序合并进默认分组定义：
//   - 组内按存序排列（只认仍存在的 id）；
//   - 未入序的新增项按默认相对序补在组末；
//   - 已被前序组领走的 id（跨组移动）不再在原组重复出现。
export function applySidebarOrder(groups: readonly NavGroup[], order: SidebarOrderMap): NavGroup[] {
  const seen = new Set<string>();
  return groups.map((group) => {
    const byId = new Map<string, NavMainItem>();
    for (const item of group.items) byId.set(item.id, item);
    const stored = order[String(group.id)] ?? [];
    const items: NavMainItem[] = [];
    for (const id of stored) {
      const item = byId.get(id);
      if (item && !seen.has(id)) {
        items.push(item);
        seen.add(id);
      }
    }
    for (const item of group.items) {
      if (!seen.has(item.id)) {
        items.push(item);
        seen.add(item.id);
      }
    }
    return { ...group, items };
  });
}

// moveSidebarItem 计算拖拽后的新序（纯函数）：active 从原组摘出，插到目标位置
// （over 是 item id = 插在它前面；over 是 "grp:<id>" = 目标组末尾）。找不到落点
// 原样返回。目标组 id 不在 groups 里（悬空存储）也原样返回。
export function moveSidebarItem(
  groups: readonly NavGroup[],
  activeId: string,
  overId: string,
): SidebarOrderMap {
  const current: SidebarOrderMap = {};
  for (const g of groups) current[String(g.id)] = g.items.map((i) => i.id);
  const sourceKey = Object.keys(current).find((k) => current[k].includes(activeId));
  if (!sourceKey) return current;

  let targetKey: string;
  let insertAt: number;
  if (overId.startsWith("grp:")) {
    targetKey = overId.slice(4);
    insertAt = -1;
    if (!(targetKey in current)) return current;
  } else {
    const hit = Object.keys(current).find((k) => current[k].includes(overId));
    if (!hit) return current;
    targetKey = hit;
    insertAt = current[hit].indexOf(overId);
  }

  const next: SidebarOrderMap = {};
  for (const [k, ids] of Object.entries(current)) {
    next[k] = ids.filter((id) => id !== activeId);
  }
  if (insertAt < 0 || insertAt >= next[targetKey].length) {
    next[targetKey] = [...next[targetKey], activeId];
  } else {
    next[targetKey] = [...next[targetKey].slice(0, insertAt), activeId, ...next[targetKey].slice(insertAt)];
  }
  return next;
}
