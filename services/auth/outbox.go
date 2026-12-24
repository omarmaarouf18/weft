package main

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/omarmaarouf18/weft/kit/bus"
	"github.com/omarmaarouf18/weft/kit/service"
)

// The outbox of "users.created". Creating a user and publishing its event are
// two stores, and either can fail after the other. So the user is stored
// together with a note that its event is owed (UserStore.FindOrCreate), and
// the note goes away only once the event is published. The sign-in publishes
// at once; what it could not publish, because the bus was unreachable or the
// process died, drainOutbox publishes later, on any instance.
//
// An event can therefore arrive late, and twice when the note could not be
// removed: consumers deduplicate on the message key, the user id.
const (
	// eventLease is how long one publisher has an owed event to itself. It is
	// also the least time before a failed event is tried again.
	eventLease = time.Minute
	// outboxInterval is how often each instance looks for owed events: one
	// indexed query when there are none.
	outboxInterval = 15 * time.Second
	// outboxTimeout bounds one step, well inside eventLease.
	outboxTimeout = 10 * time.Second
)

// announce publishes u's "users.created" event and settles the note.
func (a *Auth) announce(ctx context.Context, u *User) error {
	// A client that hangs up must not stop it halfway.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), outboxTimeout)
	defer cancel()
	if _, err := a.svc.Publish(ctx, "users.created", map[string]string{"user_id": u.ID, "email": u.Email, "phone": u.Phone}, bus.WithKey(u.ID)); err != nil {
		a.log.Error("publish users.created failed, will retry", slog.String("user_id", u.ID), slog.String("error", err.Error()))
		return err
	}
	if err := a.users.MarkAnnounced(ctx, u.ID); err != nil {
		a.log.Warn("users.created was published but not recorded, it will be published again", slog.String("user_id", u.ID), slog.String("error", err.Error()))
		return err
	}
	return nil
}

// drainOutbox publishes the owed events, oldest first, until none is left or
// one fails: then the bus or the database is down, and the next round retries.
func (a *Auth) drainOutbox(ctx context.Context) {
	for ctx.Err() == nil {
		cctx, cancel := context.WithTimeout(ctx, outboxTimeout)
		u, err := a.users.ClaimUnannounced(cctx)
		cancel()
		if errors.Is(err, errNotFound) {
			return
		}
		if err != nil {
			if ctx.Err() == nil {
				a.log.Error("looking for unpublished users.created events failed", slog.String("error", err.Error()))
			}
			return
		}
		if a.announce(ctx, u) != nil {
			return
		}
	}
}

// startOutbox drains the outbox now and every outboxInterval until s shuts
// down; shutdown waits for the event in hand.
func (a *Auth) startOutbox(s *service.Service) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(outboxInterval)
		defer t.Stop()
		for {
			a.drainOutbox(s.Context())
			select {
			case <-s.Context().Done():
				return
			case <-t.C:
			}
		}
	}()
	s.OnShutdown(func(ctx context.Context) error {
		select {
		case <-done:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
}
