package runtime

import "context"

// ConsoleReader returns bounded chunks from the managed boot console.
type ConsoleReader interface {
	ReadConsole(ctx context.Context, name, incarnation string, after uint64) (ConsolePage, error)
}

type ConsolePage struct {
	Incarnation string `json:"incarnation"`
	Next        uint64 `json:"next"`
	Data        []byte `json:"data"`
	More        bool   `json:"more"`
}
