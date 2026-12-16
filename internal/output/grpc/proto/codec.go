package proto

import "encoding/json"

// JSONCodec encodes the hand-written proto stub structs as JSON. Both the
// server constructors and the listen gRPC client force this codec locally,
// avoiding a process-global encoding.RegisterCodec("proto") override that
// would break real protobuf gRPC clients (e.g. Google Pub/Sub) in the same
// binary.
type JSONCodec struct{}

func (JSONCodec) Marshal(v any) ([]byte, error)      { return json.Marshal(v) }
func (JSONCodec) Unmarshal(data []byte, v any) error { return json.Unmarshal(data, v) }
func (JSONCodec) Name() string                       { return "proto" }
