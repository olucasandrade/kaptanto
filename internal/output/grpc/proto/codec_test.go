package proto

import "testing"

func TestForcedJSONCodec(t *testing.T) {
	c := JSONCodec{}
	if c.Name() != "proto" {
		t.Fatalf("unexpected stub codec name %q", c.Name())
	}
	payload := map[string]string{"consumer": "reader"}
	b, err := c.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]string
	if err := c.Unmarshal(b, &got); err != nil || got["consumer"] != "reader" {
		t.Fatalf("round trip: %v, %v", got, err)
	}
	if c.Unmarshal([]byte("{"), &got) == nil {
		t.Fatal("malformed payload accepted")
	}
}
