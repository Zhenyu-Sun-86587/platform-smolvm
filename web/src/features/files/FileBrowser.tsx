import { t } from "../../i18n"
import { useEffect, useRef, useState } from "react"
import { ArrowUp, Clipboard, Download, FileText, FolderClosed, FolderPlus, Pencil, RefreshCw, Upload } from "lucide-react"
import type { GuestFileCapability, GuestFileEntry, Machine, Page } from "../../../../sdk/typescript/src/index"
import { machine as machinePath, PlatformError } from "../../../../sdk/typescript/src/index"
import { api, fixtureScene } from "../../api"
import { Callout, download, label, machinePowerState, str } from "../../common"
import { friendlyText, machineCLIArg } from "../../display"
import { guestWorkspace, listGuestWorkspace } from "../../guest-workspace"
import type { Actions } from "../../main"
import { Button, Modal } from "../../ui"
import { CommandPanel } from "../machine/WorkspaceGuide"
import { fileDigest } from "./digest"
import type { FileCapabilities } from "../../../../sdk/typescript/src/files"
import { FileBrowserV2, fileSystem } from "./FileBrowserV2"
import styles from "./files.module.css"

type Transfer = { mode: "upload"; picked?: File } | { mode: "preview"; path: string; contents: string; editable: boolean }
type Verification = { path: string; sha256: string }
const sizeFormat = new Intl.NumberFormat(undefined, { maximumFractionDigits: 1 })

function bytes(value: number) {
  if (value < 1024) return sizeFormat.format(value) + " B"
  if (value < 1048576) return sizeFormat.format(value / 1024) + " KiB"
  return sizeFormat.format(value / 1048576) + " MiB"
}

function fileSupport(machine: Machine, key: GuestFileCapability) {
  return machine.capabilities?.[key]
}
function fileLimit(machine: Machine, key: GuestFileCapability) {
  const cap = fileSupport(machine, key)
  const max = cap?.constraints?.max_bytes
  return cap?.supported && typeof max === "number" && Number.isSafeInteger(max) && max > 0 ? max : undefined
}
function execution(machine: Machine) {
  return JSON.stringify([machine.machine_id, machine.binding_generation, machine.binding?.binding_id,
    machine.binding?.incarnation_id, machine.binding?.execution_epoch])
}
function directory(entry: GuestFileEntry) {
  return entry.type === "directory" || entry.type === "dir"
}
function file(entry: GuestFileEntry) {
  return entry.type === "file" || entry.type === "regular"
}
const safePath = (path: string) => path.startsWith("/") && !path.includes("\0") &&
  (path === "/" || !path.slice(1).split("/").some(part => !part || part === "." || part === "..")) &&
  new TextEncoder().encode(path).length <= 4096
const child = (path: string, name: string) => path.replace(/\/$/, "") + "/" + name
const parent = (path: string) => path.slice(0, path.lastIndexOf("/")) || "/"

function shellPath(path: string) {
  return /^[a-zA-Z0-9_./-]+$/.test(path) ? path : "'" + path.replaceAll("'", "'\\''") + "'"
}

function changedExecution() {
  return new PlatformError(409, {
    code: "GENERATION_CONFLICT", message: t("The machine execution has changed. Reopen the directory before using files."),
  })
}

async function readText(response: Response, max: number) {
  if (!response.body) return ""
  const reader = response.body.getReader()
  const decoder = new TextDecoder("utf-8", { fatal: true })
  let total = 0
  let content = ""
  try {
    for (;;) {
      const chunk = await reader.read()
      if (chunk.done) break
      total += chunk.value.byteLength
      if (total > max) throw new Error(t("This file exceeds the ") + bytes(max) + t(" text preview limit."))
      content += decoder.decode(chunk.value, { stream: true })
    }
    content += decoder.decode()
    if (Array.from(content).some(char => char.charCodeAt(0) < 32 && !"\t\r\n".includes(char))) {
      throw new Error(t("This file contains binary data. Download it to inspect its contents."))
    }
    return content
  } finally {
    await reader.cancel().catch(() => {})
    reader.releaseLock()
  }
}

export function Files(props: { machine: Machine; actions: Actions; initialSaved?: boolean }) {
  return <FileViews key={props.machine.machine_id} {...props} />
}

