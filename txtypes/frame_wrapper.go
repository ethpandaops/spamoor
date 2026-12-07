package txtypes

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/rlp"
)

// EIP-8288 mempool wrappers.
//
// A transaction with dependency frames does not travel alone: it is submitted in a
// wrapper carrying the proofs of its dependencies. The EIP defines the wrapper as a
// mempool object only; eth_sendProofWrapper is the RPC method clients take it through.
const (
	// ProofWrapperModeDirect carries one proof per dependency.
	ProofWrapperModeDirect = 0

	// ProofWrapperModeRecursive carries one dependency proof, a recursive STARK over all
	// dependencies.
	ProofWrapperModeRecursive = 1

	// Dependency limits of a wrapper, in either mode.
	MaxLeanSigDepsPerWrapper   = 16
	MaxLeanStarkDepsPerWrapper = 1
)

// ErrInvalidProofWrapper is the base error for a malformed mempool wrapper.
var ErrInvalidProofWrapper = errors.New("invalid proof wrapper")

// ProofWrapper is the mempool wrapper [transactions, mode, content], whose content is
// [deps, proofs] in a direct wrapper and [deps, dependency_proof] in a recursive one.
//
// Transactions are frame transactions and Dependencies is the canonical union of their
// dependencies. A direct wrapper holds one entry of Proofs per dependency, in the same
// order; a recursive one holds DependencyProof, whose public input is DependenciesHash
// of the dependencies.
type ProofWrapper struct {
	Transactions    []*Transaction
	Mode            uint8
	Dependencies    []FrameDependency
	Proofs          [][]byte
	DependencyProof []byte
}

// NewDirectProofWrapper builds the direct wrapper of txs: it takes the union of their
// dependencies and looks up the proof of each one in proofs,
// which is keyed by the resolved dependency, the one carrying a transaction's signature
// hash where its frame carries zero.
func NewDirectProofWrapper(txs []*Transaction, proofs map[FrameDependency][]byte) (*ProofWrapper, error) {
	wrapper := &ProofWrapper{Mode: ProofWrapperModeDirect}

	if err := wrapper.setTransactions(txs); err != nil {
		return nil, err
	}

	wrapper.Proofs = make([][]byte, 0, len(wrapper.Dependencies))

	for _, dep := range wrapper.Dependencies {
		proof, ok := proofs[dep]
		if !ok {
			return nil, fmt.Errorf("%w: no proof for the %s dependency over %s under %s",
				ErrInvalidProofWrapper, dep.Scheme, dep.DataHash, dep.VerificationKey)
		}

		wrapper.Proofs = append(wrapper.Proofs, proof)
	}

	return wrapper, nil
}

// NewRecursiveProofWrapper builds the recursive wrapper of txs around dependencyProof,
// a recursive STARK over the union of their dependencies.
func NewRecursiveProofWrapper(txs []*Transaction, dependencyProof []byte) (*ProofWrapper, error) {
	wrapper := &ProofWrapper{Mode: ProofWrapperModeRecursive, DependencyProof: dependencyProof}

	if err := wrapper.setTransactions(txs); err != nil {
		return nil, err
	}

	return wrapper, nil
}

// setTransactions stores txs together with the union of their dependencies.
func (w *ProofWrapper) setTransactions(txs []*Transaction) error {
	deps, err := wrappedDependencies(txs)
	if err != nil {
		return err
	}

	w.Transactions = txs
	w.Dependencies = deps

	return nil
}

// wrappedDependencies returns the canonical union of the transactions' dependencies.
func wrappedDependencies(txs []*Transaction) ([]FrameDependency, error) {
	union := make([]FrameDependency, 0, len(txs))

	for i, tx := range txs {
		frameTx, ok := tx.Inner().(*FrameTx)
		if !ok {
			return nil, fmt.Errorf("%w: transaction %d is not a frame transaction", ErrInvalidProofWrapper, i)
		}

		deps, err := frameTx.Dependencies()
		if err != nil {
			return nil, err
		}

		union = append(union, deps...)
	}

	return CanonicalDependencies(union), nil
}

// Validate checks the wrapper against the rules a mempool node applies before it looks
// at the proofs themselves: every transaction being valid and within its own dependency
// limits, the dependency list being the canonical union of the transactions'
// dependencies, the wrapper's dependency limits, and the mode's own shape.
func (w *ProofWrapper) Validate() error {
	if len(w.Transactions) == 0 {
		return fmt.Errorf("%w: no transactions", ErrInvalidProofWrapper)
	}

	for i, tx := range w.Transactions {
		frameTx, ok := tx.Inner().(*FrameTx)
		if !ok {
			return fmt.Errorf("%w: transaction %d is not a frame transaction", ErrInvalidProofWrapper, i)
		}

		if err := frameTx.ValidatePayload(); err != nil {
			return fmt.Errorf("%w: transaction %d: %w", ErrInvalidProofWrapper, i, err)
		}

		if err := frameTx.validateDependencyLimits(); err != nil {
			return fmt.Errorf("%w: transaction %d: %w", ErrInvalidProofWrapper, i, err)
		}
	}

	deps, err := wrappedDependencies(w.Transactions)
	if err != nil {
		return err
	}

	if len(deps) != len(w.Dependencies) {
		return fmt.Errorf("%w: %d dependencies listed, the transactions declare %d",
			ErrInvalidProofWrapper, len(w.Dependencies), len(deps))
	}

	for i := range deps {
		if deps[i] != w.Dependencies[i] {
			return fmt.Errorf("%w: dependency %d is not the one the transactions declare",
				ErrInvalidProofWrapper, i)
		}
	}

	switch w.Mode {
	case ProofWrapperModeDirect:
		if len(w.Proofs) != len(w.Dependencies) {
			return fmt.Errorf("%w: %d proofs for %d dependencies",
				ErrInvalidProofWrapper, len(w.Proofs), len(w.Dependencies))
		}
	case ProofWrapperModeRecursive:
		if len(w.DependencyProof) == 0 {
			return fmt.Errorf("%w: recursive wrapper without a proof", ErrInvalidProofWrapper)
		}
	default:
		return fmt.Errorf("%w: unknown mode %d", ErrInvalidProofWrapper, w.Mode)
	}

	return w.validateLimits()
}

