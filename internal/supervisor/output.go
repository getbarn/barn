package supervisor

import (
	"bufio"
	"cmp"
	"io"
	"maps"
	"slices"
	"sync"
	"time"
)

// Line is one line of a Process's output (stdout and stderr together).
type Line struct {
	// Seq orders lines across every Process of the Supervisor, so output of
	// several Processes can be interleaved. It is the order lines were read
	// from the Processes' pipes: lines two Processes write within moments of
	// each other may come out in either order.
	Seq     uint64
	Time    time.Time
	Process string
	Text    string
}

// RecentLines is how many lines of output are kept in memory per Process.
const RecentLines = 1000

// maxLineBytes caps one line. Longer output without a newline is split.
const maxLineBytes = 64 << 10

// groupOutput holds the output buffers and per-group change notification for
// one Worktree's Processes, so output in one Worktree never blocks or wakes
// log followers of another.
type groupOutput struct {
	mu      sync.Mutex
	procs   map[string]*output
	changed chan struct{} // closed and replaced on every line in this group
}

// output is everything a Process has written. It outlives the Process (and
// its restarts), so its recent lines can still be read after it stops.
// recent/next/maxSeq are guarded by the owning groupOutput's mu; file is
// guarded by fileMu so disk I/O never holds groupOutput.mu or outMu.
type output struct {
	recent []Line // ring of the last RecentLines lines
	next   int    // where the next line goes once recent is full
	maxSeq uint64 // Seq of the most recently added line

	fileMu sync.Mutex
	file   *logFile
}

// setFile makes path the output's log file from now on.
func (o *output) setFile(path string, opts Options) {
	o.fileMu.Lock()
	defer o.fileMu.Unlock()
	if o.file != nil && o.file.path == path {
		return
	}
	o.file.close()
	o.file = nil
	if path != "" {
		o.file = &logFile{path: path, maxBytes: opts.LogMaxBytes, backups: opts.LogBackups}
	}
}

func (o *output) writeToFile(text string) error {
	o.fileMu.Lock()
	defer o.fileMu.Unlock()
	return o.file.writeLine(text)
}

func (o *output) closeFile() {
	o.fileMu.Lock()
	defer o.fileMu.Unlock()
	o.file.close()
}

func (o *output) add(l Line) {
	o.maxSeq = l.Seq
	if len(o.recent) < RecentLines {
		o.recent = append(o.recent, l)
		return
	}
	o.recent[o.next] = l
	o.next = (o.next + 1) % RecentLines
}

// appendAfter appends all kept lines with Seq > after (oldest first) to dst
// without cloning the full ring buffer. The caller holds the group's mu.
func (o *output) appendAfter(dst []Line, after uint64) []Line {
	if o.maxSeq <= after || len(o.recent) == 0 {
		return dst
	}
	appendSeg := func(seg []Line) {
		if len(seg) == 0 || seg[len(seg)-1].Seq <= after {
			return
		}
		if seg[0].Seq > after {
			dst = append(dst, seg...)
			return
		}
		i, _ := slices.BinarySearchFunc(seg, after+1, func(l Line, target uint64) int {
			return cmp.Compare(l.Seq, target)
		})
		dst = append(dst, seg[i:]...)
	}
	appendSeg(o.recent[o.next:])
	appendSeg(o.recent[:o.next])
	return dst
}

// groupOut returns the groupOutput for group, creating it if needed.
func (s *Supervisor) groupOut(group string) *groupOutput {
	s.outMu.RLock()
	g := s.outputs[group]
	s.outMu.RUnlock()
	if g != nil {
		return g
	}
	s.outMu.Lock()
	defer s.outMu.Unlock()
	if g = s.outputs[group]; g == nil {
		g = &groupOutput{procs: map[string]*output{}, changed: make(chan struct{})}
		s.outputs[group] = g
	}
	return g
}

// ensureOutput returns the groupOutput and output for Process name of group.
func (s *Supervisor) ensureOutput(group, name string) (*groupOutput, *output) {
	g := s.groupOut(group)
	g.mu.Lock()
	o := g.procs[name]
	if o == nil {
		o = &output{}
		g.procs[name] = o
	}
	g.mu.Unlock()
	return g, o
}

// OutputNames returns the names of group's Processes that have output kept,
// sorted, whether or not they are still running.
func (s *Supervisor) OutputNames(group string) []string {
	s.outMu.RLock()
	g := s.outputs[group]
	s.outMu.RUnlock()
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Sorted(maps.Keys(g.procs))
}

// writeLine records one line of output from Process name of group and wakes
// everyone following that group's output. Disk writes run under the Process's
// own fileMu before publishing to memory, so readers see lines only once
// persisted without disk I/O ever blocking readers or other Processes.
func (s *Supervisor) writeLine(group, name, text string) {
	g, o := s.ensureOutput(group, name)
	if err := o.writeToFile(text); err != nil {
		s.log.Warn("writing Process log file", "group", group, "process", name, "err", err)
	}
	g.mu.Lock()
	seq := s.seq.Add(1)
	o.add(Line{Seq: seq, Time: s.clock.Now(), Process: name, Text: text})
	close(g.changed)
	g.changed = make(chan struct{})
	g.mu.Unlock()
}

// closeLogFiles closes every open log file. A later line reopens its file.
func (s *Supervisor) closeLogFiles() {
	s.outMu.RLock()
	groups := make([]*groupOutput, 0, len(s.outputs))
	for _, g := range s.outputs {
		groups = append(groups, g)
	}
	s.outMu.RUnlock()
	for _, g := range groups {
		g.mu.Lock()
		procs := make([]*output, 0, len(g.procs))
		for _, o := range g.procs {
			procs = append(procs, o)
		}
		g.mu.Unlock()
		for _, o := range procs {
			o.closeFile()
		}
	}
}

// copyOutput reads r line by line into the output of Process name of group
// until EOF.
func (s *Supervisor) copyOutput(group, name string, r io.Reader) {
	br := bufio.NewReaderSize(r, maxLineBytes)
	for {
		line, err := br.ReadSlice('\n')
		if len(line) > 0 {
			text := string(line)
			if text[len(text)-1] == '\n' {
				text = text[:len(text)-1]
			}
			s.writeLine(group, name, text)
		}
		if err != nil && err != bufio.ErrBufferFull {
			return
		}
	}
}

// Output returns the kept output of group's Processes written after the line
// numbered after, oldest first. With process set, only that Process's
// output is returned. It also returns a channel that is closed when any
// Process in group next writes a line, so callers can follow output without
// missing any.
func (s *Supervisor) Output(group, process string, after uint64) ([]Line, <-chan struct{}) {
	g := s.groupOut(group)
	g.mu.Lock()
	defer g.mu.Unlock()
	var lines []Line
	contributors := 0
	if process != "" {
		if o := g.procs[process]; o != nil {
			lines = o.appendAfter(lines, after)
		}
	} else {
		for _, o := range g.procs {
			before := len(lines)
			lines = o.appendAfter(lines, after)
			if len(lines) > before {
				contributors++
			}
		}
	}
	if contributors > 1 {
		slices.SortFunc(lines, func(a, b Line) int { return cmp.Compare(a.Seq, b.Seq) })
	}
	return lines, g.changed
}
