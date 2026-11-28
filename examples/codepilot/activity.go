package main

import (
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/aenawi/uhp-go/uhp"
	"github.com/aenawi/uhp-go/uhp/uhpgo"
)

// feedPoint reads the page's Last-Event-ID for the activity feed. Without one
// the feed starts at 0, which on a harness feed means everything the server
// still holds: uhpd keeps at least the last 512 events per harness.
func feedPoint(header string) (int, bool) {
	if header == "" {
		return 0, true
	}
	n, err := strconv.Atoi(header)
	if err != nil || n < 0 || n >= 1<<30 {
		return 0, false
	}
	return n + 1, true
}

// activity answers GET /api/activity: every task of the user's on the harness,
// live, whichever page or tab started it.
//
// It follows the harness's feed (StreamHarness), which carries every task on
// the harness at once, other people's included. A text delta names an item and
// not a task, so on its own a feed is one interleaved text that cannot be
// separated again. uhpd adds the task and its session to each event, and
// NextInto decodes them into uhpgo.Event. The session is what is checked: an
// event is passed on only when its session is the user's, and an event that
// names no session is dropped, since nobody can say whose it is. The one
// exception is an error that names no task, which is about the feed itself.
//
// The ids the page is sent are the feed's own sequence numbers, so it can come
// back with the last one it saw. If that is older than anything the server
// still holds, the feed is opened again from the start, and the page is told
// to clear what it shows first, since it is about to be sent all of it again.
//
// A task that starts in another tab can have its very first event filtered
// out: the feed and the task's own stream deliver it at the same moment, and
// the session is recorded as the user's when the stream's copy arrives. The
// page makes a task's card from whichever of its events comes first, and the
// task's final event carries the whole response.
func (a *app) activity(w http.ResponseWriter, r *http.Request, user string) {
	from, ok := feedPoint(r.Header.Get("Last-Event-ID"))
	if !ok {
		writeError(w, http.StatusBadRequest, "bad_last_event_id",
			"Last-Event-ID must be a sequence number this page was sent.")
		return
	}
	st, err := a.client.StreamHarness(r.Context(), a.harness, from)
	reset := false
	if e, ok := uhp.AsError(err); ok && e.Code == uhpgo.CodeEventGap && from > 0 {
		st, err = a.client.StreamHarness(r.Context(), a.harness, 0)
		reset = true
	}
	if err != nil {
		a.upstreamError(w, err)
		return
	}
	defer func() { _ = st.Close() }()

	out := startSSE(w)
	if reset && out.send(frame{clearID: true, event: "codepilot.reset", data: []byte("{}")}) != nil {
		return
	}
	pump(r.Context(), st, out, a.keepAlive, func(u upstream) (bool, error) {
		f := frame{id: strconv.Itoa(u.ev.SequenceNumber), event: u.ev.Type}
		switch {
		case u.ext.SessionID == "" && u.ext.ResponseID == "" && u.ev.Type == uhp.EventError:
			// A notice about the feed, such as having fallen out of the
			// server's window while reading. uhpd sends it with an empty id,
			// which tells the reader to start again from what the server
			// still holds; the page is passed the same instruction.
			if u.id == "" {
				f.id, f.clearID = "", true
			}
		case !a.owns(user, u.ext.SessionID):
			return false, nil
		}
		ext := u.ext
		ext.Event = u.ev // the protocol half, with its type filled in where the frame left it out
		data, err := json.Marshal(ext)
		if err != nil {
			return false, err
		}
		f.data = data
		return false, out.send(f)
	})
}
