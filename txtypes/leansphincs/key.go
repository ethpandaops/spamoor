package leansphincs

import (
	"encoding/binary"

	"github.com/ethereum/go-ethereum/crypto"
)

// Key is a leanSPHINCS key pair. It keeps the top tree of the hypertree, which every
// signature needs and which costs as much to build as the rest of a signature.
//
// A Key is safe for concurrent use.
type Key struct {
	seed  [SeedSize]byte
	skPrf [32]byte
	pk    [PublicKeySize]byte

	// top is the top tree: its leaves, then each height up to the root.
	top *tree
}

// tree is a built Merkle tree: every node, level by level from the leaves.
type tree struct {
	height int
	levels [][]byte
}

// root returns the tree's root.
func (t *tree) root() []byte {
	return t.levels[t.height]
}

// path writes the siblings on the way from leaf up to the root, height 0 first.
func (t *tree) path(leaf uint32, out []byte) {
	for z := range t.height {
		sibling := (leaf >> z) ^ 1
		copy(out[z*n:(z+1)*n], t.levels[z][sibling*n:(sibling+1)*n])
	}
}

// buildTree hashes the leaves of a tree of the given height up to its root. typ and
// keyPair are the address type and key pair word of its nodes, and treeIndex maps a
// height and a node index to the node's address word.
func (h *hasher) buildTree(key otsKey, typ, keyPair uint32, height int, treeIndex func(z, j uint32) uint32, leaves []byte) *tree {
	t := &tree{height: height, levels: make([][]byte, height+1)}
	t.levels[0] = leaves

	for z := 1; z <= height; z++ {
		below := t.levels[z-1]
		level := make([]byte, len(below)/2)

		for j := range uint32(len(level) / n) {
			h.adrs(key, typ, keyPair, uint32(z), treeIndex(uint32(z), j))
			h.node(below[2*j*n:], below[(2*j+1)*n:], level[j*n:(j+1)*n])
		}

		t.levels[z] = level
	}

	return t
}

// prf derives a secret value, PRF(PK.seed, SK.seed, ADRS), for the address already set.
func (h *hasher) prf(seed *[SeedSize]byte, out []byte) {
	copy(h.payload(), seed[:])
	h.sum(SeedSize, out)
}

// chainStarts derives the starts of the 64 chains of a one-time key.
func (h *hasher) chainStarts(seed *[SeedSize]byte, key otsKey, out *[chains * n]byte) {
	for i := range uint32(chains) {
		h.adrs(key, adrsWotsPrf, key.leaf, i, 0)
		h.prf(seed, out[i*n:(i+1)*n])
	}
}

// otsPublicLeaf computes the Merkle leaf of a one-time key from its secrets.
func (h *hasher) otsPublicLeaf(seed *[SeedSize]byte, key otsKey, out []byte) {
	var ends [chains * n]byte

	h.chainStarts(seed, key, &ends)

	for i := range uint32(chains) {
		h.chain(key, i, 0, chainSteps, ends[i*n:(i+1)*n])
	}

	copy(h.payload(), ends[:])
	h.otsLeafHash(key, out)
}

// hypertree builds tree number treeIdx of a layer: the leaves of all its one-time keys,
// then its nodes.
func (h *hasher) hypertree(seed *[SeedSize]byte, layer int, treeIdx uint64) *tree {
	height := int(layerHeight[layer])
	leaves := make([]byte, n<<height)
	key := otsKey{layer: uint32(layer), tree: treeIdx}

	for e := range uint32(1) << height {
		key.leaf = e
		h.otsPublicLeaf(seed, key, leaves[e*n:(e+1)*n])
	}

	key.leaf = 0

	return h.buildTree(key, adrsTree, 0, height, plainIndex, leaves)
}

// NewKey derives the key pair of a 32-byte seed, the whole secret key. It builds the
// top tree: 2^10 one-time keys.
func NewKey(seed []byte) (*Key, error) {
	if len(seed) != SeedSize {
		return nil, ErrSeedSize
	}

	key := &Key{}
	copy(key.seed[:], seed)

	// PK.seed and SK.prf are two hashes of SK.seed under the scheme's name.
	var expanded [32]byte

	state := crypto.NewKeccakState()
	keccak(state, expanded[:], schemeTag, key.seed[:], []byte{0})
	copy(key.pk[:n], expanded[:n])
	keccak(state, key.skPrf[:], schemeTag, key.seed[:], []byte{1})

	h := newHasher(key.pk[:n])
	key.top = h.hypertree(&key.seed, layers-1, 0)
	copy(key.pk[n:], key.top.root())

	return key, nil
}

