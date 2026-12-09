package identity

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"strings"

	"golang.org/x/crypto/argon2"
)

const (
	argonMemory  = 32 * 1024
	argonTime    = 2
	argonThreads = 1
	saltSize     = 16
	digestSize   = 32
	phcPrefix    = "$argon2id$v=19$m=32768,t=2,p=1$"
)

var phcEncoding = base64.RawStdEncoding.Strict()

func passwordHash(password string) string {
	salt := make([]byte, saltSize)
	rand.Read(salt)
	digest := derivePassword(password, salt)
	return phcPrefix + phcEncoding.EncodeToString(salt) + "$" + phcEncoding.EncodeToString(digest)
}

func derivePassword(password string, salt []byte) []byte {
	return argon2.IDKey([]byte(password), salt, argonTime, argonMemory, argonThreads, digestSize)
}

func verifyPassword(password, stored string) (valid, upgrade bool) {
	if data, ok := strings.CutPrefix(stored, phcPrefix); ok {
		saltText, digestText, ok := strings.Cut(data, "$")
		if ok && len(saltText) == phcEncoding.EncodedLen(saltSize) && len(digestText) == phcEncoding.EncodedLen(digestSize) {
			salt, saltErr := phcEncoding.DecodeString(saltText)
			digest, digestErr := phcEncoding.DecodeString(digestText)
			if saltErr == nil && digestErr == nil {
				return subtle.ConstantTimeCompare(digest, derivePassword(password, salt)) == 1, false
			}
		}
	}
	// Spend the same Argon2 work for unknown users and legacy SHA-256 records.
	derivePassword(password, make([]byte, saltSize))
	if data, ok := strings.CutPrefix(stored, "pbkdf2-sha256$600000$"); ok {
		saltText, digestText, ok := strings.Cut(data, "$")
		if ok && len(saltText) == 2*saltSize && len(digestText) == 2*digestSize {
			salt, saltErr := hex.DecodeString(saltText)
			digest, digestErr := hex.DecodeString(digestText)
			if saltErr == nil && digestErr == nil {
				derived, _ := pbkdf2.Key(sha256.New, password, salt, 600_000, digestSize)
				return subtle.ConstantTimeCompare(digest, derived) == 1, true
			}
		}
	}
	if len(stored) != 2*digestSize {
		return false, false
	}
	expected, err := hex.DecodeString(stored)
	digest := sha256.Sum256([]byte(password))
	return err == nil && subtle.ConstantTimeCompare(digest[:], expected) == 1, true
}
