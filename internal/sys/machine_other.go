//go:build !darwin

package sys

func hardwareID() string { return "" }
