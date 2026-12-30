package varlinkapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

func TestTailLinesKeepsTheLastLinesWithinTheCap(t *testing.T) {
	var b strings.Builder
	for i := 1; i <= 100; i++ {
		fmt.Fprintf(&b, "line %d\n", i)
		if i%10 == 0 {
			b.WriteString("\n   \n") // blank lines say nothing
		}
	}
	got := tailLines(b.String(), 60, 1<<20)
	lines := strings.Split(got, "\n")
	if len(lines) != 60 || lines[0] != "line 41" || lines[59] != "line 100" {
		t.Errorf("got %d lines, %q .. %q", len(lines), lines[0], lines[len(lines)-1])
	}
	// A carriage return ends a line: repart redraws its progress with it.
	if got := tailLines("a 1%\rb 2%\nc\n", 2, 1<<20); got != "b 2%\nc" {
		t.Errorf("got %q", got)
	}
	// The byte cap cuts at a line start, from the end.
	got = tailLines(b.String(), 60, 30)
	if got != "line 98\nline 99\nline 100" {
		t.Errorf("got %q", got)
	}
	if got := tailLines("", 60, 100); got != "" {
		t.Errorf("got %q", got)
	}
}

func TestSystemCommanderPassesEnv(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh is needed")
	}
	out, err := SystemCommander().Run(context.Background(), "sh", []string{"-c", `echo "$FISHERMAN_TEST_A|$FISHERMAN_TEST_B|${PATH:+path}"`},
		CmdOpts{Env: []string{"FISHERMAN_TEST_A=1", "FISHERMAN_TEST_B=two"}})
	if err != nil {
		t.Fatal(err)
	}
	// The extra entries come on top of fishermand's own environment.
	if got := strings.TrimSpace(string(out)); got != "1|two|path" {
		t.Errorf("got %q", got)
	}
	// With a NOTIFY_SOCKET too, both reach the command.
	out, err = SystemCommander().Run(context.Background(), "sh", []string{"-c", `echo "$FISHERMAN_TEST_A|${NOTIFY_SOCKET:+notify}"`},
		CmdOpts{Env: []string{"FISHERMAN_TEST_A=1"}, OnNotify: func(string) {}})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(out)); got != "1|notify" {
		t.Errorf("got %q", got)
	}
}

func TestSystemCommanderErrorKeepsTheStderrTailForTheLog(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh is needed")
	}
	script := `i=1; while [ $i -le 100 ]; do echo "line $i" >&2; i=$((i+1)); done; exit 1`
	_, err := SystemCommander().Run(context.Background(), "sh", []string{"-c", script}, CmdOpts{})
	var ce *CmdError
	if !errors.As(err, &ce) {
		t.Fatalf("err = %v, want *CmdError", err)
	}
	if ce.Stderr != "line 100" {
		t.Errorf("Stderr = %q, want the last line only", ce.Stderr)
	}
	lines := strings.Split(ce.Log, "\n")
	if len(lines) != stderrLogLines || lines[0] != "line 41" || lines[len(lines)-1] != "line 100" {
		t.Errorf("Log has %d lines, %q .. %q", len(lines), lines[0], lines[len(lines)-1])
	}
	if strings.Contains(ce.Error(), "line 99") {
		t.Errorf("the error message carries more than the last line: %q", ce.Error())
	}
	// A Quiet command keeps its stderr out of both.
	_, err = SystemCommander().Run(context.Background(), "sh", []string{"-c", script}, CmdOpts{Quiet: true})
	if !errors.As(err, &ce) || ce.Stderr != "" || ce.Log != "" {
		t.Errorf("Quiet command kept stderr: %+v", ce)
	}
}

