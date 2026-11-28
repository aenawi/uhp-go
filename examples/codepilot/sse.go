package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/aenawi/uhp-go/uhp"
	"github.com/aenawi/uhp-go/uhp/uhpgo"
)

// frame is one Server-Sent Event as codepilot writes it to the browser.
type frame struct {
	// id is the `id:` line, which the page sends back as Last-Event-ID to
	// carry on where it stopped. Empty writes no id line, and the page keeps
	// the resume point it had.
	id string
	// clearID writes an empty `id:` line instead, which wipes the page's
	// resume point: the next connection asks for everything from the start.
	clearID bool
	event   string
	data    []byte
}

// writeFrame writes f in the Server-Sent Events wire format, in one write.
//
// The id and the event name are copied from the UHP server's stream, so they
// are checked rather than trusted: a line break in either would end the field
// early and let whatever followed be read as fields of codepilot's own, a
// `data:` line the page would then act on. A frame whose event name is not a
// plain dotted word is not written at all, and an id that is not one is left
// out. Data is JSON, which has no raw line breaks, and is split on them anyway,
// one `data:` line each, because that is how SSE carries text that has them.
func writeFrame(w io.Writer, f frame) error {
	if !safeName(f.event) {
		return nil
	}
	var b strings.Builder
	switch {
	case f.clearID:
		b.WriteString("id:\n")
	case f.id != "" && safeID(f.id):
		b.WriteString("id: " + f.id + "\n")
	}
	b.WriteString("event: " + f.event + "\n")
	data := strings.ReplaceAll(strings.ReplaceAll(string(f.data), "\r\n", "\n"), "\r", "\n")
	for line := range strings.SplitSeq(data, "\n") {
		b.WriteString("data: " + line + "\n")
	}
	b.WriteString("\n")
	_, err := io.WriteString(w, b.String())
	return err
}

// safeName is an event name that cannot break out of its line: letters,
// digits, dots, dashes and underscores, which is every name UHP defines and
// every one codepilot adds.
func safeName(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '.', r == '_', r == '-':
		default:
			return false
		}
	}
	return true
}

// safeID is an id codepilot could have issued: a sequence number.
func safeID(s string) bool {
	n, err := strconv.Atoi(s)
	return err == nil && n >= 0 && strconv.Itoa(n) == s
}

// sse is an open event stream to the browser.
type sse struct {
	w  io.Writer
	rc *http.ResponseController
}

// startSSE sends the headers that make a response an event stream, and
// flushes them so the page knows at once that the request was accepted.
func startSSE(w http.ResponseWriter) *sse {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	// A proxy that buffers the response turns a stream into one late reply,
	// which looks exactly like a slow agent. nginx reads this header.
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	s := &sse{w: w, rc: http.NewResponseController(w)}
	_ = s.rc.Flush()
	return s
}

// send writes one frame and flushes it, so the page has each event as soon as
// the agent produced it rather than when a buffer fills.
func (s *sse) send(f frame) error {
	if err := writeFrame(s.w, f); err != nil {
		return err
	}
	return s.rc.Flush()
}

// sendJSON is send with a value to encode as the data.
func (s *sse) sendJSON(event string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.send(frame{event: event, data: data})
}

// keepAlive writes an SSE comment, which carries nothing and is dropped by
// every reader. While the agent thinks there is nothing to send, and a
// connection with nothing on it for long enough is closed by whatever proxy is
// in the way; a write is also how codepilot finds out the page has gone.
func (s *sse) keepAlive() error {
	if _, err := io.WriteString(s.w, ": keep-alive\n\n"); err != nil {
		return err
	}
	return s.rc.Flush()
}

// upstream is one event read from the UHP server, or the error that ended the
// stream.
type upstream struct {
	ev  uhp.Event
	ext uhpgo.Event // the same event with this server's two additions
	id  string      // the `id:` the server sent with it
	err error
}

// pump reads st and hands each event to handle until handle says stop, the
// stream ends, or ctx does. In between it writes a keep-alive comment whenever
// the browser has had nothing for a while. It reports whether handle stopped
// it, which for a task's stream means its terminal event arrived.
//
// The reading happens in a goroutine of its own, because a read blocks until
// the server sends something and the keep-alives have to be written while it
// waits. The goroutine ends when the stream does: every caller cancels ctx or
// closes st on its way out, and either makes the read return.
func pump(ctx context.Context, st *uhp.Stream, out *sse, every time.Duration,
	handle func(upstream) (stop bool, err error)) bool {
	events := make(chan upstream)
	done := make(chan struct{})
	defer close(done)
	go func() {
		for {
			var u upstream
			u.ev, u.err = st.NextInto(&u.ext)
			// Read here, not by the caller: the decoder changes it on every
			// read, and this goroutine is the only one reading.
			u.id = st.LastEventID()
			select {
			case events <- u:
			case <-done:
				return
			}
			if u.err != nil {
				return
			}
		}
	}()

	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case u := <-events:
			if u.err != nil {
				return false
			}
			stop, err := handle(u)
			if err != nil {
				return false
			}
			if stop {
				return true
			}
		case <-tick.C:
			if out.keepAlive() != nil {
				return false
			}
		case <-ctx.Done():
			return false
		}
	}
}

// relayTask copies a task's own stream to the browser until its terminal
// event, and reports whether that arrived. Each frame carries the event's
// sequence number as its id, which is the resume point the page sends back.
// Stream.Next has already checked the numbers have no gaps, so a sequence
// number is exactly where the task's stream can be picked up again.
func relayTask(ctx context.Context, st *uhp.Stream, out *sse, every time.Duration) bool {
	return pump(ctx, st, out, every, func(u upstream) (bool, error) {
		data, err := json.Marshal(u.ev)
		if err != nil {
			return false, err
		}
		f := frame{id: strconv.Itoa(u.ev.SequenceNumber), event: u.ev.Type, data: data}
		if err := out.send(f); err != nil {
			return false, err
		}
		return u.ev.IsTerminal(), nil
	})
}

// sessionOf is the session a response belongs to, which UHP reports in its
// metadata.
func sessionOf(resp *uhp.Response) string {
	if resp == nil {
		return ""
	}
	s, _ := resp.Metadata["session_id"].(string)
	return s
}

// terminalEvent is the event a stream ends with for a final status. A
// cancelled task ends with response.failed, and its status is what says it was
// cancelled (Streaming §3).
func terminalEvent(status uhp.ResponseStatus) string {
	switch status {
	case uhp.StatusCompleted:
		return uhp.EventResponseCompleted
	case uhp.StatusIncomplete:
		return uhp.EventResponseIncomplete
	default:
		return uhp.EventResponseFailed
	}
}

// ended reports whether a status is one a task never leaves. Anything else,
// including a status this program has never heard of, is still going.
func ended(status uhp.ResponseStatus) bool {
	switch status {
	case uhp.StatusCompleted, uhp.StatusIncomplete, uhp.StatusFailed, uhp.StatusCancelled:
		return true
	}
	return false
}
