package repart

import (
	"strings"
	"testing"
)

func TestKeepTakesOnlyTheSharedTypes(t *testing.T) {
	const esp = "c12a7328-f81f-11d2-ba4b-00a0c93ec93b"
	const msr = "e3c9e316-0b5c-4db8-817d-f92df00215ae"
	defs := []Definition{{FileName: "01-copy.conf", Text: "[Partition]\nType=" + esp + "\nCopyBlocks=/x\n"}}
	got := Keep(Table{Partitions: []Partition{
		{Index: 1, Type: strings.ToUpper(esp)},
		{Index: 2, Type: msr},
		{Index: 3, Type: esp},
	}}, defs)
	if len(got) != 2 || got[0].FileName != "00-keep-001.conf" || got[1].FileName != "00-keep-003.conf" {
		t.Fatalf("Keep = %+v, want one definition for each ESP", got)
	}
	for _, d := range got {
		if d.FileName >= defs[0].FileName || !strings.Contains(d.Text, "Weight=0") || strings.Contains(d.Text, "CopyBlocks") {
			t.Errorf("%s must sort first, not grow and copy nothing: %q", d.FileName, d.Text)
		}
	}
}
