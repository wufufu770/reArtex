"use client";

import * as React from "react";

import Link from "next/link";
import { usePathname } from "next/navigation";

import {
  closestCorners,
  DndContext,
  type DragEndEvent,
  PointerSensor,
  useDroppable,
  useSensor,
  useSensors,
} from "@dnd-kit/core";
import { SortableContext, useSortable, verticalListSortingStrategy } from "@dnd-kit/sortable";
import { ChevronRight, GripVertical } from "lucide-react";

import { Collapsible, CollapsibleContent, CollapsibleTrigger } from "@/components/ui/collapsible";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuGroup,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import {
  SidebarGroup,
  SidebarGroupContent,
  SidebarGroupLabel,
  SidebarMenu,
  SidebarMenuBadge,
  SidebarMenuButton,
  SidebarMenuItem,
  SidebarMenuSub,
  SidebarMenuSubButton,
  SidebarMenuSubItem,
  useSidebar,
} from "@/components/ui/sidebar";
import { useSidebarHidden } from "@/hooks/use-sidebar-hidden";
import { api } from "@/lib/api";
import { useI18n } from "@/lib/i18n";
import {
  applySidebarOrder,
  loadSidebarOrder,
  moveSidebarItem,
  SIDEBAR_ORDER_RESET_EVENT,
  type SidebarOrderMap,
  saveSidebarOrder,
} from "@/lib/sidebar-order";
import { applySidebarVisibility } from "@/lib/sidebar-visibility";
import { cn } from "@/lib/utils";
import { visibleSetInterval } from "@/lib/visible-interval";
import { localizeSidebarGroups } from "@/navigation/sidebar/localize";
import type {
  NavBadge,
  NavGroup,
  NavMainItem,
  NavMainLinkItem,
  NavMainParentItem,
} from "@/navigation/sidebar/sidebar-items";

interface NavMainProps {
  readonly items: readonly NavGroup[];
}
interface NavItemProps {
  readonly item: NavMainItem;
  readonly isItemActive: (item: NavMainItem) => boolean;
  readonly isSubItemActive: (url: string) => boolean;
  readonly isSubmenuOpen: (item: NavMainParentItem) => boolean;
  readonly onNavigate: (id: string) => void;
}

interface NavLinkItemProps {
  readonly item: NavMainLinkItem;
  readonly isActive: boolean;
  readonly showIconFallback: boolean;
  readonly onNavigate: (id: string) => void;
}

interface NavLinkIconProps {
  readonly item: NavMainLinkItem;
  readonly showFallback: boolean;
}

interface NavDropdownItemProps {
  readonly item: NavMainParentItem;
  readonly isActive: boolean;
  readonly isSubItemActive: (url: string) => boolean;
}

interface NavCollapsibleItemProps {
  readonly item: NavMainParentItem;
  readonly isActive: boolean;
  readonly defaultOpen: boolean;
  readonly isSubItemActive: (url: string) => boolean;
}

// dnd-kit 的 CSS.Transform.toString（@dnd-kit/utilities v3.2.2）内联版：
// 该包是 @dnd-kit/sortable 的传递依赖、未在 package.json 声明，biome 的
// noUndeclaredDependencies 会报错。这里按原实现逐字复刻（Math.round + scaleX/
// scaleY 分离），行为不变；改动只是把一个 3 行纯函数从幽灵依赖里搬出来。
function transformToCss(t: { x: number; y: number; scaleX: number; scaleY: number } | null): string | undefined {
  if (!t) return undefined;
  const tx = t.x ? Math.round(t.x) : 0;
  const ty = t.y ? Math.round(t.y) : 0;
  return `translate3d(${tx}px, ${ty}px, 0) scaleX(${t.scaleX}) scaleY(${t.scaleY})`;
}

function CollapsedIconFallback({ title }: { title: string }) {
  return (
    <span className="flex size-4 shrink-0 items-center justify-center rounded-xs font-medium text-[10px] outline">
      {title.slice(0, 1)}
    </span>
  );
}

function hasSubItems(item: NavMainItem): item is NavMainParentItem {
  return Boolean(item.subItems?.length);
}

