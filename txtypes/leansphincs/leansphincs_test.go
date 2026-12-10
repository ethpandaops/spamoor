package leansphincs

import (
	"bytes"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The vectors in testdata are copied verbatim from crates/lean_sphincs/tests/lean_sphincs/
// of leanEthereum/leanVM at bindings-v0.23.0-beta.3 (commit c61a17c4349fc810cb3715cf6d7ae71a871da365).
//
// known_answer.hex: seed S[i] = byte(37*i + 11), message m[i] = byte(7*i + 3);
// line 1 is the 36-byte public key, line 2 is the 5646-byte signature.
func knownSeed() []byte {
	seed := make([]byte, SeedSize)
	for i := range seed {
		seed[i] = byte(37*i + 11)
	}

	return seed
}

func knownMessage() []byte {
	msg := make([]byte, MessageSize)
	for i := range msg {
		msg[i] = byte(7*i + 3)
	}

	return msg
}

func mustDecodeHex(t *testing.T, s string) []byte {
	t.Helper()

	raw, err := hex.DecodeString(strings.TrimSpace(s))
	if err != nil {
		t.Fatalf("decode hex: %v", err)
	}

	return raw
}

// TestKnownAnswer checks key generation, signing, and verification byte-for-byte
// against leanVM@bindings-v0.23.0-beta.3 known_answer.hex.
func TestKnownAnswer(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "known_answer.hex"))
	if err != nil {
		t.Fatal(err)
	}

	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("known_answer.hex has %d lines, want 2", len(lines))
	}

	wantPK := mustDecodeHex(t, lines[0])
	wantSig := mustDecodeHex(t, lines[1])

	key, err := NewKey(knownSeed())
	if err != nil {
		t.Fatal(err)
	}

	pk := key.PublicKey()
	if !bytes.Equal(pk[:], wantPK) {
		t.Fatalf("public key %x, want %x", pk, wantPK)
	}

	msg := knownMessage()

	sig, err := key.Sign(msg)
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(sig, wantSig) {
		t.Fatalf("signature differs from known_answer.hex (first bytes %x, want %x)", sig[:18], wantSig[:18])
	}

	if !Verify(pk[:], msg, sig) {
		t.Fatal("known_answer signature does not verify")
	}
}

// TestKnownAnswerRejects checks that Verify rejects all 21 negative vectors from
// leanVM@bindings-v0.23.0-beta.3 known_answer_rejects.hex (single-bit flips across
// every section plus forged off-by-one target-sum signatures).
func TestKnownAnswerRejects(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "known_answer_rejects.hex"))
	if err != nil {
		t.Fatal(err)
	}

	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 21 {
		t.Fatalf("known_answer_rejects.hex has %d lines, want 21", len(lines))
	}

	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) != 4 {
			t.Fatalf("unexpected line format: %q", line)
		}

		name := fields[0]
		pk := mustDecodeHex(t, fields[1])
		msg := mustDecodeHex(t, fields[2])
		sig := mustDecodeHex(t, fields[3])

		t.Run(name, func(t *testing.T) {
			if Verify(pk, msg, sig) {
				t.Fatalf("Verify accepted negative vector %s", name)
			}
		})
	}
}

// TestInvalidSizes checks that wrong-length seeds, messages, keys, and signatures are rejected.
func TestInvalidSizes(t *testing.T) {
	if _, err := NewKey(make([]byte, SeedSize-1)); err != ErrSeedSize {
		t.Fatalf("short seed error = %v, want ErrSeedSize", err)
	}

	if _, err := NewKey(make([]byte, SeedSize+1)); err != ErrSeedSize {
		t.Fatalf("long seed error = %v, want ErrSeedSize", err)
	}

	key, err := NewKey(bytes.Repeat([]byte{0x42}, SeedSize))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := key.Sign(make([]byte, MessageSize-1)); err != ErrMessageSize {
		t.Fatalf("short message error = %v, want ErrMessageSize", err)
	}

	if _, err := key.Sign(make([]byte, MessageSize+1)); err != ErrMessageSize {
		t.Fatalf("long message error = %v, want ErrMessageSize", err)
	}

	msg := bytes.Repeat([]byte{0x17}, MessageSize)

	sig, err := key.Sign(msg)
	if err != nil {
		t.Fatal(err)
	}

	pk := key.PublicKey()
	if !Verify(pk[:], msg, sig) {
		t.Fatal("fresh signature does not verify")
	}

	wrongMsg := bytes.Clone(msg)
	wrongMsg[MessageSize-1] ^= 0x01

	wrongSeed, wrongRoot := pk, pk
	wrongSeed[0] ^= 0x01
	wrongRoot[PublicKeySize-1] ^= 0x01

	rejected := map[string]bool{
		"wrong message":     Verify(pk[:], wrongMsg, sig),
		"wrong PK.seed":     Verify(wrongSeed[:], msg, sig),
		"wrong PK.root":     Verify(wrongRoot[:], msg, sig),
		"short signature":   Verify(pk[:], msg, sig[:SignatureSize-1]),
		"long signature":    Verify(pk[:], msg, append(bytes.Clone(sig), 0)),
		"short message":     Verify(pk[:], msg[:MessageSize-1], sig),
		"short public key":  Verify(pk[:PublicKeySize-1], msg, sig),
		"other key's proof": Verify(pk[:], msg, mustSign(t, bytes.Repeat([]byte{0x43}, SeedSize), msg)),
	}

	for name, verified := range rejected {
		if verified {
			t.Errorf("verification accepts a %s", name)
		}
	}
}

func mustSign(t *testing.T, seed, msg []byte) []byte {
	t.Helper()

	key, err := NewKey(seed)
	if err != nil {
		t.Fatal(err)
	}

	sig, err := key.Sign(msg)
	if err != nil {
		t.Fatal(err)
	}

	return sig
}

func TestSizes(t *testing.T) {
	if SignatureSize != 5646 || PublicKeySize != 36 || MessageSize != 36 || SeedSize != 32 {
		t.Fatalf("sizes are sig=%d pk=%d msg=%d seed=%d, want 5646/36/36/32",
			SignatureSize, PublicKeySize, MessageSize, SeedSize)
	}
}

func BenchmarkNewKey(b *testing.B) {
	seed := bytes.Repeat([]byte{0x42}, SeedSize)

	for b.Loop() {
		if _, err := NewKey(seed); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSign(b *testing.B) {
	key, err := NewKey(bytes.Repeat([]byte{0x42}, SeedSize))
	if err != nil {
		b.Fatal(err)
	}

	msg := make([]byte, MessageSize)

	for b.Loop() {
		msg[0]++

		if _, err := key.Sign(msg); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkVerify(b *testing.B) {
	key, err := NewKey(bytes.Repeat([]byte{0x42}, SeedSize))
	if err != nil {
		b.Fatal(err)
	}

	msg := make([]byte, MessageSize)

	sig, err := key.Sign(msg)
	if err != nil {
		b.Fatal(err)
	}

	pk := key.PublicKey()

	for b.Loop() {
		if !Verify(pk[:], msg, sig) {
			b.Fatal("signature does not verify")
		}
	}
}
