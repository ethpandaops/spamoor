package frametxfuzz

import (
	"github.com/ethereum/go-ethereum/common"

	"github.com/ethpandaops/spamoor/txtypes"
)

// The introspection sweep: operations that make each instruction EIP-8141 and its
// extensions introduce execute inside a frame. Returned values are discarded.
//
// What the sweep respects is where an instruction halts by definition, since a frame that
// halts stops exercising anything after it:
//
//   - FRAMEPARAM's status and gas-used parameters halt for the current or a later frame;
//   - TXTRACE and EVENTDATACOPY exist only inside an ASSERT frame, and their indexed
//     parameters halt past the end of the table they index.

// appendReads adds the introspection sweep for a frame at the given index.
func appendReads(script *ProbeScript, recipe *Recipe, sender common.Address, frameIndex int) {
	appendTxParamReads(script, recipe)
	appendFrameParamReads(script, frameIndex)
	appendHasClaimReads(script, sender)
}

// appendTxParamReads sweeps the transaction-scoped parameters.
func appendTxParamReads(script *ProbeScript, recipe *Recipe) {
	for _, param := range []uint8{
		TxParamTxType, TxParamNonce, TxParamSender,
		TxParamGasTipCap, TxParamMaxFee, TxParamBlobHashCount,
		TxParamFrameCount, TxParamFrameIndex, TxParamStateGasLeft,
	} {
		script.ReadTxParam(param)
	}

	if recipe.NonceKeys > 0 {
		// EIP-8250's indices, defined whatever key set the transaction selects.
		for _, param := range []uint8{TxParamLegacyNonce, TxParamNonceKeyCount, TxParamNonceKeysHash, TxParamNonceKey0} {
			script.ReadTxParam(param)
		}
	}
}

// appendFrameParamReads sweeps the frame-scoped parameters.
func appendFrameParamReads(script *ProbeScript, frameIndex int) {
	for _, param := range []uint8{
		FrameParamTarget, FrameParamExecutionLimit, FrameParamMode, FrameParamFlags,
		FrameParamDataLength, FrameParamAllowedScope, FrameParamAtomicBatch,
		FrameParamValue, FrameParamStateLimit,
	} {
		script.ReadFrameParam(param, frameIndex)
	}

	// Status and gas used are defined only for frames that have completed, so they are
	// read against the frame before this one.
	if frameIndex > 0 {
		for _, param := range []uint8{FrameParamStatus, FrameParamExecutionUsed, FrameParamStateUsed} {
			script.ReadFrameParam(param, frameIndex-1)
		}
	}

	// One word of another frame's data, which is what FRAMEDATALOAD is for.
	if frameIndex > 0 {
		script.ReadFrameData(frameIndex-1, 0)
	}
}

// appendHasClaimReads exercises HASCLAIM against the sender's secp256k1 claim and an
// unmatched claim under LEANSPHINCS_VERIFIER.
func appendHasClaimReads(script *ProbeScript, sender common.Address) {
	script.ReadHasClaim(txtypes.Secp256k1Verifier, common.BytesToHash(sender.Bytes()), common.Hash{})
	script.ReadHasClaim(txtypes.LeanSphincsVerifier, common.Hash{0x01}, common.Hash{0x02})
}

// appendAssertReads sweeps EIP-7906's assertion instructions from inside an ASSERT frame.
//
// The count parameters are defined for any transaction. The balance table always has an
// entry, since the payer's pre-charge is a balance change, so its index 0 is safe to
// read. The event table is only read when an earlier probe frame emitted a log, and even
// then a batch unroll can have discarded it: a halt there is the whole-body revert
// EIP-7906 specifies, which is as much a case as the read.
func appendAssertReads(script *ProbeScript, recipe *Recipe) {
	for _, param := range assertTraceCounts {
		script.ReadTxTrace(param, 0)
	}

	for _, param := range assertTraceBalance {
		script.ReadTxTrace(param, 0)
	}

	if !recipe.emitsLog() {
		return
	}

	for _, param := range assertTraceEvent {
		script.ReadTxTrace(param, 0)
	}

	script.ReadEventData(0, 0, 32)
}
