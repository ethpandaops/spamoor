package leansphincs

import (
	"crypto/sha3"
	"encoding/binary"
)

// Key is a leanSPHINCS key pair. It keeps the pruned top subtree (first 2^10 leaves)
// and its 10 surrogate siblings above it, which every signature needs and which dominate
// key generation cost.
//
// A Key is safe for concurrent use.
type Key struct {
	seed       [SeedSize]byte
	skPrf      [32]byte
	pk         [PublicKeySize]byte
	top        *tree
	surrogates [surrogateCount * n]byte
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
func (h *hasher) buildTree(key otsKey, typ uint8, keyPair uint32, height int, treeIndex func(z, j uint32) uint32, leaves []byte) *tree {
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

// secrets derives len(out) secret bytes via SHAKE256(PK.seed || ADRSc || SK.seed) for
// the address already set in h.buf.
func (h *hasher) secrets(seed *[SeedSize]byte, out []byte) {
	sh := sha3.NewSHAKE256()
	_, _ = sh.Write(h.buf[:prefixSize])
	_, _ = sh.Write(seed[:])
	_, _ = sh.Read(out)
}

// chainStarts derives the starts of the 40 chains of a one-time key in one SHAKE256 call.
func (h *hasher) chainStarts(seed *[SeedSize]byte, key otsKey, out *[chains * n]byte) {
	h.adrs(key, adrsWotsPrf, key.leaf, 0, 0)
	h.secrets(seed, out[:])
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

// subtree builds the Merkle subtree over the first 2^height leaves of the tree holding
// key: all one-time key public leaves, then the Merkle levels above them.
func (h *hasher) subtree(seed *[SeedSize]byte, key otsKey, height int) *tree {
	leaves := make([]byte, n<<height)

	for e := range uint32(1) << height {
		key.leaf = e
		h.otsPublicLeaf(seed, key, leaves[e*n:(e+1)*n])
	}

	key.leaf = 0

	return h.buildTree(key, adrsTree, 0, height, plainIndex, leaves)
}

// hypertree builds tree number treeIdx of a layer: all its one-time key leaves and
// internal Merkle nodes.
func (h *hasher) hypertree(seed *[SeedSize]byte, layer int, treeIdx uint64) *tree {
	return h.subtree(seed, otsKey{layer: uint8(layer), tree: treeIdx}, int(layerHeight[layer]))
}

// NewKey derives the key pair of a 32-byte seed, the whole secret key. It builds the
// kept subtree of the top tree (2^10 one-time keys) and folds the 10 surrogate siblings
// above it into PK.root.
func NewKey(seed []byte) (*Key, error) {
	if len(seed) != SeedSize {
		return nil, ErrSeedSize
	}

	key := &Key{}
	copy(key.seed[:], seed)

	// PK.seed || SK.prf = SHAKE256(KEYS_PREFIX || ADRSc(KEYS) || SK.seed), 52 bytes.
	var (
		keysPrefix [n]byte
		keysAdrs   [adrsSize]byte
		expanded   [n + 32]byte
	)

	copy(keysPrefix[:], schemeTag)
	keysPrefix[n-1] = byte(keptHeight)
	writeAdrs(keysAdrs[:], 0, 0, adrsKeys, 0, 0, 0)

	sh := sha3.NewSHAKE256()
	_, _ = sh.Write(keysPrefix[:])
	_, _ = sh.Write(keysAdrs[:])
	_, _ = sh.Write(key.seed[:])
	_, _ = sh.Read(expanded[:])

	copy(key.pk[:n], expanded[:n])
	copy(key.skPrf[:], expanded[n:])

	h := newHasher(key.pk[:n])
	top := otsKey{layer: layers - 1, tree: 0, leaf: 0}
	key.top = h.subtree(&key.seed, top, keptHeight)

	h.adrs(top, adrsSurrogate, 0, 0, 0)
	h.secrets(&key.seed, key.surrogates[:])

	var root [n]byte
	copy(root[:], key.top.root())

	for k := range surrogateCount {
		h.adrs(top, adrsTree, 0, uint32(keptHeight+1+k), 0)
		h.node(root[:], key.surrogates[k*n:(k+1)*n], root[:])
	}

	copy(key.pk[n:], root[:])

	return key, nil
}

// PublicKey returns the 40-byte public key, PK.seed || PK.root.
func (k *Key) PublicKey() [PublicKeySize]byte {
	return k.pk
}

// topPath writes the authentication path for a kept top-tree leaf (leaf < 2^keptHeight):
// the kept subtree siblings followed by the 10 surrogates.
func (k *Key) topPath(leaf uint32, out []byte) {
	k.top.path(leaf, out[:keptHeight*n])
	copy(out[keptHeight*n:], k.surrogates[:])
}

// nextRandomizer increments r by 1 modulo 2^(8*n), big-endian.
func nextRandomizer(r *[n]byte) {
	for i := n - 1; i >= 0; i-- {
		r[i]++
		if r[i] != 0 {
			return
		}
	}
}

// Sign signs a 40-byte message. Signing is deterministic: the same key and message give
// the same signature.
func (k *Key) Sign(msg []byte) ([]byte, error) {
	if len(msg) != MessageSize {
		return nil, ErrMessageSize
	}

	sig := make([]byte, SignatureSize)
	h := newHasher(k.pk[:n])

	// Initial randomizer: PRF_msg(SK.prf, PK.seed, FRAME, M) = Trunc_n(Keccak-256(...)).
	var (
		prfOut [32]byte
		r      [n]byte
	)

	keccak(h.state, prfOut[:], k.skPrf[:], k.pk[:n], messageFrame, msg)
	copy(r[:], prfOut[:n])

	// Search R, R+1, ... until the message digest's top leaf lands in the kept subtree.
	var (
		leaves [forsTrees]uint32
		idx    uint64
		found  bool
	)

	for attempts := uint64(0); attempts < maxAttempts; attempts++ {
		leaves, idx = messageDigest(h.state, r[:], k.pk[:], msg)
		if otsKeyOf(layers-1, idx).leaf>>keptHeight == 0 {
			found = true

			break
		}

		nextRandomizer(&r)
	}

	if !found {
		return nil, ErrNoRandomizer
	}

	copy(sig[:n], r[:])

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

		if err := k.signLayer(h, key, signed[:], out); err != nil {
			return nil, err
		}

		if layer < layers-1 {
			built := h.hypertree(&k.seed, layer, key.tree)
			built.path(key.leaf, out[counterSize+chains*n:])
			copy(signed[:], built.root())
		} else {
			k.topPath(key.leaf, out[counterSize+chains*n:])
		}
	}

	return sig, nil
}

// signFors writes the opening of every FORS tree of instance idx, and the FORS public
// key the bottom one-time key signs.
func (k *Key) signFors(h *hasher, idx uint64, leaves *[forsTrees]uint32, out, pk []byte) {
	var roots [forsTrees * n]byte

	bottom := otsKeyOf(0, idx)
	treeSecrets := make([]byte, forsLeaves*n)
	hashed := make([]byte, forsLeaves*n)

	for c := range uint32(forsTrees) {
		opening := out[c*forsOpeningSize : (c+1)*forsOpeningSize]

		h.adrs(bottom, adrsForsPrf, bottom.leaf, 0, c<<forsHeight)
		h.secrets(&k.seed, treeSecrets)

		copy(opening[:n], treeSecrets[leaves[c]*n:(leaves[c]+1)*n])

		for s := range uint32(forsLeaves) {
			leaf := hashed[s*n : (s+1)*n]
			h.adrs(bottom, adrsForsTree, bottom.leaf, 0, (c<<forsHeight)|s)
			h.hash(treeSecrets[s*n:(s+1)*n], leaf)
		}

		// The built tree aliases hashed as its leaves; its path and root are copied out
		// before the next tree overwrites them.
		built := h.buildTree(bottom, adrsForsTree, bottom.leaf, forsHeight, forsIndex(c), hashed)
		built.path(leaves[c], opening[n:])
		copy(roots[c*n:], built.root())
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
	for ; counter < maxAttempts; counter++ {
		if h.encode(key, msg, uint32(counter), &x) {
			break
		}
	}

	if counter == maxAttempts {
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
