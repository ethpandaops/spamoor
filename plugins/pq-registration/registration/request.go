package registration

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math/big"
	"strconv"
	"strings"

	"github.com/ethereum/go-ethereum/crypto"
)

// Request kinds, as named in the --kinds option.
const (
	// KindValid registers a fresh key with a valid proof of possession.
	KindValid = "valid"
	// KindInvalidProof breaks the last Merkle sibling, so the contract does all of the
	// verification work before it reverts.
	KindInvalidProof = "invalid-proof"
	// KindConsolidation names a target validator and carries no proof.
	KindConsolidation = "consolidation"
)

const (
	blsPubkeySize = 48
	vrfDataSize   = 40

	validatorRequestSize     = blsPubkeySize + xmssPubkeySize + vrfDataSize + 2 + xmssSignatureSize
	builderRequestSize       = blsPubkeySize + xmssPubkeySize + xmssSignatureSize
	consolidationRequestSize = blsPubkeySize + 32 + blsPubkeySize
)

var popDomain = crypto.Keccak256([]byte("leanXMSS registration proof of possession v1"))

// registration is the material of one request, kept so it can be sent more than once: the
// proof does not name the sender, and the contract does not look for duplicates.
type registration struct {
	blsPubkey  []byte
	xmssPubkey []byte
	signature  []byte
}

func popMessage(chainID *big.Int, blsPubkey, xmssPubkey []byte) []byte {
	id := make([]byte, 32)
	chainID.FillBytes(id)

	return append(crypto.Keccak256(popDomain, id, blsPubkey, xmssPubkey), make([]byte, 8)...)
}

func newRegistration(chainID *big.Int, blsPubkey []byte) (*registration, error) {
	key, err := newOneTimeKey()
	if err != nil {
		return nil, err
	}

	signature, err := key.sign(popMessage(chainID, blsPubkey, key.publicKey()))
	if err != nil {
		return nil, err
	}

	return &registration{
		blsPubkey:  blsPubkey,
		xmssPubkey: key.publicKey(),
		signature:  signature,
	}, nil
}

// calldata encodes the registration for the validator or the builder contract. The VRF data
// of a validator is not covered by the proof, so it is fresh in every request.
func (r *registration) calldata(builder bool, sweepThreshold uint16, breakProof bool) ([]byte, error) {
	data := make([]byte, 0, validatorRequestSize)
	data = append(data, r.blsPubkey...)
	data = append(data, r.xmssPubkey...)

	if !builder {
		vrfData := make([]byte, vrfDataSize)
		if _, err := rand.Read(vrfData); err != nil {
			return nil, fmt.Errorf("could not read randomness: %w", err)
		}

		data = append(data, vrfData...)
		data = binary.LittleEndian.AppendUint16(data, sweepThreshold)
	}

	data = append(data, r.signature...)
	if breakProof {
		data[len(data)-1] ^= 0x01
	}

	return data, nil
}

func consolidationCalldata(source, target []byte) []byte {
	data := make([]byte, 0, consolidationRequestSize)
	data = append(data, source...)
	data = append(data, make([]byte, 32)...)

	return append(data, target...)
}

// randomBlsPubkey returns 48 bytes shaped like a compressed BLS public key. No validator has
// it, so the consensus layer ignores the request after its public key lookup.
func randomBlsPubkey() ([]byte, error) {
	pubkey := make([]byte, blsPubkeySize)
	if _, err := rand.Read(pubkey); err != nil {
		return nil, fmt.Errorf("could not read randomness: %w", err)
	}

	pubkey[0] = pubkey[0]&0x0f | 0x80

	return pubkey, nil
}

func splitList(list string) []string {
	items := []string{}

	for _, item := range strings.Split(list, ",") {
		if item = strings.TrimSpace(item); item != "" {
			items = append(items, item)
		}
	}

	return items
}

func parsePubkeys(list string) ([][]byte, error) {
	pubkeys := [][]byte{}

	for _, item := range splitList(list) {
		pubkey, err := hex.DecodeString(strings.TrimPrefix(item, "0x"))
		if err != nil || len(pubkey) != blsPubkeySize {
			return nil, fmt.Errorf("invalid BLS public key %q", item)
		}

		pubkeys = append(pubkeys, pubkey)
	}

	return pubkeys, nil
}

// parseKinds expands a weighted list such as "valid:3,consolidation" into a schedule with
// one entry per unit of weight.
func parseKinds(list string) ([]string, error) {
	schedule := []string{}

	for _, item := range splitList(list) {
		kind, weightStr, hasWeight := strings.Cut(item, ":")
		weight := uint64(1)

		if hasWeight {
			var err error
			if weight, err = strconv.ParseUint(weightStr, 10, 16); err != nil {
				return nil, fmt.Errorf("invalid weight in %q: %w", item, err)
			}
		}

		if kind != KindValid && kind != KindInvalidProof && kind != KindConsolidation {
			return nil, fmt.Errorf("unknown request kind %q (use %s, %s or %s)", kind, KindValid, KindInvalidProof, KindConsolidation)
		}

		for i := uint64(0); i < weight; i++ {
			schedule = append(schedule, kind)
		}
	}

	if len(schedule) == 0 {
		return nil, fmt.Errorf("no request kinds selected")
	}

	return schedule, nil
}
