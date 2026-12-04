package guestidentity

import _ "embed"

//go:embed sandboxctl-guest/SKILL.md
var Skill string

//go:embed sandboxctl-automation/SKILL.md
var AutomationSkill string

//go:embed sandboxctl-desktop/SKILL.md
var DesktopSkill string

//go:embed link-skill.sh
var LinkSkill string

//go:embed install-agent.sh
var InstallAgent []byte

//go:embed clipboard/xclip
var ClipboardXClip []byte

//go:embed clipboard/profile.sh
var ClipboardProfile []byte
