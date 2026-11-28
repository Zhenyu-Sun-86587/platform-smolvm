import { useEffect, useState } from "react"
import { SnapshotVersionsResource } from "../../../../sdk/typescript/src/snapshot-versions"
import type { SnapshotTransfer } from "../../../../sdk/typescript/src/snapshot-versions"
import { api } from "../../api"
import { label } from "../../common"

const versions = new SnapshotVersionsResource(api)

export function SnapshotTransferStatus({ operation }: { operation: string }) {
  const [attempt, setAttempt] = useState<SnapshotTransfer>()
  useEffect(() => {
    const controller = new AbortController()
    let retry: number | undefined
    const read = async () => {
      try {
        const transfer = await versions.transfer(operation, controller.signal)
        if (controller.signal.aborted) return
        setAttempt(transfer)
        if (!["succeeded", "failed", "cancelled"].includes(transfer.state)) {
          retry = window.setTimeout(read, 1000)
        }
      } catch {
        if (!controller.signal.aborted) retry = window.setTimeout(read, 2500)
      }
    }
    void read()
    return () => {
      controller.abort()
      window.clearTimeout(retry)
    }
  }, [operation])
  if (attempt?.transfer_attempt_id !== operation) return null
  return <p className="subtle" role="status">
    {label(attempt.direction)} · {label(attempt.state)} · {attempt.bytes_transferred.toLocaleString()} bytes
    {attempt.error_code && ` · ${label(attempt.error_code)}`}
  </p>
}
