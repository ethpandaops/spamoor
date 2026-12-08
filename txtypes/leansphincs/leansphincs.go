// Package leansphincs implements leanSPHINCS, the stateless hash-based signature scheme
// the EIP-8141 LEANSPHINCS_VERIFIER checks: SLH-DSA of FIPS 205 on Keccak-256 truncated
// to 16 bytes, with WOTS+C one-time signatures and a hypertree of three layers.
//
// It follows the Cryptography/Sphincs module of ethereum/EthLib at commit
// f0e41b61ed6349f7ae35e8a4528c7da847bf27a8, the revision EIP-8141 pins, and is checked
// byte for byte against that module's test vectors.
//
// One configuration exists: FORS with 24 trees of 1024 leaves, WOTS+C with 64 chains of
// 4 positions and digit sum 128, and tree heights 8, 8 and 10 from the bottom. A public
// key is 32 bytes and a signature 7740 bytes. A key must not sign more than 2^30
// messages; nothing here counts them.
package leansphincs

import (
	"encoding/binary"
	"errors"

	"github.com/ethereum/go-ethereum/crypto"
)

// Sizes of the serialized objects.
const (
	// SeedSize is the length of SK.seed, the whole secret key.
	SeedSize = 32
	// MessageSize is the length of a message: a 256-bit hash.
	MessageSize = 32
	// PublicKeySize is the length of a public key, PK.seed || PK.root.
	PublicKeySize = 2 * n
	// SignatureSize is the length of a signature.
	SignatureSize = n + forsTrees*forsOpeningSize + 2*(counterSize+chains*n+lowerHeight*n) + counterSize + chains*n + topHeight*n
)

// Scheme parameters.
const (
	n           = 16 // bytes of a hash value
	adrsSize    = 32
	prefixSize  = n + adrsSize // PK.seed || ADRS, before the payload of an addressed hash
	counterSize = 4

	chains      = 64  // v: chains of a one-time key, one 2-bit digit each
	chainSteps  = 3   // steps from the start of a chain to its end
	targetSum   = 128 // digit sum of a codeword
	topHeight   = 10
	lowerHeight = 8
	layers      = 3

	forsTrees       = 24
	forsHeight      = 10
	forsLeaves      = 1 << forsHeight
	forsOpeningSize = n + forsHeight*n

	digestSize    = 34 // md (30) || tree index (3) || leaf index (1)
	mdSize        = 30
	treeIndexBits = topHeight + lowerHeight

	forsOffset = n
	htOffset   = forsOffset + forsTrees*forsOpeningSize
)

// Address types: the codes of FIPS 205 §4.2, and 7 for the WOTS+C encoding.
const (
	adrsWotsHash  = 0
	adrsWotsPk    = 1
	adrsTree      = 2
	adrsForsTree  = 3
	adrsForsRoots = 4
	adrsWotsPrf   = 5
	adrsForsPrf   = 6
	adrsWotsEnc   = 7
)

var (
	// ErrSeedSize is returned for a seed that is not SeedSize bytes long.
	ErrSeedSize = errors.New("leansphincs: seed must be 32 bytes")
	// ErrMessageSize is returned for a message that is not MessageSize bytes long.
	ErrMessageSize = errors.New("leansphincs: message must be 32 bytes")
	// ErrNoCodeword is returned when no counter encodes a message as a codeword, which
	// happens with probability below exp(-2^18).
	ErrNoCodeword = errors.New("leansphincs: no counter gives a codeword")

	// schemeTag is the scheme's name: the prefix of the key expansion and the context
	// of PRF_msg.
	schemeTag = []byte("leanSPHINCS")
)

// layerHeight and layerBelow give, per layer from the bottom, the height of its trees
// and the index bits below it.
var (
	layerHeight = [layers]uint{lowerHeight, lowerHeight, topHeight}
	layerBelow  = [layers]uint{0, lowerHeight, 2 * lowerHeight}
)

// otsKey names a one-time key: its layer, its tree on that layer and its leaf.
type otsKey struct {
	layer uint32
	tree  uint64
	leaf  uint32
}

// otsKeyOf returns the key of a layer on the way from bottom leaf idx up to the root.
func otsKeyOf(layer int, idx uint32) otsKey {
	return otsKey{
		layer: uint32(layer),
		tree:  uint64(idx >> (layerBelow[layer] + layerHeight[layer])),
		leaf:  (idx >> layerBelow[layer]) & (1<<layerHeight[layer] - 1),
	}
}

