package nodeproto

const SavedFilesPath = Prefix + "/backup/saved-files"

// SavedFileFault recognizes the public, read-only errors safe to forward.
func SavedFileFault(code string) bool {
	switch code {
	case "SAVED_FILE_UNAVAILABLE", "FILE_TYPE", "FILE_TOO_LARGE", "FILE_RANGE":
		return true
	default:
		return false
	}
}
