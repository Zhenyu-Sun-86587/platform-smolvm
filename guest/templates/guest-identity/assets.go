package guestidentity

import _ "embed"

//go:embed sandboxctl-guest/SKILL.md
var Skill string

//go:embed link-skill.sh
var LinkSkill string

//go:embed install-agent.sh
var InstallAgent []byte
