//go:build !linux

package vault

func ownerless(string) bool { return false }
