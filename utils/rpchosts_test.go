package utils

import (
	"reflect"
	"testing"
)

func TestSplitRpcHosts(t *testing.T) {
	got := SplitRpcHosts([]string{
		"http://a:8545,http://b:8545",
		"group(private,-default)name(Private Intake)http://c:8080/rpc",
		"headers(X-A:1|X-B:2)group(x,y)http://d, ,",
	})
	want := []string{
		"http://a:8545",
		"http://b:8545",
		"group(private,-default)name(Private Intake)http://c:8080/rpc",
		"headers(X-A:1|X-B:2)group(x,y)http://d",
	}

	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}
