import { t } from "../../i18n"
import { useEffect, useState } from "react"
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
    const read = async () => {
      try {
        const transfer = await versions.transfer(operation, controller.signal)
        if (controller.signal.aborted) return
        setCurrent({ id: operation, attempt: transfer })
        if (!["succeeded", "failed", "cancelled"].includes(transfer.state)) {
          retry = window.setTimeout(read, 1000)
        }
      } catch {
        if (controller.signal.aborted) return
        setCurrent(previous => ({ id: operation, attempt: previous?.id === operation ? previous.attempt : undefined, unavailable: true }))
        retry = window.setTimeout(read, 2500)
      }
    }
    void read()
    return () => {
      controller.abort()
      window.clearTimeout(retry)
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