// TestRealInstallRepartFailureLogsItsStderr: repart runs at debug level, and
// when it fails, the lines before its last one reach fishermand's journal at
// warning level while the failed event keeps the short message
// (tuna-os/tunaOS#5593: the last line was "Informing kernel about changed
// partitions..." and nothing said why).
func TestRealInstallRepartFailureLogsItsStderr(t *testing.T) {
	fx := newInstallFixture(t, false)
	var journal bytes.Buffer
	fx.real.Log = slog.New(slog.NewTextHandler(&journal, nil))
	var env []string
	fx.cmd.hook = func(ctx context.Context, name string, args []string, o CmdOpts) ([]byte, error, bool) {
		if name == "systemd-repart" {
			env = o.Env
			return nil, &CmdError{Name: name, Err: errors.New("exit status 1"),
				Stderr: "Informing kernel about changed partitions...",
				Log:    "Failed to reread partition table: Operation not permitted\nInforming kernel about changed partitions..."}, true
		}
		return nil, nil, false
	}
	err := fx.real.Install(context.Background(), fixturePlan(Encryption{Type: "luks_passphrase", Passphrase: ptr(Secret("x pass phrase"))}), &recReporter{})
	var ie *InstallError
	if !errors.As(err, &ie) || ie.Reason != ReasonRepartError {
		t.Fatalf("err = %v, want a repart_failed InstallError", err)
	}
	if strings.Contains(ie.Message, "Operation not permitted") {
		t.Errorf("the user-facing message carries the journal lines: %q", ie.Message)
	}
	if !slices.Contains(env, "SYSTEMD_LOG_LEVEL=debug") || !slices.Contains(env, "SYSTEMD_LOG_TARGET=console-prefixed") {
		t.Errorf("repart env = %q", env)
	}
	got := journal.String()
	for _, want := range []string{
		`level=WARN msg="systemd-repart failed; its last stderr lines follow" step=partition exit="exit status 1" lines=2`,
		`level=WARN msg="systemd-repart stderr" line="Failed to reread partition table: Operation not permitted"`,
		`level=WARN msg="systemd-repart stderr" line="Informing kernel about changed partitions..."`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("journal lacks %s:\n%s", want, got)
		}
	}
	if strings.Contains(got, "x pass phrase") {
		t.Error("the journal carries the passphrase")
	}
}

// TestRealInstallRepartFailureNamesTheErrorNotTheDebugLog: at debug level the
// cleanup after a failed copy prints more lines than the error (libcryptsetup
// releasing the device), and the failed event must still name the error.
// console-prefixed puts the syslog priority, with the daemon facility, before
// each line: 27 is an error, 31 is debug.
func TestRealInstallRepartFailureNamesTheErrorNotTheDebugLog(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh is needed")
	}
	fx := newInstallFixture(t, false)
	var journal bytes.Buffer
	fx.real.Log = slog.New(slog.NewTextHandler(&journal, nil))
	const script = `printf '%s\n' "<27>Failed to copy in data from '/dev/x': Input/output error" '<31># Releasing crypt device /dev/sdb3 context.' >&2; exit 1`
	fx.cmd.hook = func(ctx context.Context, name string, args []string, o CmdOpts) ([]byte, error, bool) {
		if name != "systemd-repart" {
			return nil, nil, false
		}
		out, err := SystemCommander().Run(ctx, "sh", []string{"-c", script}, o)
		return out, err, true
	}
	err := fx.real.Install(context.Background(), fixturePlan(Encryption{Type: "luks_passphrase", Passphrase: ptr(Secret("x pass phrase"))}), &recReporter{})
	var ie *InstallError
	if !errors.As(err, &ie) {
		t.Fatalf("err = %v, want an InstallError", err)
	}
	if !strings.HasSuffix(ie.Message, "exit status 1: Failed to copy in data from '/dev/x': Input/output error") {
		t.Errorf("message = %q", ie.Message)
	}
	got := journal.String()
	for _, want := range []string{"Input/output error", `line="# Releasing crypt device /dev/sdb3 context."`} {
		if !strings.Contains(got, want) {
			t.Errorf("journal lacks %s:\n%s", want, got)
		}
	}
	if strings.Contains(got, "<27>") || strings.Contains(got, "<31>") {
		t.Errorf("the journal carries the priority prefixes:\n%s", got)
	}
}

func TestTailPicksTheErrorLine(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"no prefixes", "a\nb\n\n", "b"},
		{"error before debug", "<27>boom\n<31>cleanup", "boom"},
		{"error before info", "<27>boom\n<30>done", "boom"},
		{"last error", "<27>first\n<27>second\n<31>x", "second"},
		{"no error line", "<28>careful\n<31>x", "careful"},
		{"unprefixed child output", "mkfs: bad\n<31>x", "mkfs: bad"},
		{"debug only", "<31>one\n<31>two", "two"},
		{"progress redraws", "a 1%\rboom\r\x1b[K\r", "boom"},
		{"empty", "", ""},
	} {
		if got := tail(tc.in); got != tc.want {
			t.Errorf("%s: tail(%q) = %q, want %q", tc.name, tc.in, got, tc.want)
		}
	}
}
