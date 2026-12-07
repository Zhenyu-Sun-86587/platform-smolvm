import { t } from "../../i18n"
import { useEffect, useRef, useState } from "react"
import type { DragEvent, KeyboardEvent, MouseEvent } from "react"
import { ArrowUp, Clipboard, Copy, Download, FileText, FolderClosed, FolderPlus, Pencil, RefreshCw, Scissors, Trash2, Upload } from "lucide-react"
import type { FileCapabilities, FileEntry, FileOverwrite, FilePath, FileTransfer, FileView, FileViewOptions } from "../../../../sdk/typescript/src/files"
import { FileSystemResource } from "../../../../sdk/typescript/src/files"
import type { Machine, Mutation } from "../../../../sdk/typescript/src/index"
import { PlatformError } from "../../../../sdk/typescript/src/index"
import { pause } from "../../../../sdk/typescript/src/transport"
import { api } from "../../api"
import { label, Callout, download, time } from "../../common"
import { friendlyText } from "../../display"
import { guestWorkspace, listGuestWorkspace } from "../../guest-workspace"
import { Button, Modal } from "../../ui"
import { captureDrop, entryPath, fileBasename, fileChild, fileParent, filePathKey, pathLabel, uploadDrop, validFileName } from "./drop"
import type { DroppedNode } from "./drop"
import styles from "./files.module.css"

export const fileSystem = new FileSystemResource(api)

type ClipboardItems = { mode: "copy" | "cut"; entries: FileEntry[] }
type RowSelection = { keys: Set<string>; anchor?: string; focus?: string }
type Job = {
  label: string
  run: (intent: Mutation, revision: number, signal: AbortSignal, dispatched: () => void) => Promise<FileTransfer>
  cutKey?: string
}
type JobResult = { label: string; state: string; receipt?: FileTransfer; error?: unknown }
type Queue = {
  control: AbortController
  id?: string
  sent: boolean
  cancel?: Promise<FileTransfer | undefined>
}
type Dialog =
  | { kind: "mkdir" }
  | { kind: "rename"; item: FileEntry }
  | { kind: "remove"; entries: FileEntry[] }
  | { kind: "overwrite"; entries: string[]; jobs: Job[] }
  | { kind: "text"; item: FileEntry; contents: string; baseSha256?: string; conflict?: boolean; editable: boolean }

const emptySelection = (): RowSelection => ({ keys: new Set() })
const rowKey = (entry: FileEntry) => filePathKey(entryPath(entry))
const dragType = "application/x-sandbox-guest-files"
const browserDownloadLimit = 256 * 1024 ** 2
const bytes = (count: number) => count < 1024 ? count + " B" : count < 1024 ** 2
  ? (count / 1024).toLocaleString(undefined, { maximumFractionDigits: 1 }) + " KiB"
  : (count / 1024 ** 2).toLocaleString(undefined, { maximumFractionDigits: 1 }) + " MiB"

export function fileExecution(machine: Machine) {
  return JSON.stringify([machine.machine_id, machine.binding_generation, machine.binding?.binding_id,
    machine.binding?.incarnation_id, machine.binding?.execution_epoch])
}

function absolutePath(path: string) {
  return path[0] === "/" && !path.includes("\0") && (path === "/" || path.slice(1).split("/").every(validFileName))
}

function isMissing(error: unknown) { return error instanceof PlatformError && error.code === "NOT_FOUND" }

async function textContent(response: Response, max: number, signal?: AbortSignal) {
  const { fileDigest } = await import("./digest")
  if (!response.body) {
    return { contents: "", sha256: await fileDigest(new Blob([]), signal) }
  }
  const reader = response.body.getReader()
  const decoder = new TextDecoder("utf-8", { fatal: true })
  const chunks: Uint8Array<ArrayBuffer>[] = []
  let content = ""
  let size = 0
  try {
    for (;;) {
      const next = await reader.read()
      if (next.done) break
      size += next.value.byteLength
      if (size > max) throw new Error(t("This file exceeds the text preview limit."))
      chunks.push(new Uint8Array(next.value))
      content += decoder.decode(next.value, { stream: true })
    }
    content += decoder.decode()
    if (Array.from(content).some(char => char.charCodeAt(0) < 32 && !"\t\r\n".includes(char))) {
      throw new Error(t("Download this binary file to inspect its contents."))
    }
    const sha256 = await fileDigest(new Blob(chunks), signal)
    return { contents: content, sha256 }
  } finally {
    await reader.cancel().catch(() => {})
    reader.releaseLock()
  }
}

type DownloadPicker = (options: { suggestedName: string }) => Promise<{ createWritable(): Promise<WritableStream<Uint8Array>> }>

async function saveDownload(response: Response, filename: string, signal: AbortSignal,
  progress: (bytes: number) => void, file?: Awaited<ReturnType<DownloadPicker>>) {
  if (!response.body) return download(response, filename)
  let received = 0
  const stream = response.body.pipeThrough(new TransformStream<Uint8Array, Uint8Array>({
    transform(chunk, output) {
      received += chunk.byteLength
      if (!file && received > browserDownloadLimit) {
        throw new Error(t("This browser can download up to 256 MiB in Files. Use pock files cp for larger downloads."))
      }
      progress(received)
      output.enqueue(chunk)
    },
  }))
  if (file) return stream.pipeTo(await file.createWritable(), { signal })
  return download(new Response(stream), filename)
}

