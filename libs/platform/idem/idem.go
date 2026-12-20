// Package idem holds helpers for idempotent request handling.
package idem

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"regexp"
)

const Header = "Idempotency-Key"

var keyPattern = regexp.MustCompile(`^[A-Za-z0-9_\-:.]{8,128}$`)

// ValidKey reports whether k is an acceptable idempotency key.
func ValidKey(k string) bool { return keyPattern.MatchString(k) }

// Hash fingerprints a request payload so that a reused key with a
// different body can be detected.
func Hash(v any) string {
	b, _ := json.Marshal(v)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// KeyFrom returns the idempotency key header of r.
func KeyFrom(r *http.Request) string { return r.Header.Get(Header) }
