import type { FileOverwrite, FilePath, FileSystemResource, FileTransfer } from "../../../../sdk/typescript/src/files"
import type { Mutation } from "../../../../sdk/typescript/src/index"
import { decodeFilePath } from "../../../../sdk/typescript/src/files"
import { fileDigest } from "./digest"

export interface DroppedNode {
  name: string
  file?: File
  children?: DroppedNode[]
}

export interface FileDropTarget {
  /** The actual open filesystem directory, obtained from the Desktop file manager. */
  directory?: FilePath
  /** The Guest home returned by the authenticated files capability endpoint. */
  home?: FilePath
}

const encoder = new TextEncoder()
const decoder = new TextDecoder()
const blockSize = 512

export function entryPath(entry: { path: string; path_bytes?: string }): FilePath {
  return entry.path_bytes ? decodeFilePath(entry.path_bytes) : entry.path
}

export function pathLabel(path: FilePath) { return typeof path === "string" ? path : decoder.decode(path) }

export function filePathKey(path: FilePath) { return String(typeof path === "string" ? encoder.encode(path) : path) }

function lastPathSeparator(path: Uint8Array) { return path.lastIndexOf(47) }

export function fileBasename(path: FilePath): FilePath {
  if (typeof path === "string") return path.slice(path.lastIndexOf("/") + 1)
  return path.slice(lastPathSeparator(path) + 1)
}

export function fileParent(path: FilePath): FilePath {
  if (typeof path === "string") return path.slice(0, path.lastIndexOf("/")) || "/"
  return path.slice(0, Math.max(1, lastPathSeparator(path)))
}

export function fileChild(parent: FilePath, name: FilePath): FilePath {
  if (typeof parent === "string" && typeof name === "string") return parent.replace(/\/$/, "") + "/" + name
  const directory = typeof parent === "string" ? encoder.encode(parent) : parent
  const child = typeof name === "string" ? encoder.encode(name) : name
  const separator = directory.at(-1) === 47 ? 0 : 1
  const joined = new Uint8Array(directory.length + separator + child.length)
  joined.set(directory)
  if (separator) joined[directory.length] = 47
  joined.set(child, directory.length + separator)
  return joined
}

export function validFileName(name: string) {
  return name !== "." && name !== ".." && name !== "" && !/[\/\0]/.test(name) && encoder.encode(name).length <= 255
}

function childItems(reader: FileSystemDirectoryReader): Promise<FileSystemEntry[]> {
  return new Promise((resolve, reject) => reader.readEntries(resolve, reject))
}

async function readEntry(entry: FileSystemEntry, signal: AbortSignal, take: () => void, depth = 1): Promise<DroppedNode> {
  signal.throwIfAborted()
  if (depth > 64 || !validFileName(entry.name)) throw new Error("The dropped directory contains an unsupported path.")
  take()
  if (entry.isFile) {
    const file = await new Promise<File>((resolve, reject) => (entry as FileSystemFileEntry).file(resolve, reject))
    return { name: entry.name, file }
  }
  const reader = (entry as FileSystemDirectoryEntry).createReader()
  const children: DroppedNode[] = []
  for (;;) {
    signal.throwIfAborted()
    const batch = await childItems(reader)
    if (!batch.length) return { name: entry.name, children }
    for (const next of batch) children.push(await readEntry(next, signal, take, depth + 1))
  }
}

/** Capture DataTransfer items synchronously while the browser still grants access. */
export function captureDrop(data: DataTransfer) {
  const roots = Array.from(data.items)
    .filter(item => item.kind === "file")
    .map(item => item.webkitGetAsEntry?.() ?? item.getAsFile())
    .filter((item): item is FileSystemEntry | File => item !== null)
  const fallback = Array.from(data.files)
  return async (signal: AbortSignal, maxEntries = 16384) => {
    let count = 0
    const take = () => {
      if (++count > maxEntries) throw new Error("The dropped directory exceeds the Guest entry limit.")
    }
    const nodes: DroppedNode[] = []
    for (const root of roots.length ? roots : fallback) {
      signal.throwIfAborted()
      if (root instanceof File) {
        take()
        nodes.push({ name: root.name, file: root })
      } else {
        nodes.push(await readEntry(root, signal, take))
      }
    }
    return nodes
  }
}

function field(header: Uint8Array, offset: number, size: number, value: string) {
  const bytes = encoder.encode(value)
  if (bytes.length > size) throw new Error("A directory archive header is too long.")
  header.set(bytes, offset)
}