export function NavMain({ items }: NavMainProps) {
  const rawPath = usePathname();
  // 路由段含中文，pathname 可能是百分号编码，解码后再与导航 url 比较，保证高亮命中。
  const path = (() => {
    try {
      return decodeURIComponent(rawPath);
    } catch {
      return rawPath;
    }
  })();

  // 同 URL 双入口消歧（0.13.7，审查 F7）：「业务建模」与「偏锋探索」共享
  // /function/business-graph——按 pathname 判定两者同时高亮。记录最近点击的
  // 入口 id；刚进入（未点击）时只亮同 URL 组的第一个。
  // 自定义排序（0.17.87）：拖拽调整上下顺序（组内/跨组），顺序存 localStorage；
  // 「恢复默认排序」清存储后经 SIDEBAR_ORDER_RESET_EVENT 立即回默认序。
  const [order, setOrder] = React.useState<SidebarOrderMap>({});
  React.useEffect(() => {
    setOrder(loadSidebarOrder());
    const onReset = () => setOrder(loadSidebarOrder());
    window.addEventListener(SIDEBAR_ORDER_RESET_EVENT, onReset);
    return () => window.removeEventListener(SIDEBAR_ORDER_RESET_EVENT, onReset);
  }, []);
  const merged = React.useMemo(() => applySidebarOrder(items, order), [items, order]);
  // 可见性配置（部署级 sidebar.config.json ∪ 用户级 localStorage）：**只在渲染时
  // 过滤**，排序仍按全部条目算（拖拽落点也按全部条目）——所以取消隐藏后条目
  // 回到它原来的位置，不会被甩到组末。
  const { hidden } = useSidebarHidden();
  const { t } = useI18n();
  // 文案本地化放在可见性过滤之后：只换 title/label，不动 id——排序与可见性都按 id
  // 存，所以切语言不会打乱用户的自定义顺序。
  const visible = React.useMemo(
    () => localizeSidebarGroups(applySidebarVisibility(merged, hidden), t),
    [merged, hidden, t],
  );

  const [activeEntryId, setActiveEntryId] = React.useState<string | null>(null);
  const firstLinkIdForUrl = React.useMemo(() => {
    const m = new Map<string, string>();
    for (const g of visible) {
      for (const it of g.items) {
        if (!hasSubItems(it) && !m.has(it.url)) m.set(it.url, it.id);
      }
    }
    return m;
  }, [visible]);

  const isItemActive = (item: NavMainItem) => {
    if (hasSubItems(item)) {
      return item.subItems.some((sub) => path.startsWith(sub.url));
    }

    if (path !== item.url) return false;
    const ambiguous = visible.some((g) =>
      g.items.some((it) => !hasSubItems(it) && it.url === item.url && it.id !== item.id),
    );
    if (!ambiguous) return true;
    if (activeEntryId !== null) return activeEntryId === item.id;
    return firstLinkIdForUrl.get(item.url) === item.id;
  };

  const isSubItemActive = (url: string) => {
    return path === url;
  };

  const isSubmenuOpen = (item: NavMainParentItem) => {
    return item.subItems.some((sub) => path.startsWith(sub.url));
  };
  const { state, isMobile } = useSidebar();
  const dragDisabled = state === "collapsed" && !isMobile;
  const sensors = useSensors(useSensor(PointerSensor, { activationConstraint: { distance: 4 } }));
  const onDragEnd = React.useCallback(
    (event: DragEndEvent) => {
      const { active, over } = event;
      if (!over || active.id === over.id) return;
      const next = moveSidebarItem(merged, String(active.id), String(over.id));
      saveSidebarOrder(next);
      setOrder(next);
    },
    [merged],
  );

  return (
    <DndContext sensors={sensors} collisionDetection={closestCorners} onDragEnd={onDragEnd}>
      {visible.map((group) => (
        <SortableContext
          key={group.id}
          items={group.items.map((item) => item.id)}
          strategy={verticalListSortingStrategy}
        >
          <GroupDropZone groupId={group.id}>
            <SidebarGroup>
              {group.label && (
                <SidebarGroupLabel className="group-data-[collapsible=icon]:pointer-events-none">
                  {group.label}
                </SidebarGroupLabel>
              )}
              <SidebarGroupContent>
                <SidebarMenu>
                  {group.items.map((item) => (
                    <SortableRow key={item.id} id={item.id} disabled={dragDisabled}>
                      <NavItem
                        item={item}
                        isItemActive={isItemActive}
                        isSubItemActive={isSubItemActive}
                        isSubmenuOpen={isSubmenuOpen}
                        onNavigate={setActiveEntryId}
                      />
                    </SortableRow>
                  ))}
                </SidebarMenu>
              </SidebarGroupContent>
            </SidebarGroup>
          </GroupDropZone>
        </SortableContext>
      ))}
    </DndContext>
  );
}

