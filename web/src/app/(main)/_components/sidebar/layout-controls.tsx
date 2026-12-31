"use client";

import { GripVertical, Settings } from "lucide-react";

import { Button } from "@/components/ui/button";
import { Checkbox } from "@/components/ui/checkbox";
import { Label } from "@/components/ui/label";
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover";
import { ScrollArea } from "@/components/ui/scroll-area";
import { Select, SelectContent, SelectGroup, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { ToggleGroup, ToggleGroupItem } from "@/components/ui/toggle-group";
import { useSidebarHidden } from "@/hooks/use-sidebar-hidden";
import { type FontKey, fontOptions } from "@/lib/fonts/registry";
import { useI18n } from "@/lib/i18n";
import { LOCALE_LABELS, LOCALES, type Locale } from "@/lib/i18n/dictionaries";
import type { ContentLayout, NavbarStyle, SidebarCollapsible, SidebarVariant } from "@/lib/preferences/layout";
import {
  applyContentLayout,
  applyFont,
  applyNavbarStyle,
  applySidebarCollapsible,
  applySidebarVariant,
} from "@/lib/preferences/layout-utils";
import { PREFERENCE_DEFAULTS } from "@/lib/preferences/preferences-config";
import { persistPreference } from "@/lib/preferences/preferences-storage";
import { THEME_PRESET_OPTIONS, type ThemeMode, type ThemePreset } from "@/lib/preferences/theme";
import { applyThemePreset } from "@/lib/preferences/theme-utils";
import { resetSidebarOrder } from "@/lib/sidebar-order";
import { deployHiddenSidebarIds, resetSidebarHidden } from "@/lib/sidebar-visibility";
import { localizeSidebarGroups } from "@/navigation/sidebar/localize";
import { sidebarItems } from "@/navigation/sidebar/sidebar-items";
import { usePreferencesStore } from "@/stores/preferences/preferences-provider";

export function LayoutControls() {
  const themeMode = usePreferencesStore((s) => s.themeMode);
  const resolvedThemeMode = usePreferencesStore((s) => s.resolvedThemeMode);
  const setThemeMode = usePreferencesStore((s) => s.setThemeMode);
  const themePreset = usePreferencesStore((s) => s.themePreset);
  const setThemePreset = usePreferencesStore((s) => s.setThemePreset);
  const contentLayout = usePreferencesStore((s) => s.contentLayout);
  const setContentLayout = usePreferencesStore((s) => s.setContentLayout);
  const navbarStyle = usePreferencesStore((s) => s.navbarStyle);
  const setNavbarStyle = usePreferencesStore((s) => s.setNavbarStyle);
  const variant = usePreferencesStore((s) => s.sidebarVariant);
  const setSidebarVariant = usePreferencesStore((s) => s.setSidebarVariant);
  const collapsible = usePreferencesStore((s) => s.sidebarCollapsible);
  const setSidebarCollapsible = usePreferencesStore((s) => s.setSidebarCollapsible);
  const font = usePreferencesStore((s) => s.font);
  const setFont = usePreferencesStore((s) => s.setFont);

  // 文案与语言：t 缺键回落 fallback（=改造前逐字文案），所以未抽取处不会变成裸键名。
  const { locale, setLocale, t } = useI18n();
  // 导航入口清单与侧边栏用同一份本地化结果，面板里看到的就是侧边栏上显示的。
  const navGroups = localizeSidebarGroups(sidebarItems, t);

  const onThemePresetChange = (preset: ThemePreset) => {
    applyThemePreset(preset);
    setThemePreset(preset);
    void persistPreference("theme_preset", preset);
  };

  const onThemeModeChange = (mode: ThemeMode | "") => {
    if (!mode) return;
    setThemeMode(mode);
    void persistPreference("theme_mode", mode);
  };

  const onContentLayoutChange = (layout: ContentLayout | "") => {
    if (!layout) return;
    applyContentLayout(layout);
    setContentLayout(layout);
    void persistPreference("content_layout", layout);
  };

  const onNavbarStyleChange = (style: NavbarStyle | "") => {
    if (!style) return;
    applyNavbarStyle(style);
    setNavbarStyle(style);
    void persistPreference("navbar_style", style);
  };

  const onSidebarStyleChange = (value: SidebarVariant | "") => {
    if (!value) return;
    setSidebarVariant(value);
    applySidebarVariant(value);
    void persistPreference("sidebar_variant", value);
  };

  const onSidebarCollapseModeChange = (value: SidebarCollapsible | "") => {
    if (!value) return;
    setSidebarCollapsible(value);
    applySidebarCollapsible(value);
    void persistPreference("sidebar_collapsible", value);
  };

  const onFontChange = (value: FontKey | "") => {
    if (!value) return;
    applyFont(value);
    setFont(value);
    void persistPreference("font", value);
  };

  // 导航入口可见性（灵活#5）：勾选=显示。部署级隐藏项（sidebar.config.json）
  // 置灰不可改——那是部署决定，不是用户偏好。
  const { userHidden, hidden, setUserHidden } = useSidebarHidden();
  const deployHidden = deployHiddenSidebarIds();
  const toggleNavItem = (id: string, show: boolean) => {
    const next = new Set(userHidden);
    if (show) next.delete(id);
    else next.add(id);
    setUserHidden([...next]);
  };

  const handleRestore = () => {
    onThemePresetChange(PREFERENCE_DEFAULTS.theme_preset);
    onThemeModeChange(PREFERENCE_DEFAULTS.theme_mode);
    onContentLayoutChange(PREFERENCE_DEFAULTS.content_layout);
    onNavbarStyleChange(PREFERENCE_DEFAULTS.navbar_style);
    onSidebarStyleChange(PREFERENCE_DEFAULTS.sidebar_variant);
    onSidebarCollapseModeChange(PREFERENCE_DEFAULTS.sidebar_collapsible);
    onFontChange(PREFERENCE_DEFAULTS.font);
    resetSidebarOrder();
    resetSidebarHidden();
  };

  const aria = t("panel.aria", "布局偏好设置");

  return (
    <Popover>
      <PopoverTrigger asChild>
        <Button size="icon" aria-label={aria} title={aria}>
          <Settings />
        </Button>
      </PopoverTrigger>
      <PopoverContent align="end">
        <div className="flex flex-col gap-5">
          <div className="space-y-1.5">
            <h4 className="font-medium text-sm leading-none">{t("panel.title", "Preferences")}</h4>
            <p className="text-muted-foreground text-xs">
              {t("panel.subtitle", "Customize your dashboard layout preferences.")}
            </p>
          </div>
          <div className="space-y-3 **:data-[slot=toggle-group]:w-full **:data-[slot=toggle-group-item]:flex-1 **:data-[slot=toggle-group-item]:text-xs">
            <div className="space-y-1">
              <Label className="font-medium text-xs">{t("panel.themePreset", "Theme Preset")}</Label>
              <Select value={themePreset} onValueChange={onThemePresetChange}>
                <SelectTrigger size="sm" className="w-full text-xs">
                  <SelectValue placeholder={t("panel.themePreset.placeholder", "Preset")} />
                </SelectTrigger>
                <SelectContent>
                  <SelectGroup>
                    {THEME_PRESET_OPTIONS.map((preset) => (
                      <SelectItem key={preset.value} className="text-xs" value={preset.value}>
                        <span
                          className="size-2.5 rounded-full"
                          style={{
                            backgroundColor:
                              (resolvedThemeMode ?? "light") === "dark" ? preset.primary.dark : preset.primary.light,
                          }}
                        />
                        {preset.label}
                      </SelectItem>
                    ))}
                  </SelectGroup>
                </SelectContent>
              </Select>
            </div>

            <div className="space-y-1">
              <Label className="font-medium text-xs">{t("panel.fonts", "Fonts")}</Label>
              <Select value={font} onValueChange={onFontChange}>
                <SelectTrigger size="sm" className="w-full text-xs">
                  <SelectValue placeholder={t("panel.fonts.placeholder", "Select font")} />
                </SelectTrigger>
                <SelectContent>
                  <SelectGroup>
                    {fontOptions.map((font) => (
                      <SelectItem key={font.key} className="text-xs" value={font.key}>
                        {font.label}
                      </SelectItem>
                    ))}
                  </SelectGroup>
                </SelectContent>
              </Select>
            </div>

            <div className="space-y-1">
              <Label className="font-medium text-xs">{t("panel.themeMode", "Theme Mode")}</Label>
              <ToggleGroup
                size="sm"
                spacing={0}
                variant="outline"
                type="single"
                value={themeMode}
                onValueChange={onThemeModeChange}
              >
                <ToggleGroupItem value="light" aria-label={t("panel.themeMode.lightAria", "Toggle light")}>
                  {t("panel.themeMode.light", "Light")}
                </ToggleGroupItem>
                <ToggleGroupItem value="dark" aria-label={t("panel.themeMode.darkAria", "Toggle dark")}>
                  {t("panel.themeMode.dark", "Dark")}
                </ToggleGroupItem>
                <ToggleGroupItem value="system" aria-label={t("panel.themeMode.systemAria", "Toggle system")}>
                  {t("panel.themeMode.system", "System")}
                </ToggleGroupItem>
              </ToggleGroup>
            </div>

            <div className="space-y-1">
              <Label className="font-medium text-xs">{t("panel.pageLayout", "Page Layout")}</Label>
              <ToggleGroup
                size="sm"
                spacing={0}
                variant="outline"
                type="single"
                value={contentLayout}
                onValueChange={onContentLayoutChange}
              >
                <ToggleGroupItem value="centered" aria-label={t("panel.pageLayout.centeredAria", "Toggle centered")}>
                  {t("panel.pageLayout.centered", "Centered")}
                </ToggleGroupItem>
                <ToggleGroupItem
                  value="full-width"
                  aria-label={t("panel.pageLayout.full-widthAria", "Toggle full-width")}
                >
                  {t("panel.pageLayout.full-width", "Full Width")}
                </ToggleGroupItem>
              </ToggleGroup>
            </div>

            <div className="space-y-1">
              <Label className="font-medium text-xs">{t("panel.navbarBehavior", "Navbar Behavior")}</Label>
              <ToggleGroup
                size="sm"
                spacing={0}
                variant="outline"
                type="single"
                value={navbarStyle}
                onValueChange={onNavbarStyleChange}
              >
                <ToggleGroupItem value="sticky" aria-label={t("panel.navbarBehavior.stickyAria", "Toggle sticky")}>
                  {t("panel.navbarBehavior.sticky", "Sticky")}
                </ToggleGroupItem>
                <ToggleGroupItem value="scroll" aria-label={t("panel.navbarBehavior.scrollAria", "Toggle scroll")}>
                  {t("panel.navbarBehavior.scroll", "Scroll")}
                </ToggleGroupItem>
              </ToggleGroup>
            </div>

            <div className="space-y-1">
              <Label className="font-medium text-xs">{t("panel.sidebarStyle", "Sidebar Style")}</Label>
              <ToggleGroup
                size="sm"
                spacing={0}
                variant="outline"
                type="single"
                value={variant}
                onValueChange={onSidebarStyleChange}
              >
                <ToggleGroupItem value="inset" aria-label={t("panel.sidebarStyle.insetAria", "Toggle inset")}>
                  {t("panel.sidebarStyle.inset", "Inset")}
                </ToggleGroupItem>
                <ToggleGroupItem value="sidebar" aria-label={t("panel.sidebarStyle.sidebarAria", "Toggle sidebar")}>
                  {t("panel.sidebarStyle.sidebar", "Sidebar")}
                </ToggleGroupItem>
                <ToggleGroupItem value="floating" aria-label={t("panel.sidebarStyle.floatingAria", "Toggle floating")}>
                  {t("panel.sidebarStyle.floating", "Floating")}
                </ToggleGroupItem>
              </ToggleGroup>
            </div>

            <div className="space-y-1">
              <Label className="font-medium text-xs">{t("panel.sidebarCollapse", "Sidebar Collapse Mode")}</Label>
              <ToggleGroup
                size="sm"
                spacing={0}
                variant="outline"
                type="single"
                value={collapsible}
                onValueChange={onSidebarCollapseModeChange}
              >
                <ToggleGroupItem value="icon" aria-label={t("panel.sidebarCollapse.iconAria", "Toggle icon")}>
                  {t("panel.sidebarCollapse.icon", "Icon")}
                </ToggleGroupItem>
                <ToggleGroupItem
                  value="offcanvas"
                  aria-label={t("panel.sidebarCollapse.offcanvasAria", "Toggle offcanvas")}
                >
                  {t("panel.sidebarCollapse.offcanvas", "OffCanvas")}
                </ToggleGroupItem>
              </ToggleGroup>
            </div>

            <div className="space-y-1">
              <Label className="font-medium text-xs">{t("panel.navEntries", "导航入口")}</Label>
              <ScrollArea className="h-48 rounded-md border p-2">
                {navGroups.map((group) => (
                  <div key={group.id} className="mb-2 last:mb-0">
                    {group.label && <p className="text-[11px] text-muted-foreground">{group.label}</p>}
                    {group.items.map((item) => (
                      <div key={item.id} className="flex items-center gap-2 py-0.5 text-xs">
                        <Checkbox
                          aria-label={item.title}
                          checked={!hidden.has(item.id)}
                          disabled={deployHidden.includes(item.id)}
                          onCheckedChange={(v) => toggleNavItem(item.id, v === true)}
                        />
                        <span>{item.title}</span>
                      </div>
                    ))}
                  </div>
                ))}
              </ScrollArea>
              <Button
                type="button"
                size="sm"
                variant="outline"
                className="w-full text-xs"
                onClick={() => resetSidebarHidden()}
              >
                {t("panel.showAll", "恢复全部显示")}
              </Button>
            </div>

            <div className="space-y-1">
              <Label className="font-medium text-xs">{t("panel.language", "界面语言")}</Label>
              <ToggleGroup
                size="sm"
                spacing={0}
                variant="outline"
                type="single"
                value={locale}
                onValueChange={(next) => {
                  if (!next) return;
                  setLocale(next as Locale);
                }}
              >
                {LOCALES.map((code) => (
                  <ToggleGroupItem key={code} value={code} aria-label={LOCALE_LABELS[code]}>
                    {LOCALE_LABELS[code]}
                  </ToggleGroupItem>
                ))}
              </ToggleGroup>
            </div>

            <Button
              type="button"
              size="sm"
              variant="outline"
              className="w-full text-xs"
              onClick={() => resetSidebarOrder()}
            >
              <GripVertical />
              {t("panel.resetOrder", "恢复默认排序")}
            </Button>

            <Button type="button" size="sm" variant="outline" className="w-full text-xs" onClick={handleRestore}>
              {t("panel.restoreDefaults", "Restore Defaults")}
            </Button>
          </div>
        </div>
      </PopoverContent>
    </Popover>
  );
}
