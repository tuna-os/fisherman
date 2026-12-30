package varlinkapi

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/tuna-os/fisherman/internal/handoff"
	"github.com/tuna-os/fisherman/internal/runner"
)

// CmdOpts are the optional inputs of one command.
type CmdOpts struct {
	// Stdin feeds the command's standard input. Secrets go here, never in
	// the argument list.
	Stdin []byte
	// Quiet keeps the command's stderr out of the returned error. Set it on
	// every command that takes a secret.
	Quiet bool
	// OnStderr, when set, receives each line of the command's stderr as it
	// is written (a carriage return ends a line too, as progress output uses
	// it). The lines are still kept for the error.
	OnStderr func(line string)
	// OnNotify, when set, gives the command a NOTIFY_SOCKET and receives each
	// datagram it sends (sd_notify text, KEY=VALUE lines). systemd-repart
	// reports the copy percentages that way: it draws them on stderr only
	// when stdout and stderr are terminals.
	OnNotify func(msg string)
	// Env adds KEY=VALUE entries to the command's environment, on top of
	// fishermand's own. Never a secret: a process's environment is readable
	// in /proc, and it is not redacted anywhere.
	Env []string
}

// Commander is the one seam the real executor runs host programs through:
// context aware, with stdin, returning stdout. The system implementation
// applies the halt gate and the Flatpak wrapping of internal/runner. Unit
// tests substitute a fake that records the command lines, so the goldens pin
// exactly what an install runs.
//
// Implementations must not log arguments or stdin.
type Commander interface {
	Run(ctx context.Context, name string, args []string, o CmdOpts) ([]byte, error)
}

// CmdError is a failed command. It names the program and the exit status,
// plus the line of stderr that says why (see tail) unless the command was Quiet. It never carries
// the arguments: they name devices, slots and paths, and the failed event
// shows the message to the user.
//
// Log is the longer record for fishermand's journal, never for the user:
// the last stderrLogLines lines of stderr, at most stderrLogBytes bytes.
// It is empty when the command was Quiet.
type CmdError struct {
	Name   string
	Err    error
	Stderr string
	Log    string
}

func (e *CmdError) Error() string {
	if e.Stderr != "" {
		return fmt.Sprintf("%s: %v: %s", e.Name, e.Err, e.Stderr)
	}
	return fmt.Sprintf("%s: %v", e.Name, e.Err)
}

func (e *CmdError) Unwrap() error { return e.Err }

// cancelGrace is how long a cancelled command gets to tear itself down after
// SIGTERM before it is killed: systemd-repart removes its own dm mappings
// when it can.
const cancelGrace = 30 * time.Second

type systemCommander struct{}

func (systemCommander) Run(ctx context.Context, name string, args []string, o CmdOpts) ([]byte, error) {
	env := o.Env
	if o.OnNotify != nil {
		// A failure to listen costs the progress, never the command.
		if nl, err := listenNotify(o.OnNotify); err == nil {
			defer nl.close()
			env = append(slices.Clip(env), "NOTIFY_SOCKET="+nl.path)
		}
	}
	// HostCommand applies the halt gate and the Flatpak wrapping. Its
	// *exec.Cmd has no context, so rebuild it with one: SIGTERM first, then
	// the kill after cancelGrace.
	hc := runner.HostCommand(name, args...)
	if len(env) > 0 {
		// flatpak-spawn --host does not pass the sandbox's environment on:
		// the extra entries travel as --env= flags there, and as cmd.Env
		// otherwise.
		hostName, hostArgs := runner.HostArgsWithEnv(name, args, env)
		hc = runner.WrappedCommand(hostName, hostArgs...)
		hc.Env = append(os.Environ(), env...)
	}
	cmd := exec.CommandContext(ctx, hc.Args[0], hc.Args[1:]...)
	cmd.Env = hc.Env
	if hc.Err != nil {
		cmd.Err = hc.Err
	}
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = cancelGrace
	if o.Stdin != nil {
		cmd.Stdin = bytes.NewReader(o.Stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if o.OnStderr != nil {
		lw := &lineWriter{on: o.OnStderr}
		cmd.Stderr = io.MultiWriter(&stderr, lw)
		defer lw.flush()
	}
	if err := cmd.Run(); err != nil {
		ce := &CmdError{Name: name, Err: err}
		if ctx.Err() != nil {
			ce.Err = ctx.Err()
		}
		if !o.Quiet {
			ce.Stderr = tail(stderr.String())
			ce.Log = tailLines(stderr.String(), stderrLogLines, stderrLogBytes)
		}
		return nil, ce
	}
	return stdout.Bytes(), nil
}

// lineWriter splits what it is given into lines at \n and \r.
type lineWriter struct {
	on  func(string)
	buf []byte
}

func (w *lineWriter) Write(p []byte) (int, error) {
	for _, c := range p {
		if c == '\n' || c == '\r' {
			w.flush()
			continue
		}
		w.buf = append(w.buf, c)
	}
	return len(p), nil
}

func (w *lineWriter) flush() {
	if len(w.buf) > 0 {
		w.on(string(w.buf))
		w.buf = w.buf[:0]
	}
}

// notifyListener is the NOTIFY_SOCKET of one command: a datagram socket in a
// private directory, read until close.
type notifyListener struct {
	dir, path string
	conn      *net.UnixConn
	done      chan struct{}
}

func listenNotify(on func(string)) (*notifyListener, error) {
	dir, err := os.MkdirTemp("", "fishermand-notify-")
	if err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "n")
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: path, Net: "unixgram"})
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	l := &notifyListener{dir: dir, path: path, conn: conn, done: make(chan struct{})}
	go func() {
		defer close(l.done)
		buf := make([]byte, 4096)
		for {
			n, _, err := conn.ReadFromUnix(buf)
			if n > 0 {
				on(string(buf[:n]))
			}
			if err != nil {
				return
			}
		}
	}()
	return l, nil
}

