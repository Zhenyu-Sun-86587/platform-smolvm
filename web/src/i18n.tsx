import { createContext, useContext, useLayoutEffect, useSyncExternalStore } from "react"
import type { ReactNode } from "react"
import { chinese } from "./zh"

type Language = "en" | "zh"
const storageKey = "sandbox.lang"
const browserLanguage = (): Language => navigator.language.startsWith("zh") ? "zh" : "en"

function readLanguage(): Language {
  try {
    const value = localStorage.getItem(storageKey)
    if (value === "zh" || value === "en") return value
  } catch {}
  return browserLanguage()
}

let current = readLanguage()
const listeners = new Set<() => void>()
const subscribe = (listener: () => void) => {
  listeners.add(listener)
  return () => { listeners.delete(listener) }
}
const getLanguage = () => current
export const locale = () => current === "zh" ? "zh-CN" : "en-US"

export function t(english: string, zh?: string): string {
  return current === "zh" ? zh ?? (Object.hasOwn(chinese, english) ? chinese[english] : english) : english
}

function setLanguage(lang: Language) {
  current = lang
  try { localStorage.setItem(storageKey, lang) } catch {}
  listeners.forEach(listener => listener())
}

const LanguageContext = createContext({ lang: current, setLanguage, t })

export function I18nProvider({ children }: { children: ReactNode }) {
  const lang = useSyncExternalStore(subscribe, getLanguage)
  useLayoutEffect(() => {
    document.documentElement.lang = locale()
    document.title = t("Sandbox Console", "Sandbox 控制台")
  }, [lang])
  return <LanguageContext.Provider value={{ lang, setLanguage, t }}>{children}</LanguageContext.Provider>
}

export const useI18n = () => useContext(LanguageContext)

export function LanguageSwitcher() {
  const { lang, setLanguage } = useI18n()
  const name = lang === "en" ? "切换到中文" : "Switch to English"
  return <button type="button" className="language-switch" aria-label={name} title={name}
    onClick={() => setLanguage(lang === "en" ? "zh" : "en")}>
    <span lang="zh-CN" data-active={lang === "zh"}>中</span><span aria-hidden="true">/</span>
    <span lang="en" data-active={lang === "en"}>EN</span>
  </button>
}