function tarHeader(name: string, type: "0" | "5" | "x", size = 0, mtime = 0): ArrayBuffer {
  const header = new Uint8Array(blockSize)
  const octal = (offset: number, length: number, value: number) =>
    field(header, offset, length, value.toString(8).padStart(length - 1, "0") + "\0")
  field(header, 0, 100, name)
  octal(100, 8, type === "5" ? 0o755 : 0o644)
  octal(108, 8, 0)
  octal(116, 8, 0)
  octal(124, 12, size)
  octal(136, 12, mtime)
  header.fill(32, 148, 156)
  field(header, 156, 1, type)
  field(header, 257, 6, "ustar\0")
  field(header, 263, 2, "00")
  const sum = header.reduce((total, value) => total + value, 0)
  field(header, 148, 8, sum.toString(8).padStart(6, "0") + "\0 ")
  return header.buffer
}

function padding(size: number) { return new Uint8Array((blockSize - size % blockSize) % blockSize) }

function paxPath(path: string) {
  const value = " path=" + path + "\n"
  const length = encoder.encode(value).length
  let total = length + 1
  while (total !== length + String(total).length) total = length + String(total).length
  return new Blob([String(total), value])
}

export function archiveDrop(node: DroppedNode, maxBytes = 4 * 1024 ** 3, maxEntries = 16384): Blob {
  const parts: BlobPart[] = []
  let used = 2 * blockSize
  let count = 0
  function add(item: DroppedNode, parent: string, depth: number) {
    const name = parent + item.name
    const nameBytes = encoder.encode(name)
    if (!validFileName(item.name) || nameBytes.length > 4096 || depth > 64 ||
        Boolean(item.file) === Boolean(item.children) || ++count > maxEntries) {
      throw new Error("The directory has an invalid path or exceeds the Guest entry limit.")
    }
    let headerName = name
    if (nameBytes.length > 100 || nameBytes.some(byte => byte >= 128)) {
      const pax = paxPath(name)
      used += blockSize + pax.size + padding(pax.size).byteLength
      parts.push(tarHeader("PaxHeader", "x", pax.size), pax, padding(pax.size))
      headerName = "pax-entry"
    }
    const size = item.file?.size ?? 0
    used += blockSize + size + padding(size).byteLength
    if (used > maxBytes) throw new Error("The directory archive exceeds the Guest upload limit.")
    const mtime = Math.max(0, Math.floor((item.file?.lastModified ?? Date.now()) / 1000))
    parts.push(tarHeader(headerName, item.file ? "0" : "5", size, mtime))
    if (item.file) parts.push(item.file, padding(size))
    else for (const child of item.children ?? []) add(child, name + "/", depth + 1)
  }
  add(node, "", 1)
  parts.push(new Uint8Array(2 * blockSize))
  return new Blob(parts, { type: "application/x-tar" })
}

export interface FileDropOptions {
  overwrite?: FileOverwrite
  maxBytes?: number
  maxEntries?: number
  desktopSession?: string
  revision?: number
  signal: AbortSignal
  intent: Mutation
  dispatched?: () => void
}

/** M09 desktop drop can use this same per-root upload and receipt contract. */
export async function uploadDrop(fs: FileSystemResource, machine: string, target: FileDropTarget,
  node: DroppedNode, options: FileDropOptions): Promise<FileTransfer> {
  const directory = target.directory ?? target.home
  if (directory === undefined) throw new Error("The Guest file manager directory and home are unavailable.")
  if (!validFileName(node.name)) throw new Error("Choose a valid Guest filename.")
  const body = node.file ?? archiveDrop(node, options.maxBytes, options.maxEntries)
  if (options.maxBytes !== undefined && body.size > options.maxBytes) {
    throw new Error("The selected file exceeds the Guest upload limit.")
  }
  const sha256 = await fileDigest(body, options.signal)
  options.signal.throwIfAborted()
  const request = { ...options, sha256 }
  options.dispatched?.()
  const receipt = node.file
    ? await fs.write(machine, fileChild(directory, node.name), body, request)
    : await fs.uploadArchive(machine, directory, body, request)
  if (receipt.state === "completed" && (receipt.sha256 !== sha256 || receipt.bytes !== body.size)) {
    throw new Error("The upload receipt did not match the submitted file. Check the saved bytes before writing again.")
  }
  return receipt
}
