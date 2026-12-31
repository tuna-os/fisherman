package install

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tuna-os/fisherman/internal/progress"
)

// tuna-os/fisherman#605: a line over the reader's limit stopped the reader
// without draining the pipe, so cmd.Wait never returned.

// longLineScript prints a 400000 byte line, then a normal one.
const longLineScript = `head -c 400000 /dev/zero | tr '\0' x; echo; echo 'after the long line'`

// relayed runs fn with os.Stdout captured, and fails if it does not return.
func relayed(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "stdout")
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = f
	defer func() { os.Stdout = old }()

	done := make(chan error, 1)
	go func() { done <- fn() }()
	select {
	case err = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("hung on a long output line")
	}
	if _, serr := f.Seek(0, io.SeekStart); serr != nil {
		t.Fatal(serr)
	}
	out, rerr := io.ReadAll(f)
	if rerr != nil {
		t.Fatal(rerr)
	}
	return string(out), err
}

func TestRunWithSubstepsLongLine(t *testing.T) {
	out, err := relayed(t, func() error {
		return runWithSubsteps(exec.Command("sh", "-c", longLineScript+`; echo 'installation complete'`))
	})
	if err != nil {
		t.Fatalf("runWithSubsteps() error = %v", err)
	}
	for _, want := range []string{"\nafter the long line\n", "bootc installation complete"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q", want)
		}
	}
	if n := strings.Count(out, "x"); n < 400000 {
		t.Errorf("relayed %d bytes of the long line, want all 400000", n)
	}
}

// failure runs script, which must exit non-zero, and returns the error text
// after checking that the error event can carry all of it.
func failure(t *testing.T, script string) string {
	t.Helper()
	_, err := relayed(t, func() error {
		return runWithSubsteps(exec.Command("sh", "-c", script+"; exit 3"))
	})
	if err == nil {
		t.Fatal("runWithSubsteps() error = nil, want exit status 3")
	}
	msg := err.Error()
	if !strings.Contains(msg, "exit status 3") {
		t.Errorf("error lacks the exit status: %.200q", msg)
	}
	// The error event cuts a long message at its end (2048 bytes), and
	// callers put their own text in front.
	if len(msg) > 1900 {
		t.Errorf("error is %d bytes; its end is cut off the event", len(msg))
	}
	return msg
}

// repeat is a script that prints n bytes of c, without a newline.
func repeat(c string, n int) string {
	return fmt.Sprintf(`head -c %d /dev/zero | tr '\0' '%s'`, n, c)
}

func TestRunWithSubstepsLongLineFailure(t *testing.T) {
	for _, n := range []int{400000, 800000, 1200000, 8 * maxLine} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			msg := failure(t, repeat("x", n)+`; echo; echo 'No space left on device'`)
			if !strings.Contains(msg, "No space left on device") {
				t.Errorf("error lacks the last output: %.200q", msg)
			}
		})
	}
}

// Each of these pushed the reason, or the lines around it, out of the error.
func TestRunWithSubstepsFailureKeepsReason(t *testing.T) {
	for _, tc := range []struct {
		name, script string
		want         []string
	}{
		{"redrawn Copying blob line is noise in every piece",
			`echo 'the reason'; printf 'Copying blob '; ` + repeat("x", 20*maxLine) + `; echo`,
			[]string{"the reason"}},
		{"long line keeps its own end",
			repeat("x", 3*maxLine) + `; echo ' end of the long line'`,
			[]string{"end of the long line"}},
		{"many lines at the line limit",
			`i=0; while [ $i -lt 20 ]; do ` + repeat("y", maxTailLine) + `; echo; i=$((i+1)); done; echo 'the reason'`,
			[]string{"the reason"}},
		{"over-long grub-install line",
			`printf 'grub2-install: error: disk full '; ` + repeat("x", 400000) + `; echo; echo 'the last line'`,
			[]string{"grub-install reported: grub2-install: error: disk full", "the last line"}},
		{"grub-install reason late in an over-long line",
			repeat("x", 400000) + `; printf 'grub-install: error: disk full '; ` + repeat("z", 400000) + `; echo; echo 'the last line'`,
			[]string{"grub-install reported: grub-install: error: disk full", "the last line"}},
		{"grub-install match split between two pieces",
			repeat("x", maxLine-5) + `; echo 'grub-install: error: disk full'; echo 'the last line'`,
			[]string{"grub-install reported: grub-install: error: disk full", "the last line"}},
		{"grub-install reason split between two pieces",
			repeat("x", maxLine-22) + `; echo 'grub-install: error: disk full'; echo 'the last line'`,
			[]string{"grub-install reported: grub-install: error: disk full", "the last line"}},
		{"three long grub-install lines",
			`for i in 1 2 3; do printf "grub-install: error: number $i "; ` + repeat("x", 2000) + `; echo; done; echo 'the last line'`,
			[]string{"grub-install: error: number 3", "the last line"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := failure(t, tc.script)
			for _, want := range tc.want {
				if !strings.Contains(msg, want) {
					t.Errorf("error lacks %q:\n%.3000s", want, msg)
				}
			}
		})
	}
}

// substeps records the substep messages emitted during the test.
func substeps(t *testing.T) *[]string {
	t.Helper()
	var got []string
	old := progress.SubstepFn
	progress.SubstepFn = func(m string) { got = append(got, m) }
	t.Cleanup(func() { progress.SubstepFn = old })
	return &got
}

func TestRunWithSubstepsLongLineSubstepIsBounded(t *testing.T) {
	got := substeps(t)
	_, err := relayed(t, func() error {
		return runWithSubsteps(exec.Command("sh", "-c", `printf 'layers needed: 64 '; `+repeat("x", 400000)+`; echo`))
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range *got {
		if len(m) > 1024 {
			t.Errorf("substep message is %d bytes", len(m))
		}
	}
}

// A later piece of a split line is not a new "Copying blob" line.
func TestPullImageOnceCountsALongLineOnce(t *testing.T) {
	got := substeps(t)
	old := CommandFn
	defer func() { CommandFn = old }()
	CommandFn = func(string, ...string) *exec.Cmd {
		// The second piece starts with the text of a layer line.
		return exec.Command("sh", "-c", `printf 'Copying blob sha256:a'; `+
			repeat("x", maxLine-len("Copying blob sha256:a"))+`; echo 'Copying blob sha256:b'`)
	}
	if _, err := relayed(t, func() error { return pullImageOnce("img:tag", 0, "", "", "") }); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(*got, "Pulling image: layer 2") {
		t.Errorf("one line was counted as two layers: %q", *got)
	}
}

func TestPullImageOnceLongLine(t *testing.T) {
	for _, tc := range []struct {
		name, exit string
		fails      bool
	}{{"success", "exit 0", false}, {"failure", "exit 125", true}} {
		t.Run(tc.name, func(t *testing.T) {
			old := CommandFn
			defer func() { CommandFn = old }()
			CommandFn = func(string, ...string) *exec.Cmd {
				return exec.Command("sh", "-c", longLineScript+"; "+tc.exit)
			}
			out, err := relayed(t, func() error { return pullImageOnce("img:tag", 0, "", "", "") })
			if (err != nil) != tc.fails {
				t.Fatalf("pullImageOnce() error = %v, want failure %v", err, tc.fails)
			}
			if !strings.Contains(out, "\nafter the long line\n") {
				t.Error("the line after the long one was not relayed")
			}
		})
	}
}