// validateLimits checks the wrapper's dependency limits.
func (w *ProofWrapper) validateLimits() error {
	sigs, starks := 0, 0

	for _, dep := range w.Dependencies {
		if dep.Scheme == DepSchemeLeanStark {
			starks++
		} else {
			sigs++
		}
	}

	if sigs > MaxLeanSigDepsPerWrapper {
		return fmt.Errorf("%w: %d leanSPHINCS dependencies, a wrapper holds %d",
			ErrInvalidProofWrapper, sigs, MaxLeanSigDepsPerWrapper)
	}

	if starks > MaxLeanStarkDepsPerWrapper {
		return fmt.Errorf("%w: %d leanSTARK dependencies, a wrapper holds %d",
			ErrInvalidProofWrapper, starks, MaxLeanStarkDepsPerWrapper)
	}

	return nil
}

// rlpProofWrapper is the wrapper's wire form. The content list differs by mode, so it
// is carried raw.
type rlpProofWrapper struct {
	Transactions [][]byte
	Mode         uint8
	Content      rlp.RawValue
}

// rlpDirectContent is the content of a direct wrapper.
type rlpDirectContent struct {
	Dependencies [][]byte
	Proofs       [][]byte
}

// rlpRecursiveContent is the content of a recursive wrapper.
type rlpRecursiveContent struct {
	Dependencies    [][]byte
	DependencyProof []byte
}

// MarshalBinary returns the wrapper's RLP encoding, the argument of
// eth_sendProofWrapper. Transactions are encoded in their network form.
func (w *ProofWrapper) MarshalBinary() ([]byte, error) {
	wire := rlpProofWrapper{
		Transactions: make([][]byte, 0, len(w.Transactions)),
		Mode:         w.Mode,
	}

	for i, tx := range w.Transactions {
		encoded, err := tx.MarshalNetwork()
		if err != nil {
			return nil, fmt.Errorf("failed encoding transaction %d: %w", i, err)
		}

		wire.Transactions = append(wire.Transactions, encoded)
	}

	deps := make([][]byte, 0, len(w.Dependencies))
	for _, dep := range w.Dependencies {
		deps = append(deps, EncodeDependencies([]FrameDependency{dep}))
	}

	var content any

	switch w.Mode {
	case ProofWrapperModeDirect:
		proofs := w.Proofs
		if proofs == nil {
			proofs = [][]byte{}
		}

		content = &rlpDirectContent{Dependencies: deps, Proofs: proofs}
	case ProofWrapperModeRecursive:
		content = &rlpRecursiveContent{Dependencies: deps, DependencyProof: w.DependencyProof}
	default:
		return nil, fmt.Errorf("%w: unknown mode %d", ErrInvalidProofWrapper, w.Mode)
	}

	var err error

	if wire.Content, err = rlp.EncodeToBytes(content); err != nil {
		return nil, err
	}

	return rlp.EncodeToBytes(&wire)
}

// UnmarshalBinary decodes a wrapper from its RLP encoding. It checks the encoding only;
// Validate checks the wrapper against its transactions.
func (w *ProofWrapper) UnmarshalBinary(data []byte) error {
	var wire rlpProofWrapper
	if err := rlp.DecodeBytes(data, &wire); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidProofWrapper, err)
	}

	decoded := ProofWrapper{
		Transactions: make([]*Transaction, 0, len(wire.Transactions)),
		Mode:         wire.Mode,
	}

	for i, raw := range wire.Transactions {
		tx, err := DecodeTx(raw)
		if err != nil {
			return fmt.Errorf("%w: transaction %d: %v", ErrInvalidProofWrapper, i, err)
		}

		decoded.Transactions = append(decoded.Transactions, tx)
	}

	var deps [][]byte

	switch wire.Mode {
	case ProofWrapperModeDirect:
		var content rlpDirectContent
		if err := rlp.DecodeBytes(wire.Content, &content); err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidProofWrapper, err)
		}

		deps, decoded.Proofs = content.Dependencies, content.Proofs
	case ProofWrapperModeRecursive:
		var content rlpRecursiveContent
		if err := rlp.DecodeBytes(wire.Content, &content); err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidProofWrapper, err)
		}

		deps, decoded.DependencyProof = content.Dependencies, content.DependencyProof
	default:
		return fmt.Errorf("%w: unknown mode %d", ErrInvalidProofWrapper, wire.Mode)
	}

	decoded.Dependencies = make([]FrameDependency, 0, len(deps))

	for i, triple := range deps {
		if len(triple) != DependencyTripleBytes || !bytes.Equal(triple[:31], make([]byte, 31)) {
			return fmt.Errorf("%w: dependency %d is not a %d-byte triple", ErrInvalidProofWrapper, i, DependencyTripleBytes)
		}

		dep := (&Frame{Mode: FrameModeDepVerify, Data: triple}).Dependencies()[0]
		if !dep.Scheme.Allowed() {
			return fmt.Errorf("%w: dependency %d declares the %s scheme", ErrInvalidProofWrapper, i, dep.Scheme)
		}

		decoded.Dependencies = append(decoded.Dependencies, dep)
	}

	*w = decoded

	return nil
}
