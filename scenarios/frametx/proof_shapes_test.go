package frametx

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"

	"github.com/ethpandaops/spamoor/txtypes"
)

// Every default shape, led by the sender's proof frame, is a valid and mempool
// eligible transaction of the PROOF frame revision.
func TestShapesWithProofFrame(t *testing.T) {
	sender := common.HexToAddress("0x1000")

	for _, name := range defaultShapes {
		t.Run(string(name), func(t *testing.T) {
			shape, err := buildShape(name, shapeParams{
				sender: sender, target: common.HexToAddress("0x2000"), amount: uint256.NewInt(1),
				userOpGas: 30_000, verifyGas: 5_000, frameCount: 3, expiryAt: 1 << 40,
			})
			if err != nil {
				t.Fatal(err)
			}

			frames := append([]*txtypes.Frame{txtypes.Secp256k1ProofFrame(sender)}, shape.frames...)
			tx := txtypes.NewFrameTx(uint256.NewInt(1), sender, 0,
				txtypes.FrameFees{MaxFee: uint256.NewInt(1e18), GasTipCap: uint256.NewInt(1)}, frames, nil)
			tx.ProofFrames = true

			if err := tx.ValidatePayload(); err != nil {
				t.Fatalf("invalid: %v", err)
			}

			if err := tx.ValidateMempoolPrefix(); err != nil {
				t.Fatalf("not mempool eligible: %v", err)
			}
		})
	}
}

// A batch at the frame cap still fits once the sender's proof frame leads it.
func TestBatchShapeLeavesRoomForProofFrame(t *testing.T) {
	sender := common.HexToAddress("0x1000")

	shape, err := buildShape(shapeBatch, shapeParams{
		sender: sender, target: common.HexToAddress("0x2000"), amount: uint256.NewInt(1),
		userOpGas: 30_000, verifyGas: 5_000, frameCount: txtypes.MaxFrames, reservedFrames: 1, expiryAt: 1 << 40,
	})
	if err != nil {
		t.Fatal(err)
	}

	frames := append([]*txtypes.Frame{txtypes.Secp256k1ProofFrame(sender)}, shape.frames...)
	if len(frames) != txtypes.MaxFrames {
		t.Fatalf("%d frames, want %d", len(frames), txtypes.MaxFrames)
	}

	tx := txtypes.NewFrameTx(uint256.NewInt(1), sender, 0,
		txtypes.FrameFees{MaxFee: uint256.NewInt(1e18), GasTipCap: uint256.NewInt(1)}, frames, nil)
	tx.ProofFrames = true

	if err := tx.ValidatePayload(); err != nil {
		t.Fatalf("invalid: %v", err)
	}
}
