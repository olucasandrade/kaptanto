package doctor

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestUnavailableSource(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, kind := range []string{"postgres", "mongodb"} {
		result := Run(ctx, kind+"://127.0.0.1:1/db", nil)
		if result.OK || result.SourceType != kind || len(result.Items) != 1 || result.Items[0].Name != "connect" || result.Items[0].Status != StatusFail {
			t.Fatalf("%s: %+v", kind, result)
		}
	}
}

func TestReadinessReport(t *testing.T) {
	for _, ok := range []bool{false, true} {
		r := &Result{OK: ok, SourceType: "postgres", Items: []Item{{Name: "connect", Status: StatusPass}, {Name: "primary_key", Status: StatusWarn}}}
		if !ok {
			r.add(Item{Name: "replication_privilege", Status: StatusFail, FixSQL: "ALTER ROLE example WITH REPLICATION;\n-- retry"})
		}
		var buf bytes.Buffer
		Render(&buf, r)
		out := buf.String()
		if !strings.Contains(out, "WARN") || strings.Contains(out, "not ready") == ok || strings.Contains(out, "fix: -- retry") == ok {
			t.Fatal(out)
		}
		b, err := MarshalJSON(r)
		if err != nil {
			t.Fatal(err)
		}
		var decoded Result
		if err := json.Unmarshal(b, &decoded); err != nil || decoded.OK != ok || len(decoded.Items) != len(r.Items) {
			t.Fatalf("round trip: %s", b)
		}
	}
}

func TestInvalidMongoURI(t *testing.T) {
	result := Run(t.Context(), "mongodb://localhost:invalid/db", nil)
	if result.OK || len(result.Items) != 1 || !strings.Contains(result.Items[0].Message, "cannot connect to MongoDB") {
		t.Fatalf("invalid URI: %+v", result)
	}
}

func TestReplicaSetCheck(t *testing.T) {
	for _, tc := range []struct {
		hello   map[string]any
		want    Status
		message string
	}{
		{map[string]any{"setName": "rs0"}, StatusPass, "rs0"},
		{map[string]any{"isWritablePrimary": true}, StatusFail, "Change Streams"},
		{map[string]any{"setName": ""}, StatusFail, "Change Streams"},
	} {
		item := replicaSetCheck(tc.hello)
		if item.Name != "replica_set" || item.Status != tc.want || !strings.Contains(item.Message, tc.message) {
			t.Errorf("%v: %+v", tc.hello, item)
		}
	}
}
