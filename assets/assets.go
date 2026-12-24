// Package assets embeds the templates shipped inside the binary: prompts, owner rules, the project card
// template and example, and the browser check script jobs get a copy of. The names inside Templates are
// relative to this directory (prompts/kind-fix.md, rules/owner.md, cards/template.md,
// scripts/ui-check.mjs); go:embed reaches only its own directory, which is why the files live here.
// The agent-jobs skill is not embedded: it ships as a file (skills/agent-jobs/SKILL.md, where the plugin
// format expects it).
package assets

import "embed"

// Templates holds prompts/*.md, rules/*.md, cards/*.md and scripts/ui-check.mjs.
//
//go:embed prompts/*.md rules/*.md cards/*.md scripts/ui-check.mjs
var Templates embed.FS
