import { t } from "./i18n"
import type { LifecyclePolicy, LifecyclePolicyPatch } from "../../sdk/typescript/src/index"
import type { Field } from "./common"
import { num, str } from "./common"

export function policyFields(p: LifecyclePolicy, advanced = true): Field[] {
  const sleep: Field[] = [
    { name: "auto_standby", label: t("Enable automatic standby", "启用自动待机"), type: "checkbox", value: p.auto_standby },
    { name: "standby_after_seconds", label: t("Standby after idle seconds", "进入待机前的空闲时间（秒）"), type: "number", min: 0, required: true, value: p.standby_after_seconds },
    { name: "auto_hibernate", label: t("Enable automatic hibernation", "启用自动休眠"), type: "checkbox", value: p.auto_hibernate },
    { name: "hibernate_after_seconds", label: t("Hibernate after idle seconds", "进入休眠前的空闲时间（秒）"), type: "number", min: 0, required: true, value: p.hibernate_after_seconds },
  ]
  if (!advanced) return sleep
  return [...sleep,
    { name: "keep_running", label: t("Keep running", "保持运行"), type: "checkbox", value: p.keep_running },
    { name: "reclaim_priority", label: t("Reclaim priority (0 is reclaimed first, 100 last)", "回收优先级（0 最先，100 最后）"), type: "number", min: 0, max: 100, required: true, value: p.reclaim_priority },
    { name: "pressure_reclaim", label: t("Memory pressure", "内存压力"), value: p.pressure_reclaim,
      options: [{ value: "idle_only", label: t("Reclaim idle instances", "回收空闲实例") }, { value: "disabled", label: t("Exclude from pressure reclaim", "不参与压力回收") }] },
    { name: "min_running_after_wake_seconds", label: t("Minimum running seconds after wake", "唤醒后最短运行时间（秒）"), type: "number", min: 0, value: p.min_running_after_wake_seconds, required: true },
    { name: "retry_backoff_seconds", label: t("Retry interval (seconds)", "重试间隔（秒）"), type: "number", min: 1, value: p.retry_backoff_seconds, required: true },
    { name: "api_access", label: t("Wake on authorized API access", "已授权的 API 访问可唤醒"), type: "checkbox", value: p.wake_conditions.api_access },
    { name: "service_access", label: t("Wake on authorized service access", "已授权的服务访问可唤醒"), type: "checkbox", value: p.wake_conditions.service_access },
    { name: "private_network_packet", label: t("Wake on an authorized private packet", "已授权的私有网络数据包可唤醒"), type: "checkbox", value: p.wake_conditions.private_network_packet },
    { name: "allow_cold_start", label: t("Allow access to start a stopped instance", "允许访问请求启动已停止的实例"), type: "checkbox", value: p.wake_conditions.allow_cold_start },
  ]
}

export function policyInput(form: FormData, advanced = true): LifecyclePolicyPatch {
  const sleep = {
    auto_standby: form.has("auto_standby"), standby_after_seconds: num(form, "standby_after_seconds"),
    auto_hibernate: form.has("auto_hibernate"), hibernate_after_seconds: num(form, "hibernate_after_seconds"),
  }
  if (!advanced) return sleep
  return { ...sleep,
    keep_running: form.has("keep_running"), reclaim_priority: num(form, "reclaim_priority"),
    pressure_reclaim: str(form, "pressure_reclaim") === "idle_only" ? "idle_only" : "disabled",
    min_running_after_wake_seconds: num(form, "min_running_after_wake_seconds"), retry_backoff_seconds: num(form, "retry_backoff_seconds"),
    wake_conditions: { api_access: form.has("api_access"), service_access: form.has("service_access"),
      private_network_packet: form.has("private_network_packet"), allow_cold_start: form.has("allow_cold_start") },
  }
}

export function policyOverrides(form: FormData, current: LifecyclePolicy): LifecyclePolicyPatch {
  const { wake_conditions, ...settings } = policyInput(form)
  const overrides = Object.fromEntries(Object.entries(settings).filter(([key, value]) =>
    value !== current[key as keyof LifecyclePolicy]))
  const wake = Object.fromEntries(Object.entries(wake_conditions ?? {}).filter(([key, value]) =>
    value !== current.wake_conditions[key as keyof LifecyclePolicy["wake_conditions"]]))
  return Object.keys(wake).length ? { ...overrides, wake_conditions: wake } : overrides
}