// GroupDropZone 让空组也能接住跨组拖拽（组容器是 droppable 目标）。
function GroupDropZone({ groupId, children }: { groupId: number; children: React.ReactNode }) {
  const { setNodeRef } = useDroppable({ id: `grp:${groupId}` });
  return <div ref={setNodeRef}>{children}</div>;
}

// SortableRow 是一条可拖拽的导航行：拖拽只走手柄（行内点击照常跳转）。
function SortableRow({ id, disabled, children }: { id: string; disabled: boolean; children: React.ReactNode }) {
  const { t } = useI18n();
  const { setNodeRef, transform, transition, listeners, attributes, isDragging } = useSortable({
    id,
    disabled,
  });
  return (
    <div
      ref={setNodeRef}
      style={{ transform: transformToCss(transform), transition }}
      className={cn("group/row relative", isDragging && "z-50 opacity-70")}
    >
      {children}
      {!disabled && (
        <button
          type="button"
          {...listeners}
          {...attributes}
          className="absolute top-1/2 right-5 z-10 -translate-y-1/2 cursor-grab touch-none rounded p-0.5 text-muted-foreground opacity-0 transition-opacity hover:bg-accent hover:text-foreground active:cursor-grabbing group-hover/row:opacity-100"
          aria-label={t("panel.dragHandle", "拖动调整顺序")}
        >
          <GripVertical className="size-3" />
        </button>
      )}
    </div>
  );
}

function NavItem({ item, isItemActive, isSubItemActive, isSubmenuOpen, onNavigate }: NavItemProps) {
  const { state, isMobile } = useSidebar();
  const isCollapsedDesktop = state === "collapsed" && !isMobile;

  if (!hasSubItems(item)) {
    return (
      <NavLinkItem
        item={item}
        isActive={isItemActive(item)}
        showIconFallback={isCollapsedDesktop}
        onNavigate={onNavigate}
      />
    );
  }

  if (isCollapsedDesktop) {
    return <NavDropdownItem item={item} isActive={isItemActive(item)} isSubItemActive={isSubItemActive} />;
  }

  return (
    <NavCollapsibleItem
      item={item}
      isActive={isItemActive(item)}
      defaultOpen={isSubmenuOpen(item)}
      isSubItemActive={isSubItemActive}
    />
  );
}

// InterceptPendingBadge polls /api/intercept/pending every 5 s and shows a red
// count badge when there are unresolved approval requests.（0.17.86 起挂在
// 「拦截中心」合并入口上——原「审批记录」独立入口已并入。）
function InterceptPendingBadge() {
  const [count, setCount] = React.useState(0);
  React.useEffect(() => {
    let live = true;
    async function poll() {
      try {
        const list = await api.interceptPending();
        if (live) setCount(list.length);
      } catch {
        /* ignore */
      }
    }
    void poll();
    const t = visibleSetInterval(poll, 5000);
    return () => {
      live = false;
      t();
    };
  }, []);
  if (count === 0) return null;
  return (
    <SidebarMenuBadge className="flex h-4.5 min-w-[18px] items-center justify-center rounded-full bg-amber-500 px-1 font-semibold text-[10px] text-white leading-none shadow-sm ring-1 ring-amber-400/40">
      {count > 99 ? "99+" : count}
    </SidebarMenuBadge>
  );
}

function NavLinkItem({ item, isActive, showIconFallback, onNavigate }: NavLinkItemProps) {
  return (
    <SidebarMenuItem>
      <SidebarMenuButton asChild aria-disabled={item.disabled} tooltip={item.title} isActive={isActive}>
        <Link
          prefetch={false}
          href={item.url}
          target={item.newTab ? "_blank" : undefined}
          rel={item.newTab ? "noreferrer" : undefined}
          onClick={() => onNavigate(item.id)}
        >
          <NavLinkIcon item={item} showFallback={showIconFallback} />
          <span>{item.title}</span>
        </Link>
      </SidebarMenuButton>
      {item.id === "intercept" ? <InterceptPendingBadge /> : <NavItemBadge badge={item.badge} />}
    </SidebarMenuItem>
  );
}