// PublicKey returns the public key, PK.seed || PK.root.
func (k *Key) PublicKey() [PublicKeySize]byte {
	return k.pk
}

// Sign signs a 32-byte message. Signing is deterministic: the same key and message give
// the same signature.
func (k *Key) Sign(msg []byte) ([]byte, error) {
	if len(msg) != MessageSize {
		return nil, ErrMessageSize
	}

	sig := make([]byte, SignatureSize)
	h := newHasher(k.pk[:n])

	// The randomizer: PRF_msg(SK.prf, PK.seed, 0x00 || len(ctx) || ctx || M).
	var randomizer [32]byte

	keccak(h.state, randomizer[:], k.skPrf[:], k.pk[:n], []byte{0, byte(len(schemeTag))}, schemeTag, msg)
	copy(sig[:n], randomizer[:n])

	leaves, idx := messageDigest(h.state, sig[:n], k.pk[:], msg)

	// FORS instance idx opens the leaf the digest picked in each tree.
	var signed [n]byte

	k.signFors(h, idx, &leaves, sig[forsOffset:htOffset], signed[:])

	// Each layer's key signs what the layer below gives, with its path.
	offset := htOffset

	for layer := range layers {
		key := otsKeyOf(layer, idx)
		height := int(layerHeight[layer])
		out := sig[offset : offset+counterSize+chains*n+height*n]
		offset += len(out)

		built := k.top
		if layer < layers-1 {
			built = h.hypertree(&k.seed, layer, key.tree)
		}

		if err := k.signLayer(h, key, signed[:], out); err != nil {
			return nil, err
		}

		built.path(key.leaf, out[counterSize+chains*n:])
		copy(signed[:], built.root())
	}

	return sig, nil
}

// signFors writes the opening of every FORS tree of instance idx, and the FORS public
// key the bottom one-time key signs.
func (k *Key) signFors(h *hasher, idx uint32, leaves *[forsTrees]uint32, out, pk []byte) {
	var roots [forsTrees * n]byte

	bottom := otsKeyOf(0, idx)
	hashed := make([]byte, forsLeaves*n)

	for kappa := range uint32(forsTrees) {
		opening := out[kappa*forsOpeningSize : (kappa+1)*forsOpeningSize]

		for s := range uint32(forsLeaves) {
			leaf := hashed[s*n : (s+1)*n]

			h.adrs(bottom, adrsForsPrf, bottom.leaf, 0, kappa<<forsHeight+s)
			h.prf(&k.seed, leaf)

			if s == leaves[kappa] {
				copy(opening[:n], leaf)
			}

			h.adrs(bottom, adrsForsTree, bottom.leaf, 0, kappa<<forsHeight+s)
			h.hash(leaf, leaf)
		}

		// The built tree aliases hashed as its leaves; its path and root are copied out
		// before the next tree overwrites them.
		built := h.buildTree(bottom, adrsForsTree, bottom.leaf, forsHeight, forsIndex(kappa), hashed)
		built.path(leaves[kappa], opening[n:])
		copy(roots[kappa*n:], built.root())
	}

	copy(h.payload(), roots[:])
	h.adrs(bottom, adrsForsRoots, bottom.leaf, 0, 0)
	h.sum(forsTrees*n, pk)
}

// signLayer writes a one-time signature of msg: the least counter whose encoding is a
// codeword, then each chain revealed at the position its digit names.
func (k *Key) signLayer(h *hasher, key otsKey, msg, out []byte) error {
	var x [chains]uint8

	counter := uint64(0)
	for ; counter < 1<<32; counter++ {
		if h.encode(key, msg, uint32(counter), &x) {
			break
		}
	}

	if counter == 1<<32 {
		return ErrNoCodeword
	}

	binary.BigEndian.PutUint32(out, uint32(counter))

	var values [chains * n]byte

	h.chainStarts(&k.seed, key, &values)

	for i := range uint32(chains) {
		h.chain(key, i, 0, uint32(x[i]), values[i*n:(i+1)*n])
	}

	copy(out[counterSize:], values[:])

	return nil
}
