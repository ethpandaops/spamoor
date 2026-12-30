package registration

import (
	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"

	"github.com/ethpandaops/spamoor/utils"
)

// constructorSource returns the code that follows it.
const constructorSource = `
	push @.start
	codesize
	sub
	dup1
	push @.start
	push0
	codecopy
	push0
	return

.start:
`

// batcherSource is a contract that makes one call per request in its calldata, which is
// target (32) || value per call (32) || request size (32) || requests. It ignores failed
// calls, so an invalid request does not take the others with it, and returns what is left
// of the value to the caller. The stack holds the calldata offset of the next request.
const batcherSource = `
	push 96                ; [offset]

loop:
	dup1                   ; [offset, offset]
	calldatasize           ; [size, offset, offset]
	gt                     ; [more, offset]
	iszero                 ; [done, offset]
	jumpi @done            ; [offset]

	push 64
	calldataload           ; [len, offset]
	dup1
	dup3
	push0
	calldatacopy           ; [len, offset]

	push0
	push0                  ; [0, 0, len, offset]
	dup3                   ; [len, 0, 0, len, offset]
	push0                  ; [0, len, 0, 0, len, offset]
	push 32
	calldataload           ; [value, 0, len, 0, 0, len, offset]
	push0
	calldataload           ; [target, value, 0, len, 0, 0, len, offset]
	gas
	call                   ; [ok, len, offset]
	pop
	add                    ; [offset]
	jump @loop

done:
	push0
	push0
	push0
	push0
	selfbalance
	caller
	gas
	call
	stop
`

func batcherInitcode() ([]byte, error) {
	constructor, err := utils.CompileGeas(constructorSource)
	if err != nil {
		return nil, err
	}

	runtime, err := utils.CompileGeas(batcherSource)
	if err != nil {
		return nil, err
	}

	return append(constructor, runtime...), nil
}

// batchCalldata encodes a call to the batcher. All requests must have the same size.
func batchCalldata(target common.Address, fee *uint256.Int, requests [][]byte) []byte {
	data := common.LeftPadBytes(target.Bytes(), 32)
	data = append(data, common.LeftPadBytes(fee.Bytes(), 32)...)
	data = append(data, common.LeftPadBytes(uint256.NewInt(uint64(len(requests[0]))).Bytes(), 32)...)

	for _, request := range requests {
		data = append(data, request...)
	}

	return data
}
