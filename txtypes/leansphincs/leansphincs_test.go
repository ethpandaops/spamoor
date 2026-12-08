package leansphincs

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"gopkg.in/yaml.v3"
)

// The vectors in testdata are the key_gen and sign cases of ethereum/EthLib at
// f0e41b61ed6349f7ae35e8a4528c7da847bf27a8 (tests/cryptography/sphincs, CC0). The
// known_answer cases are the output of an independent implementation.
type vector struct {
	Input struct {
		Seed    string `yaml:"seed"`
		Message string `yaml:"message"`
	} `yaml:"input"`
	Output *string `yaml:"output"`
}

func loadVectors(t *testing.T, pattern string) map[string]vector {
	t.Helper()

	files, err := filepath.Glob(filepath.Join("testdata", pattern))
	if err != nil || len(files) == 0 {
		t.Fatalf("no vectors match %q: %v", pattern, err)
	}

	vectors := make(map[string]vector, len(files))

	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}

		var v vector
		if err := yaml.Unmarshal(raw, &v); err != nil {
			t.Fatalf("%s: %v", file, err)
		}

		vectors[filepath.Base(file)] = v
	}

	return vectors
}

func TestKeyGenVectors(t *testing.T) {
	for name, v := range loadVectors(t, "key_gen_*.yaml") {
		t.Run(name, func(t *testing.T) {
			key, err := NewKey(hexutil.MustDecode(v.Input.Seed))
			if v.Output == nil {
				if err == nil {
					t.Fatal("expected the seed to be rejected")
				}

				return
			}

			if err != nil {
				t.Fatal(err)
			}

			pk := key.PublicKey()
			if want := hexutil.MustDecode(*v.Output); !bytes.Equal(pk[:], want) {
				t.Fatalf("public key %x, want %x", pk, want)
			}
		})
	}
}

func TestSignVectors(t *testing.T) {
	for name, v := range loadVectors(t, "sign_*.yaml") {
		t.Run(name, func(t *testing.T) {
			msg := hexutil.MustDecode(v.Input.Message)

			key, err := NewKey(hexutil.MustDecode(v.Input.Seed))
			if err != nil {
				if v.Output != nil {
					t.Fatal(err)
				}

				return
			}

			sig, err := key.Sign(msg)
			if v.Output == nil {
				if err == nil {
					t.Fatal("expected the message to be rejected")
				}

				return
			}

			if err != nil {
				t.Fatal(err)
			}

			if want := hexutil.MustDecode(*v.Output); !bytes.Equal(sig, want) {
				t.Fatalf("signature differs from the vector (first bytes %x, want %x)", sig[:16], want[:16])
			}

			pk := key.PublicKey()
			if !Verify(pk[:], msg, sig) {
				t.Fatal("the vector's signature does not verify")
			}
		})
	}
}

// TestVerifyRejects mutates a valid signature in every part of its layout, and checks
// that verification refuses each mutation and every input of the wrong length.
func TestVerifyRejects(t *testing.T) {
	seed := bytes.Repeat([]byte{0x42}, SeedSize)
	msg := bytes.Repeat([]byte{0x17}, MessageSize)

	key, err := NewKey(seed)
	if err != nil {
		t.Fatal(err)
	}

	sig, err := key.Sign(msg)
	if err != nil {
		t.Fatal(err)
	}

	pk := key.PublicKey()
	if !Verify(pk[:], msg, sig) {
		t.Fatal("a fresh signature does not verify")
	}

	layer := counterSize + chains*n
	offsets := map[string]int{
		"randomizer":         0,
		"fors secret":        forsOffset,
		"fors path":          forsOffset + n,
		"last fors opening":  htOffset - 1,
		"bottom counter":     htOffset + counterSize - 1,
		"bottom chain value": htOffset + counterSize,
		"bottom sibling":     htOffset + layer,
		"middle counter":     htOffset + layer + lowerHeight*n + counterSize - 1,
		"middle chain value": htOffset + layer + lowerHeight*n + counterSize,
		"top chain value":    htOffset + 2*(layer+lowerHeight*n) + counterSize,
		"top last sibling":   SignatureSize - 1,
	}

	for name, offset := range offsets {
		tampered := bytes.Clone(sig)
		tampered[offset] ^= 0x01

		if Verify(pk[:], msg, tampered) {
			t.Errorf("a signature with a tampered %s verifies", name)
		}
	}

	wrongMsg := bytes.Clone(msg)
	wrongMsg[31] ^= 0x01

	wrongSeed, wrongRoot := pk, pk
	wrongSeed[0] ^= 0x01
	wrongRoot[PublicKeySize-1] ^= 0x01

	rejected := map[string]bool{
		"wrong message":     Verify(pk[:], wrongMsg, sig),
		"wrong PK.seed":     Verify(wrongSeed[:], msg, sig),
		"wrong PK.root":     Verify(wrongRoot[:], msg, sig),
		"short signature":   Verify(pk[:], msg, sig[:SignatureSize-1]),
		"long signature":    Verify(pk[:], msg, append(bytes.Clone(sig), 0)),
		"short message":     Verify(pk[:], msg[:31], sig),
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

func TestSignatureSize(t *testing.T) {
	if SignatureSize != 7740 || PublicKeySize != 32 {
		t.Fatalf("sizes are %d and %d, the specification has 7740 and 32", SignatureSize, PublicKeySize)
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
