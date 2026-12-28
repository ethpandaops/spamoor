// Package leansphincs implements leanSPHINCS, the stateless hash-based signature scheme
// the EIP-8141 LEANSPHINCS_VERIFIER checks: SLH-DSA (FIPS 205) over Keccak-256 truncated
// to 20 bytes, with WOTS+C one-time signatures, FORS, and a three-layer hypertree with
// top-tree surrogate pruning.
//
// It follows crates/lean_sphincs of leanEthereum/leanVM at bindings-v0.25.0
// (commit 9e2be15fa108cebd2b374f20e7e5955af6cacdbf) and formal/Scheme/Spec.lean of
// ethereum/lean-sphincs at commit 27c690a43fef4df2077002ab50bbbd0fd5c79f49, and is
// checked byte for byte against known_answer.hex and known_answer_rejects.hex.
//
// Parameters: n = 20, FORS k = 17 trees of height a = 10, WOTS+C with v = 40 chains of
// w = 16 positions (4-bit MSB-first digits) and target sum T = 375, hypertree layer
// heights (5, 5, 20) from bottom to top, and standard user profile b = 10 kept top-tree
// leaves with 10 surrogates above them. A public key is 40 bytes, a message is 40 bytes,
// and a signature is 6772 bytes. A standard key must not exceed 130,687 signing requests;
// nothing here counts them.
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
	// MessageSize is the length of a leanSPHINCS message.
	MessageSize = 40
	// PublicKeySize is the length of a public key, PK.seed || PK.root.
	PublicKeySize = 2 * n
	// SignatureSize is the length of a signature.
	SignatureSize = n + forsTrees*forsOpeningSize +
		2*(counterSize+chains*n+lowerHeight*n) +
		counterSize + chains*n + topHeight*n
)

// Scheme parameters.
const (
	n           = 20 // bytes of a hash value
	adrsSize    = 22 // FIPS 205 compressed address ADRSc
	prefixSize  = n + adrsSize
	counterSize = 4

	chains      = 40  // v: chains of a one-time key, one 4-bit digit each
	chainSteps  = 15  // w - 1: steps from the start of a chain to its end
	targetSum   = 375 // T: digit sum of a codeword
	lowerHeight = 5
	topHeight   = 20
	keptHeight  = 10 // b: height of the kept top-tree subtree (standard user profile)
	layers      = 3

	surrogateCount = topHeight - keptHeight
	totalHeight    = 2*lowerHeight + topHeight // h = 30

	forsTrees       = 17
	forsHeight      = 10
	forsLeaves      = 1 << forsHeight
	forsOpeningSize = n + forsHeight*n

	mdSize        = (forsTrees*forsHeight + 7) / 8 // 22 bytes (170 bits)
	treeIndexBits = totalHeight - lowerHeight      // 25 bits

	forsOffset = n
	htOffset   = forsOffset + forsTrees*forsOpeningSize

	maxAttempts = uint64(1) << 32
)

// Address types: FIPS 205's numbering, plus leanSPHINCS's encoding, surrogate, and key
// derivation types.
const (
	adrsChain     uint8 = 0
	adrsWotsPk    uint8 = 1
	adrsTree      uint8 = 2
	adrsForsTree  uint8 = 3
	adrsForsRoots uint8 = 4
	adrsWotsPrf   uint8 = 5
	adrsForsPrf   uint8 = 6
	adrsEncoding  uint8 = 7
	adrsSurrogate uint8 = 8
	adrsKeys      uint8 = 9
)

var (
	// ErrSeedSize is returned for a seed that is not SeedSize bytes long.
	ErrSeedSize = errors.New("leansphincs: seed must be 32 bytes")
	// ErrMessageSize is returned for a message that is not MessageSize bytes long.
	ErrMessageSize = errors.New("leansphincs: message must be 40 bytes")
	// ErrNoCodeword is returned when no counter encodes a message as a codeword within
	// 2^32 attempts.
	ErrNoCodeword = errors.New("leansphincs: no counter gives a codeword")
	// ErrNoRandomizer is returned when no randomizer lands in the kept top subtree within
	// 2^32 attempts.
	ErrNoRandomizer = errors.New("leansphincs: no randomizer lands in the kept top subtree")

	// schemeTag prefixes KEYS_PREFIX in key derivation.
	schemeTag = []byte("leanSPHINCS")

	// context is the signed domain separation context string.
	contextStr = []byte("leanSPHINCS:160-v1")

	// messageFrame is FIPS 205's pure framing: 0x00 || len(context) || context.
	messageFrame = append([]byte{0x00, byte(len(contextStr))}, contextStr...)
)

// layerHeight and layerBelow give, per layer from the bottom, the height of its trees
// and the index bits below it.
var (
	layerHeight = [layers]uint{lowerHeight, lowerHeight, topHeight}
	layerBelow  = [layers]uint{0, lowerHeight, 2 * lowerHeight}
)

// otsKey names a one-time key: its layer, its tree on that layer and its leaf.
type otsKey struct {
	layer uint8
	tree  uint64
	leaf  uint32
}

// otsKeyOf returns the key of a layer on the way from bottom leaf idx up to the root.
func otsKeyOf(layer int, idx uint64) otsKey {
	e := idx >> layerBelow[layer]
	height := layerHeight[layer]

	return otsKey{
		layer: uint8(layer),
		tree:  e >> height,
		leaf:  uint32(e & ((uint64(1) << height) - 1)),
	}
}

// hasher computes the scheme's tweakable hash Th(PK.seed, ADRSc, M), reusing one
// preimage buffer. It is not safe for concurrent use.
type hasher struct {
	state crypto.KeccakState
	// buf is PK.seed || ADRSc || payload, with room for the largest payload: the 40
	// chain ends of a one-time key (800 bytes).
	buf [prefixSize + chains*n]byte
	out [32]byte
}

