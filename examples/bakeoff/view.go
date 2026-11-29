package main

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/aenawi/uhp-go/uhp"
)

// view is where progress goes: stderr.
//
// On a terminal the table is drawn in place and redrawn as events arrive,
// with log lines printed above it. Anywhere else, such as a CI log or a file,
// a redrawn table would be a pile of copies, so each step is a line of its
// own and the table is printed once, at the end, on stdout.
type view struct {
	mu    sync.Mutex
	w     io.Writer
	live  bool
	last  string // the frame on screen
	lines int    // how many lines it takes
}

// Escape sequences for drawing in place. Line wrapping is turned off while
// the table is live, so a row wider than the terminal is cut at its edge
// rather than wrapped onto a second line the redraw would not know to move
// back over.
const (
	escUp        = "\x1b[%dA" // the cursor up n lines
	escClearDown = "\x1b[J"   // clear from the cursor to the end of the screen
	escNoWrap    = "\x1b[?7l"
	escWrap      = "\x1b[?7h"
	escNoCursor  = "\x1b[?25l"
	escCursor    = "\x1b[?25h"
)

func newView(w io.Writer, env func(string) string) *view {
	return &view{w: w, live: isTerminal(w) && env("TERM") != "dumb"}
}

// isTerminal reports whether w is a terminal, from the standard library
// alone: a character device is a terminal, and a pipe or a file is not.
func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

func (v *view) start() {
	if v.live {
		fmt.Fprint(v.w, escNoWrap+escNoCursor)
	}
}

// close takes the live table off the screen and gives the terminal back as
// it was. The final table goes to stdout after it.
func (v *view) close() {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.live {
		v.wipe()
		v.last = ""
		fmt.Fprint(v.w, escWrap+escCursor)
	}
}

// logf prints a line of progress. On a terminal it goes above the table,
// which is drawn again under it.
func (v *view) logf(format string, args ...any) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.wipe()
	fmt.Fprintf(v.w, "bakeoff: "+format+"\n", args...)
	v.draw(v.last)
}

