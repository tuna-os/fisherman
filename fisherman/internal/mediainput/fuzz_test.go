package mediainput

import (
	"bytes"
	"encoding/json"
	"testing"
)

// FuzzParseMediaInput checks that ParseMediaInput never panics, and that it
// accepts nothing the standard library's strict decoder refuses. Run it with
// `just fuzz-mediainput`.
func FuzzParseMediaInput(f *testing.F) {
	for _, seed := range []string{
		`{"kind":"oci-layout","image":"i","platformManifestDigest":"sha256:abc","indexDigest":"sha256:def","configDigest":"sha256:012","ociLayoutPath":"/l","containersStoragePath":"/s","targetImgref":"t","platform":"linux/amd64","catalogVersion":"1","qualificationId":"q","schemaVersion":1}`,
		`{"kind":"oci-layout","image":"i","platform_manifest_digest":"sha256:abc","oci_layout_path":"/l","containers_storage_path":"/s","target_imgref":"t","catalog_version":"1","qualification_id":"q","schema_version":"v1"}`,
		`{"kind":"oci-layout","image":"i","platform-manifest-digest":"sha256:abc","oci-layout-path":"/l","containers-storage-path":"/s","target-imgref":"t","catalog-version":"1","qualification-id":"q","schema-version":1}`,
		`{"version":2.0,"catalogVersion":3}`,
		`{"schemaVersion":"x"}`,
		`null`,
		``,
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if _, err := ParseMediaInput(data); err != nil {
			return
		}
		dec := json.NewDecoder(bytes.NewReader(data))
		var raw map[string]json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			t.Errorf("ParseMediaInput accepted %q, strict decoding refuses it: %v", data, err)
		}
		if !json.Valid(data) {
			t.Errorf("ParseMediaInput accepted invalid JSON %q", data)
		}
	})
}
