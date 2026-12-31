//go:build !windows

package tabid

func consoleTyping(int) Typing { return nil }
