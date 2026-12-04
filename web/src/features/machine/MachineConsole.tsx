import { useEffect, useState } from "react"
import { api, Callout } from "../../common"
import { t } from "../../i18n"

export function MachineConsole({ machine }: { machine: string }) {
  const [text, setText] = useState("")
  const [error, setError] = useState<unknown>()
  const [follow, setFollow] = useState(true)

  useEffect(() => {
    const controller = new AbortController()
    const decoder = new TextDecoder()
    setText("")
    setError(undefined)
    async function read() {
      try {
        for await (const chunk of api.machines.logs(machine, { follow, signal: controller.signal })) {
          const value = decoder.decode(chunk, { stream: true })
          if (!controller.signal.aborted) setText(previous => (previous + value).slice(-262144))
        }
        if (!controller.signal.aborted) {
          const rest = decoder.decode()
          if (rest) setText(previous => (previous + rest).slice(-262144))
        }
      } catch (error) {
        if (!controller.signal.aborted) setError(error)
      }
    }
    void read()
    return () => controller.abort()
  }, [follow, machine])

  return <section aria-label={t("Machine console log", "机器控制台日志")}>
    <label><input type="checkbox" checked={follow} onChange={event => setFollow(event.target.checked)} />{" "}
      {t("Follow new output", "跟读新输出")}</label>
    <Callout error={error} />
    <pre tabIndex={0} aria-label={t("Console output", "控制台输出")} style={{ overflow: "auto", maxHeight: "65vh" }}>
      {text || (!error ? t("No console output yet.", "暂无控制台输出。") : "")}
    </pre>
  </section>
}
