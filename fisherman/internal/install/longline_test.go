package install

import (
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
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

func TestRunWithSubstepsLongLineFailure(t *testing.T) {
	_, err := relayed(t, func() error {
		return runWithSubsteps(exec.Command("sh", "-c", longLineScript+`; exit 3`))
	})
	if err == nil {
		t.Fatal("runWithSubsteps() error = nil, want exit status 3")
	}
	msg := err.Error()
	if !strings.Contains(msg, "exit status 3") || !strings.Contains(msg, "after the long line") {
		t.Errorf("error lacks exit status or last output: %.200q", msg)
	}
	// The error event cuts a long message at its end (2048 bytes).
	if len(msg) > 2048 {
		t.Errorf("error is %d bytes; the long line pushes the last output out of the event", len(msg))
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
