package frametx

import (
	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"
	"github.com/sirupsen/logrus"

	"github.com/ethpandaops/spamoor/spamoor"
	"github.com/ethpandaops/spamoor/txtypes"
)

// The frame shapes are independent of how the sender authenticates, so scenarios that
// send them from another kind of account build them through this API. A built shape
// starts at its validation frames: the caller prepends the sender's proof frames.

// ShapeSet is a parsed, weighted list of frame shapes.
type ShapeSet struct {
	shapes *weightedShapes
}

// ShapeParams carries what a shape needs to build its frames.
type ShapeParams struct {
	Sender common.Address
	Target common.Address
	// TargetEmpty reports that the target does not exist yet, so a value transfer to it
	// pays the state gas of an account creation.
	TargetEmpty bool
	Amount      *uint256.Int
	Data        []byte

	UserOpGas uint64
	VerifyGas uint64
	StateGas  uint64
	// FrameCount is the number of user operation frames of the batch shape.
	FrameCount uint64
	// ReservedFrames is how many frames the caller adds, which the frame cap must leave
	// room for.
	ReservedFrames uint64
	// ExpiryAt is the deadline of the expiry shape, in seconds since the epoch.
	ExpiryAt uint64
}

// Shape is a shape's frame list together with the frame statuses a correct client
// reports for it.
type Shape struct {
	Name           string
	Frames         []*txtypes.Frame
	ExpectedStatus []uint64
	// ExpectBodyReverted marks a shape whose ASSERT frame fails, so everything after the
	// validation prefix is discarded.
	ExpectBodyReverted bool
}

// ParseShapes parses a weighted shape list such as "self-verify:10,atomic:2", or "all".
func ParseShapes(spec string) (*ShapeSet, error) {
	shapes, err := parseShapes(spec)
	if err != nil {
		return nil, err
	}

	return &ShapeSet{shapes: shapes}, nil
}

// Build assembles the frames of the shape picked for transaction txIdx.
func (s *ShapeSet) Build(txIdx uint64, p ShapeParams) (*Shape, error) {
	built, err := buildShape(s.shapes.pick(txIdx), shapeParams{
		sender:         p.Sender,
		target:         p.Target,
		amount:         p.Amount,
		data:           p.Data,
		userOpGas:      p.UserOpGas,
		verifyGas:      p.VerifyGas,
		stateGas:       p.StateGas,
		frameCount:     p.FrameCount,
		reservedFrames: p.ReservedFrames,
		expiryAt:       p.ExpiryAt,
		targetEmpty:    p.TargetEmpty,
	})
	if err != nil {
		return nil, err
	}

	return &Shape{
		Name:               string(built.name),
		Frames:             built.frames,
		ExpectedStatus:     built.expectedStatus,
		ExpectBodyReverted: built.expectBodyReverted,
	}, nil
}

// CompareStatuses compares a frame receipt against the statuses a shape expects, and
// returns a description of the disagreement or "" when they match.
func CompareStatuses(expected []uint64, extra *txtypes.FrameReceiptExtra) string {
	return compareStatuses(expected, extra)
}

// FormatStatuses renders the frame statuses of a receipt for logging.
func FormatStatuses(extra *txtypes.FrameReceiptExtra) string {
	return formatStatuses(extra)
}

// ParseEnvelope resolves an --envelope option: "auto" (or "") defers to runtime
// detection, reported by the second return value.
func ParseEnvelope(spec string) (txtypes.FrameExtensions, bool, error) {
	return parseEnvelope(spec)
}

// ResolveExtensions reconciles a parsed --envelope choice with the chain's detected
// frame transaction support. When autoDetect is true, support.Extensions is returned.
// When pinned explicitly, requesting extensions the chain neither advertises nor has
// pending behavioral verification for returns an error, and pinning base EIP-8141 on a
// chain advertising EIP-8250 logs a warning about the 32/128 gas delta.
func ResolveExtensions(pinned txtypes.FrameExtensions, autoDetect bool, support spamoor.FrameSupport, logger logrus.FieldLogger) (txtypes.FrameExtensions, error) {
	return resolveExtensions(pinned, autoDetect, support, logger)
}
