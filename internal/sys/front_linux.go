package sys

import (
	"strconv"
	"strings"
)

// Front tells whether process pid has its terminal: it runs, is not stopped, and what is typed there goes to it and not to
// the shell that started it. false where that cannot be told.
func Front(pid int) bool { return frontOf(ProcFS{"/proc"}, pid) }

func frontOf(p ProcFS, pid int) bool {
	s, err := Read(p.file(pid, "stat"))
	if err != nil {
		return false
	}
	// After the command name: state ppid pgrp session tty_nr tpgid ...
	f := strings.Fields(s[strings.LastIndexByte(s, ')')+1:])
	if len(f) < 6 || strings.ContainsAny(f[0], "TtZX") {
		return false
	}
	front, err := strconv.Atoi(f[5])
	return err == nil && front > 0 && f[2] == f[5]
}
