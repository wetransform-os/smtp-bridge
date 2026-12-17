package bridge

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"slices"
)

// Fingerprint returns the first 8 hex characters of the SHA-256 of secret.
func Fingerprint(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])[:8]
}

// HashMessage hashes sender, sorted recipients and raw message with
// length-prefixed fields, so field boundaries are unambiguous.
func HashMessage(from string, rcpts []string, raw []byte) [32]byte {
	sorted := slices.Clone(rcpts)
	slices.Sort(sorted)

	h := sha256.New()
	write := func(b []byte) {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(b)))
		h.Write(n[:])
		h.Write(b)
	}
	write([]byte(from))
	var count [8]byte
	binary.BigEndian.PutUint64(count[:], uint64(len(sorted)))
	h.Write(count[:])
	for _, r := range sorted {
		write([]byte(r))
	}
	write(raw)

	var out [32]byte
	h.Sum(out[:0])
	return out
}
