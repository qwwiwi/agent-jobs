// Package deploy embeds the service templates that `agent-jobs setup` renders: the systemd user unit
// (Linux) and the launchd agent (macOS). go:embed reaches only its own directory, which is why this
// file lives next to them. scripts/install-linux.sh and the manual launchd steps use the same files.
package deploy

import _ "embed"

// SystemdUnit is systemd/agent-jobs@.service, the user unit template (instance = agent name).
//
//go:embed systemd/agent-jobs@.service
var SystemdUnit string

// LaunchdPlist is launchd/com.agent-jobs.daemon.plist.template with {{AGENT}}, {{BIN}} and {{HOME}}.
//
//go:embed launchd/com.agent-jobs.daemon.plist.template
var LaunchdPlist string
