package security

import (
	"strings"
	"testing"
)

func BenchmarkArgon2IDDefaults(b *testing.B) {
	hasher := NewArgon2IDHasher()
	value := strings.Repeat("x", 16)

	b.Run("hash", func(b *testing.B) {
		b.ReportAllocs()

		for b.Loop() {
			if _, err := hasher.Hash(value); err != nil {
				b.Error("Argon2id hashing failed")

				return
			}
		}
	})
	b.Run("compare", func(b *testing.B) {
		stored, err := hasher.Hash(value)
		if err != nil {
			b.Error("Argon2id setup failed")

			return
		}
		b.ReportAllocs()

		for b.Loop() {
			if err := hasher.Compare(stored, value); err != nil {
				b.Error("Argon2id comparison failed")

				return
			}
		}
	})
}
