package handoff

import "time"

const (
	// Capability is advertised by Guest Agents supporting incremental workspace handoff.
	Capability = "system-workspace-handoff-v1"

	// ChunkThreshold is the minimum file size that uses FastCDC chunking (256 KiB).
	ChunkThreshold = 256 * 1024
	CDCMinChunk    = 16 * 1024
	CDCAvgChunk    = 64 * 1024
	CDCMaxChunk    = 256 * 1024

	MaxEntries = 200_000
	MaxBytes   = 4 << 30 // 4 GiB
	MaxDepth   = 64
)

type ChunkRef struct {
	Offset uint64 `json:"offset"`
	Size   uint32 `json:"size"`
	SHA256 string `json:"sha256"`
}

type TreeEntry struct {
	Path    string     `json:"path"`
	Kind    string     `json:"kind"` // "file" | "dir" | "symlink"
	Mode    uint32     `json:"mode"`
	Size    uint64     `json:"size"`
	MtimeNS int64      `json:"mtime_ns"`
	SHA256  string     `json:"sha256,omitempty"`
	Target  string     `json:"target,omitempty"`
	Chunks  []ChunkRef `json:"chunks,omitempty"`
}

type TreeSnapshot struct {
	Root    string      `json:"root"`
	Exists  bool        `json:"exists"`
	Entries []TreeEntry `json:"entries"`
}

type ApplyPlan struct {
	Root          string    `json:"root"`
	Owner         string    `json:"owner,omitempty"`
	CreateParents bool      `json:"create_parents,omitempty"`
	Ops           []ApplyOp `json:"ops"`
}

type ApplyOp struct {
	Op         string          `json:"op"` // mkdir | put_file | copy_local | assemble_chunks | symlink | chmod | delete
	Path       string          `json:"path"`
	SourcePath string          `json:"source_path,omitempty"`
	Mode       uint32          `json:"mode,omitempty"`
	Size       uint64          `json:"size,omitempty"`
	SHA256     string          `json:"sha256,omitempty"`
	Target     string          `json:"target,omitempty"`
	Chunks     []AssembleChunk `json:"chunks,omitempty"`
}

type AssembleChunk struct {
	Source     string `json:"source"` // "remote" | "stream"
	SourcePath string `json:"source_path,omitempty"`
	Offset     uint64 `json:"offset,omitempty"`
	Size       uint32 `json:"size"`
	SHA256     string `json:"sha256"`
}

type FetchBlob struct {
	Path   string `json:"path"`
	Offset uint64 `json:"offset"`
	Size   uint64 `json:"size"`
	SHA256 string `json:"sha256"`
}

type ApplyReceipt struct {
	Root             string `json:"root"`
	AppliedOps       int    `json:"applied_ops"`
	FilesWritten     int    `json:"files_written"`
	FilesCopiedLocal int    `json:"files_copied_local"`
	ChunksReused     int    `json:"chunks_reused"`
	ChunksStreamed   int    `json:"chunks_streamed"`
	DirsCreated      int    `json:"dirs_created"`
	SymlinksWritten  int    `json:"symlinks_written"`
	Deleted          int    `json:"deleted"`
	BytesReceived    uint64 `json:"bytes_received"`
	StreamSHA256     string `json:"stream_sha256"`
}

type ScanOptions struct {
	IncludeGit bool     `json:"include_git"`
	All        bool     `json:"all"`
	Excludes   []string `json:"excludes,omitempty"`
	CachePath  string   `json:"-"`
}

type Conflict struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

type DiffEntry struct {
	Path   string `json:"path"`
	Action string `json:"action"` // add | modify | delete | chmod | symlink | copy_local | conflict
	Size   uint64 `json:"size,omitempty"`
}

type ReconcileSummary struct {
	Added            int    `json:"added"`
	Modified         int    `json:"modified"`
	Deleted          int    `json:"deleted"`
	CopiedLocal      int    `json:"copied_local"`
	Unchanged        int    `json:"unchanged"`
	ChunksReused     int    `json:"chunks_reused"`
	ChunksToTransfer int    `json:"chunks_to_transfer"`
	BytesToTransfer  uint64 `json:"bytes_to_transfer"`
	TotalBytes       uint64 `json:"total_bytes"`
}

type ReconcileResult struct {
	Plan            ApplyPlan        `json:"plan"`
	NeedBlobs       []FetchBlob      `json:"need_blobs,omitempty"`
	Conflicts       []Conflict       `json:"conflicts,omitempty"`
	Changes         []DiffEntry      `json:"changes,omitempty"`
	Summary         ReconcileSummary `json:"summary"`
	NeedsRootCreate bool             `json:"needs_root_create,omitempty"`
	NextBase        TreeSnapshot     `json:"-"`
}

type Record struct {
	ID            string    `json:"handoff_id"`
	MachineID     string    `json:"machine_id"`
	Direction     string    `json:"direction"` // "handoff" | "handback"
	RemotePath    string    `json:"remote_path"`
	LocalName     string    `json:"local_name,omitempty"`
	StreamSHA256  string    `json:"stream_sha256,omitempty"`
	FileCount     int       `json:"file_count"`
	TransferBytes int64     `json:"transfer_bytes"`
	GitHead       string    `json:"git_head,omitempty"`
	CreatedBy     string    `json:"created_by,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
}
