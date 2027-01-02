package receipt

import (
	"os"
	"path/filepath"
	"testing"
)

// FuzzEvaluate checks that Evaluate never panics on untrusted receipt,
// collection and status bytes, and that every result carries a defined
// outcome and a reason, for both kinds of evidence. Run it with
// `just fuzz-receipt`.
func FuzzEvaluate(f *testing.F) {
	seed := func(receipt, collection, status string) {
		read := func(rel string) []byte {
			b, err := os.ReadFile(filepath.Join("testdata", rel))
			if err != nil {
				f.Fatal(err)
			}
			return b
		}
		f.Add(read(receipt), read(collection), read(status))
	}
	seed("receipts/ostree.json", "collections/ok.json", "status/ostree-booted.json")
	seed("receipts/composefs.json", "collections/ok.json", "status/composefs-booted.json")
	seed("receipts/media-index.json", "collections/ok.json", "status/index-digest-booted.json")
	seed("receipts/ostree.json", "collections/ok.json", "status/staged-not-booted.json")

	outcomes := map[string]bool{
		OutcomeVerified:    true,
		OutcomeMismatch:    true,
		OutcomeUnsupported: true,
		OutcomeUnavailable: true,
		OutcomeNotYetRun:   true,
	}
	f.Fuzz(func(t *testing.T, receipt, collection, status []byte) {
		for _, evidence := range []string{EvidenceCollected, EvidenceLive} {
			res := Evaluate(Input{
				Receipt:    receipt,
				Evidence:   evidence,
				Collection: collection,
				Status:     status,
				Now:        testNow,
			})
			if !outcomes[res.Outcome] {
				t.Errorf("%s: undefined outcome %q", evidence, res.Outcome)
			}
			if res.Reason == "" {
				t.Errorf("%s: outcome %q has no reason", evidence, res.Outcome)
			}
		}
	})
}
