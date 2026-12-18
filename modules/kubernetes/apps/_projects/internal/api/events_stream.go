package api

// The Events page's read side (INFRA-37-I): a filtered page of the event log
// and a live tail over Server-Sent Events.
//
// The tail is SSE rather than a WebSocket because it is one-way, works
// through Cloudflare's tunnel and Istio as a plain long GET, reconnects by
// itself in the browser (EventSource sends Last-Event-ID, which is the seq),
// and needs no dependency on either side. It is pub/sub only, with no
// durability of its own: each stream keeps a cursor and re-reads the log
// with the same ListEvents (filters and the caller's project scope) whenever
// the events.Hub says something committed, plus a slow poll in case a
// NOTIFY was lost across a reconnect. So a stream can be late, never lossy.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"shamrock.systems/projects/internal/auth"
	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/store"
)

const (
	// maxEventStreams caps concurrent live tails: each holds a goroutine and
	// queries the log on every event. A handful of tabs is the real load.
	maxEventStreams = 32
	// eventStreamPoll is the fallback re-read when no NOTIFY arrives.
	eventStreamPoll = 10 * time.Second
	// eventStreamHeartbeat keeps proxies (Cloudflare, Istio) from closing an
	// idle stream.
	eventStreamHeartbeat = 20 * time.Second
)

// eventFilterFromQuery reads the list/stream filters: project (slug), ticket
// (key), type or types (comma-separated, globs allowed), after_seq,
// before_seq, latest=1 and limit.
func eventFilterFromQuery(q url.Values, c auth.Caller) store.EventFilter {
	limit := store.DefaultEventLimit
	if v := q.Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			limit = n
		}
	}
	afterSeq, _ := strconv.ParseInt(q.Get("after_seq"), 10, 64)
	beforeSeq, _ := strconv.ParseInt(q.Get("before_seq"), 10, 64)
	var types []string
	for _, raw := range append(q["types"], q["type"]...) {
		for _, t := range strings.Split(raw, ",") {
			if t = strings.TrimSpace(t); t != "" {
				types = append(types, t)
			}
		}
	}
	return store.EventFilter{
		Scope:     c.ProjectScope,
		Project:   strings.TrimSpace(q.Get("project")),
		TicketKey: strings.TrimSpace(q.Get("ticket")),
		Types:     types,
		AfterSeq:  afterSeq,
		BeforeSeq: beforeSeq,
		Latest:    q.Get("latest") == "1",
		Limit:     limit,
	}
}

// handleListEvents serves GET /api/v1/events: a page of events in seq order
// and the cursor (the highest seq returned, or with latest=1 and nothing
// matching, the log's head) to pass as after_seq to the stream.
func (s *UIServer) handleListEvents(w http.ResponseWriter, r *http.Request, c auth.Caller) {
	f := eventFilterFromQuery(r.URL.Query(), c)
	evs, cursor, err := s.store.ListEvents(r.Context(), f)
	if err != nil {
		apiErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if f.Latest && f.BeforeSeq == 0 && len(evs) == 0 {
		if head, err := s.store.HeadEventSeq(r.Context()); err == nil && head > cursor {
			cursor = head
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"events": evs,
		"cursor": cursor,
	})
}

// handleEventStream serves GET /api/v1/events/stream as text/event-stream.
// Each event is sent as `event: event`, `id: <seq>`, `data: <json>`. The
// stream starts after Last-Event-ID (a browser reconnect), else after
// after_seq, else at the log's head (only new events).
func (s *UIServer) handleEventStream(w http.ResponseWriter, r *http.Request, c auth.Caller) {
	if s.eventHub == nil {
		apiErr(w, http.StatusServiceUnavailable, "live events are not enabled")
		return
	}
	if s.streams.Add(1) > maxEventStreams {
		s.streams.Add(-1)
		apiErr(w, http.StatusServiceUnavailable, "too many live event streams; close a tab")
		return
	}
	defer s.streams.Add(-1)

	q := r.URL.Query()
	f := eventFilterFromQuery(q, c)
	f.Latest, f.BeforeSeq = false, 0
	f.Limit = store.MaxEventLimit
	// A browser reconnect repeats the original URL (after_seq included) and
	// adds Last-Event-ID, the last seq it got: that one wins.
	switch {
	case r.Header.Get("Last-Event-ID") != "":
		f.AfterSeq, _ = strconv.ParseInt(r.Header.Get("Last-Event-ID"), 10, 64)
	case q.Get("after_seq") != "":
	default:
		head, err := s.store.HeadEventSeq(r.Context())
		if err != nil {
			apiErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		f.AfterSeq = head
	}
	if f.AfterSeq < 0 {
		f.AfterSeq = 0
	}

	rc := http.NewResponseController(w)
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache, no-transform")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	wake, unsubscribe := s.eventHub.Subscribe()
	defer unsubscribe()

	// retry: how long the browser waits before reconnecting.
	if _, err := fmt.Fprintf(w, "retry: 5000\n: cursor %d\n\n", f.AfterSeq); err != nil {
		return
	}
	if err := rc.Flush(); err != nil {
		return
	}

	send := func() error {
		for {
			evs, cursor, err := s.store.ListEvents(r.Context(), f)
			if err != nil {
				return err
			}
			for _, ev := range evs {
				if err := writeSSEEvent(w, ev); err != nil {
					return err
				}
			}
			f.AfterSeq = cursor
			if len(evs) > 0 {
				if err := rc.Flush(); err != nil {
					return err
				}
			}
			if len(evs) < f.Limit {
				return nil
			}
		}
	}
	if err := send(); err != nil {
		return
	}

	poll := time.NewTicker(eventStreamPoll)
	defer poll.Stop()
	beat := time.NewTicker(eventStreamHeartbeat)
	defer beat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.eventHub.Done():
			return
		case <-wake:
			if send() != nil {
				return
			}
		case <-poll.C:
			if send() != nil {
				return
			}
		case <-beat.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			if rc.Flush() != nil {
				return
			}
		}
	}
}

func writeSSEEvent(w http.ResponseWriter, ev events.Event) error {
	b, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	// json.Marshal never emits a raw newline, so one data: line suffices.
	_, err = fmt.Fprintf(w, "id: %d\nevent: event\ndata: %s\n\n", ev.Seq, b)
	return err
}
