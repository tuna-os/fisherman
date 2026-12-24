package recipe

import (
	"bytes"
	"encoding/json"
	"testing"
)

// FuzzParse checks that Parse never panics, and that it accepts nothing the
// standard library's strict decoder refuses. Run it with `just fuzz-recipe`.
func FuzzParse(f *testing.F) {
	for _, seed := range []string{
		`{"disk":"/dev/vda","filesystem":"xfs","image":"i","hostname":"h",
			"encryption":{"type":"none"},"flatpaks":["a.b.C"],
			"user":{"username":"u","password":"p","groups":["wheel"]}}`,
		`{"filesystem":"xfs","image":"i","customMounts":[
			{"partition":"/dev/vda1","target":"/boot/efi","fstype":"fat32"},
			{"partition":"/dev/vda2","target":"/","fstype":"xfs"}]}`,
		`null`,
		``,
		// A duplicated key: the decoder applies every occurrence, so a
		// misspelling in an earlier one must still be refused. The fuzzer
		// does not find these from the seeds above.
		`{"user":{"pasword":"x"},"user":{}}`,
		`{"encryption":{"type":"luks-passphrase","passphrase":"p"},"encryption":{}}`,
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if _, err := Parse(data); err != nil {
			return
		}
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.DisallowUnknownFields()
		var r Recipe
		if err := dec.Decode(&r); err != nil {
			t.Errorf("Parse accepted %q, strict decoding refuses it: %v", data, err)
		}
	})
}