export function FileBrowserV2({ machine, capability, saved }: {
  machine: Machine; capability?: FileCapabilities; saved: boolean
}) {
  const id = machine.machine_id
  const execution = fileExecution(machine)
  const supports = (name: string) => capability?.operations.some(operation => operation === name) === true
  const [directory, setDirectory] = useState<FilePath>(guestWorkspace)
  const [input, setInput] = useState(guestWorkspace)
  const [page, setPage] = useState<{ entries: FileEntry[]; more?: string }>()
  const [view, setView] = useState<FileView>()
  const viewRef = useRef<FileView | undefined>(undefined)
  const [selection, select] = useState<RowSelection>(emptySelection)
  const [clipboard, setClipboard] = useState<ClipboardItems>()
  const [menu, setMenu] = useState<{ x: number; y: number }>()
  const [dialog, setDialog] = useState<Dialog>()
  const [busy, setBusy] = useState(false)
  const [executing, setExecuting] = useState(false)
  const [problem, setProblem] = useState<unknown>()
  const [outcomes, setOutcomes] = useState<JobResult[]>([])
  const [progress, setProgress] = useState<FileTransfer>()
  const [transferIDs, setTransferIDs] = useState<Record<number, string>>({})
  const [dropTarget, setDropTarget] = useState<string>()
  const load = useRef<AbortController | undefined>(undefined)
  const queue = useRef<Queue | undefined>(undefined)
  const rows = useRef(new Map<string, HTMLButtonElement>())
  const nativeInput = useRef<HTMLInputElement>(null)
  const dragItems = useRef<FileEntry[]>([])
  const latestExecution = useRef(execution)
  latestExecution.current = execution

  const selected = page?.entries.filter(item => selection.keys.has(rowKey(item))) ?? []
  const editable = !saved && !view?.read_only
  const available = !busy && !executing && Boolean(page)

  function requireCurrent() {
    if (!saved && latestExecution.current !== execution) throw new PlatformError(409, {
      code: "GENERATION_CONFLICT", message: t("The machine execution changed. Refresh Files before continuing."),
    })
  }

  async function checkLiveExecution(signal: AbortSignal) {
    if (saved) return
    const latest = await api.getMachine(id, signal)
    if (fileExecution(latest) !== execution) throw new PlatformError(409, {
      code: "GENERATION_CONFLICT", message: t("The machine execution changed. Refresh Files before continuing."),
    })
    return latest
  }

  function viewOptions(signal: AbortSignal): FileViewOptions {
    return { view: saved ? "saved" : "live", viewId: viewRef.current?.view_id ?? viewRef.current?.capture_id, signal }
  }

  async function inspect(target?: FilePath, cursor?: string, retainSelection = false) {
    load.current?.abort()
    const request = new AbortController()
    load.current = request
    setBusy(true)
    setProblem(undefined)
    try {
      if (typeof target === "string" && !absolutePath(target)) throw new Error(t("Enter an absolute Guest directory."))
      const list = (path: FilePath) => fileSystem.list(id, path, { ...viewOptions(request.signal), cursor })
      const { path, page: next } = target === undefined ? await listGuestWorkspace(list) : { path: target, page: await list(target) }
      request.signal.throwIfAborted()
      requireCurrent()
      if (next.next_cursor && next.next_cursor === cursor) throw new Error(t("The server returned a file cursor that did not advance."))
      if (saved) {
        const pinned = viewRef.current?.view_id ?? viewRef.current?.capture_id
        const actual = next.view?.view_id ?? next.view?.capture_id
        if (!next.view || next.view.source_kind !== "saved_filesystem" || !next.view.read_only || !actual ||
            (pinned && pinned !== actual)) {
          throw new Error(t("The response did not identify the requested immutable saved filesystem."))
        }
        viewRef.current = next.view
        setView(next.view)
      }
      setDirectory(path)
      setInput(pathLabel(path))
      setPage(before => ({ entries: cursor ? [...before?.entries ?? [], ...next.items] : next.items, more: next.next_cursor }))
      if (!cursor) {
        if (retainSelection) {
          const keys = new Set(next.items.map(rowKey))
          select(before => ({
            keys: new Set([...before.keys].filter(key => keys.has(key))),
            anchor: before.anchor && keys.has(before.anchor) ? before.anchor : undefined,
            focus: before.focus && keys.has(before.focus) ? before.focus : undefined,
          }))
        } else select(emptySelection())
        setMenu(undefined)
      }
    } catch (error) {
      if (!request.signal.aborted) setProblem(error)
    } finally {
      if (load.current === request) {
        load.current = undefined
        setBusy(false)
      }
    }
  }

  useEffect(() => {
    void inspect()
    return () => {
      load.current?.abort()
      queue.current?.control.abort()
    }
  }, [])

  function selectRow(item: FileEntry, additive = false, range = false) {
    const key = rowKey(item)
    select(before => {
      const keys = additive ? new Set(before.keys) : new Set<string>()
      const current = page?.entries.map(rowKey) ?? []
      if (range) {
        const first = current.indexOf(before.anchor ?? key)
        const last = current.indexOf(key)
        for (const value of current.slice(Math.min(Math.max(0, first), last), Math.max(first, last) + 1)) keys.add(value)
        return { keys, anchor: before.anchor ?? key, focus: key }
      }
      if (additive && keys.has(key)) keys.delete(key)
      else keys.add(key)
      return { keys, anchor: key, focus: key }
    })
  }

  function keepClipboard(mode: ClipboardItems["mode"]) {
    if (selected.length && (mode === "copy" ? supports("copy") : supports("rename"))) {
      setClipboard({ mode, entries: selected })
      setMenu(undefined)
    }
  }

  async function preflight(plan: (signal: AbortSignal) => Promise<{ conflicts: string[]; jobs: Job[] }>) {
    if (queue.current || busy || !editable) return
    const pending = { control: new AbortController(), sent: false }
    queue.current = pending
    setExecuting(true)
    setProblem(undefined)
    setMenu(undefined)
    let prepared: Awaited<ReturnType<typeof plan>> | undefined
    try {
      prepared = await plan(pending.control.signal)
    } catch (error) {
      if (!pending.control.signal.aborted) setProblem(error)
    } finally {
      if (queue.current === pending) {
        queue.current = undefined
        setExecuting(false)
      }
    }
    if (!prepared || pending.control.signal.aborted) return
    if (prepared.conflicts.length) setDialog({ kind: "overwrite", entries: prepared.conflicts, jobs: prepared.jobs })
    else void run(prepared.jobs)
  }

  function paste(items = clipboard, destination = directory) {
    if (!items || !available || !editable) return
    if (!supports(items.mode === "copy" ? "copy" : "rename")) return
    void preflight(async signal => {
      const jobs: Job[] = []
      const conflicts: string[] = []
      const targets = new Set<string>()
      for (const entry of items.entries) {
        const source = entryPath(entry)
        const target = fileChild(destination, fileBasename(source))
        if (filePathKey(source) === filePathKey(target)) throw new Error(t("Choose a different directory for ") + entry.name + ".")
        if (targets.has(filePathKey(target))) throw new Error(t("Multiple selected items have the same destination name."))
        targets.add(filePathKey(target))
        const overwrite: FileOverwrite = await fileSystem.exists(id, target, { follow: false, signal }) ? "replace" : "reject"
        if (overwrite === "replace") conflicts.push(pathLabel(target))
        jobs.push({ label: pathLabel(target), cutKey: items.mode === "cut" ? rowKey(entry) : undefined,
          run: (intent, revision, signal, sent) => {
            sent()
            const options = { intent, revision, signal, overwrite }
            return items.mode === "cut" ? fileSystem.rename(id, source, target, options)
              : fileSystem.copy(id, source, target, { ...options, recursive: entry.type === "directory" })
          },
        })
      }
      return { conflicts, jobs }
    })
  }

  function upload(getNodes: (signal: AbortSignal) => Promise<DroppedNode[]>, destination = directory) {
    if (!available || !editable || !supports("write")) return
    void preflight(async signal => {
      const conflicts: string[] = []
      const jobs: Job[] = []
      const names = new Set<string>()
      for (const node of await getNodes(signal)) {
        if (!validFileName(node.name) || names.has(node.name)) throw new Error(t("The drop contains an invalid or repeated filename."))
        names.add(node.name)
        if (!node.file && !supports("archive")) throw new Error(t("This Guest does not support directory upload."))
        const target = fileChild(destination, node.name)
        const overwrite: FileOverwrite = await fileSystem.exists(id, target, { follow: false, signal }) ? "replace" : "reject"
        if (overwrite === "replace") conflicts.push(pathLabel(target))
        jobs.push({ label: pathLabel(target), run: (intent, revision, signal, sent) =>
          uploadDrop(fileSystem, id, { directory: destination }, node, {
            intent, revision, signal, overwrite, maxBytes: capability?.max_upload_bytes,
            maxEntries: capability?.max_archive_entries, dispatched: sent,
          }) })
      }
      return { conflicts, jobs }
    })
  }

  async function monitor(idempotencyKey: string, signal: AbortSignal) {
    while (!signal.aborted) {
      try {
        const receipt = await fileSystem.transfer(id, idempotencyKey, signal)
        if (!signal.aborted) setProgress(receipt)
        if (receipt.state !== "running") return
      } catch {
        // The operation may still be receiving its request. Its response provides the final receipt.
      }
      try { await pause(350, signal) } catch { return }
    }
  }

  async function cancelTransfer(transfer: string) {
    const timeout = AbortSignal.timeout(5000)
    try {
      return await fileSystem.cancel(id, transfer, timeout)
    } catch (error) {
      if (!isMissing(error)) setProblem(error)
      return undefined
    }
  }

  function cancel() {
    const active = queue.current
    if (!active || active.control.signal.aborted) return
    if (active.id && active.sent) active.cancel = cancelTransfer(active.id)
    active.control.abort()
  }

  async function reconcile(transfer: string): Promise<FileTransfer | undefined> {
    const signal = AbortSignal.timeout(2500)
    try {
      let result: FileTransfer | undefined
      for (let attempt = 0; attempt < 5; attempt++) {
        try {
          result = await fileSystem.transfer(id, transfer, signal)
          if (result.state !== "running") return result
        } catch (error) {
          if (!isMissing(error)) return undefined
        }
        await pause(240, signal)
      }
      return result
    } catch {
      return undefined
    }
  }

  async function run(jobs: Job[]) {
    if (!jobs.length || queue.current || busy || !editable) return
    setDialog(undefined)
    setMenu(undefined)
    setProblem(undefined)
    setProgress(undefined)
    const results: JobResult[] = jobs.map(job => ({ label: job.label, state: "queued" }))
    setOutcomes([...results])
    setTransferIDs({})
    const pending: Queue = { control: new AbortController(), sent: false }
    const signal = pending.control.signal
    queue.current = pending
    setExecuting(true)
    try {
      const latest = await checkLiveExecution(signal)
      if (!latest) return
      for (const [index, job] of jobs.entries()) {
        if (signal.aborted) break
        requireCurrent()
        pending.sent = false
        pending.id = undefined
        const intent = await api.intent(signal)
        pending.id = intent.key
        const poll = new AbortController()
        results[index] = { label: job.label, state: "running" }
        setOutcomes([...results])
        setProgress(undefined)
        let receipt: FileTransfer | undefined
        let problem: unknown
        try {
          receipt = await job.run(intent, latest.revision, signal, () => {
            pending.sent = true
            setTransferIDs(before => ({ ...before, [index]: intent.key }))
            void monitor(intent.key, poll.signal)
          })
        } catch (error) {
          problem = error
          if (pending.sent && (signal.aborted || !(error instanceof PlatformError) ||
              error.code === "OUTCOME_UNKNOWN" || error.effect === "unknown")) {
            receipt = await pending.cancel
            if (!receipt || receipt.state === "running") receipt = await reconcile(intent.key)
          }
        } finally {
          poll.abort()
        }
        if (receipt?.id !== undefined && receipt.id !== intent.key) {
          receipt = undefined
          problem = new Error(t("The server returned a receipt for a different file transfer."))
        }
        if (receipt?.state === "completed" && problem instanceof Error &&
            problem.message.startsWith("The upload receipt did not match")) {
          receipt = undefined
        }
        const state = receipt?.state === "running" ? "outcome_unknown"
          : receipt?.state ?? (pending.sent && (signal.aborted || problem instanceof PlatformError &&
            (problem.effect === "unknown" || problem.code === "OUTCOME_UNKNOWN")) ? "outcome_unknown"
            : signal.aborted ? "cancelled" : "failed")
        results[index] = { label: job.label, state, receipt, error: state === "completed" ? undefined : problem }
        if (state === "completed" && job.cutKey) {
          setClipboard(before => {
            if (before?.mode !== "cut") return before
            const remaining = before.entries.filter(entry => rowKey(entry) !== job.cutKey)
            return remaining.length ? { mode: "cut", entries: remaining } : undefined
          })
        }
        setOutcomes([...results])
        if (state !== "completed") break
      }
    } catch (error) {
      if (!signal.aborted) setProblem(error)
    } finally {
      if (queue.current === pending) {
        queue.current = undefined
        setExecuting(false)
        setProgress(undefined)
        setOutcomes(results.map(result => result.state === "queued" ? { ...result, state: "not started" } : result))
        const refresh = results.some(result => result.state !== "queued" && result.state !== "running")
        if (refresh) void inspect(directory, undefined, true)
      }
    }
  }

  function requestDownloads(entries: FileEntry[]) {
    if (!available || !entries.length || queue.current) return
    const picker = (window as typeof window & { showSaveFilePicker?: DownloadPicker }).showSaveFilePicker
    const first = entries[0]
    const chosen = entries.length === 1 && picker ? picker.call(window, { suggestedName:
      first.name + (first.type === "directory" ? ".tar" : "") }) : undefined
    setMenu(undefined)
    const pending = { control: new AbortController(), sent: false }
    queue.current = pending
    setExecuting(true)
    setProblem(undefined)
    setTransferIDs({})
    const results: JobResult[] = entries.map(item => ({ label: item.name, state: "not started" }))
    setOutcomes([...results])
    void (async () => {
      const signal = pending.control.signal
      try {
        const file = await chosen
        for (const [index, entry] of entries.entries()) {
          signal.throwIfAborted()
          results[index].state = "running"
          setOutcomes([...results])
          setProgress(undefined)
          try {
            await checkLiveExecution(signal)
            const isDirectory = entry.type === "directory"
            const response = await (isDirectory ? fileSystem.archive(id, entryPath(entry), viewOptions(signal))
              : fileSystem.read(id, entryPath(entry), viewOptions(signal)))
            await saveDownload(response, entry.name + (isDirectory ? ".tar" : ""), signal,
              bytes => setProgress({ id: "download", state: "running", bytes }), file)
            results[index].state = "completed"
          } catch (error) {
            results[index] = { label: entry.name, state: signal.aborted ? "cancelled" : "failed", error }
            break
          } finally {
            setOutcomes([...results])
          }
        }
      } catch (error) {
        if (!(error instanceof DOMException && error.name === "AbortError")) setProblem(error)
      } finally {
        if (queue.current === pending) {
          queue.current = undefined
          setExecuting(false)
          setProgress(undefined)
        }
      }
    })()
  }

  function openEntry(item: FileEntry) {
    if (!available) return
    if (item.type === "directory") { void inspect(entryPath(item)); return }
    if (item.type !== "file" || item.size > 1024 ** 2) return
    const request = new AbortController()
    load.current = request
    setBusy(true)
    setProblem(undefined)
    void checkLiveExecution(request.signal)
      .then(() => fileSystem.read(id, entryPath(item), viewOptions(request.signal)))
      .then(res => textContent(res, 1024 ** 2, request.signal)).then(({ contents, sha256 }) => {
      request.signal.throwIfAborted()
      setDialog({ kind: "text", item, contents, baseSha256: sha256, editable: editable && supports("write") })
    }).catch(error => {
      if (!request.signal.aborted) setProblem(error)
    }).finally(() => {
      if (load.current === request) {
        load.current = undefined
        setBusy(false)
      }
    })
  }

  function submit(e: React.FormEvent<HTMLFormElement>) {
    e.preventDefault()
    if (!dialog || executing) return
    const form = new FormData(e.currentTarget)
    switch (dialog.kind) {
      case "mkdir": {
        const name = String(form.get("name") ?? "")
        if (!validFileName(name)) { setProblem(new Error(t("Choose a valid directory name."))); return }
        const target = fileChild(directory, name)
        void run([{ label: pathLabel(target), run: (intent, revision, signal, sent) => {
          sent()
          return fileSystem.mkdir(id, target, { intent, revision, signal })
        } }])
        return
      }
      case "rename": {
        const item = dialog.item
        const name = String(form.get("name") ?? "")
        if (!validFileName(name)) { setProblem(new Error(t("Choose a valid Guest filename."))); return }
        const source = entryPath(item)
        const target = fileChild(directory, name)
        if (name === item.name || filePathKey(source) === filePathKey(target)) { setDialog(undefined); return }
        void preflight(async signal => {
          const overwrite: FileOverwrite = await fileSystem.exists(id, target, { follow: false, signal }) ? "replace" : "reject"
          return { conflicts: overwrite === "replace" ? [pathLabel(target)] : [], jobs: [{
            label: pathLabel(target), run: (intent, revision, signal, sent) => {
              sent()
              return fileSystem.rename(id, source, target, { intent, revision, signal, overwrite })
            },
          }] }
        })
        return
      }
      case "remove":
        void run(dialog.entries.map(entry => ({ label: entry.name, run: (intent, revision, signal, sent) => {
          sent()
          return fileSystem.remove(id, entryPath(entry), { intent, revision, signal, recursive: entry.type === "directory" })
        } })))
        return
      case "overwrite":
        void run(dialog.jobs)
        return
      case "text": {
        if (!dialog.editable) { setDialog(undefined); return }
        void saveTextFile(dialog, String(form.get("contents") ?? ""), false)
      }
    }
  }

  async function saveTextFile(current: Extract<Dialog, { kind: "text" }>, contents: string, forceOverwrite: boolean) {
    if (queue.current || busy || !editable) return
    const source = entryPath(current.item)
    const body = new Blob([contents])
    const pending: Queue = { control: new AbortController(), sent: false }
    const signal = pending.control.signal
    queue.current = pending
    setExecuting(true)
    setProblem(undefined)
    try {
      const latest = await checkLiveExecution(signal)
      if (!latest) return
      requireCurrent()
      const intent = await api.intent(signal)
      pending.id = intent.key
      const { fileDigest } = await import("./digest")
      const sha256 = await fileDigest(body, signal)
      pending.sent = true
      const receipt = await fileSystem.write(id, source, body, {
        intent, revision: latest.revision, signal, sha256, overwrite: "replace",
        ...(forceOverwrite || !current.baseSha256 ? {} : { expectedSha256: current.baseSha256 }),
      })
      if (receipt.state === "completed" && (receipt.bytes !== body.size || receipt.sha256 !== sha256)) {
        throw new Error("The upload receipt did not match the submitted file. Check the saved bytes before writing again.")
      }
      setDialog(undefined)
      setOutcomes([{ label: pathLabel(source), state: receipt.state, receipt }])
      void inspect(directory, undefined, true)
    } catch (error) {
      if (signal.aborted) return
      if (error instanceof PlatformError && error.code === "FILE_CONFLICT") {
        setDialog({ ...current, contents, conflict: true })
        setProblem(error)
        return
      }
      setProblem(error)
    } finally {
      if (queue.current === pending) {
        queue.current = undefined
        setExecuting(false)
      }
    }
  }

  function shortcut(event: KeyboardEvent<HTMLElement>) {
    if (event.target instanceof HTMLElement && event.target.closest("input, textarea, [contenteditable=true]")) return
    if (!available || dialog) return
    const primary = event.ctrlKey || event.metaKey
    const key = event.key.toLowerCase()
    const first = selected[0]
    if (primary && key === "a") {
      const keys = new Set(page?.entries.map(rowKey))
      select({ keys, anchor: selection.anchor ?? keys.values().next().value, focus: selection.focus })
    } else if (primary && key === "c" && editable) keepClipboard("copy")
    else if (primary && key === "x" && editable) keepClipboard("cut")
    else if (primary && key === "v" && editable) paste()
    else if (key === "f2" && selected.length === 1 && editable && supports("rename")) setDialog({ kind: "rename", item: first })
    else if (key === "delete" && selected.length && editable && supports("remove")) setDialog({ kind: "remove", entries: selected })
    else if (event.key === "ArrowUp" || event.key === "ArrowDown") {
      const entries = page?.entries ?? []
      if (!entries.length) return
      const focused = entries.findIndex(entry => rowKey(entry) === selection.focus)
      const index = Math.max(0, Math.min(entries.length - 1, focused + (event.key === "ArrowUp" ? -1 : 1)))
      const entry = entries[index]
      if (primary && !event.shiftKey) select(before => ({ ...before, focus: rowKey(entry) }))
      else selectRow(entry, primary, event.shiftKey)
      rows.current.get(rowKey(entry))?.focus()
    } else if (event.code === "Space" && primary) {
      const focused = page?.entries.find(entry => rowKey(entry) === selection.focus)
      if (!focused) return
      selectRow(focused, true)
    } else if (event.key === "Escape" && menu) setMenu(undefined)
    else return
    event.preventDefault()
  }

  function contextMenu(event: MouseEvent, entry: FileEntry) {
    event.preventDefault()
    if (!available) return
    if (!selection.keys.has(rowKey(entry))) selectRow(entry)
    setMenu({ x: Math.min(event.clientX, Math.max(0, window.innerWidth - 210)),
      y: Math.min(event.clientY, Math.max(0, window.innerHeight - 250)) })
  }

  function dragOver(event: DragEvent, target: FilePath) {
    const types = event.dataTransfer.types
    if (!types.includes("Files") && !types.includes(dragType)) return
    event.preventDefault()
    event.stopPropagation()
    const eligible = available && editable && (types.includes("Files") ? supports("write") : supports("rename") || supports("copy"))
    event.dataTransfer.dropEffect = eligible
      ? types.includes("Files") || event.metaKey || event.ctrlKey ? "copy" : "move" : "none"
    if (eligible) setDropTarget(filePathKey(target))
  }

  function drop(event: DragEvent, target: FilePath) {
    event.preventDefault()
    event.stopPropagation()
    setDropTarget(undefined)
    if (event.dataTransfer.types.includes("Files")) {
      const captured = captureDrop(event.dataTransfer)
      upload(signal => captured(signal, capability?.max_archive_entries), target)
    } else if (event.dataTransfer.types.includes(dragType) && dragItems.current.length) {
      paste({ mode: event.metaKey || event.ctrlKey ? "copy" : "cut", entries: dragItems.current }, target)
      dragItems.current = []
    }
  }

  const selectedItem = selected.length === 1 ? selected[0] : undefined
  const downloadItems = selected.filter(item => item.type === "directory" ? saved || supports("archive") : saved || supports("read"))
  const cut = new Set(clipboard?.mode === "cut" ? clipboard.entries.map(rowKey) : [])
  const dialogTitle = dialog?.kind === "mkdir" ? t("New folder")
    : dialog?.kind === "rename" ? t("Rename file or folder") : dialog?.kind === "remove" ? t("Delete selected items")
      : dialog?.kind === "overwrite" ? t("Replace existing items?") : dialog?.kind === "text" && dialog.editable ? t("Edit text file") : t("Preview text file")
  return <section className={styles.files} aria-labelledby="guest-files-title" onKeyDown={shortcut}>
    <header className={styles.header}>
      <div><h2 id="guest-files-title">{t("Browse files")}</h2>
        {saved && <p>{view ? t("Read-only capture from ") + time(view.captured_at) +
          (view.scope ? " · " + (Array.isArray(view.scope) ? view.scope.join(", ") : view.scope) : "") : t("Saved captures are read-only.")}</p>}
      </div>
      <div className={styles.actions}>
        {selectedItem?.type === "file" && <Button size="sm" disabled={!available || selectedItem.size > 1024 ** 2}
          onClick={() => openEntry(selectedItem)}><Pencil size={15}/> {t("Text")}</Button>}
        <Button size="sm" disabled={!available || !selected.length || downloadItems.length !== selected.length}
          onClick={() => requestDownloads(downloadItems)}><Download size={15}/> {t("Download")}</Button>
        {editable && <>
          <Button size="sm" disabled={!available || !supports("mkdir")} onClick={() => setDialog({ kind: "mkdir" })}>
            <FolderPlus size={15}/> {t("New folder")}</Button>
          <Button size="sm" disabled={!available || !supports("write")} onClick={() => nativeInput.current?.click()}>
            <Upload size={15}/> {t("Upload")}</Button>
          <Button size="sm" disabled={!available || !clipboard} onClick={() => paste()}><Clipboard size={15}/> {t("Paste")}</Button>
        </>}
      </div>
    </header>
    <input hidden ref={nativeInput} type="file" multiple onChange={event => {
      const files = Array.from(event.currentTarget.files ?? [])
      event.currentTarget.value = ""
      upload(async () => files.map(file => ({ name: file.name, file })))
    }}/>
    <Callout error={problem} />
    {menu && <div className={styles.contextMenu} style={{ left: menu.x, top: menu.y }} aria-label={t("Selected file actions")}>
      <Button size="sm" disabled={selected.length !== 1} onClick={() => selectedItem && openEntry(selectedItem)}>{t("Open")}</Button>
      <Button size="sm" disabled={!downloadItems.length || downloadItems.length !== selected.length}
        onClick={() => requestDownloads(downloadItems)}><Download size={15}/> {t("Download")}</Button>
      {editable && <>
        <Button size="sm" disabled={!supports("copy")} onClick={() => keepClipboard("copy")}><Copy size={15}/> {t("Copy")}</Button>
        <Button size="sm" disabled={!supports("rename")} onClick={() => keepClipboard("cut")}><Scissors size={15}/> {t("Cut")}</Button>
        <Button size="sm" disabled={!selectedItem || !supports("rename")}
          onClick={() => selectedItem && setDialog({ kind: "rename", item: selectedItem })}><Pencil size={15}/> {t("Rename")}</Button>
        <Button size="sm" disabled={!supports("remove")}
          onClick={() => setDialog({ kind: "remove", entries: selected })}><Trash2 size={15}/> {t("Delete")}</Button>
      </>}
      <Button size="sm" onClick={() => setMenu(undefined)}>{t("Close")}</Button>
    </div>}
    <div className={styles.browser} data-dragging={dropTarget === filePathKey(directory)}
      onDragOver={event => dragOver(event, directory)} onDrop={event => drop(event, directory)}
      onDragLeave={event => { if (!(event.relatedTarget instanceof Node) || !event.currentTarget.contains(event.relatedTarget)) setDropTarget(undefined) }}>
      <div className={styles.tableScroll} data-loaded={Boolean(page)} tabIndex={0} aria-label={t("Guest file listing")}>
        <table className={styles.table}>
          <thead><tr><th scope="col">{t("Name")}</th><th scope="col">{t("Size")}</th><th scope="col">{t("Permissions")}</th><th scope="col">{t("Modified")}</th><th scope="col">{t("Type")}</th></tr></thead>
          <tbody><tr><td colSpan={5}><button type="button" className={styles.entry} aria-label={t("Parent directory")}
            disabled={!available || filePathKey(directory) === filePathKey("/")} onClick={() => void inspect(fileParent(directory))}>
            <ArrowUp size={15}/> ..
          </button></td></tr>
          {page?.entries.map(entry => {
            const key = rowKey(entry)
            const isDirectory = entry.type === "directory"
            const Icon = isDirectory ? FolderClosed : FileText
            return <tr key={key} data-selected={selection.keys.has(key)} data-cut={cut.has(key)} data-target={dropTarget === key}
              onContextMenu={event => contextMenu(event, entry)} onDoubleClick={() => openEntry(entry)}
              onDragOver={isDirectory ? event => dragOver(event, entryPath(entry)) : undefined}
              onDrop={isDirectory ? event => drop(event, entryPath(entry)) : undefined}>
              <td><button type="button" className={styles.entry} title={entry.name} aria-pressed={selection.keys.has(key)}
                draggable={editable && available} ref={node => { if (node) rows.current.set(key, node); else rows.current.delete(key) }}
                onFocus={() => select(before => ({ ...before, focus: key }))}
                onClick={event => selectRow(entry, event.metaKey || event.ctrlKey, event.shiftKey)}
                onKeyDown={event => {
                  if (event.key !== "Enter") return
                  event.preventDefault()
                  openEntry(entry)
                }} onDragStart={event => {
                  if (!selection.keys.has(key)) selectRow(entry)
                  dragItems.current = selection.keys.has(key) ? selected : [entry]
                  event.dataTransfer.setData(dragType, "selection")
                  event.dataTransfer.effectAllowed = "copyMove"
                }} onDragEnd={() => { dragItems.current = []; setDropTarget(undefined) }}>
                <Icon size={16}/><span>{entry.name}</span>
              </button></td>
              <td>{isDirectory ? "" : bytes(entry.size)}</td><td>{(entry.mode & 0o7777).toString(8)}</td>
              <td title={time(entry.modified_at)}>{time(entry.modified_at)}</td><td title={label(entry.type)}>{label(entry.type)}</td>
            </tr>
          })}</tbody>
        </table>
        {busy && !page && <p className={styles.empty} role="status">{t("Reading directory…")}</p>}
        {!busy && page?.entries.length === 0 && <p className={styles.empty}>{t("This directory is empty.")}</p>}
      </div>
      <footer className={styles.footer}>
        <code>{pathLabel(directory)}</code>
        {selected.length > 0 && <span>{selected.length} {t("selected")}</span>}
        <form className={styles.pathBar} onSubmit={event => { event.preventDefault(); void inspect(input) }}>
          <input aria-label={t("Guest directory")} value={input} onChange={event => setInput(event.target.value)} required />
          <Button type="submit" size="sm" disabled={busy || executing}>{t("Go")}</Button>
          <Button size="icon" aria-label={t("Reload directory")} disabled={busy || executing}
            onClick={() => void inspect(directory, undefined, true)}><RefreshCw size={13}/></Button>
        </form>
        {page?.more && <Button size="sm" disabled={busy || executing} onClick={() => void inspect(directory, page.more)}>{t("Load more")}</Button>}
      </footer>
    </div>
    {(executing || outcomes.length > 0) && <section className={styles.transferStatus} aria-label={t("File transfers")}>
      <div className={styles.actions}>
        {executing && <><span role="status">{progress?.bytes === undefined ? t("Working…") : bytes(progress.bytes) + t(" transferred")}</span>
          <Button size="sm" onClick={cancel}>{t("Cancel transfer")}</Button></>}
        {!executing && <Button size="sm" onClick={() => { setOutcomes([]); setTransferIDs({}) }}>{t("Clear transfer history")}</Button>}
      </div>
      <ul>
        {outcomes.map((outcome, index) => <li key={index}>
          <strong>{outcome.label}</strong> · {label(outcome.state)}
          {outcome.receipt?.message && <> · {friendlyText(outcome.receipt.message)}</>}
          {transferIDs[index] && outcome.state === "outcome_unknown" && !executing &&
            <Button size="sm" onClick={() => void reconcile(transferIDs[index]).then(receipt => {
              if (receipt && receipt.state !== "running") {
                setOutcomes(before => before.map((row, item) => item === index ? { ...row, state: receipt.state, receipt, error: undefined } : row))
                void inspect(directory, undefined, true)
              } else setProblem(new Error(t("The final receipt is not available yet.", "最终回执暂不可用。")))
            })}>{t("Check receipt")}</Button>}
          <Callout error={outcome.error} />
          {outcome.receipt?.items?.length ? <details><summary>{t("Transferred items")}</summary><ul>
            {outcome.receipt.items.map((item, i) => <li key={i}>{item.path} · {label(item.state)}{item.code ? " · " + item.code : ""}</li>)}
          </ul></details> : null}
        </li>)}
      </ul>
    </section>}
    <Modal open={Boolean(dialog)} onOpenChange={open => { if (!open && !executing) setDialog(undefined) }}
      title={dialogTitle} busy={executing} size="lg">
      <form className={styles.transfer} onSubmit={submit}>
        {(dialog?.kind === "mkdir" || dialog?.kind === "rename") && <label className="field">
          <span>{t("Name")}</span><input name="name" defaultValue={dialog.kind === "rename" ? dialog.item.name : ""} required autoFocus />
        </label>}
        {dialog?.kind === "remove" && <p>{t("Delete")} {dialog.entries.map(entry => entry.name).join(", ")} {t("and any selected directory contents?")}</p>}
        {dialog?.kind === "overwrite" && <>
          <p>{t("Replace these files or directories, including the existing directory contents.")}</p>
          <ul>{dialog.entries.map(entry => <li key={entry}>{entry}</li>)}</ul>
        </>}
        {dialog?.kind === "text" && <>
          {dialog.conflict && <div className="callout" role="alert">
            <strong>{t("File changed on machine", "文件已在机器上被修改")}</strong>
            <span>{t("This file changed after you opened it. Your edits are preserved below; review or choose Force overwrite to replace it.", "打开后此文件已在机器上发生变更。你的编辑内容已保留在下方；可检查后再决定是否强制覆盖。")}</span>
          </div>}
          <label className="field"><span>{dialog.item.path}</span>
            <textarea name="contents" value={dialog.contents} onChange={event => setDialog({ ...dialog, contents: event.target.value })} rows={12} readOnly={!dialog.editable}/>
          </label>
        </>}
        <Callout error={problem} />
        <div className={styles.actions}>
          <Button disabled={executing} onClick={() => setDialog(undefined)}>
            {dialog?.kind === "text" && !dialog.editable ? t("Close") : t("Cancel")}
          </Button>
          {dialog?.kind === "text" && dialog.editable && dialog.conflict && <Button variant="secondary" disabled={executing}
            onClick={() => void saveTextFile(dialog, dialog.contents, true)}>
            {t("Force overwrite", "强制覆盖")}
          </Button>}
          {(dialog?.kind !== "text" || dialog.editable) && <Button type="submit" variant="primary" disabled={executing}>
            {dialog?.kind === "mkdir" ? t("Create") : dialog?.kind === "remove" ? t("Delete") : dialog?.kind === "overwrite" ? t("Replace") : t("Save")}
          </Button>}
        </div>
      </form>
    </Modal>
  </section>
}
