package agentauth

import _ "embed"

// GuestScript runs as the sandbox user; stdin carries the private payload.
//
//go:embed materialize.py
var GuestScript string

func Paths(provider string) []string {
	root := "/home/sandbox/"
	switch provider {
	case Codex:
		return []string{root + ".codex/auth.json"}
	case Claude:
		return []string{root + ".claude/.credentials.json", root + ".claude.json", root + ".claude/settings.json"}
	case Google:
		return []string{root + ".gemini/antigravity/oauth_creds.json", root + ".gemini/antigravity-cli/antigravity-oauth-token"}
	}
	return nil
}
