package bidi

import (
	"encoding/json"
	"testing"
)

func TestHeaderPairsFromRawObject(t *testing.T) {
	pairs, err := headerPairsFromRaw(json.RawMessage(`{"X-Test":"1","Authorization":"Bearer abc"}`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(pairs) != 2 {
		t.Fatalf("got %d pairs, want 2: %+v", len(pairs), pairs)
	}
	got := map[string]string{}
	for _, p := range pairs {
		got[p.Name] = p.Value
	}
	if got["X-Test"] != "1" || got["Authorization"] != "Bearer abc" {
		t.Fatalf("unexpected pairs: %+v", got)
	}
}

func TestHeaderPairsFromRawArray(t *testing.T) {
	pairs, err := headerPairsFromRaw(json.RawMessage(`[{"name":"X-Test","value":"1"}]`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(pairs) != 1 || pairs[0].Name != "X-Test" || pairs[0].Value != "1" {
		t.Fatalf("unexpected pairs: %+v", pairs)
	}
}