func newHasher(pkSeed []byte) *hasher {
	h := &hasher{state: crypto.NewKeccakState()}
	copy(h.buf[:n], pkSeed)

	return h
}

// writeAdrs writes FIPS 205's 22-byte compressed address ADRSc into dst:
// layer (1) || tree (8) || type (1) || keypair (4) || word2 (4) || word3 (4), big-endian.
func writeAdrs(dst []byte, layer uint8, tree uint64, typ uint8, keyPair, word2, word3 uint32) {
	dst[0] = layer
	binary.BigEndian.PutUint64(dst[1:9], tree)
	dst[9] = typ
	binary.BigEndian.PutUint32(dst[10:14], keyPair)
	binary.BigEndian.PutUint32(dst[14:18], word2)
	binary.BigEndian.PutUint32(dst[18:22], word3)
}

// adrs sets the compressed address in the preimage buffer.
func (h *hasher) adrs(key otsKey, typ uint8, keyPair, word2, word3 uint32) {
	writeAdrs(h.buf[n:prefixSize], key.layer, key.tree, typ, keyPair, word2, word3)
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

// digits writes the 40 4-bit digits of a digest (MSB-first nibble per half-byte) and
// returns their sum.
func digits(d []byte, out *[chains]uint8) int {
	sum := 0

	for i := range chains {
		digit := (d[i/2] >> (4 - 4*(i%2))) & 0x0f
		out[i] = digit
		sum += int(digit)
	}

	return sum
}

// messageDigest computes H_msg(R, PK.seed, PK.root, FRAME, M) = Keccak-256(X) (120 bytes)
// and splits its first 27 bytes into the 17 FORS leaf indices and the 30-bit bottom
// leaf index.
func messageDigest(state crypto.KeccakState, randomizer, pk, msg []byte) (leaves [forsTrees]uint32, idx uint64) {
	var d [32]byte

	keccak(state, d[:], randomizer[:n], pk[:PublicKeySize], messageFrame, msg[:MessageSize])

	// base_2b(md, a=10, k=17): leaf c is bits 10*c .. 10*c+9, MSB-first.
	for c := range forsTrees {
		bit := c * forsHeight
		word := uint32(d[bit/8])<<8 | uint32(d[bit/8+1])
		leaves[c] = (word >> (16 - forsHeight - bit%8)) & (forsLeaves - 1)
	}

	tree := (uint64(d[mdSize])<<24 | uint64(d[mdSize+1])<<16 | uint64(d[mdSize+2])<<8 | uint64(d[mdSize+3])) & ((uint64(1) << treeIndexBits) - 1)
	leaf := uint64(d[mdSize+4]) & ((uint64(1) << lowerHeight) - 1)
	idx = tree<<lowerHeight | leaf

	return leaves, idx
}

// encode computes Enc(K, M, c), the digest a one-time key signs for a counter, and
// reports whether its 40 4-bit digits sum to targetSum.
func (h *hasher) encode(key otsKey, msg []byte, counter uint32, x *[chains]uint8) bool {
	var d [n]byte

	h.adrs(key, adrsEncoding, key.leaf, 0, 0)
	copy(h.payload(), msg[:n])
	binary.BigEndian.PutUint32(h.payload()[n:], counter)
	h.sum(n+counterSize, d[:])

	return digits(d[:], x) == targetSum
}

// chain walks chain i of a one-time key for steps steps from position start, in place.
func (h *hasher) chain(key otsKey, i, start, steps uint32, value []byte) {
	for mu := start; mu < start+steps; mu++ {
		h.adrs(key, adrsChain, key.leaf, i, mu)
		h.hash(value, value)
	}
}

// otsLeafHash hashes the 40 chain ends, already in the payload area, into the Merkle
// leaf of a one-time key.
func (h *hasher) otsLeafHash(key otsKey, out []byte) {
	h.adrs(key, adrsWotsPk, key.leaf, 0, 0)
	h.sum(chains*n, out)
}

// climb folds a path of siblings from a leaf up to the root of its tree, in place in
// node. treeIndex maps a height and a node index at that height to the address word of
// the node.
func (h *hasher) climb(key otsKey, typ uint8, keyPair, leafIndex uint32, height int, treeIndex func(z, j uint32) uint32, node, path []byte) {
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

// forsIndex returns the node index function of FORS tree c, which packs the tree index
// into the high bits above the node index at height z.
func forsIndex(c uint32) func(z, j uint32) uint32 {
	return func(z, j uint32) uint32 { return (c << (forsHeight - z)) | j }
}

// Verify reports whether signature is a valid leanSPHINCS signature of the 40-byte msg
// under the 40-byte public key pk. Any input of the wrong length is rejected.
func Verify(pk, msg, signature []byte) bool {
	if len(pk) != PublicKeySize || len(msg) != MessageSize || len(signature) != SignatureSize {
		return false
	}

	h := newHasher(pk[:n])
	leaves, idx := messageDigest(h.state, signature[:n], pk, msg)

	// The FORS openings lead to the FORS public key of instance idx.
	bottom := otsKeyOf(0, idx)

	var roots [forsTrees * n]byte

	for c := range uint32(forsTrees) {
		opening := signature[forsOffset+c*forsOpeningSize:]
		node := roots[c*n : (c+1)*n]

		h.adrs(bottom, adrsForsTree, bottom.leaf, 0, (c<<forsHeight)|leaves[c])
		h.hash(opening, node)
		h.climb(bottom, adrsForsTree, bottom.leaf, leaves[c], forsHeight, forsIndex(c), node, opening[n:])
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
