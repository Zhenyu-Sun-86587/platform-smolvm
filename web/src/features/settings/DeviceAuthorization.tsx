import { t } from "../../i18n"
import { useEffect, useState } from "react"
import { api } from "../../api"
import { Callout } from "../../common"
import { Brand } from "../../layout"

type State = "pending" | "approved" | "denied" | "cancelled" | "consumed" | "expired"
type Request = {
  label: string
  platform: string
  client_version: string
  state: State
  expires_at: string
}

const descriptions: Record<Exclude<State, "pending">, string> = {
  approved: "Device approved. Return to the client to finish signing in.",
  denied: "Device authorization denied.",
  cancelled: "The client cancelled this request.",
  consumed: "This device already signed in.",
  expired: "This request expired. Start a new sign-in from the client.",
}

export function DeviceAuthorization({ id, code }: { id: string; code: string }) {
  const [request, setRequest] = useState<Request>()
  const [error, setError] = useState<unknown>()
  const [busy, setBusy] = useState(false)
  const path = "auth/device-authorizations/" + encodeURIComponent(id)

  useEffect(() => {
    const abort = new AbortController()
    api.response(path + "/review", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ user_code: code }),
      signal: abort.signal,
    }).then(response => response.json()).then(setRequest).catch(error => {
      if (!abort.signal.aborted) setError(error)
    })
    return () => abort.abort()
  }, [code, path])

  const decide = async (decision: "approved" | "denied") => {
    setBusy(true)
    setError(undefined)
    try {
      setRequest(await api.mutate<Request>(path + "/decision", { user_code: code, decision }))
    } catch (error) {
      setError(error)
    } finally {
      setBusy(false)
    }
  }

  return <main className="login"><section>
    <Brand />
    <h1>{t("Authorize device")}</h1>
    <Callout error={error} />
    {!request && !error && <p role="status">{t("Loading device request…")}</p>}
    {request?.state === "pending" && <>
      <p>{t("Approve only if the client you just used shows the same code. This device will have full owner API access.")}</p>
      <dl>
        <dt>{t("Device")}</dt><dd>{request.label}</dd>
        <dt>{t("Client")}</dt><dd>{request.platform} · {request.client_version}</dd>
        <dt>{t("Platform URL")}</dt><dd>{location.origin}</dd>
        <dt>{t("Confirmation code")}</dt><dd><strong>{code}</strong></dd>
      </dl>
      <div className="toolbar">
        <button type="button" disabled={busy} onClick={() => void decide("denied")}>{t("Deny")}</button>
        <button type="button" className="primary" disabled={busy} onClick={() => void decide("approved")}>{t("Approve device")}</button>
      </div>
    </>}
    {request && request.state !== "pending" && <p role="status">{t(descriptions[request.state])}</p>}
    <a href="#/dashboard">{t("Return to console")}</a>
  </section></main>
}
