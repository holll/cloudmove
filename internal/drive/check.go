package drive

import (
	"encoding/hex"
	"path"
	"strings"
)

// HTTPClass keeps rate limits and authentication challenges out of automatic
// network retries. A nil class means the failure needs manual investigation.
func HTTPClass(status int) error {
	switch status {
	case 401, 403, 429:
		return ErrAuth
	case 408, 500, 502, 503, 504:
		return ErrTemporary
	}
	return nil
}

// SameSource only authorizes a single regular file with an exact stable ID
// and a full provider digest. Callers must use the freshly resolved ID.
func SameSource(p string, expected, got File, algorithm string) bool {
	if !path.IsAbs(p) || path.Clean(p) != p || p == "/" || strings.ContainsAny(p, "\\\x00\r\n") || expected.Dir || got.Dir || expected.ID == "" || expected.ID == "0" || expected.ID != got.ID || expected.Name != path.Base(p) || expected.Name != got.Name || expected.Size < 0 || expected.Size != got.Size {
		return false
	}
	if algorithm != "sha1" && algorithm != "gcid" {
		return false
	}
	sum := expected.Hashes[algorithm]
	if len(sum) != 40 || !strings.EqualFold(sum, got.Hashes[algorithm]) {
		return false
	}
	_, err := hex.DecodeString(sum)
	return err == nil
}
