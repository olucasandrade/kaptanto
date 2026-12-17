package rewindapply

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestDecodeLines(t *testing.T) {
	ndjson := "{\"key\":{\"id\":\"1\"},\"row\":{\"id\":\"1\",\"status\":\"paid\"},\"exists\":true}\n" +
		"{\"key\":{\"id\":\"2\"},\"row\":null,\"exists\":false}\n"
	lines, err := DecodeLines(strings.NewReader(ndjson))
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 2 || !lines[0].Exists || lines[1].Exists || lines[0].Key == nil || lines[0].Row == nil {
		t.Fatalf("unexpected lines: %+v", lines)
	}
	if _, err := DecodeLines(strings.NewReader("not json\n")); err == nil {
		t.Fatal("expected decode error")
	}
}

func TestNormalizedKeyEquivalence(t *testing.T) {
	a := map[string]any{"id": "1"}
	b := normalizeViaJSON(map[string]any{"id": int32(1)})
	if normalizedKeyString(a) != normalizedKeyString(b) {
		t.Fatalf("expected equivalent keys: %q vs %q", normalizedKeyString(a), normalizedKeyString(b))
	}
	orig := json.RawMessage(`{"id":42}`)
	v, err := decodeJSONValue(orig)
	if err != nil {
		t.Fatal(err)
	}
	if normalizedKeyString(v.(map[string]any)) != `{"id":"42"}` {
		t.Fatalf("unexpected normalized key: %s", normalizedKeyString(v.(map[string]any)))
	}
}
