package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/aenawi/uhp-go/uhp"
)

// The chat's three rules, in group mode.
const (
	// person is the name the chat gives the person's messages. No teammate
	// can have it.
	person = "you"
	// skipWord is a teammate passing: the message needs nothing from it.
	skipWord = "[skip]"
	// maxHops is how many teammate turns one of the person's messages can
	// cause. Two agents that keep mentioning each other would otherwise talk
	// until somebody noticed the bill.
	maxHops = 3
)

// message is one message in the chat.
type message struct {
	From string `json:"from"` // "you", or a teammate's name
	Text string `json:"text"`
}

// chatRoom is group mode's state: the chat so far, and how much of it each
// teammate has seen.
//
// Every teammate keeps one session, which already holds everything it was
// shown before. So each turn passes it only the new part of the chat, the
// messages since its last turn, rather than the whole of it again.
type chatRoom struct {
	names []string // the team, in plan order; the first takes the person's messages that mention nobody
	log   []message
	read  map[string]int // how many messages of the log each teammate has seen
}

func newChatRoom(names []string) *chatRoom {
	return &chatRoom{names: names, read: make(map[string]int, len(names))}
}

// unread is the part of the chat name has not seen.
func (c *chatRoom) unread(name string) []message { return c.log[c.read[name]:] }

// next is who answers a message: the first teammate it mentions, other than
// its author. A message from the person that mentions nobody goes to the
// first teammate on the team; one from a teammate that mentions nobody goes
// to nobody, and the conversation is the person's again.
func (c *chatRoom) next(text, from string) string {
	if name := firstMention(text, c.names, from); name != "" {
		return name
	}
	if from == person && len(c.names) > 0 {
		return c.names[0]
	}
	return ""
}

// relayEnd is why a relay stopped.
type relayEnd int

const (
	endQuiet  relayEnd = iota // the last answer mentioned nobody
	endSkip                   // a teammate passed, with [skip] or with nothing at all
	endHops                   // an answer mentioned someone after the last hop
	endBroken                 // a turn did not complete
)

// relayResult is how a relay went.
type relayResult struct {
	end     relayEnd
	hops    int    // the teammate turns it took
	last    string // the teammate who answered last, or passed
	unasked string // for endHops: the teammate the last answer mentioned
	err     error  // for endBroken
}

// askFunc is one teammate's turn in the chat: it is shown the part of the
// chat it has not seen, and answers. An error is a turn that did not
// complete.
type askFunc func(name string, unread []message) (string, error)

// relay carries one of the person's messages around the team. The teammate it
// goes to answers; the first teammate that answer mentions answers next; and
// so on, until an answer mentions nobody, a teammate passes, or the message
// has caused maxHops turns. An answer is added to the chat; a pass is not.
//
// A teammate's place in the chat moves on only when its turn completes, so a
// turn that failed shows it the same messages again next time.
func (c *chatRoom) relay(text string, ask askFunc) relayResult {
	c.log = append(c.log, message{From: person, Text: text})
	who := c.next(text, person)
	for hop := 1; ; hop++ {
		answer, err := ask(who, c.unread(who))
		if err != nil {
			return relayResult{end: endBroken, hops: hop, last: who, err: err}
		}
		c.read[who] = len(c.log)
		if isSkip(answer) {
			return relayResult{end: endSkip, hops: hop, last: who}
		}
		c.log = append(c.log, message{From: who, Text: answer})
		c.read[who] = len(c.log)
		next := c.next(answer, who)
		switch {
		case next == "":
			return relayResult{end: endQuiet, hops: hop, last: who}
		case hop == maxHops:
			return relayResult{end: endHops, hops: hop, last: who, unasked: next}
		}
		who = next
	}
}

// isSkip reports whether an answer passes: [skip], alone or as its last line,
// or nothing at all. Words before a last-line [skip] are the agent deciding,
// not something to add to the chat. Code marks around it are allowed.
func isSkip(answer string) bool {
	s := strings.TrimSpace(answer)
	if s == "" {
		return true
	}
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		s = strings.TrimSpace(s[i+1:])
	}
	return strings.EqualFold(strings.Trim(s, "`*_ "), skipWord)
}

// firstMention is the first teammate text mentions, other than self: an "@"
// followed by a teammate's name, with nothing on either side that would make
// the name part of a longer word, an address or a path. Case does not matter.
//
// A mention in code, fenced or inline, or in a quoted line does not count:
// those are about a name, not to it, and an agent quoting what someone said
// must not hand the conversation to whoever was named in it.
func firstMention(text string, names []string, self string) string {
	fence := ""
	for line := range strings.Lines(text) {
		trimmed := strings.TrimSpace(line)
		if fence != "" {
			if strings.HasPrefix(trimmed, fence) && strings.Trim(trimmed, fence[:1]) == "" {
				fence = ""
			}
			continue
		}
		if f := fenceOf(trimmed); f != "" {
			fence = f
			continue
		}
		if strings.HasPrefix(trimmed, ">") {
			continue
		}
		if name := mentionIn(stripCode(line), names, self); name != "" {
			return name
		}
	}
	return ""
}