// hasher computes the scheme's tweakable hash Th(PK.seed, ADRS, M), reusing one
// preimage buffer. It is not safe for concurrent use.
type hasher struct {
	state crypto.KeccakState
	// buf is PK.seed || ADRS || payload, with room for the largest payload: the 64
	// chain ends of a one-time key.
	buf [prefixSize + chains*n]byte
	out [32]byte
}

func newHasher(pkSeed []byte) *hasher {
	h := &hasher{state: crypto.NewKeccakState()}
	copy(h.buf[:n], pkSeed)

	return h
}

// adrs sets the address: the layer, the tree as a 96-bit word, the type and three
// type-specific words, all big-endian.
func (h *hasher) adrs(key otsKey, typ, keyPair, word2, word3 uint32) {
	a := h.buf[n:prefixSize]
	binary.BigEndian.PutUint32(a[0:4], key.layer)
	binary.BigEndian.PutUint32(a[4:8], 0)
	binary.BigEndian.PutUint64(a[8:16], key.tree)
	binary.BigEndian.PutUint32(a[16:20], typ)
	binary.BigEndian.PutUint32(a[20:24], keyPair)
	binary.BigEndian.PutUint32(a[24:28], word2)
	binary.BigEndian.PutUint32(a[28:32], word3)
}

// payload returns the payload area of the preimage buffer.
func (h *hasher) payload() []byte {
	return h.buf[prefixSize:]
}

// sum hashes the prefix and the first size payload bytes, and writes the n-byte result
// to out.
func (h *hasher) sum(size int, out []byte) {
	h.state.Reset()
	_, _ = h.state.Write(h.buf[:prefixSize+size])
	_, _ = h.state.Read(h.out[:])
	copy(out[:n], h.out[:n])
}

// hash is one n-byte payload hashed in place: F of FIPS 205.
func (h *hasher) hash(in, out []byte) {
	copy(h.payload(), in[:n])
	h.sum(n, out)
}

// node hashes two children into their parent.
func (h *hasher) node(left, right, out []byte) {
	copy(h.payload(), left[:n])
	copy(h.payload()[n:], right[:n])
	h.sum(2*n, out)
}

// keccak hashes the concatenation of parts with plain Keccak-256.
func keccak(state crypto.KeccakState, out []byte, parts ...[]byte) {
	state.Reset()

	for _, part := range parts {
		_, _ = state.Write(part)
	}

	_, _ = state.Read(out)
}

// digits writes the 64 digits of a digest, two bits each and most significant first,
// and returns their sum.
func digits(d []byte, out *[chains]uint8) int {
	sum := 0

	for i := range chains {
		digit := (d[i/4] >> (6 - 2*(i%4))) & 3
		out[i] = digit
		sum += int(digit)
	}

	return sum
}

// messageDigest computes H_msg(R, PK.seed, PK.root, M), MGF1 of RFC 8017 on Keccak-256,
// and splits it into the leaf of each FORS tree and the bottom leaf index.
func messageDigest(state crypto.KeccakState, randomizer, pk, msg []byte) (leaves [forsTrees]uint32, idx uint32) {
	var (
		block   [2 * 32]byte
		counter [4]byte
	)

	for i := range 2 {
		binary.BigEndian.PutUint32(counter[:], uint32(i))
		keccak(state, block[i*32:(i+1)*32], randomizer[:n], pk[:PublicKeySize], msg, counter[:])
	}

	d := block[:digestSize]

	// base_2b(md, a, k): leaf kappa is bits 10*kappa to 10*kappa+9, most significant
	// first.
	for kappa := range forsTrees {
		bit := kappa * forsHeight
		word := uint32(d[bit/8])<<8 | uint32(d[bit/8+1])

		leaves[kappa] = (word >> (16 - forsHeight - bit%8)) & (forsLeaves - 1)
	}

	tree := (uint32(d[mdSize])<<16 | uint32(d[mdSize+1])<<8 | uint32(d[mdSize+2])) & (1<<treeIndexBits - 1)
	idx = tree<<lowerHeight | uint32(d[mdSize+3])

	return leaves, idx
}