function FileViews({ machine, actions, initialSaved = false }: { machine: Machine; actions: Actions; initialSaved?: boolean }) {
  const current = execution(machine)
  const power = machinePowerState(machine)
  const [saved, setSaved] = useState(initialSaved)
  const [probe, setProbe] = useState<{ current: string; capability?: FileCapabilities; error?: unknown }>()
  const [attempt, retry] = useState(0)

  useEffect(() => {
    if (fixtureScene || saved || power !== "running") return
    const request = new AbortController()
    void fileSystem.capabilities(machine.machine_id, request.signal)
      .then(capability => { if (!request.signal.aborted) setProbe({ current, capability }) })
      .catch(error => {
        if (request.signal.aborted) return
        const legacy = error instanceof PlatformError && (error.status === 404 || error.status === 405 ||
          error.code === "CAPABILITY_UNSUPPORTED")
        setProbe(legacy ? { current } : { current, error })
      })
    return () => request.abort()
  }, [current, power, saved, attempt])

  if (fixtureScene) return <LegacyFiles machine={machine} actions={actions} />
  const detected = probe?.current === current ? probe : undefined
  return <div className={styles.files}>
    <div className={styles.actions} aria-label={t("File source")}>
      <Button size="sm" aria-pressed={!saved} onClick={() => setSaved(false)}>{t("Live Guest")}</Button>
      <Button size="sm" aria-pressed={saved} onClick={() => setSaved(true)}>{t("Saved capture")}</Button>
    </div>
    {saved ? <FileBrowserV2 key="saved" machine={machine} saved />
      : power === "running" && !detected ? <p role="status">{t("Checking Guest file capabilities…")}</p>
      : detected?.error ? <>
        <Callout error={detected.error} />
        <Button size="sm" onClick={() => { setProbe(undefined); retry(previous => previous + 1) }}>{t("Retry file capabilities")}</Button>
      </>
      : power === "running" && detected?.capability?.version === 2
        ? <FileBrowserV2 key={current} machine={machine} capability={detected.capability} saved={false} />
        : <LegacyFiles machine={machine} actions={actions} />}
  </div>
}

function LegacyFiles({ machine, actions }: { machine: Machine; actions: Actions }) {
  const current = execution(machine)
  const initial = useRef(current)
  return <Browser key={current} machine={machine} actions={actions} current={current} autoload={initial.current === current} />
}

