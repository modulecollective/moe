//go:build !linux

package scratch

func checkMounts(string) error { return nil }
