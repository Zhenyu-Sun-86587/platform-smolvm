import { t } from "../../i18n"
import { useEffect, useState } from "react"
import { PlatformError } from "../../../../sdk/typescript/src/index"
import { SnapshotVersionsResource } from "../../../../sdk/typescript/src/snapshot-versions"
import type { SnapshotTransfer } from "../../../../sdk/typescript/src/snapshot-versions"
import { api } from "../../api"
import { label } from "../../common"
import { operationHref } from "../operations/OperationResults"

const versions = new SnapshotVersionsResource(api)

export function SnapshotTransferStatus({ operation, revision = 0, link = true }: { operation: string; revision?: number; link?: boolean }) {
  const [current, setCurrent] = useState<{ id: string; attempt?: SnapshotTransfer; unavailable?: boolean }>()
  useEffect(() => {
    const controller = new AbortController()
    let retry: number | undefined
    let inFlight = false
    let terminal = false
    let seq = 0
    const schedule = (ms: number) => {
      window.clearTimeout(retry)
      if (controller.signal.aborted || terminal || document.visibilityState !== "visible") return
      retry = window.setTimeout(() => { void read() }, ms)
    }
    const read = async () => {
      if (controller.signal.aborted || terminal || inFlight || document.visibilityState !== "visible") return
      window.clearTimeout(retry)
      inFlight = true
      const reqSeq = ++seq
      try {
        const transfer = await versions.transfer(operation, controller.signal)
        if (controller.signal.aborted || reqSeq !== seq || terminal) return
        setCurrent({ id: operation, attempt: transfer })
        if (["succeeded", "failed", "cancelled"].includes(transfer.state)) {
          terminal = true
        } else {
          schedule(1000)
        }
      } catch (error) {
        if (controller.signal.aborted || reqSeq !== seq || terminal) return
        setCurrent(previous => ({ id: operation, attempt: previous?.id === operation ? previous.attempt : undefined, unavailable: true }))
        if (!(error instanceof PlatformError) || error.status >= 500 || error.status === 408) {
          schedule(2500)
        }
      } finally {
        inFlight = false
      }
    }
    const onVisible = () => {
      if (document.visibilityState === "visible") {
        void read()
      } else {
        window.clearTimeout(retry)
      }
    }
    document.addEventListener("visibilitychange", onVisible)
    void read()
    return () => {
      controller.abort()
      window.clearTimeout(retry)
      document.removeEventListener("visibilitychange", onVisible)
    }
  }, [operation, revision])
  const attempt = current?.id === operation ? current.attempt : undefined
  const unavailable = current?.id === operation && current.unavailable
  return <p className="subtle" role="status">
    {link ? <a href={operationHref(operation)}>{t("View transfer operation")}</a> : t("Snapshot transfer")}
    {unavailable ? t(" · Transfer status unknown") : attempt ? <> · {label(attempt.direction)} · {label(attempt.state)}</> : t(" · Loading transfer status")}
    {attempt && <> · {attempt.bytes_transferred.toLocaleString()} {t("bytes")}{attempt.error_code && " · " + attempt.error_code}</>}
  </p>
}
