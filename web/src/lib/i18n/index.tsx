"use client";

import * as React from "react";

import { LOCALES, type Locale, translate } from "./dictionaries";

export { LOCALE_LABELS, LOCALES, type Locale } from "./dictionaries";

// 零依赖 i18n 运行时。
//
// 为什么自建：本仓前端无任何 i18n 依赖，且 CI 走静态导出（output: "export"），
// 服务端中间件/请求级 locale 那套方案不可用；纯客户端 provider + 字典是唯一
// 与现有构建口径兼容的形态。
//
// 默认语言 zh（= 改造前逐字文案），locale 存 localStorage（与侧边栏排序/可见性
// 同款先例：纯前端偏好）。首帧恒为默认语言、挂载后读存储——静态导出预渲染的是
// 默认语言，水合后切换，不制造水合不匹配。

export const LOCALE_STORAGE_KEY = "artex_locale";
export const DEFAULT_LOCALE: Locale = "zh";

export function loadLocale(): Locale {
  if (typeof window === "undefined") return DEFAULT_LOCALE;
  try {
    const raw = window.localStorage.getItem(LOCALE_STORAGE_KEY);
    if (raw && (LOCALES as readonly string[]).includes(raw)) return raw as Locale;
  } catch {
    /* 读不到按默认语言 */
  }
  return DEFAULT_LOCALE;
}

export function saveLocale(locale: Locale): void {
  if (typeof window === "undefined") return;
  try {
    window.localStorage.setItem(LOCALE_STORAGE_KEY, locale);
  } catch {
    /* 存不下不阻断渲染 */
  }
}

export interface I18nContextValue {
  readonly locale: Locale;
  readonly setLocale: (locale: Locale) => void;
  /** t(key, fallback)：字典缺键时回落到 fallback（缺省=键名），未抽取文案保持原样。 */
  readonly t: (key: string, fallback?: string) => string;
}

const I18nContext = React.createContext<I18nContextValue | null>(null);

export function I18nProvider({ children }: { readonly children: React.ReactNode }) {
  const [locale, setLocaleState] = React.useState<Locale>(DEFAULT_LOCALE);

  React.useEffect(() => {
    setLocaleState(loadLocale());
  }, []);

  // <html lang> 跟着走：静态导出只能预渲染默认语言，客户端切换后同步属性，
  // 读屏器与字体回退才拿到正确语言。
  React.useEffect(() => {
    document.documentElement.lang = locale === "zh" ? "zh-CN" : "en";
  }, [locale]);

  const setLocale = React.useCallback((next: Locale) => {
    saveLocale(next);
    setLocaleState(next);
  }, []);

  const t = React.useCallback((key: string, fallback?: string) => translate(locale, key, fallback), [locale]);

  const value = React.useMemo<I18nContextValue>(() => ({ locale, setLocale, t }), [locale, setLocale, t]);

  return <I18nContext.Provider value={value}>{children}</I18nContext.Provider>;
}

const fallbackValue: I18nContextValue = {
  locale: DEFAULT_LOCALE,
  setLocale: () => undefined,
  t: (key, fallback) => translate(DEFAULT_LOCALE, key, fallback),
};

/** useI18n 取当前语言与 t；未包 Provider（独立渲染/单测）时按默认语言直读字典，不抛错。 */
export function useI18n(): I18nContextValue {
  return React.useContext(I18nContext) ?? fallbackValue;
}