function NavLinkIcon({ item, showFallback }: NavLinkIconProps) {
  const Icon = item.icon;

  if (Icon) {
    return <Icon />;
  }

  if (showFallback) {
    return <CollapsedIconFallback title={item.title} />;
  }

  return null;
}

function NavDropdownItem({ item, isActive, isSubItemActive }: NavDropdownItemProps) {
  const Icon = item.icon;

  return (
    <SidebarMenuItem>
      <DropdownMenu>
        <DropdownMenuTrigger asChild>
          <SidebarMenuButton tooltip={item.title} isActive={isActive} disabled={item.disabled}>
            {Icon ? <Icon /> : <CollapsedIconFallback title={item.title} />}
            <span>{item.title}</span>
          </SidebarMenuButton>
        </DropdownMenuTrigger>

        <DropdownMenuContent side="right" align="start" sideOffset={12} className="w-48">
          <DropdownMenuGroup>
            {item.subItems.map((subItem) => {
              const SubIcon = subItem.icon;

              return (
                <DropdownMenuItem key={subItem.id} asChild disabled={subItem.disabled}>
                  <Link
                    prefetch={false}
                    href={subItem.url}
                    target={subItem.newTab ? "_blank" : undefined}
                    rel={subItem.newTab ? "noreferrer" : undefined}
                    aria-current={isSubItemActive(subItem.url) ? "page" : undefined}
                    className="flex items-center gap-2"
                  >
                    {SubIcon && <SubIcon />}
                    <span>{subItem.title}</span>
                  </Link>
                </DropdownMenuItem>
              );
            })}
          </DropdownMenuGroup>
        </DropdownMenuContent>
      </DropdownMenu>
    </SidebarMenuItem>
  );
}

function NavCollapsibleItem({ item, isActive, defaultOpen, isSubItemActive }: NavCollapsibleItemProps) {
  const Icon = item.icon;

  return (
    <Collapsible asChild defaultOpen={defaultOpen} className="group/collapsible">
      <SidebarMenuItem>
        <CollapsibleTrigger asChild>
          <SidebarMenuButton tooltip={item.title} isActive={isActive} disabled={item.disabled}>
            {Icon && <Icon />}
            <span>{item.title}</span>
            <ChevronRight className="ml-auto transition-transform duration-200 group-data-[state=open]/collapsible:rotate-90" />
          </SidebarMenuButton>
        </CollapsibleTrigger>
        <NavItemBadge badge={item.badge} />

        <CollapsibleContent>
          <SidebarMenuSub>
            {item.subItems.map((subItem) => {
              const SubIcon = subItem.icon;

              return (
                <SidebarMenuSubItem key={subItem.id}>
                  <SidebarMenuSubButton
                    asChild
                    aria-disabled={subItem.disabled}
                    isActive={isSubItemActive(subItem.url)}
                  >
                    <Link
                      prefetch={false}
                      href={subItem.url}
                      target={subItem.newTab ? "_blank" : undefined}
                      rel={subItem.newTab ? "noreferrer" : undefined}
                    >
                      {SubIcon && <SubIcon />}
                      <span>{subItem.title}</span>
                    </Link>
                  </SidebarMenuSubButton>
                </SidebarMenuSubItem>
              );
            })}
          </SidebarMenuSub>
        </CollapsibleContent>
      </SidebarMenuItem>
    </Collapsible>
  );
}

function NavItemBadge({ badge }: { badge?: NavBadge }) {
  if (!badge) {
    return null;
  }

  return (
    <SidebarMenuBadge
      className={cn(
        "rounded-sm border capitalize",
        badge === "new" &&
          "border-green-600 text-green-600 peer-hover/menu-button:text-green-600 peer-data-active/menu-button:text-green-600",
        badge === "soon" && "border-muted-foreground text-muted-foreground",
      )}
    >
      {badge}
    </SidebarMenuBadge>
  );
}
