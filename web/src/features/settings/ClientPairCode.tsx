import { useEffect, useState } from "react"
import { api } from "../../api"
import { Callout, CopyValue, Section } from "../../common"
import { t } from "../../i18n"
import styles from "./settings.module.css"

type PairCode = { pair_code: string; command: string; cert_sha256: string; expires_at: string }

export function ClientPairCode() {
  const [pair, setPair] = useState<PairCode>()
  const [now, setNow] = useState(Date.now)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState<unknown>()
  const [expired, setExpired] = useState(false)
  useEffect(() => {
    if (!pair) return
    const tick = () => {
      const current = Date.now()
      setNow(current)
      if (current >= Date.parse(pair.expires_at)) {
        setPair(undefined)
        setExpired(true)
      }
    }
    tick()
    const timer = window.setInterval(tick, 1000)
    return () => window.clearInterval(timer)
  }, [pair])

  async function generate() {
    setBusy(true)
    setError(undefined)
    try {
      const response = await api.response("auth/client-pair-codes", { method: "POST" })
      setNow(Date.now())
      setExpired(false)
      setPair(await response.json())
    } catch (reason) {
      setError(reason)
    } finally {
      setBusy(false)
    }
  }
  const seconds = pair ? Math.max(0, Math.ceil((Date.parse(pair.expires_at) - now) / 1000)) : 0
  const remaining = Math.floor(seconds / 60) + ":" + String(seconds % 60).padStart(2, "0")
  return <Section title={t("Pair CLI & macOS Menu Bar", "配对本机 CLI 与 macOS 菜单栏")}>
    <p>{t("Use a one-time code to sign in on your device. Anyone with this code can sign in as you.", "使用一次性配对码在你的设备上登录。持有码的人可以用你的身份登录。")}</p>
    {!pair && <button type="button" className="primary" disabled={busy} onClick={generate}>
      {busy ? t("Generating…", "正在生成…") : t("Generate Pair Code", "生成配对码")}
    </button>}
    <Callout error={error} />
    {expired && <p role="status">{t("Pair code expired. Generate a new code to sign in.", "配对码已过期，请生成新码登录。")}</p>}
    {pair && <div className={styles.pairDetails}>
      {[[t("Terminal command", "终端命令"), pair.command], [t("Pair code for the macOS Menu Bar app", "macOS 菜单栏应用配对码"), pair.pair_code]].map(([label, value]) =>
        <div className={styles.pairRow} key={label}>
          <label>{label}<input readOnly spellCheck={false} value={value} onFocus={event => event.target.select()} /></label>
          <CopyValue value={value} caption={t("Copy", "复制")} />
        </div>)}
      <small>{t(`Expires in ${remaining}`, `${remaining} 后过期`)}{pair.cert_sha256 && <> · SHA-256 <code title={pair.cert_sha256}>{pair.cert_sha256.slice(0, 16)}…</code></>}</small>
      <button type="button" className="text-button" onClick={() => setPair(undefined)}>{t("Hide code", "隐藏配对码")}</button>
    </div>}
    <p>{t("With a trusted certificate on your domain, sign in directly with", "为域名配置受信任的证书后，可直接运行")} <code>sandboxctl login https://your-domain.example</code></p>
  </Section>
}
