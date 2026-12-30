package registration

import (
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"math/bits"

	"github.com/ethereum/go-ethereum/crypto"
)

// leanXMSS parameters (ethereum/lean-xmss): WOTS+C with 80 chains of 4 positions whose
// digits sum to 160, under a Merkle tree of height 32, over 20-byte hashes.
const (
	hashSize   = 20
	chainCount = 80
	chainSteps = 3
	digitSum   = 160
	treeHeight = 32

	xmssPubkeySize    = 2 * hashSize
	xmssMessageSize   = 40
	xmssSignatureSize = 4 + hashSize + chainCount*hashSize + treeHeight*hashSize

	addressSize = 22

	addressChain  = 0
	addressWotsPk = 1
	addressTree   = 2
)

// xmssFrame is FIPS 205's framing of a message under the scheme's context string.
var xmssFrame = append([]byte{0x00, 0x12}, []byte("leanXMSS:160-v1\x00\x00\x00")...)

// oneTimeKey is a leanXMSS key that can sign at a single leaf. The leaf is a real
// one-time key and its Merkle siblings are random, so the key costs a few hundred hashes
// instead of the 2^32 one-time keys of a full tree, and a verifier cannot tell.
type oneTimeKey struct {
	param  []byte
	root   []byte
	leaf   uint32
	chains [][]byte // the 4 positions of each chain, concatenated
	path   []byte
}

func hashNode(keccak crypto.KeccakState, param []byte, kind byte, keypair, word2, word3 uint32, data []byte) []byte {
	buf := make([]byte, hashSize+addressSize, hashSize+addressSize+len(data))
	copy(buf, param)

	// Layer (1 byte) and tree (8 bytes) are always zero.
	address := buf[hashSize:]
	address[9] = kind
	binary.BigEndian.PutUint32(address[10:], keypair)
	binary.BigEndian.PutUint32(address[14:], word2)
	binary.BigEndian.PutUint32(address[18:], word3)

	hash := crypto.HashData(keccak, append(buf, data...))

	return hash.Bytes()[:hashSize]
}

func newOneTimeKey() (*oneTimeKey, error) {
	seed := make([]byte, hashSize+4+chainCount*hashSize+treeHeight*hashSize)
	if _, err := rand.Read(seed); err != nil {
		return nil, fmt.Errorf("could not read randomness: %w", err)
	}

	key := &oneTimeKey{
		param:  seed[:hashSize],
		leaf:   binary.BigEndian.Uint32(seed[hashSize:]),
		chains: make([][]byte, chainCount),
		path:   seed[hashSize+4+chainCount*hashSize:],
	}
	starts := seed[hashSize+4:]
	keccak := crypto.NewKeccakState()

	ends := make([]byte, 0, chainCount*hashSize)
	for i := 0; i < chainCount; i++ {
		value := starts[i*hashSize : (i+1)*hashSize]
		positions := append(make([]byte, 0, (chainSteps+1)*hashSize), value...)

		for step := 0; step < chainSteps; step++ {
			value = hashNode(keccak, key.param, addressChain, key.leaf, uint32(i), uint32(step), value)
			positions = append(positions, value...)
		}

		key.chains[i] = positions
		ends = append(ends, value...)
	}

	node := hashNode(keccak, key.param, addressWotsPk, key.leaf, 0, 0, ends)

	for level := 1; level <= treeHeight; level++ {
		sibling := key.path[(level-1)*hashSize : level*hashSize]
		pair := make([]byte, 0, 2*hashSize)

		if (key.leaf>>uint(level-1))&1 == 0 {
			pair = append(append(pair, node...), sibling...)
		} else {
			pair = append(append(pair, sibling...), node...)
		}

		index := uint32(uint64(key.leaf) >> uint(level))
		node = hashNode(keccak, key.param, addressTree, 0, uint32(level), index, pair)
	}

	key.root = node

	return key, nil
}

func (key *oneTimeKey) publicKey() []byte {
	return append(append(make([]byte, 0, xmssPubkeySize), key.param...), key.root...)
}

// digitsSum adds up the 80 two-bit digits in the first 20 bytes of a digest: every set bit
// counts once, and the high bit of each digit once more.
func digitsSum(digest []byte) int {
	const highBits = 0xaaaaaaaaaaaaaaaa

	a := binary.BigEndian.Uint64(digest)
	b := binary.BigEndian.Uint64(digest[8:])
	c := uint64(binary.BigEndian.Uint32(digest[16:]))

	return bits.OnesCount64(a) + bits.OnesCount64(a&highBits) +
		bits.OnesCount64(b) + bits.OnesCount64(b&highBits) +
		bits.OnesCount64(c) + bits.OnesCount64(c&highBits)
}

// sign signs a 40-byte message. The search for a randomizer whose digits have the required
// sum takes tens of thousands of hashes, which is nearly all the work.
func (key *oneTimeKey) sign(message []byte) ([]byte, error) {
	if len(message) != xmssMessageSize {
		return nil, fmt.Errorf("message has %d bytes, want %d", len(message), xmssMessageSize)
	}

	input := make([]byte, hashSize)
	if _, err := rand.Read(input); err != nil {
		return nil, fmt.Errorf("could not read randomness: %w", err)
	}

	input = append(input, key.param...)
	input = append(input, key.root...)
	input = append(input, xmssFrame...)
	input = append(input, message...)
	input = binary.BigEndian.AppendUint32(input, key.leaf)

	keccak := crypto.NewKeccakState()
	digest := crypto.HashData(keccak, input)

	for counter := uint64(0); digitsSum(digest[:]) != digitSum; counter++ {
		binary.BigEndian.PutUint64(input, counter)
		digest = crypto.HashData(keccak, input)
	}

	signature := make([]byte, 0, xmssSignatureSize)
	signature = binary.BigEndian.AppendUint32(signature, key.leaf)
	signature = append(signature, input[:hashSize]...)

	for i := 0; i < chainCount; i++ {
		digit := int(digest[i/4]>>uint(6-2*(i%4))) & 3
		signature = append(signature, key.chains[i][digit*hashSize:(digit+1)*hashSize]...)
	}

	return append(signature, key.path...), nil
}
