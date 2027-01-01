package main

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

func openRequestStore(t *testing.T, dir string) *LocalStore {
	t.Helper()
	s, err := OpenLocalStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestRequestsFollowTheirConversations(t *testing.T) {
	ctx := t.Context()
	s := openRequestStore(t, t.TempDir())
	alice := LocalAgent{ID: "codex:thread", Name: "alice"}
	bob := LocalAgent{ID: "claude:chat", Name: "bob"}
	other := LocalAgent{ID: "codex:other", Name: "other"}
	for _, id := range []string{"one", "two"} {
		if err := s.ask(ctx, alice, bob.ID, id, "question "+id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Send(ctx, "note", alice.Name, bob.ID, "FYI"); err != nil {
		t.Fatal(err)
	}
	bob.Name = "renamed"
	got, err := s.TakeInboxMulti(ctx, bob.mailboxKeys(), false, 20)
	if err != nil || len(got) != 3 || !got[0].Request || !got[1].Request || got[2].Request {
		t.Fatalf("inbox = %+v, %v", got, err)
	}
	if pending, err := s.pending(ctx, bob, false); err != nil || len(pending) != 2 || pending[0].ClaimedBy != "" {
		t.Fatalf("after reading = %+v, %v", pending, err)
	}
	if pending, err := s.pending(ctx, other, false); err != nil || len(pending) != 0 {
		t.Fatalf("other inbox = %+v, %v", pending, err)
	}
	if _, err := s.claim(ctx, other, "one", time.Minute); err == nil {
		t.Fatal("wrong mailbox claimed")
	}
	if _, err := s.claim(ctx, bob, "note", time.Minute); err == nil {
		t.Fatal("claimed ordinary mail")
	}
	if _, err := s.reply(ctx, bob, "one", "early", "early", 1); err == nil {
		t.Fatal("answered before claiming")
	}
	for _, id := range []string{"one", "two"} {
		if _, err := s.claim(ctx, bob, id, time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.reply(ctx, other, "one", "unrelated", "wrong", 1); err == nil {
		t.Fatal("wrong mailbox answered")
	}
	alice.Name = "new-name"
	if _, err := s.reply(ctx, bob, "two", "second", "answer two", 1); err != nil {
		t.Fatal(err)
	}
	pending, err := s.pending(ctx, alice, true)
	if err != nil || len(pending) != 1 || pending[0].ID != "one" || pending[0].ClaimedBy != bob.ID || pending[0].ClaimUntil == "" {
		t.Fatalf("sent after reply = %+v, %v", pending, err)
	}
	if _, err := s.reply(ctx, bob, "one", "first", "answer one", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := s.claim(ctx, bob, "two", time.Minute); err == nil {
		t.Fatal("claimed completed request")
	}
	if pending, err := s.pending(ctx, bob, false); err != nil || len(pending) != 0 {
		t.Fatalf("pending = %+v, %v", pending, err)
	}
	replies, err := s.TakeInboxMulti(ctx, alice.mailboxKeys(), false, 20)
	if err != nil || len(replies) != 2 || replies[0].ReplyTo != "two" || replies[0].Body != "answer two" || replies[1].ReplyTo != "one" || replies[1].Request {
		t.Fatalf("replies = %+v, %v", replies, err)
	}
	log, err := s.Log(ctx, time.Time{}, 10, false)
	if err != nil {
		t.Fatal(err)
	}
	refs := map[string]LogMessage{}
	for _, m := range log {
		refs[m.ID] = m
	}
	if !refs["two"].Request || refs["second"].ReplyTo != "two" || refs["second"].ToKey != alice.ID {
		t.Fatalf("log = %+v", refs)
	}
}

func TestRequestHasOneClaimAndOneAnswer(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	stores := []*LocalStore{openRequestStore(t, dir), openRequestStore(t, dir)}
	recipient := LocalAgent{ID: "codex:thread", Name: "team"}
	if err := stores[0].ask(ctx, LocalAgent{ID: "from", Name: "from"}, recipient.ID, "request", "question"); err != nil {
		t.Fatal(err)
	}
	race := func(work func(*LocalStore, int) error) {
		t.Helper()
		var wg sync.WaitGroup
		start := make(chan struct{})
		failures := make([]error, len(stores))
		for i, s := range stores {
			wg.Go(func() { <-start; failures[i] = work(s, i) })
		}
		close(start)
		wg.Wait()
		if (failures[0] == nil) == (failures[1] == nil) {
			t.Fatalf("expected one winner: %v", failures)
		}
	}
	race(func(s *LocalStore, i int) error {
		_, err := s.claim(ctx, recipient, "request", time.Minute)
		return err
	})
	// A failed answer insert must leave the winning claim intact.
	if _, err := stores[0].reply(ctx, recipient, "request", "request", "collision", 1); err == nil {
		t.Fatal("accepted duplicate message id")
	}
	race(func(s *LocalStore, i int) error {
		_, err := s.reply(ctx, recipient, "request", fmt.Sprint(i), "answer", 1)
		return err
	})
	if got, err := stores[0].TakeInbox(ctx, "from", false, 20); err != nil || len(got) != 1 || got[0].ReplyTo != "request" {
		t.Fatalf("answers = %+v, %v", got, err)
	}
}

func TestAbandonedRequestCanBeReclaimed(t *testing.T) {
	ctx := t.Context()
	s := openRequestStore(t, t.TempDir())
	from := LocalAgent{ID: "asker", Name: "asker"}
	first := LocalAgent{ID: "codex:a", Name: "team"}
	next := LocalAgent{ID: "codex:b", Name: "team"}
	if err := s.ask(ctx, from, "team", "id", "question"); err != nil {
		t.Fatal(err)
	}
	checkWatch := func(want int) {
		t.Helper()
		got, err := s.peekLocal(ctx, next.mailboxKeys(), true)
		if err != nil || len(got) != want {
			t.Fatalf("watch = %+v, %v", got, err)
		}
	}
	checkWatch(1)
	if _, err := s.claim(ctx, first, "id", 0); err == nil {
		t.Fatal("zero lease")
	}
	if _, err := s.claim(ctx, first, "id", time.Minute); err != nil {
		t.Fatal(err)
	}
	checkWatch(0)
	if _, err := s.db.ExecContext(ctx, "UPDATE local_requests SET claim_until = unixepoch() - 1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.reply(ctx, first, "id", "stale", "answer", 1); err == nil {
		t.Fatal("expired claim replied")
	}
	if got, err := s.PeekUnreadMulti(ctx, next.mailboxKeys()); err != nil || len(got) != 0 {
		t.Fatalf("plain watch = %+v, %v", got, err)
	}
	checkWatch(1)
	pending, err := s.pending(ctx, next, false)
	if err != nil || len(pending) != 1 || pending[0].ClaimedBy != "" {
		t.Fatalf("pending = %+v, %v", pending, err)
	}
	reclaimed, err := s.claim(ctx, next, "id", time.Minute)
	if err != nil || reclaimed.Attempt != 2 {
		t.Fatalf("reclaim = %+v, %v", reclaimed, err)
	}
	if _, err := s.reply(ctx, next, "id", "old-attempt", "answer", 1); err == nil {
		t.Fatal("previous attempt answered on a new claim")
	}
	if _, err := s.reply(ctx, first, "id", "late", "answer", 2); err == nil {
		t.Fatal("previous claimant replied")
	}
	if _, err := s.reply(ctx, next, "id", "ok", "answer", reclaimed.Attempt); err != nil {
		t.Fatal(err)
	}
	checkWatch(0)
}

func TestConcurrentFirstRequests(t *testing.T) {
	dir := t.TempDir()
	ctx := t.Context()
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Go(func() {
			<-start
			s, err := OpenLocalStore(dir)
			if err != nil {
				t.Error(err)
				return
			}
			defer s.Close()
			name := fmt.Sprintf("sender-%d", i)
			if err := s.ask(ctx, LocalAgent{ID: name, Name: name}, "receiver", name, "question"); err != nil {
				t.Error(err)
			}
		})
	}
	close(start)
	wg.Wait()
	got, err := openRequestStore(t, dir).pending(ctx, LocalAgent{ID: "receiver", Name: "receiver"}, false)
	if err != nil || len(got) != 4 {
		t.Fatalf("first requests = %+v, %v", got, err)
	}
}
