package install

import (
	"bufio"
	"io"
	"strings"
)

const (
	// maxLine is the most of one output line held in memory.
	maxLine = 256 * 1024
	// maxTailLine keeps a huge line from pushing the lines after it out of
	// the error event, which cuts a long message at its end.
	maxTailLine = 512
)

// forEachLine calls fn for each line of r until EOF. A line longer than
// maxLine is passed on in pieces: the reader must never stop early, because
// the child then blocks on its pipe and cmd.Wait never returns.
func forEachLine(r io.Reader, fn func(string)) {
	br := bufio.NewReaderSize(r, maxLine)
	split := false
	for {
		b, err := br.ReadSlice('\n')
		line := strings.TrimSuffix(strings.TrimSuffix(string(b), "\n"), "\r")
		// Skip the empty rest of a line that was split right before its
		// newline, and the empty read at EOF.
		if len(b) > 0 && (line != "" || !split) {
			fn(line)
		}
		split = err == bufio.ErrBufferFull
		if err != nil && !split {
			return
		}
	}
}

// tailLine is line as the failure tail keeps it. It keeps the end: output
// redrawn with \r has its newest text there.
func tailLine(line string) string {
	if len(line) <= maxTailLine {
		return line
	}
	return "…" + strings.ToValidUTF8(line[len(line)-maxTailLine:], "")
}
