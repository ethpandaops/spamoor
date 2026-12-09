package txtypes

import (
	"encoding/binary"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

// Protocol state derivations for EIP-8272 recent roots. Reading the resulting slots is
// the caller's business.

// EIP-8272 recent root constants.
const (
	// RecentRootLength is the number of entries a root source can hold, so a source
	// overwrites itself once every RecentRootLength slots.
	RecentRootLength = 8192

	// RecentRootUsableWindow is the largest current_slot - slot a reference may have.
	RecentRootUsableWindow = 8191

	// RecentRootWriteLength is the exact calldata length the recent root contract
	// accepts: a 32-byte salt followed by a 32-byte root. Anything else reverts.
	RecentRootWriteLength = 64
)

var (
	// RecentRootEntryDomain separates committed entry hashes from storage keys.
	RecentRootEntryDomain = crypto.Keccak256Hash([]byte("RECENT_ROOT_ENTRY"))

	// RecentRootStorageDomain separates storage keys from committed entry hashes.
	RecentRootStorageDomain = crypto.Keccak256Hash([]byte("RECENT_ROOT_STORAGE"))
)

// RecentRootReference is one tuple of an EIP-8272 recent root verifier frame: a root a
// source committed during a slot.
type RecentRootReference struct {
	SourceID common.Hash
	Slot     uint64
	Root     common.Hash
}

// Copy returns a copy of the reference.
func (r *RecentRootReference) Copy() *RecentRootReference {
	cpy := *r

	return &cpy
}

// RecentRootVerifyData packs references as the recent root contract's validation
// calldata: the concatenation of source_id || uint64_be(slot) || root, with no selector
// or length prefix. Its length is never 64 bytes, so it cannot be mistaken for a write.
func RecentRootVerifyData(references []*RecentRootReference) []byte {
	data := make([]byte, 0, len(references)*RecentRootTupleBytes)

	for _, ref := range references {
		data = append(data, ref.SourceID.Bytes()...)
		data = binary.BigEndian.AppendUint64(data, ref.Slot)
		data = append(data, ref.Root.Bytes()...)
	}

	return data
}

// ParseRecentRootVerifyData unpacks validation calldata into its references. It
// rejects what the contract rejects: empty data, a length that is not whole tuples, or
// more than MaxRecentRootReferences of them.
func ParseRecentRootVerifyData(data []byte) ([]*RecentRootReference, error) {
	if len(data) == 0 || len(data)%RecentRootTupleBytes != 0 {
		return nil, fmt.Errorf("%w: recent root data of %d bytes is not whole %d-byte tuples",
			ErrInvalidFrameTx, len(data), RecentRootTupleBytes)
	}

	count := len(data) / RecentRootTupleBytes
	if count > MaxRecentRootReferences {
		return nil, fmt.Errorf("%w: %d recent root references exceeds the cap of %d",
			ErrInvalidFrameTx, count, MaxRecentRootReferences)
	}

	references := make([]*RecentRootReference, 0, count)

	for i := 0; i < count; i++ {
		tuple := data[i*RecentRootTupleBytes : (i+1)*RecentRootTupleBytes]

		references = append(references, &RecentRootReference{
			SourceID: common.BytesToHash(tuple[:32]),
			Slot:     binary.BigEndian.Uint64(tuple[32:40]),
			Root:     common.BytesToHash(tuple[40:72]),
		})
	}

	return references, nil
}

// RecentRootSourceID returns the identifier of a root source, keccak256(address || salt).
//
// A single address addresses as many independent sources as it has salts.
func RecentRootSourceID(source common.Address, salt common.Hash) common.Hash {
	buf := make([]byte, 0, 52)
	buf = append(buf, source.Bytes()...)
	buf = append(buf, salt.Bytes()...)

	return crypto.Keccak256Hash(buf)
}

// RecentRootEntryHash returns the value the recent root contract commits for a
// (source, slot, root) triple. A reference is valid only when the source's storage
// holds exactly this hash.
func RecentRootEntryHash(sourceID common.Hash, slot uint64, root common.Hash) common.Hash {
	buf := make([]byte, 0, 104)
	buf = append(buf, RecentRootEntryDomain.Bytes()...)
	buf = append(buf, sourceID.Bytes()...)
	buf = binary.BigEndian.AppendUint64(buf, slot)
	buf = append(buf, root.Bytes()...)

	return crypto.Keccak256Hash(buf)
}

// RecentRootStorageKey returns the RecentRootAddress storage key holding a source's
// entry for a ring index. Use RecentRootIndex to derive the index from a slot.
func RecentRootStorageKey(sourceID common.Hash, index uint64) common.Hash {
	buf := make([]byte, 0, 72)
	buf = append(buf, RecentRootStorageDomain.Bytes()...)
	buf = append(buf, sourceID.Bytes()...)
	buf = binary.BigEndian.AppendUint64(buf, index)

	return crypto.Keccak256Hash(buf)
}

// RecentRootIndex returns the ring index a slot's entry occupies.
func RecentRootIndex(slot uint64) uint64 { return slot % RecentRootLength }

// RecentRootSlotStorageKey is the common case of RecentRootStorageKey: the key holding
// whatever a source committed during a given slot.
func RecentRootSlotStorageKey(sourceID common.Hash, slot uint64) common.Hash {
	return RecentRootStorageKey(sourceID, RecentRootIndex(slot))
}

// RecentRootWriteCalldata builds the recent root contract's only call: salt || root,
// exactly RecentRootWriteLength bytes, sent with zero value and not through
// DELEGATECALL, or the call reverts.
func RecentRootWriteCalldata(salt, root common.Hash) []byte {
	data := make([]byte, 0, RecentRootWriteLength)
	data = append(data, salt.Bytes()...)
	data = append(data, root.Bytes()...)

	return data
}

// RecentRootReferenceUsable reports whether a reference to slot may be declared by a
// transaction executing in currentSlot. A root written during slot S becomes usable in
// S+1 and stays usable for RecentRootUsableWindow slots.
func RecentRootReferenceUsable(currentSlot, slot uint64) bool {
	if currentSlot <= slot {
		return false
	}

	return currentSlot-slot <= RecentRootUsableWindow
}
