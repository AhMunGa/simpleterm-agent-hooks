// Package host tells what the app's Ports and Monitor tools show of a Windows machine. Without it the
// app starts PowerShell for each answer, every five or six seconds while such a tool shows: one to two
// seconds of a processor each time. The lines are those of the app's own PowerShell scripts, so that it
// reads both the same way (README.md, "What a Windows server listens on and does").
package host

import (
	"bufio"
	"encoding/base64"
	"io"
)

const (
	exitOK     = 0
	exitFailed = 1
	exitMisuse = 2
)

// Run is "host ports" or "host stats".
func Run(a []string, w io.Writer) int {
	if len(a) != 1 || a[0] != "ports" && a[0] != "stats" {
		return exitMisuse
	}
	b := bufio.NewWriter(w)
	tell := ports
	if a[0] == "stats" {
		tell = stats
	}
	if !tell(b) || b.Flush() != nil {
		return exitFailed
	}
	return exitOK
}

// word is a name that may hold anything, as Base64 of its UTF-8. "": there is none.
func word(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