// mentionIn is the first teammate one line of prose mentions.
func mentionIn(line string, names []string, self string) string {
	for i := 0; i < len(line); i++ {
		if line[i] != '@' {
			continue
		}
		if before, _ := utf8.DecodeLastRuneInString(line[:i]); i > 0 &&
			(unicode.IsLetter(before) || unicode.IsDigit(before) || strings.ContainsRune(".-@/+", before)) {
			continue // an address, such as hello@example.com
		}
		j := i + 1
		for j < len(line) && nameByte(line[j]) {
			j++
		}
		if after, size := utf8.DecodeRuneInString(line[j:]); size > 0 {
			switch {
			case unicode.IsLetter(after) || unicode.IsDigit(after) || after == '@' || after == '/':
				continue // a longer word, or a path: @copywritersé, @team/tools
			case strings.ContainsRune("._*~", after):
				// The end of a sentence, or of emphasis such as _@qa_, unless
				// a letter follows: @copywriter.md, @copy_writer.
				if next, _ := utf8.DecodeRuneInString(line[j+size:]); unicode.IsLetter(next) || unicode.IsDigit(next) {
					continue
				}
			}
		}
		token := strings.ToLower(strings.TrimRight(line[i+1:j], "-"))
		if token == "" || token == self {
			continue
		}
		for _, name := range names {
			if token == name {
				return name
			}
		}
	}
	return ""
}

// nameByte is a character a teammate's name can hold, in either case.
func nameByte(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '-'
}

// stripCode blanks the inline code spans in a line: a run of backticks, to
// the next run of as many. A run that is never closed is plain text.
func stripCode(line string) string {
	var b strings.Builder
	for i := 0; i < len(line); {
		if line[i] != '`' {
			b.WriteByte(line[i])
			i++
			continue
		}
		n := ticks(line[i:])
		end := -1
		for j := i + n; j < len(line); {
			if line[j] != '`' {
				j++
				continue
			}
			m := ticks(line[j:])
			if m == n {
				end = j
				break
			}
			j += m
		}
		if end < 0 {
			b.WriteString(line[i : i+n])
			i += n
			continue
		}
		b.WriteByte(' ')
		i = end + n
	}
	return b.String()
}

func ticks(s string) int { return len(s) - len(strings.TrimLeft(s, "`")) }

// chat is group mode. The brief is the person's first message; each line
// they type after it is another, until their input ends (Ctrl-D on a
// terminal). Each message is relayed around the team before the next is
// read. A turn that does not complete ends its relay, and the person can
// carry on; Ctrl-C ends the chat.
func (t *team) chat() error {
	names := make([]string, len(t.members))
	for i, m := range t.members {
		names[i] = m.Name
	}
	t.room = newChatRoom(names)
	n := 0
	say := func(text string) error {
		n++
		hop := 0
		res := t.room.relay(text, func(name string, unread []message) (string, error) {
			hop++
			return t.chatTurn(t.member(name), fmt.Sprintf("chat-%d.%d", n, hop), unread)
		})
		return t.afterRelay(res)
	}

	t.log.logf("the brief goes to %s; the team hands it on with @mentions", t.room.next(t.cfg.brief, person))
	if err := say(t.cfg.brief); err != nil {
		return err
	}
	interactive := isTerminal(t.in)
	if interactive {
		t.log.logf("say more to the team, one message a line; Ctrl-D ends the chat")
	}
	lines := readLines(t.in, t.stops.done)
	for {
		if interactive {
			fmt.Fprint(t.log.w, person+"> ")
		}
		select {
		case line, ok := <-lines:
			if !ok {
				if interactive {
					fmt.Fprintln(t.log.w)
				}
				t.log.logf("the chat is over")
				return nil
			}
			if line = strings.TrimSpace(line); line == "" {
				continue
			}
			if err := say(line); err != nil {
				return err
			}
		case <-t.stops.first:
			return errStopped
		}
	}
}

// chatTurn is one teammate's turn in the chat.
func (t *team) chatTurn(m *member, label string, unread []message) (string, error) {
	tr, err := t.turn(m, label, chatText(m.Name, unread))
	if err != nil {
		return "", err
	}
	if tr.Status != string(uhp.StatusCompleted) {
		return "", fmt.Errorf("%s's turn ended %s: %s", m.Name, tr.Status, tr.Detail)
	}
	return tr.Answer, nil
}

// chatText is the new part of the chat, as a teammate's turn: each message
// fenced under the name of who wrote it, so that no message can pass for one
// from someone else.
func chatText(name string, unread []message) string {
	var b strings.Builder
	b.WriteString("The team chat, since your last turn:\n")
	for _, msg := range unread {
		who := msg.From
		if who == person {
			who = "the person"
		}
		fmt.Fprintf(&b, "\nFrom %s:\n%s\n", who, fenced(msg.Text))
	}
	fmt.Fprintf(&b, "\nIt is your turn, %s.", name)
	return b.String()
}

// afterRelay says how a relay ended. A stop ends the chat; a turn that did
// not complete is a problem for the record, and the chat goes on.
func (t *team) afterRelay(res relayResult) error {
	switch res.end {
	case endSkip:
		t.log.logf("%s had nothing to add", res.last)
	case endHops:
		t.log.logf("%s mentioned %s, but one message moves the chat on at most %d times; say something to carry on",
			res.last, res.unasked, maxHops)
	case endBroken:
		if errors.Is(res.err, errStopped) {
			return errStopped
		}
		t.problems = append(t.problems, "chat: "+res.err.Error())
		t.log.logf("%v; say something to carry on", res.err)
	}
	return nil
}

// readLines reads the person's lines, one at a time, until their input ends
// or done is closed.
func readLines(r io.Reader, done <-chan struct{}) <-chan string {
	lines := make(chan string)
	go func() {
		defer close(lines)
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
		for sc.Scan() {
			select {
			case lines <- sc.Text():
			case <-done:
				return
			}
		}
	}()
	return lines
}

// isTerminal reports whether r is a terminal, where a person is typing and a
// prompt helps.
func isTerminal(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}
