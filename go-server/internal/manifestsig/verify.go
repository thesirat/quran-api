// Package manifestsig provides optional sigstore-style signature
// verification for the corpus manifest.json. The verification is wired
// from main via db.VerifyManifestSignature; if MANIFEST_PUBKEY isn't set,
// the hook is left nil and Open skips the check (backward compatible).
//
// We deliberately avoid the heavy `sigstore-go` SDK here. The signature
// format is plain ed25519: the build tool (cmd/sign-manifest) writes
// dist/manifest.json.sig containing a base64 ed25519 signature of the
// canonical manifest bytes. Verification is ~30 LoC and adds no transitive
// deps. A future move to full Cosign keyless OIDC verification can swap
// out this implementation behind the same db.VerifyManifestSignature hook.
package manifestsig

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
)

// LoadPublicKey reads an ed25519 public key from PEM bytes (the form
// emitted by `openssl genpkey -algorithm ed25519` + `openssl pkey -pubout`).
func LoadPublicKey(pemBytes []byte) (ed25519.PublicKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("manifestsig: no PEM block in pubkey")
	}
	// PKIX SubjectPublicKeyInfo wraps a 32-byte ed25519 key with a 12-byte
	// ASN.1 prefix. Extract by suffix instead of pulling in crypto/x509:
	// keeps the dep set tiny.
	if len(block.Bytes) < ed25519.PublicKeySize {
		return nil, errors.New("manifestsig: pubkey too short")
	}
	return ed25519.PublicKey(block.Bytes[len(block.Bytes)-ed25519.PublicKeySize:]), nil
}

// Verifier returns a function suitable for db.VerifyManifestSignature.
// On call, it reads <manifest>.sig (base64-encoded ed25519 signature) and
// verifies it against the manifest bytes using pubKey.
func Verifier(pubKey ed25519.PublicKey) func(manifestPath string) error {
	return func(manifestPath string) error {
		manifest, err := os.ReadFile(manifestPath)
		if err != nil {
			return fmt.Errorf("read manifest: %w", err)
		}
		sigPath := manifestPath + ".sig"
		sigB64, err := os.ReadFile(sigPath)
		if err != nil {
			return fmt.Errorf("read signature %s: %w", sigPath, err)
		}
		sig, err := base64.StdEncoding.DecodeString(string(trimWhitespace(sigB64)))
		if err != nil {
			return fmt.Errorf("decode signature: %w", err)
		}
		if !ed25519.Verify(pubKey, manifest, sig) {
			return errors.New("signature does not match manifest (corpus tampered with or wrong key)")
		}
		return nil
	}
}

func trimWhitespace(b []byte) []byte {
	start, end := 0, len(b)
	for start < end {
		c := b[start]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			start++
			continue
		}
		break
	}
	for end > start {
		c := b[end-1]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			end--
			continue
		}
		break
	}
	return b[start:end]
}
