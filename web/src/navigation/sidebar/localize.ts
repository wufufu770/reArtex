import type { NavGroup } from "./sidebar-items";

export type Translate = (key: string, fallback?: string) => string;

/**
 * localizeSidebarGroups 把分组/条目的 title 换成字典文案。
 *
 * 键取**稳定 id**（nav.<条目 id> / nav.group.<分组 id>），不是文案本身——文案改
 * 了键不变，用户的排序与可见性配置（都按 id 存）不受影响。字典缺键时回落到
 * 目录里的原 title，所以未翻译的条目保持原样。
 */
export function localizeSidebarGroups(groups: readonly NavGroup[], t: Translate): NavGroup[] {
  return groups.map((group) => ({
    ...group,
    label: group.label === undefined ? undefined : t(`nav.group.${group.id}`, group.label),
    items: group.items.map((item) => {
      if (item.subItems) {
        return {
          ...item,
          title: t(`nav.${item.id}`, item.title),
          subItems: item.subItems.map((sub) => ({ ...sub, title: t(`nav.${sub.id}`, sub.title) })),
        };
      }
      return { ...item, title: t(`nav.${item.id}`, item.title) };
    }),
  }));
}
