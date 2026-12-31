package sys

const (
	offPgid  = 564
	offTpgid = 576
	statStop = 4 // SSTOP
)

// Front tells whether process pid has its terminal: it runs, is not stopped, and what is typed there goes to it and not to
// the shell that started it. false where that cannot be told.
func Front(pid int) bool {
	b := one(pid)
	return b != nil && b[offStat] != statStop && b[offStat] != statZombie && le32(b, offTdev) != -1 &&
		le32(b, offTpgid) > 0 && le32(b, offPgid) == le32(b, offTpgid)
}
