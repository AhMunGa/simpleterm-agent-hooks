package sys

import (
	"os"
	"runtime"
	"strings"
	"sync"
)

// Machine tells this machine from every other one, also from a copy of it and from one that has the same home: its own
// number, and the name it was given (a copied virtual machine often has both of the first, until somebody names it anew).
// "" where nothing tells. Not to be sent: only what is hashed with a secret of this host leaves it.
var Machine = sync.OnceValue(func() string {
	if n := TestEnv("MACHINE"); n != "" {
		return n
	}
	id := hardwareID()
	for _, f := range []string{"/etc/machine-id", "/var/lib/dbus/machine-id", "/etc/hostid"} {
		if id == "" && runtime.GOOS != "windows" {
			id = strings.TrimSpace(Line(f, 1))
		}
	}
	name := ""
	switch {
	case runtime.GOOS == "windows":
		name, _ = os.Hostname()
	case runtime.GOOS == "darwin": // its name goes by the network it is in
	case IsFile("/.dockerenv"), IsFile("/run/.containerenv"): // named anew each time it is made, with the same home
	default:
		name = strings.TrimSpace(Line("/etc/hostname", 1))
	}
	return strings.Trim(id+" "+name, " ")
})
