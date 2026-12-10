package spamoor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
)

type stubRPCError struct {
	code int
	msg  string
}

func (e stubRPCError) Error() string  { return e.msg }
func (e stubRPCError) ErrorCode() int { return e.code }

func TestRPCErrorCode(t *testing.T) {
	t.Parallel()

	if code, ok := RPCErrorCode(nil); ok || code != 0 {
		t.Fatalf("RPCErrorCode(nil) = (%d, %v), want (0, false)", code, ok)
	}

	if code, ok := RPCErrorCode(errors.New("plain error")); ok || code != 0 {
		t.Fatalf("RPCErrorCode(plain) = (%d, %v), want (0, false)", code, ok)
	}

	wrapped := fmt.Errorf("rpc call failed: %w", stubRPCError{code: -32000, msg: "execution reverted"})
	if code, ok := RPCErrorCode(wrapped); !ok || code != -32000 {
		t.Fatalf("RPCErrorCode(wrapped) = (%d, %v), want (-32000, true)", code, ok)
	}
}

func TestClientCallContractAndCallRPC(t *testing.T) {
	t.Parallel()

	var gotMethod string
	var gotParams []json.RawMessage

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage   `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		gotMethod = req.Method
		gotParams = req.Params

		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "eth_call":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":"0xdeadbeef"}`, req.ID)
		case "custom_err":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32000,"message":"execution halted"}}`, req.ID)
		default:
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":"ok"}`, req.ID)
		}
	}))
	defer srv.Close()

	client, err := NewClient(&ClientOptions{RpcHost: srv.URL})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}

	to := common.HexToAddress("0x1111111111111111111111111111111111111111")
	out, err := client.CallContract(context.Background(), ethereum.CallMsg{
		To:   &to,
		Data: []byte{0x01, 0x02},
	}, big.NewInt(42))
	if err != nil {
		t.Fatalf("CallContract failed: %v", err)
	}
	if !bytes.Equal(out, []byte{0xde, 0xad, 0xbe, 0xef}) {
		t.Fatalf("CallContract returned %x, want deadbeef", out)
	}
	if gotMethod != "eth_call" || len(gotParams) != 2 || string(gotParams[1]) != `"0x2a"` {
		t.Fatalf("unexpected eth_call request: method=%s params=%v", gotMethod, gotParams)
	}

	var res string
	if err := client.CallRPC(context.Background(), &res, "custom_ok"); err != nil {
		t.Fatalf("CallRPC(custom_ok) failed: %v", err)
	}
	if res != "ok" {
		t.Fatalf("CallRPC(custom_ok) = %q, want %q", res, "ok")
	}

	err = client.CallRPC(context.Background(), &res, "custom_err")
	if err == nil {
		t.Fatal("CallRPC(custom_err) succeeded, want error")
	}
	if code, ok := RPCErrorCode(err); !ok || code != -32000 {
		t.Fatalf("RPCErrorCode(custom_err) = (%d, %v), want (-32000, true)", code, ok)
	}
}
