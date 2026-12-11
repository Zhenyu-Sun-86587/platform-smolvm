import type { Client, Mutation, Page } from "./index.js"
import { machine } from "./index.js"
import { PlatformError, UnknownWriteError } from "./errors.js"
import { query } from "./streaming.js"

export type FilePath = string | Uint8Array
export type FileOverwrite = "reject" | "replace"
export type FileOperation = "mkdir" | "remove" | "copy" | "rename"
export type FileCapability = FileOperation | "list" | "stat" | "exists" | "realpath" | "read" | "write" | "archive" | "cancel"

export interface FileCapabilities {
  version: 1 | 2
  desktop_owner?: true
  operations: FileCapability[]
  max_upload_bytes?: number
  max_download_bytes?: number
  max_archive_entries?: number
  home?: string
  home_bytes?: string
}

export interface SavedFileMount {
  path: string
  path_bytes: string
  volume_id?: string
  generation_id?: string
  filesystem: string
  reason?: string
}

export interface FileView {
  source_kind: "live_guest" | "saved_filesystem"
  capture_id?: string
  view_id?: string
  captured_at?: string
  read_only: boolean
  scope?: string | string[]
  mounts?: SavedFileMount[]
  execution_epoch?: number
}

export interface FileViewOptions {
  view?: "live" | "saved"
  /** Pin subsequent calls to the immutable view returned by the first saved listing. */
  viewId?: string
  snapshotId?: string
  snapshotName?: string
  signal?: AbortSignal
}

export interface FileEntry {
  name: string
  path: string
  path_bytes: string
  type: "file" | "directory" | "symlink" | "fifo" | "socket" | "character_device" | "block_device" | "other"
  size: number
  mode: number
  modified_at?: string
}

export type FilePage = Page<FileEntry> & { view?: FileView }
export type FileTransferState = "running" | "completed" | "cancelled" | "failed" | "outcome_unknown"
export interface FileTransfer {
  id: string
  state: FileTransferState
  bytes?: number
  size?: number
  sha256?: string
  items?: { path: string; path_bytes?: string; state: string; code?: string; file_code?: string }[]
  code?: string
  file_code?: string
  message?: string
  cancel_requested?: boolean
}

export interface FileMutationOptions {
  overwrite?: FileOverwrite
  intent?: Mutation
  revision?: number
  signal?: AbortSignal
}

export interface FileWriteOptions extends FileMutationOptions {
  sha256: string
  /** Optional current SHA-256 for optimistic concurrency on live single-file replace. */
  expectedSha256?: string
  size?: number
  follow?: boolean
  /** Active desktop viewer for publishing a drop to the graphical account. */
  desktopSession?: string
}

function encodePath(path: Uint8Array): string {
  return btoa(Array.from(path, byte => String.fromCharCode(byte)).join(""))
}

export function decodeFilePath(path: string): Uint8Array {
  return Uint8Array.from(atob(path), char => char.charCodeAt(0))
}

function pathFields(path: FilePath, field = "path"): Record<string, string> {
  return typeof path === "string" ? { [field]: path } : { [field + "_bytes"]: encodePath(path) }
}

function viewFields({ view, viewId, snapshotId, snapshotName }: FileViewOptions): Record<string, string> {
  return {
    ...(view ? { view } : {}),
    ...(viewId ? { view_id: viewId } : {}),
    ...(snapshotId ? { snapshot_id: snapshotId } : {}),
    ...(snapshotName ? { snapshot_name: snapshotName } : {}),
  }
}

function base(id: string) { return machine(id) + "/files/v2" }

/** Typed v2 file operations. Older Guests retain the existing Client.files resource. */
export class FileSystemResource {
  constructor(private readonly client: Client) {}

  capabilities(id: string, signal?: AbortSignal) {
    return this.client.get<FileCapabilities>(base(id) + "/capabilities", signal)
  }

  list(id: string, path: FilePath, options: FileViewOptions & { cursor?: string; limit?: number } = {}) {
    return this.client.get<FilePage>(query(base(id) + "/list", {
      ...pathFields(path), ...viewFields(options), limit: String(options.limit ?? 100), cursor: options.cursor ?? "",
    }), options.signal)
  }

  stat(id: string, path: FilePath, options: FileViewOptions & { follow?: boolean } = {}) {
    return this.client.get<FileEntry>(query(base(id) + "/stat", {
      ...pathFields(path), ...viewFields(options), follow: String(options.follow ?? true),
    }), options.signal)
  }

  async exists(id: string, path: FilePath, options: FileViewOptions & { follow?: boolean } = {}) {
    const result = await this.client.get<{ exists: boolean }>(query(base(id) + "/exists", {
      ...pathFields(path), ...viewFields(options), follow: String(options.follow ?? true),
    }), options.signal)
    return result.exists
  }

  realpath(id: string, path: FilePath, options: FileViewOptions = {}) {
    return this.client.get<{ path: string; path_bytes: string }>(query(base(id) + "/realpath", {
      ...pathFields(path), ...viewFields(options),
    }), options.signal)
  }

  read(id: string, path: FilePath, options: FileViewOptions & { offset?: number; length?: number } = {}) {
    const range: Record<string, string> = {}
    if (options.offset !== undefined) range.offset = String(options.offset)
    if (options.length !== undefined) range.length = String(options.length)
    return this.client.response(query(base(id) + "/read", {
      ...pathFields(path), ...viewFields(options), ...range,
    }), { signal: options.signal })
  }

  download(id: string, path: FilePath, options?: FileViewOptions) {
    return this.read(id, path, options)
  }

