package apitypes

type TaskOutput struct {
	Stream       string `json:"stream"`
	Data         []byte `json:"data"`
	Start        int64  `json:"start"`
	End          int64  `json:"end"`
	Next         int64  `json:"next"`
	RetainedFrom int64  `json:"retained_from"`
	CommittedTo  int64  `json:"committed_to"`
	Dropped      int64  `json:"dropped"`
	Gap          bool   `json:"gap"`
	Complete     bool   `json:"complete"`
}
