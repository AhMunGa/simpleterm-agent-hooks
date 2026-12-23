// Package plugins holds the files that SimpleTerm puts where each coding agent reads its user's
// hooks (internal/setup). None names a version of the program or a folder of this host, so an
// update of the program changes none of them. Codex asks for its user's approval again when a
// byte of its own changes, the manifest included, so the version in it stays as it is.
package plugins

import "embed"

// Files are the files by agent.
//
//go:embed all:claude all:codex grok copilot antigravity opencode
var Files embed.FS