  archive(id: string, path: FilePath, options: FileViewOptions = {}) {
    return this.client.response(query(base(id) + "/archive", {
      ...pathFields(path), ...viewFields(options),
    }), { signal: options.signal })
  }

  write(id: string, path: FilePath, body: Blob | ReadableStream<Uint8Array>, options: FileWriteOptions) {
    return this.sendBytes(id, "write", path, body, options)
  }

  upload(id: string, path: FilePath, body: Blob | ReadableStream<Uint8Array>, options: FileWriteOptions) {
    return this.write(id, path, body, options)
  }

  uploadArchive(id: string, parent: FilePath, body: Blob | ReadableStream<Uint8Array>, options: FileWriteOptions) {
    return this.sendBytes(id, "archive", parent, body, options)
  }

  mkdir(id: string, path: FilePath, options?: FileMutationOptions & { recursive?: boolean }) {
    return this.operate(id, "mkdir", path, options)
  }

  remove(id: string, path: FilePath, options?: FileMutationOptions & { recursive?: boolean }) {
    return this.operate(id, "remove", path, options)
  }

  copy(id: string, path: FilePath, destination: FilePath, options?: FileMutationOptions & { recursive?: boolean }) {
    return this.operate(id, "copy", path, options, destination)
  }

  rename(id: string, path: FilePath, destination: FilePath, options?: FileMutationOptions) {
    return this.operate(id, "rename", path, options, destination)
  }

  transfer(id: string, transferId: string, signal?: AbortSignal) {
    return this.client.get<FileTransfer>(this.transferPath(id, transferId), signal)
  }

  async cancel(id: string, transferId: string, signal?: AbortSignal): Promise<FileTransfer> {
    const intent = await this.client.intent(signal)
    const response = await this.client.response(this.transferPath(id, transferId), {
      method: "DELETE", headers: { "If-Control-Epoch": intent.epoch }, signal,
    })
    return response.json()
  }

  listHandoffs(id: string, options: { limit?: number; signal?: AbortSignal } = {}) {
    const limit = options.limit ?? 20
    return this.client.get<{ machine_id: string; items: Record<string, unknown>[] }>(
      "machines/" + encodeURIComponent(id) + "/handoffs?limit=" + encodeURIComponent(String(limit)),
      options.signal,
    )
  }

  async planHandoff(id: string, options: {
    remotePath?: string
    localName?: string
    includeGit?: boolean
    all?: boolean
    excludes?: string[]
    signal?: AbortSignal
  } = {}): Promise<Record<string, unknown>> {
    const response = await this.client.response("machines/" + encodeURIComponent(id) + "/handoff/plan", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({
        remote_path: options.remotePath ?? "",
        local_name: options.localName ?? "",
        include_git: options.includeGit ?? true,
        all: options.all ?? false,
        excludes: options.excludes ?? [],
      }),
      signal: options.signal,
    })
    return response.json()
  }

  private transferPath(id: string, transferId: string) {
    return base(id) + "/transfers/" + encodeURIComponent(transferId)
  }

  private operate(id: string, operation: FileOperation, path: FilePath,
    options: FileMutationOptions & { recursive?: boolean } = {}, destination?: FilePath) {
    const body = {
      operation, ...pathFields(path), ...(destination === undefined ? {} : pathFields(destination, "destination")),
      recursive: options.recursive ?? false,
      ...(destination === undefined ? {} : { overwrite: options.overwrite ?? "reject" }),
    }
    return this.client.mutate<FileTransfer>(base(id) + "/operations", body, options)
  }

  private async sendBytes(id: string, kind: "write" | "archive", path: FilePath,
    body: Blob | ReadableStream<Uint8Array>, options: FileWriteOptions): Promise<FileTransfer> {
    const size = options.size ?? (body instanceof Blob ? body.size : undefined)
    if (size === undefined || !Number.isSafeInteger(size) || size < 0) {
      throw new RangeError("A valid size is required for streaming file uploads")
    }
    if (body instanceof Blob && body.size !== size) throw new RangeError("File size does not match the upload body")
    if (!/^[a-fA-F0-9]{64}$/.test(options.sha256)) throw new TypeError("A SHA-256 hex digest is required")
    const intent = options.intent ?? await this.client.intent(options.signal)
    const endpoint = query(base(id) + "/" + kind, {
      ...pathFields(path), overwrite: options.overwrite ?? "reject",
      ...(kind === "write" ? { follow: String(options.follow ?? false) } : {}),
    })
    const headers = new Headers({
      "Content-Type": kind === "archive" ? "application/x-tar" : "application/octet-stream",
      "X-Content-SHA256": options.sha256.toLowerCase(), "X-File-Size": String(size),
      "If-Control-Epoch": intent.epoch, "Idempotency-Key": intent.key,
    })
    if (options.expectedSha256) {
      if (!/^[a-fA-F0-9]{64}$/.test(options.expectedSha256)) throw new TypeError("A SHA-256 hex digest is required for expectedSha256")
      headers.set("X-Expected-SHA256", options.expectedSha256.toLowerCase())
    }
    if (options.desktopSession) headers.set("X-Desktop-Session", options.desktopSession)
    if (options.revision !== undefined) headers.set("If-Match", '"' + options.revision + '"')
    options.signal?.throwIfAborted()
    const init: RequestInit & { duplex?: "half" } = { method: "PUT", body, headers, signal: options.signal }
    if (body instanceof ReadableStream) init.duplex = "half"
    try {
      return await (await this.client.response(endpoint, init)).json()
    } catch (cause) {
      if (cause instanceof PlatformError && cause.code !== "OUTCOME_UNKNOWN" && cause.effect !== "unknown") throw cause
      throw new UnknownWriteError(intent, "PUT", endpoint, cause, options.revision)
    }
  }
}