// close reads what the command sent before it exited, then removes the
// socket.
func (l *notifyListener) close() {
	_ = l.conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	<-l.done
	_ = l.conn.Close()
	_ = os.RemoveAll(l.dir)
}

// priorityRe is the syslog priority systemd puts before each line with
// SYSTEMD_LOG_TARGET=console-prefixed: facility*8 + severity, "<27>" for an
// error of a daemon and "<31>" for its debug lines.
var priorityRe = regexp.MustCompile(`^<(\d{1,3})>`)

// escapeRe matches the terminal control sequences of a redrawn progress bar.
var escapeRe = regexp.MustCompile(`\x1b\[[0-9;]*[A-Za-z]`)

type stderrLine struct {
	text     string
	severity int // syslog severity 0..7, or -1 when the line names none
}

// stderrLines splits s into the lines that say something, without their
// priority prefixes. A carriage return ends a line too: progress output
// redraws itself with it.
func stderrLines(s string) []stderrLine {
	var out []stderrLine
	for _, l := range strings.FieldsFunc(s, func(r rune) bool { return r == '\n' || r == '\r' }) {
		severity := -1
		l = escapeRe.ReplaceAllString(l, "")
		if m := priorityRe.FindStringSubmatch(l); m != nil {
			n, _ := strconv.Atoi(m[1]) // at most three digits
			severity, l = n&7, l[len(m[0]):]
		}
		if l = strings.TrimRight(l, " \t"); strings.TrimSpace(l) != "" {
			out = append(out, stderrLine{l, severity})
		}
	}
	return out
}

// tail keeps the line of s that says why, at most 300 bytes: the last error
// line, else the last line that is not a debug line, else the last line. For
// a program that names no priorities that is its last line. At debug level
// the cleanup after a failure prints more lines than the failure itself.
func tail(s string) string {
	var last, plain, failed string
	for _, l := range stderrLines(s) {
		last = strings.TrimSpace(l.text)
		if l.severity != 7 {
			plain = last
		}
		if l.severity >= 0 && l.severity <= 3 {
			failed = last
		}
	}
	for _, v := range []string{failed, plain} {
		if v != "" {
			last = v
			break
		}
	}
	if len(last) > 300 {
		last = last[len(last)-300:]
	}
	return last
}

// stderrLogLines and stderrLogBytes bound CmdError.Log.
const (
	stderrLogLines = 60
	stderrLogBytes = 16 << 10
)

// tailLines keeps the last n lines of s that say something, without their
// priority prefixes, at most max bytes counted from the end.
func tailLines(s string, n, max int) string {
	var keep []string
	for _, l := range stderrLines(s) {
		keep = append(keep, l.text)
	}
	if len(keep) > n {
		keep = keep[len(keep)-n:]
	}
	out := strings.Join(keep, "\n")
	if len(out) > max {
		out = out[len(out)-max:]
		if i := strings.IndexByte(out, '\n'); i >= 0 {
			out = out[i+1:]
		}
	}
	return out
}

// SystemCommander runs the real programs.
func SystemCommander() Commander { return systemCommander{} }

// handoffRunner adapts a Commander to handoff.Runner.
func handoffRunner(c Commander) handoff.Runner {
	return handoff.RunnerFunc(func(ctx context.Context, name string, args ...string) error {
		_, err := c.Run(ctx, name, args, CmdOpts{})
		return err
	})
}

// fileExists reports whether path exists.
func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