// frame draws the table over the last one. It does nothing off a terminal.
func (v *view) frame(text string) {
	if !v.live {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if text == v.last && v.lines > 0 {
		return
	}
	v.wipe()
	v.draw(text)
}

// wipe and draw are called with mu held.
func (v *view) wipe() {
	if v.live && v.lines > 0 {
		fmt.Fprintf(v.w, escUp+escClearDown, v.lines)
		v.lines = 0
	}
}

func (v *view) draw(text string) {
	v.last = text
	if !v.live || text == "" {
		return
	}
	fmt.Fprint(v.w, text)
	v.lines = strings.Count(text, "\n")
}

// frame is the live table and a line under it saying how the run stands.
func (b *bakeoff) frame(now time.Time) string {
	var s strings.Builder
	b.table(&s, now, false)
	running, done := 0, 0
	for _, c := range b.all {
		switch {
		case !c.runnable:
		case c.Status == statusRunning || c.Status == statusCancelling || c.Status == statusWaiting ||
			c.Status == statusRetrying:
			running++
		default:
			done++
		}
	}
	elapsed := now.Sub(b.started).Round(time.Second)
	switch {
	case running > 0 && b.interrupted:
		fmt.Fprintf(&s, "\n%s ended, %d stopping, %s. Ctrl-C again to stop waiting.\n", plural(done, "task"), running, elapsed)
	case running > 0:
		fmt.Fprintf(&s, "\n%s ended, %d running, %s. Ctrl-C cancels them.\n", plural(done, "task"), running, elapsed)
	}
	return s.String()
}

// table writes the contestants as a table: one row each, in the order the
// server listed them or --harness named them.
//
// A blank is a value nobody reported, never a zero: tokens a server did not
// count, files on a server that does not keep them, a first token that never
// came.
func (b *bakeoff) table(w io.Writer, now time.Time, final bool) {
	scored := b.judged != nil && b.judged.scored()
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	head := "HARNESS\tMODEL\tSTATUS\tFIRST TOKEN\tTOTAL\tTOKENS IN\tTOKENS OUT\tCACHE READ\tCACHE WRITE\tFILES"
	if scored {
		head += "\tSCORE"
	}
	fmt.Fprintln(tw, head)
	for _, c := range b.all {
		cells := []string{
			c.name(), c.modelCell(), c.statusCell(),
			seconds(c.FirstToken), c.totalCell(now, final),
			tokens(c.Usage, true), tokens(c.Usage, false), cached(c.Usage, true), cached(c.Usage, false),
			c.filesCell(),
		}
		if scored {
			cells = append(cells, score(c.Score))
		}
		fmt.Fprintln(tw, strings.Join(cells, "\t"))
	}
	_ = tw.Flush()
}

// details lists what the table has no room for: why each contestant that ran,
// or was meant to, did not complete, and the judge's choice.
func (b *bakeoff) details(w io.Writer) {
	for _, c := range b.all {
		if c.why() {
			fmt.Fprintf(w, "%s: %s\n", c.name(), c.Detail)
		}
	}
	if j := b.judged; j != nil {
		fmt.Fprintln(w, j.sentence(b.all))
	}
}

// why reports whether a contestant's Detail says something its row does not.
// A harness that is not ready says so in its row, status and all.
func (c *contestant) why() bool {
	return c.Detail != "" && c.Detail != c.Status &&
		c.Status != string(uhp.StatusCompleted) && c.Status != statusNotReady
}

func (c *contestant) modelCell() string {
	switch {
	case c.Ran != "":
		return c.Ran
	case c.Model != "":
		return c.Model
	case c.runnable:
		return "(default)"
	}
	return ""
}

func (c *contestant) statusCell() string {
	switch {
	case c.Status == string(uhp.StatusIncomplete) && strings.HasPrefix(c.Detail, "stopped: "):
		return c.Status + " (" + strings.TrimPrefix(c.Detail, "stopped: ") + ")"
	case c.Code != "":
		return c.Status + " (" + c.Code + ")"
	case c.Status == statusNotReady && c.Harness.Status != "":
		return c.Status + " (" + c.Harness.Status + ")"
	}
	return c.Status
}

// totalCell is how long the task took, or, while it runs, how long it has
// been running.
func (c *contestant) totalCell(now time.Time, final bool) string {
	if c.Total != nil {
		return seconds(c.Total)
	}
	if !final && !c.sentAt.IsZero() && (c.Status == statusRunning || c.Status == statusCancelling) {
		return seconds(millis(now.Sub(c.sentAt)))
	}
	return ""
}

func (c *contestant) filesCell() string {
	if c.Files == nil {
		return ""
	}
	return strconv.Itoa(len(c.Files))
}

// seconds renders milliseconds for a person: 0.4s, 12.3s, 4m05s.
func seconds(ms *int64) string {
	if ms == nil {
		return ""
	}
	d := time.Duration(*ms) * time.Millisecond
	if d < time.Minute {
		return fmt.Sprintf("%.1fs", d.Seconds())
	}
	d = d.Round(time.Second)
	return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
}

// tokens is one of a task's token counts, or a blank when the server could
// not count them. A server reports usage as null rather than zero when it
// cannot count, and printing that as 0 would show a free run that was not.
func tokens(u *uhp.Usage, in bool) string {
	if u == nil {
		return ""
	}
	if in {
		return thousands(u.InputTokens)
	}
	return thousands(u.OutputTokens)
}

// cached is one of a task's prompt-cache counts: the tokens read from a
// cache, or written to one. Blank when the server reported none, which is
// what a zero is here: a server leaves the cache fields out when it has
// nothing to report, rather than claim a cache that was read and missed.
//
// They are shown beside the input tokens rather than added to them. Claude
// Code counts them apart, and they are most of what its tasks read, while
// Codex counts its cache reads within its input tokens. The protocol does not
// say which, so a table that added them up would be wrong for one or the
// other.
func cached(u *uhp.Usage, read bool) string {
	if u == nil {
		return ""
	}
	n := u.CacheWriteTokens
	if read {
		n = u.CacheReadTokens
	}
	if n == 0 {
		return ""
	}
	return thousands(n)
}

func score(s *float64) string {
	if s == nil {
		return ""
	}
	return strconv.FormatFloat(*s, 'f', -1, 64)
}

// thousands writes n with commas between groups of three digits.
func thousands(n int) string {
	s := strconv.Itoa(n)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	var b strings.Builder
	for i, r := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(r)
	}
	if neg {
		return "-" + b.String()
	}
	return b.String()
}

func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return strconv.Itoa(n) + " " + noun + "s"
}
