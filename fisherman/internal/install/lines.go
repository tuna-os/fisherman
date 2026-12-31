package install

import (
	"bufio"
	"io"
	"strings"
)

const (
	// maxLine is the most of one output line held in memory.
	maxLine = 256 * 1024
	// maxTailLine and maxTail bound one line of the failure tail and the
	// tail as a whole; maxGrubLine and maxGrub do the same for the
	// grub-install lines. The error event cuts a message over 2048 bytes at
	// its end, so together they stay under it, with room for the text the
	// callers put around them.
	maxTailLine = 512
	maxTail     = 1000
	maxGrubLine = 300
	maxGrub     = 700
)

// forEachLine calls fn for each line of r until EOF. A line longer than
// maxLine is passed on in pieces, with continued set on all but the first:
// the reader must never stop early, because the child then blocks on its
// pipe and cmd.Wait never returns.
func forEachLine(r io.Reader, fn func(piece string, continued bool)) {
	br := bufio.NewReaderSize(r, maxLine)
	split := false
	for {
		b, err := br.ReadSlice('\n')
		line := strings.TrimSuffix(strings.TrimSuffix(string(b), "\n"), "\r")
		// Skip the empty rest of a line that was split right before its
		// newline, and the empty read at EOF.
		if len(b) > 0 && (line != "" || !split) {
			fn(line, split)
		}
		split = err == bufio.ErrBufferFull
		if err != nil && !split {
			return
		}
	}
}

// failureOutput is what a failed command's error quotes of its output. It
// takes the pieces forEachLine passes on, and keeps one entry per line.
type failureOutput struct {
	tail, grub []string

	// The line being read:
	end    string // its last bytes, one more than maxTailLine if it is longer
	noise  bool   // it is blob copy progress, which the tail leaves out
	inTail bool   // the last tail entry is this line
	inGrub bool   // the last grub entry is this line
}

func (o *failureOutput) add(piece string, continued bool) {
	if !continued {
		o.end, o.inTail, o.inGrub = "", false, false
		o.noise = strings.HasPrefix(piece, "Copying blob")
	}
	o.addGrub(piece, continued)

	// Clone, so that an entry does not keep the whole piece in memory.
	if len(piece) > maxTailLine {
		o.end = strings.Clone(piece[len(piece)-maxTailLine-1:])
	} else {
		o.end += piece
		o.end = strings.Clone(o.end[max(0, len(o.end)-maxTailLine-1):])
	}
	if o.noise || strings.TrimSpace(o.end) == "" {
		return
	}
	if o.inTail {
		o.tail = o.tail[:len(o.tail)-1]
	}
	// Skipping pure progress noise, the retained lines are the substantive
	// ones.
	o.tail = newest(append(o.tail, tailLine(o.end)), 15, maxTail)
	o.inTail = true
}

// addGrub keeps a grub-install line from the start of a long one, not from
// its end like the tail: the reason follows the program's name.
func (o *failureOutput) addGrub(piece string, continued bool) {
	if o.inGrub {
		last := &o.grub[len(o.grub)-1]
		if room := maxGrubLine - len(*last); room > 0 {
			*last += strings.ToValidUTF8(piece[:min(room, len(piece))], "")
		}
		return
	}
	// The name may be split between the last piece and this one.
	text := o.end + piece
	at := -1
	for _, name := range []string{"grub2-install: ", "grub-install: "} {
		if i := strings.Index(text, name); i >= 0 && (at < 0 || i < at) {
			at = i
		}
	}
	if at < 0 {
		return
	}
	if continued || len(text) > maxGrubLine {
		text = text[at:]
	}
	entry := strings.Clone(strings.ToValidUTF8(text[:min(maxGrubLine, len(text))], ""))
	o.grub = newest(append(o.grub, entry), 3, maxGrub)
	o.inGrub = true
}

// newest drops the oldest of lines until at most count of them, and size
// bytes, are left. The last line always stays.
func newest(lines []string, count, size int) []string {
	total := 0
	for i := len(lines) - 1; i >= 0; i-- {
		total += len(lines[i]) + len("\n  ")
		if i < len(lines)-1 && (len(lines)-i > count || total > size) {
			return lines[i+1:]
		}
	}
	return lines
}

// tailLine is line as the failure tail keeps it. It keeps the end: output
// redrawn with \r has its newest text there.
func tailLine(line string) string {
	if len(line) <= maxTailLine {
		return line
	}
	return "…" + strings.ToValidUTF8(line[len(line)-maxTailLine:], "")
}
