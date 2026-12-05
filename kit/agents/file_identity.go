package agents

import (
	"os"
	"slices"
	"syscall"
)

// FileIdentitySet tracks filesystem objects across different path spellings.
// Its zero value is ready to use.
type FileIdentitySet struct {
	unix  map[[2]uint64]struct{}
	other []os.FileInfo
}

func unixFileIdentity(info os.FileInfo) ([2]uint64, bool) {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		return [2]uint64{uint64(stat.Dev), uint64(stat.Ino)}, true
	}
	return [2]uint64{}, false
}

// Contains reports whether the set already contains the file's identity.
func (s *FileIdentitySet) Contains(info os.FileInfo) bool {
	if id, ok := unixFileIdentity(info); ok {
		_, found := s.unix[id]
		return found
	}
	return slices.ContainsFunc(s.other, func(old os.FileInfo) bool { return os.SameFile(old, info) })
}

// Add records the file's identity and reports whether it was new.
func (s *FileIdentitySet) Add(info os.FileInfo) bool {
	if id, ok := unixFileIdentity(info); ok {
		if _, exists := s.unix[id]; exists {
			return false
		}
		if s.unix == nil {
			s.unix = make(map[[2]uint64]struct{})
		}
		s.unix[id] = struct{}{}
		return true
	}
	if s.Contains(info) {
		return false
	}
	s.other = append(s.other, info)
	return true
}
