import type { Client, Mutation, Page } from "./index.js";
export type FilePath = string | Uint8Array;
export type FileOverwrite = "reject" | "replace";
export type FileOperation = "mkdir" | "remove" | "copy" | "rename";
export type FileCapability = FileOperation | "list" | "stat" | "exists" | "realpath" | "read" | "write" | "archive" | "cancel";
export interface FileCapabilities {
    version: 1 | 2;
    desktop_owner?: true;
    operations: FileCapability[];
    max_upload_bytes?: number;
    max_download_bytes?: number;
    max_archive_entries?: number;
    home?: string;
    home_bytes?: string;
}
export interface SavedFileMount {
    path: string;
    path_bytes: string;
    volume_id?: string;
    generation_id?: string;
    filesystem: string;
    reason?: string;
}
export interface FileView {
    source_kind: "live_guest" | "saved_filesystem";
    capture_id?: string;
    view_id?: string;
    captured_at?: string;
    read_only: boolean;
    scope?: string | string[];
    mounts?: SavedFileMount[];
    execution_epoch?: number;
}
export interface FileViewOptions {
    view?: "live" | "saved";
    /** Pin subsequent calls to the immutable view returned by the first saved listing. */
    viewId?: string;
    snapshotId?: string;
    snapshotName?: string;
    signal?: AbortSignal;
}
export interface FileEntry {
    name: string;
    path: string;
    path_bytes: string;
    type: "file" | "directory" | "symlink" | "fifo" | "socket" | "character_device" | "block_device" | "other";
    size: number;
    mode: number;
    modified_at?: string;
}
export type FilePage = Page<FileEntry> & {
    view?: FileView;
};
export type FileTransferState = "running" | "completed" | "cancelled" | "failed" | "outcome_unknown";
export interface FileTransfer {
    id: string;
    state: FileTransferState;
    bytes?: number;
    size?: number;
    sha256?: string;
    items?: {
        path: string;
        path_bytes?: string;
        state: string;
        code?: string;
        file_code?: string;
    }[];
    code?: string;
    file_code?: string;
    message?: string;
    cancel_requested?: boolean;
}
export interface FileMutationOptions {
    overwrite?: FileOverwrite;
    intent?: Mutation;
    revision?: number;
    signal?: AbortSignal;
}
export interface FileWriteOptions extends FileMutationOptions {
    sha256: string;
    /** Optional current SHA-256 for optimistic concurrency on live single-file replace. */
    expectedSha256?: string;
    size?: number;
    follow?: boolean;
    /** Active desktop viewer for publishing a drop to the graphical account. */
    desktopSession?: string;
}
export declare function decodeFilePath(path: string): Uint8Array;
/** Typed v2 file operations. Older Guests retain the existing Client.files resource. */
export declare class FileSystemResource {
    private readonly client;
    constructor(client: Client);
    capabilities(id: string, signal?: AbortSignal): Promise<FileCapabilities>;
    list(id: string, path: FilePath, options?: FileViewOptions & {
        cursor?: string;
        limit?: number;
    }): Promise<FilePage>;
    stat(id: string, path: FilePath, options?: FileViewOptions & {
        follow?: boolean;
    }): Promise<FileEntry>;
    exists(id: string, path: FilePath, options?: FileViewOptions & {
        follow?: boolean;
    }): Promise<boolean>;
    realpath(id: string, path: FilePath, options?: FileViewOptions): Promise<{
        path: string;
        path_bytes: string;
    }>;
    read(id: string, path: FilePath, options?: FileViewOptions & {
        offset?: number;
        length?: number;
    }): Promise<Response>;
    download(id: string, path: FilePath, options?: FileViewOptions): Promise<Response>;
    archive(id: string, path: FilePath, options?: FileViewOptions): Promise<Response>;
    write(id: string, path: FilePath, body: Blob | ReadableStream<Uint8Array>, options: FileWriteOptions): Promise<FileTransfer>;
    upload(id: string, path: FilePath, body: Blob | ReadableStream<Uint8Array>, options: FileWriteOptions): Promise<FileTransfer>;
    uploadArchive(id: string, parent: FilePath, body: Blob | ReadableStream<Uint8Array>, options: FileWriteOptions): Promise<FileTransfer>;
    mkdir(id: string, path: FilePath, options?: FileMutationOptions & {
        recursive?: boolean;
    }): Promise<FileTransfer>;
    remove(id: string, path: FilePath, options?: FileMutationOptions & {
        recursive?: boolean;
    }): Promise<FileTransfer>;
    copy(id: string, path: FilePath, destination: FilePath, options?: FileMutationOptions & {
        recursive?: boolean;
    }): Promise<FileTransfer>;
    rename(id: string, path: FilePath, destination: FilePath, options?: FileMutationOptions): Promise<FileTransfer>;
    transfer(id: string, transferId: string, signal?: AbortSignal): Promise<FileTransfer>;
    cancel(id: string, transferId: string, signal?: AbortSignal): Promise<FileTransfer>;
    listHandoffs(id: string, options?: {
        limit?: number;
        signal?: AbortSignal;
    }): Promise<{
        machine_id: string;
        items: Record<string, unknown>[];
    }>;
    planHandoff(id: string, options?: {
        remotePath?: string;
        localName?: string;
        includeGit?: boolean;
        all?: boolean;
        excludes?: string[];
        signal?: AbortSignal;
    }): Promise<Record<string, unknown>>;
    private transferPath;
    private operate;
    private sendBytes;
}