function Browser({ machine, actions, current, autoload }: {
  machine: Machine; actions: Actions; current: string; autoload: boolean
}) {
  const capability = fileSupport(machine, "files.list")
  const canList = capability?.supported === true
  const canDownload = fileSupport(machine, "files.read")?.supported === true
  const downloadLimit = fileLimit(machine, "files.read")
  const uploadLimit = fileLimit(machine, "files.write")
  const previewLimit = fileLimit(machine, "files.preview")
  const editLimit = fileLimit(machine, "files.edit")
  const base = machinePath(machine.machine_id) + "/files"
  const power = machinePowerState(machine)
  const needsStart = power === "stopped" && machine.lifecycle_policy?.applied?.wake_conditions.allow_cold_start !== true
  const canAutoload = useRef(autoload && canList && power === "running")
  const [path, setPath] = useState(guestWorkspace)
  const [input, setInput] = useState(guestWorkspace)
  const [result, setResult] = useState<Page<GuestFileEntry>>()
  const [selected, setSelected] = useState<string>()
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState<unknown>()
  const [transfer, setTransfer] = useState<Transfer>()
  const [transferError, setTransferError] = useState<unknown>()
  const [notice, setNotice] = useState("")
  const [dragging, setDragging] = useState(false)
  const [uncertain, setUncertain] = useState<Verification>()
  const active = useRef<AbortController | undefined>(undefined)
  const entry = result?.items.find(item => item.name === selected)

  async function request(source: string, signal: AbortSignal) {
    const latest = await api.getMachine(source, signal)
    if (execution(latest) !== current) throw changedExecution()
    return latest
  }

  async function useFile(action: (signal: AbortSignal) => Promise<void>) {
    if (active.current) return
    const controller = new AbortController()
    active.current = controller
    setBusy(true)
    setError(undefined)
    try {
      await action(controller.signal)
    } catch (error) {
      if (!controller.signal.aborted) setError(error)
    } finally {
      if (active.current === controller) {
        active.current = undefined
        if (!controller.signal.aborted) setBusy(false)
      }
    }
  }

  function browse(target?: string, cursor?: string, initial = false) {
    if (!canList || needsStart) return
    void useFile(async signal => {
      if (target !== undefined && !safePath(target)) throw new Error(t("Enter an absolute Guest path without empty or relative segments."))
      if (!initial) await request(machine.machine_id, signal)
      if (!cursor) {
        setResult(undefined)
        setSelected(undefined)
      }
      const list = (path: string) => {
        const search = new URLSearchParams({ path, limit: "100" })
        if (cursor) search.set("cursor", cursor)
        return api.get<Page<GuestFileEntry>>(base + "/list?" + search, signal)
      }
      const { path, page } = target === undefined ? await listGuestWorkspace(list) : { path: target, page: await list(target) }
      if (signal.aborted) return
      if (page.next_cursor && page.next_cursor === cursor) throw new Error(t("The server did not advance the file cursor."))
      setPath(path)
      setInput(path)
      setResult(before => ({ ...page, items: cursor ? [...before?.items ?? [], ...page.items] : page.items }))
    })
  }

  useEffect(() => {
    if (canAutoload.current) browse(undefined, undefined, true)
    return () => {
      active.current?.abort()
      active.current = undefined
    }
  }, [])

  function open(item: GuestFileEntry) {
    if (!file(item) || previewLimit === undefined || item.size > previewLimit) return
    const target = child(path, item.name)
    void useFile(async signal => {
      await request(machine.machine_id, signal)
      const response = await api.downloadFile(machine.machine_id, target, signal)
      const contents = await readText(response, previewLimit)
      if (signal.aborted) return
      setTransferError(undefined)
      setTransfer({ mode: "preview", path: target, contents, editable: editLimit !== undefined && item.size <= editLimit })
    })
  }

  function getDownload(item: GuestFileEntry) {
    if (!file(item) || !canDownload || downloadLimit !== undefined && item.size > downloadLimit) return
    const target = child(path, item.name)
    void useFile(async signal => {
      await request(machine.machine_id, signal)
      const response = await api.downloadFile(machine.machine_id, target, signal)
      await download(response, item.name)
    })
  }

  function verify() {
    if (!uncertain || !canDownload) return
    void useFile(async signal => {
      await request(machine.machine_id, signal)
      const response = await api.downloadFile(machine.machine_id, uncertain.path, signal)
      const sha256 = await fileDigest(response.body ?? new Blob())
      if (signal.aborted) return
      setNotice(sha256 === uncertain.sha256
        ? t("The Guest has the submitted bytes at ") + uncertain.path + "."
        : t("The current bytes differ from the submitted bytes at ") + uncertain.path + ".")
      setUncertain(undefined)
    })
  }

  function submit(form: FormData) {
    if (!transfer || uncertain || active.current) return
    setTransferError(undefined)
    const preview = transfer.mode === "preview"
    const local = preview ? undefined : transfer.picked ?? form.get("file")
    const payload = preview ? new Blob([str(form, "contents")]) : local instanceof File && local.name ? local : undefined
    const target = preview ? transfer.path : child(path, str(form, "name") || (local instanceof File ? local.name : ""))
    const limit = preview ? editLimit : uploadLimit
    void useFile(async signal => {
      if (!payload || limit === undefined || !safePath(target) || target === "/" ||
          !preview && parent(target) !== path) {
        setTransferError(new Error(t("Choose a file and a name in the current Guest directory.")))
        return
      }
      if (payload.size > limit) {
        setTransferError(new Error(t("The maximum size is ") + bytes(limit) + "."))
        return
      }
      let digest: string | undefined
      let dispatched = false
      try {
        digest = await fileDigest(payload)
        const latest = await request(machine.machine_id, signal)
        const intent = await api.intent(signal)
        dispatched = true
        const receipt = await actions.tracked(intent => api.uploadFile(machine.machine_id, target, payload, {
          revision: latest.revision, intent, signal,
        }), { intent })
        if (receipt.state !== "uploaded" || receipt.sha256 !== digest || receipt.path !== target || receipt.size !== payload.size) {
          throw new Error(t("The upload receipt did not match the submitted file."))
        }
        if (signal.aborted) return
        setTransfer(undefined)
        setNotice(t("Saved ") + target)
        active.current = undefined
        browse(path)
      } catch (error) {
        if (signal.aborted) return
        const unknown = dispatched && (!(error instanceof PlatformError) ||
          error.detail.code === "OUTCOME_UNKNOWN" || error.detail.effect === "unknown")
        if (unknown && digest) {
          setUncertain({ path: target, sha256: digest })
          setTransfer(undefined)
          setNotice("The upload outcome is unknown. Verify the destination before writing again.")
          setError(error)
        } else {
          setTransferError(error)
        }
      }
    })
  }

  const selectedFile = entry && file(entry) ? entry : undefined
  const mayPreview = selectedFile && previewLimit !== undefined && selectedFile.size <= previewLimit
  const mayDownload = selectedFile && canDownload && (downloadLimit === undefined || selectedFile.size <= downloadLimit)
  const transferTitle = transfer?.mode === "preview" ? transfer.editable ? t("Edit text file") : t("Preview text file") : t("Upload file")

  const fileReference = fixtureScene === "27" || fixtureScene === "38"
  const canUpload = Boolean(result && uploadLimit !== undefined && !busy && !uncertain)
  function prepareUpload(picked?: File) {
    setTransferError(undefined)
    setTransfer({ mode: "upload", picked })
  }

  return <section className={styles.files} aria-labelledby="guest-files-title">
    <header className={styles.header}>
      <div><h2 id="guest-files-title" aria-label={t("Guest files")}>{t("Browse files")}</h2><p>{canUpload ? t("Drag a file here to upload") : capability?.constraints?.transport ? label(String(capability.constraints.transport)) : ""}</p></div>
      <div className={styles.actions}>
        {selectedFile && <Button size="sm" disabled={!result || busy || !mayPreview}
          title={previewLimit ? t("Text preview limit: ") + bytes(previewLimit) : undefined}
          onClick={() => open(selectedFile)}><Pencil size={15}/> {t("Text")}</Button>}
        {selectedFile && <Button size="sm" disabled={!result || busy || !mayDownload}
          title={downloadLimit ? t("Download limit: ") + bytes(downloadLimit) : undefined}
          onClick={() => getDownload(selectedFile)}><Download size={15}/> {t("Download")}</Button>}
        {fileReference && <Button size="sm" disabled title={t("Folder creation is unavailable")}><FolderPlus size={15} /> {t("New folder")}</Button>}
        <Button size="sm" disabled={!canUpload} onClick={() => prepareUpload()}><Upload size={15}/> {t("Upload")}</Button>
        {fileReference && <Button size="sm" disabled title={t("Pasting files is unavailable")}><Clipboard size={15} /> {t("Paste")}</Button>}
      </div>
    </header>
    <Callout error={error} />
    {notice && <div className={styles.notice} role="status">{notice} {uncertain && canDownload &&
      <Button size="sm" disabled={busy} onClick={verify}>{t("Verify saved bytes")}</Button>}</div>}
    <div className={styles.browser} data-dragging={dragging} onDragOver={event => {
      if (!event.dataTransfer.types.includes("Files")) return
      event.preventDefault()
      event.dataTransfer.dropEffect = canUpload ? "copy" : "none"
      if (canUpload) setDragging(true)
    }} onDragLeave={event => {
      if (!(event.relatedTarget instanceof Node) || !event.currentTarget.contains(event.relatedTarget)) setDragging(false)
    }} onDrop={event => {
      if (!event.dataTransfer.types.includes("Files")) return
      event.preventDefault()
      setDragging(false)
      if (!canUpload) return
      if (event.dataTransfer.files.length !== 1) { setError(new Error(t("Drop one file at a time."))); return }
      prepareUpload(event.dataTransfer.files[0])
    }}>
      <div className={styles.tableScroll} data-loaded={Boolean(result)}>
        <table className={styles.table}>
          <thead><tr><th scope="col">{t("Name")}</th><th scope="col">{t("Size")}</th><th scope="col">{t("Permissions")}</th><th scope="col">{t("Modified")}</th><th scope="col">{t("Added")}</th></tr></thead>
          <tbody><tr><td colSpan={5}><button type="button" className={styles.entry}
            aria-label={t("Parent directory")} disabled={!canList || busy || path === "/" || needsStart}
            onClick={() => browse(parent(path))}><ArrowUp size={15}/> <span>..</span></button></td></tr>
          {result?.items.map(item => {
            const Icon = directory(item) ? FolderClosed : FileText
            return <tr key={item.name} data-selected={selected === item.name} onDoubleClick={() => {
              if (directory(item)) browse(child(path, item.name))
              else open(item)
            }}>
              <td><button type="button" className={styles.entry} title={item.name} aria-pressed={selected === item.name}
                onClick={() => setSelected(item.name)} onKeyDown={event => {
                  if (event.key !== "Enter") return
                  event.preventDefault()
                  if (directory(item)) browse(child(path, item.name))
                  else { setSelected(item.name); open(item) }
                }}><Icon size={16}/><span>{item.name}</span></button></td>
              <td>{directory(item) ? "" : bytes(item.size)}</td><td>—</td><td>—</td><td>—</td>
            </tr>
          })}</tbody>
        </table>
        {busy && !result && <p className={styles.empty} role="status">{t("Reading Guest directory…")}</p>}
        {!busy && !result && !error && <div className={styles.empty}>
          <p>{needsStart ? t(`Machine ${machine.name} is stopped. Start it before browsing Guest files.`, `机器 ${machine.name} 已停止。请先启动机器，再浏览文件。`) :
            canList ? autoload ? t("Browse the Guest to open a directory.") : t("The execution changed. Reopen the directory to continue.")
            : capability?.message ? friendlyText(capability.message) : capability?.status === "unsupported" ? t("File access is unsupported for this machine.") : t("File access has not been verified for this machine.")}</p>
          {canList && !needsStart && <Button size="sm" onClick={() => browse()}>{t("Browse directory")}</Button>}
        </div>}
        {result?.items.length === 0 && <p className={styles.empty}>{t("This directory is empty.")}</p>}
      </div>
      <footer className={styles.footer}>
        <code>{path}</code>
        <form className={styles.pathBar} onSubmit={event => { event.preventDefault(); browse(input.trim()) }}>
          <input aria-label={t("Guest directory")} value={input} onChange={event => setInput(event.target.value)} disabled={!canList || needsStart} required />
          <Button type="submit" size="sm" disabled={!canList || busy || needsStart}>{t("Go")}</Button>
          <Button size="icon" aria-label={t("Reload directory")} disabled={!canList || busy || needsStart} onClick={() => browse(path)}><RefreshCw size={13}/></Button>
        </form>
        <div className={styles.actions}>
          {entry && directory(entry) && <Button size="sm" disabled={busy} onClick={() => browse(child(path, entry.name))}>{t("Open directory")}</Button>}
          {result?.next_cursor && <Button size="sm" disabled={busy} onClick={() => browse(path, result.next_cursor)}>{t("Load more")}</Button>}
        </div>
      </footer>
    </div>
    <CommandPanel commands={[
      "sandboxctl files put " + machineCLIArg(machine.name) + " ./local-file.txt " + shellPath(child(path, "local-file.txt")),
      "sandboxctl files get " + machineCLIArg(machine.name) + " " + shellPath(child(path, "guest-file.txt")) + " ./guest-file.txt",
    ]} />
    <Modal open={Boolean(transfer)} onOpenChange={open => { if (!open) setTransfer(undefined) }} title={transferTitle}
      description={transfer?.mode === "preview" ? transfer.path : uploadLimit ? t("Maximum upload size ") + bytes(uploadLimit) : undefined}
      busy={busy} size="lg">
      <form className={styles.transfer} onSubmit={event => { event.preventDefault(); submit(new FormData(event.currentTarget)) }}>
        {transfer?.mode === "preview" ? <label className="field"><span>{t("File contents")}</span>
          <textarea name="contents" defaultValue={transfer.contents} readOnly={!transfer.editable} rows={12} />
        </label> : <>
          {transfer?.mode === "upload" && transfer.picked
            ? <p className={styles.selectedFile}>{transfer.picked.name} · {bytes(transfer.picked.size)}</p>
            : <label className="field"><span>{t("Local file")}</span><input type="file" name="file" required /></label>}
          <label className="field"><span>{t("Guest filename")}</span><input name="name" placeholder={t("Use the local filename")} /></label>
        </>}
        <Callout error={transferError} />
        <div className={styles.actions}>
          <Button disabled={busy} onClick={() => setTransfer(undefined)}>{transfer?.mode === "preview" && !transfer.editable ? t("Close") : t("Cancel")}</Button>
          {(transfer?.mode === "upload" || transfer?.editable) && <Button type="submit" variant="primary" disabled={busy || Boolean(uncertain)}>
            {busy ? t("Saving…") : transfer.mode === "upload" ? t("Upload") : t("Save")}
          </Button>}
        </div>
      </form>
    </Modal>
  </section>
}
