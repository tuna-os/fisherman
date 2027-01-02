package varlink

import (
	"bufio"
	"bytes"
	"encoding/json"
	"testing"
)

// FuzzReadFrame feeds arbitrary socket bytes to readFrame. It checks that
// readFrame never panics, and that every frame it returns is within maxFrame
// and free of the NUL delimiter. Run it with `just fuzz-varlink`.
func FuzzReadFrame(f *testing.F) {
	for _, seed := range []string{
		`{"method":"t.Stream","more":true}` + "\x00",
		`{"method":"t.HangThenReply"}` + "\x00",
		`{"method":"org.varlink.service.GetInfo"}` + "\x00" + `{"method":"t.Echo","parameters":{"a":1}}` + "\x00",
		// Unterminated frame, then EOF.
		`{"method":"t.Echo"}`,
		// Garbage frames, as in TestPipelineMalformedClosesReader.
		"not-json\x00not-json\x00",
		"\x00",
		"",
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		br := bufio.NewReader(bytes.NewReader(data))
		for {
			frame, err := readFrame(br)
			if err != nil {
				return
			}
			if len(frame) > maxFrame {
				t.Fatalf("frame of %d bytes exceeds maxFrame", len(frame))
			}
			if bytes.IndexByte(frame, 0) >= 0 {
				t.Fatalf("frame contains a NUL byte: %q", frame)
			}
		}
	})
}

// FuzzCallDecode unmarshals arbitrary bytes into a Call, as the server does,
// then decodes the call parameters into a struct. Neither step may panic.
func FuzzCallDecode(f *testing.F) {
	for _, seed := range []string{
		`{"method":"t.Stream","more":true}`,
		`{"method":"t.HangThenReply"}`,
		`{"method":"t.Echo","parameters":{"a":1}}`,
		`{"method":"org.varlink.service.GetInterfaceDescription","parameters":{"interface":"t.x"}}`,
		`{"method":"t.Echo","parameters":null}`,
		`{"method":"t.Echo","parameters":[1,2,3],"oneway":true,"upgrade":true}`,
		`not-json`,
		`null`,
		``,
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		var call Call
		if err := json.Unmarshal(data, &call); err != nil {
			return
		}
		var p struct {
			Interface string         `json:"interface"`
			N         int            `json:"n"`
			Extra     map[string]any `json:"extra"`
		}
		_ = call.Decode(&p)
		var m map[string]any
		_ = call.Decode(&m)
	})
}
