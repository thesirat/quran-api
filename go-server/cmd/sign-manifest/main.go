// Command sign-manifest produces dist/manifest.json.sig — a base64
// ed25519 signature of dist/manifest.json — using the private key at
// $MANIFEST_PRIVKEY (a PEM file). The runtime verifies via
// internal/manifestsig.Verifier with $MANIFEST_PUBKEY.
//
// Key generation (one-time, keep the private key OFF the build host):
//
//	openssl genpkey -algorithm ed25519 -out manifest_priv.pem
//	openssl pkey -in manifest_priv.pem -pubout -out manifest_pub.pem
//
// In CI, store manifest_priv.pem as a GitHub secret; manifest_pub.pem ships
// in the image / Fly secret config.
package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"os"
)

func main() {
	manifest := flag.String("manifest", "dist/manifest.json", "Path to manifest to sign")
	keyEnv := flag.String("key-env", "MANIFEST_PRIVKEY", "Env var holding the PEM-encoded private key")
	out := flag.String("out", "", "Output path (default: <manifest>.sig)")
	flag.Parse()

	pemBytes := []byte(os.Getenv(*keyEnv))
	if len(pemBytes) == 0 {
		fail("$%s is empty — cannot sign", *keyEnv)
	}
	priv, err := loadPrivateKey(pemBytes)
	if err != nil {
		fail("load private key: %v", err)
	}

	body, err := os.ReadFile(*manifest)
	if err != nil {
		fail("read %s: %v", *manifest, err)
	}
	sig := ed25519.Sign(priv, body)

	target := *out
	if target == "" {
		target = *manifest + ".sig"
	}
	if err := os.WriteFile(target, []byte(base64.StdEncoding.EncodeToString(sig)+"\n"), 0o644); err != nil {
		fail("write %s: %v", target, err)
	}
	fmt.Println("wrote", target)
}

func loadPrivateKey(pemBytes []byte) (ed25519.PrivateKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("no PEM block")
	}
	// PKCS#8 wraps a 64-byte ed25519 secret seed (32 priv + 32 pub) with a
	// short ASN.1 header. Slice off the trailing 64 bytes — same trick as
	// the verifier's pubkey extractor.
	if len(block.Bytes) < ed25519.PrivateKeySize {
		// Some openssl versions emit just the 32-byte seed.
		if len(block.Bytes) >= ed25519.SeedSize {
			seed := block.Bytes[len(block.Bytes)-ed25519.SeedSize:]
			return ed25519.NewKeyFromSeed(seed), nil
		}
		return nil, errors.New("private key too short")
	}
	tail := block.Bytes[len(block.Bytes)-ed25519.PrivateKeySize:]
	return ed25519.PrivateKey(tail), nil
}

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "sign-manifest: "+format+"\n", args...)
	os.Exit(1)
}
