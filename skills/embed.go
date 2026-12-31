package skills

import (
	_ "embed"
	"strings"
)

//go:embed ionmux/SKILL.md
var rawIonmuxSkillMD string

// IonmuxSkillMD is the canonical Agent Skill (SKILL.md) bundled into the
// ionmux binary with normalized LF line endings so `ionmux skill install` works
// consistently on macOS, Linux, and Windows checkouts.
var IonmuxSkillMD = strings.ReplaceAll(rawIonmuxSkillMD, "\r\n", "\n")
