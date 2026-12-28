package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// eventCursor is the position of one event in a user's notification stream.
// It travels as the SSE id field, and a reconnecting client returns the last
// one it received in the Last-Event-ID header.
//
// It carries the notification's timestamp and not only its id, so a replay
// still knows where to resume when the user has deleted that notification, or
// it has expired. Clients must treat the value as opaque; its format is the
// one of the original service, so a client can move between the two.
type eventCursor struct {
	// at is the notification's timestamp, in the millisecond precision the
	// store keeps.
	at time.Time
	// id is empty for the cursor of the connected event, which marks a moment
	// and not a notification.
	id string
}

// String is "<unix ms>" or "<unix ms>.<notification id>".
func (c eventCursor) String() string {
	ms := strconv.FormatInt(c.at.UnixMilli(), 10)
	if c.id == "" {
		return ms
	}
	// Without the characters that would end or void an SSE id line.
	return ms + "." + strings.NewReplacer("\r", "", "\n", "", "\x00", "").Replace(c.id)
}

// parseEventCursor reads a cursor from a Last-Event-ID value. It reports false
// for an empty value and for one this service did not write.
func parseEventCursor(s string) (eventCursor, bool) {
	msPart, id, _ := strings.Cut(strings.TrimSpace(s), ".")
	ms, err := strconv.ParseInt(msPart, 10, 64)
	if err != nil || ms <= 0 {
		return eventCursor{}, false
	}
	return eventCursor{at: time.UnixMilli(ms).UTC(), id: id}, true
}

// formatEvent renders n as the SSE event sent to clients, for live delivery
// and for replay alike.
func formatEvent(n Notification) ([]byte, error) {
	data, err := json.Marshal(n.ToClient())
	if err != nil {
		return nil, err
	}
	return fmt.Appendf(nil, "event: notification\nid: %s\ndata: %s\n\n", eventCursor{at: n.Timestamp, id: n.ID}, data), nil
}

// eventNotificationID returns the notification id in an event rendered by
// formatEvent, or "" when the event carries none.
func eventNotificationID(event []byte) string {
	for line := range bytes.Lines(event) {
		if v, ok := bytes.CutPrefix(line, []byte("id: ")); ok {
			cursor, _ := parseEventCursor(string(v))
			return cursor.id
		}
	}
	return ""
}
