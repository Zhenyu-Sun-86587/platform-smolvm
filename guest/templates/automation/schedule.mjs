import { CronExpressionParser } from "cron-parser"

const units = new Map([
  ["ms", 1], ["millisecond", 1], ["milliseconds", 1],
  ["s", 1000], ["sec", 1000], ["second", 1000], ["seconds", 1000],
  ["m", 60000], ["min", 60000], ["minute", 60000], ["minutes", 60000],
  ["h", 3600000], ["hr", 3600000], ["hour", 3600000], ["hours", 3600000],
  ["d", 86400000], ["day", 86400000], ["days", 86400000],
  ["w", 604800000], ["week", 604800000], ["weeks", 604800000],
])
const aliases = new Set(["hourly", "daily", "weekly", "monthly", "yearly"])

export function parseSchedule(value) {
  if (typeof value !== "string" || !value.trim() || value.length > 160) throw new TypeError("An interval or UTC cron expression is required")
  let spec = value.trim()
  const duration = /^(\d+(?:\.\d+)?|\.\d+)\s*([a-z]+)$/i.exec(spec)
  if (duration) {
    const milliseconds = Number(duration[1]) * units.get(duration[2].toLowerCase())
    if (!Number.isFinite(milliseconds) || milliseconds < 1 || milliseconds > 3153600000000) {
      throw new RangeError("The interval must be between 1 millisecond and 100 years")
    }
    return { spec, after: now => now + Math.ceil(milliseconds) }
  }
  if (aliases.has(spec)) spec = "@" + spec
  if (!aliases.has(spec.slice(1)) && ![5, 6].includes(spec.split(/\s+/).length)) {
    throw new TypeError("Expected an interval or a five- or six-field UTC cron expression")
  }
  const after = now => CronExpressionParser.parse(spec, { tz: "UTC", currentDate: new Date(now) }).next().getTime()
  after(Date.now())
  return { spec, after }
}
