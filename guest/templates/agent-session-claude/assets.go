package claudeassets

import "embed"

//go:embed bridge.mjs package.json package-lock.json
var Files embed.FS
