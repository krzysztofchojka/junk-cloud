package vault

import "syscall"

// ownerless: system plików bez właścicieli plików (exFAT, FAT, NTFS, FUSE).
func ownerless(path string) bool {
	var s syscall.Statfs_t
	if syscall.Statfs(path, &s) != nil {
		return false
	}
	switch uint32(s.Type) {
	case 0x2011bab0, 0x4d44, 0x5346544e, 0x7366746e, 0x65735546:
		return true
	}
	return false
}
