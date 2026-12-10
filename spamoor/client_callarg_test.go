package spamoor

import (
	"encoding/json"
	"testing"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"

	"github.com/ethpandaops/spamoor/txtypes"
)

func TestToCallArgAuthorizationList(t *testing.T) {
	t.Parallel()

	to := common.HexToAddress("0x1111111111111111111111111111111111111111")
	delegate := common.HexToAddress("0x2222222222222222222222222222222222222222")

	// Empty authorization list should be omitted.
	plain, ok := toCallArg(ethereum.CallMsg{To: &to}).(map[string]any)
	if !ok {
		t.Fatal("toCallArg did not return map[string]any")
	}

	if _, exists := plain["authorizationList"]; exists {
		t.Fatal("unexpected authorizationList key for empty slice")
	}

	// Non-empty authorization list must be serialized into the RPC call object.
	auth := txtypes.SetCodeAuthorization{
		ChainID: *uint256.NewInt(1),
		Address: delegate,
		Nonce:   7,
	}

	withAuth, ok := toCallArg(ethereum.CallMsg{
		To:                &to,
		AuthorizationList: []txtypes.SetCodeAuthorization{auth},
	}).(map[string]any)
	if !ok {
		t.Fatal("toCallArg did not return map[string]any")
	}

	if _, exists := withAuth["authorizationList"]; !exists {
		t.Fatal("missing authorizationList key")
	}

	raw, err := json.Marshal(withAuth)
	if err != nil {
		t.Fatalf("json.Marshal(toCallArg): %v", err)
	}

	var decoded struct {
		AuthorizationList []txtypes.SetCodeAuthorization `json:"authorizationList"`
	}

	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}

	if len(decoded.AuthorizationList) != 1 || decoded.AuthorizationList[0].Address != delegate || decoded.AuthorizationList[0].Nonce != 7 {
		t.Fatalf("round-trip authorizationList mismatch: %+v", decoded.AuthorizationList)
	}
}
