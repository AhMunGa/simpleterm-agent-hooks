package hook

type openCode struct{}

// A child session's request comes from that session (SubParSession).
func (openCode) asks(*Hook) []subAsker { return nil }

func (openCode) watch(h *Hook) Watch {
	pid, _ := agentPid()
	return Watch{Pid: pid, At: h.Start}
}

// Its bridge tells of every answer.
func (openCode) window(*Hook, *Watch) window { return noWindow() }

func (openCode) ends(h *Hook) ending {
	switch h.Event {
	case "FormEnd", "ReqEnd":
		if r := cleanID(h.ReqIn); r != "" {
			return ending{what: endRequest, out: "terminal", req: r}
		}
		return ending{}
	case "PostToolUse", "PostToolUseFailure":
		return ending{}
	}
	return endsUsual(h)
}

func (openCode) handed(h *Hook) string { return "r " + h.ReqIn }

func (openCode) doing(*Hook, string, int) (string, int64) { return "", 0 }