// encode computes Enc(K, M, c), the digest a one-time key signs for a counter, and
// reports whether it is a codeword.
func (h *hasher) encode(key otsKey, msg []byte, counter uint32, x *[chains]uint8) bool {
	var d [n]byte

	h.adrs(key, adrsWotsEnc, key.leaf, 0, 0)
	copy(h.payload(), msg[:n])
	binary.BigEndian.PutUint32(h.payload()[n:], counter)
	h.sum(n+counterSize, d[:])

	return digits(d[:], x) == targetSum
}

// chain walks chain i of a one-time key for steps steps from position start, in place.
func (h *hasher) chain(key otsKey, i, start, steps uint32, value []byte) {
	for mu := start; mu < start+steps; mu++ {
		h.adrs(key, adrsWotsHash, key.leaf, i, mu)
		h.hash(value, value)
	}
}

// otsLeafHash hashes the 64 chain ends, already in the payload area, into the Merkle
// leaf of a one-time key.
func (h *hasher) otsLeafHash(key otsKey, out []byte) {
	h.adrs(key, adrsWotsPk, key.leaf, 0, 0)
	h.sum(chains*n, out)
}

// climb folds a path of siblings from a leaf up to the root of its tree, in place in
// node. treeIndex maps a height and a node index at that height to the address word of
// the node.
func (h *hasher) climb(key otsKey, typ, keyPair, leafIndex uint32, height int, treeIndex func(z, j uint32) uint32, node, path []byte) {
	for z := range height {
		sibling := path[z*n : (z+1)*n]
		parent := leafIndex >> (z + 1)

		h.adrs(key, typ, keyPair, uint32(z+1), treeIndex(uint32(z+1), parent))

		if (leafIndex>>z)&1 == 0 {
			h.node(node, sibling, node)
		} else {
			h.node(sibling, node, node)
		}
	}
}

// plainIndex is the node index of a hypertree node: its index in its own tree.
func plainIndex(_, j uint32) uint32 { return j }

// forsIndex returns the node index function of FORS tree kappa, which counts the nodes
// of a height across all trees.
func forsIndex(kappa uint32) func(z, j uint32) uint32 {
	return func(z, j uint32) uint32 { return kappa<<(forsHeight-z) + j }
}

// Verify reports whether signature is a valid leanSPHINCS signature of the 32-byte msg
// under the public key pk. Any input of the wrong length is rejected.
func Verify(pk, msg, signature []byte) bool {
	if len(pk) != PublicKeySize || len(msg) != MessageSize || len(signature) != SignatureSize {
		return false
	}

	h := newHasher(pk[:n])
	leaves, idx := messageDigest(h.state, signature[:n], pk, msg)

	// The FORS openings lead to the FORS public key of instance idx.
	bottom := otsKeyOf(0, idx)

	var roots [forsTrees * n]byte

	for kappa := range uint32(forsTrees) {
		opening := signature[forsOffset+kappa*forsOpeningSize:]
		node := roots[kappa*n : (kappa+1)*n]

		h.adrs(bottom, adrsForsTree, bottom.leaf, 0, kappa<<forsHeight+leaves[kappa])
		h.hash(opening, node)
		h.climb(bottom, adrsForsTree, bottom.leaf, leaves[kappa], forsHeight, forsIndex(kappa), node, opening[n:])
	}

	var signed [n]byte

	copy(h.payload(), roots[:])
	h.adrs(bottom, adrsForsRoots, bottom.leaf, 0, 0)
	h.sum(forsTrees*n, signed[:])

	// Each layer signs what the layer below leads to.
	offset := htOffset

	for layer := range layers {
		key := otsKeyOf(layer, idx)
		height := int(layerHeight[layer])
		sig := signature[offset:]
		offset += counterSize + chains*n + height*n

		var x [chains]uint8

		if !h.encode(key, signed[:], binary.BigEndian.Uint32(sig), &x) {
			return false
		}

		var ends [chains * n]byte

		copy(ends[:], sig[counterSize:])

		for i := range uint32(chains) {
			h.chain(key, i, uint32(x[i]), chainSteps-uint32(x[i]), ends[i*n:(i+1)*n])
		}

		copy(h.payload(), ends[:])
		h.otsLeafHash(key, signed[:])
		h.climb(key, adrsTree, 0, key.leaf, height, plainIndex, signed[:], sig[counterSize+chains*n:])
	}

	return [n]byte(signed) == [n]byte(pk[n:])
}
