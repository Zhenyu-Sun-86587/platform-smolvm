// Package brand provides the product name and its terminal artwork.
package brand

import _ "embed"

const (
	Name    = "Pocket"
	Command = "pock"
)

//go:embed terminal-wordmark.txt
var Wordmark string

//go:embed terminal-mark.txt
var Mark string
