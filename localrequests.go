package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"time"
)

// Both lookups use unique indexes and leave ordinary messages unchanged.
const requestFields = `
    EXISTS (SELECT 1 FROM local_requests WHERE request_id = id),
    COALESCE((SELECT request_id FROM local_requests WHERE reply_id = id), '')`

func requestLabel(request bool, replyTo string) string {
	if request {
		return " [request]"
	}
	if replyTo != "" {
		return " [reply to " + replyTo + "]"
	}
	return ""
}

func (s *LocalStore) ask(ctx context.Context, self LocalAgent, recipient, id, body string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, insertLocalMessage, id, self.Name, recipient, body, now()); err != nil {
		return err
	}
	// A reply must follow the conversation even if another agent takes its name.
	if _, err := tx.ExecContext(ctx, "INSERT INTO local_requests (request_id, asker) VALUES (?, ?)", id, self.ID); err != nil {
		return err
	}
	return tx.Commit()
}

type pendingRequest struct {
	Message
	To         string `json:"to"`
	ClaimedBy  string `json:"claimed_by,omitempty"`
	ClaimUntil string `json:"claim_until,omitempty"`
}

func (s *LocalStore) pending(ctx context.Context, self LocalAgent, sent bool) ([]pendingRequest, error) {
	where, args := recipientClause(self.mailboxKeys())
	if sent {
		where, args = "asker = ?", []any{self.ID}
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, sender, recipient, body, created_at,
		       CASE WHEN claim_until > unixepoch('subsec') THEN claimed_by ELSE '' END,
		       CASE WHEN claim_until > unixepoch('subsec') THEN strftime('%Y-%m-%dT%H:%M:%fZ', claim_until, 'unixepoch') ELSE '' END
		FROM local_requests JOIN local_messages ON request_id = id
		WHERE reply_id IS NULL AND `+where+` ORDER BY created_at, local_messages.rowid`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []pendingRequest{}
	for rows.Next() {
		var r pendingRequest
		if err := rows.Scan(&r.ID, &r.From, &r.To, &r.Body, &r.ReceivedAt, &r.ClaimedBy, &r.ClaimUntil); err != nil {
			return nil, err
		}
		r.Request = true
		out = append(out, r)
	}
	return out, rows.Err()
}

type requestClaim struct {
	ID         string `json:"id"`
	ClaimedBy  string `json:"claimed_by"`
	ClaimUntil string `json:"claim_until"`
	Attempt    int    `json:"attempt"`
}

// Claim by conditional write so competing listeners cannot both start work.
func (s *LocalStore) claim(ctx context.Context, self LocalAgent, id string, ttl time.Duration) (requestClaim, error) {
	if ttl < time.Second || ttl%time.Second != 0 {
		return requestClaim{}, errors.New("claim duration must be a positive whole number of seconds")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return requestClaim{}, err
	}
	defer tx.Rollback()
	where, keys := recipientClause(self.mailboxKeys())
	args := append([]any{self.ID, int64(ttl / time.Second), id}, keys...)
	c := requestClaim{ID: id, ClaimedBy: self.ID}
	err = tx.QueryRowContext(ctx, `
		UPDATE local_requests SET attempt = attempt + 1, claimed_by = ?, claim_until = unixepoch('subsec') + ?
		WHERE request_id = ? AND reply_id IS NULL AND (claim_until IS NULL OR claim_until <= unixepoch('subsec'))
		  AND EXISTS (SELECT 1 FROM local_messages WHERE id = request_id AND `+where+`)
		RETURNING attempt, strftime('%Y-%m-%dT%H:%M:%fZ', claim_until, 'unixepoch')`, args...).Scan(&c.Attempt, &c.ClaimUntil)
	if errors.Is(err, sql.ErrNoRows) {
		return requestClaim{}, errors.New("no unclaimed request with that id in this mailbox")
	}
	if err != nil {
		return requestClaim{}, err
	}
	at := now()
	if _, err := tx.ExecContext(ctx, `
		UPDATE local_messages SET read_at = ?, notified_at = COALESCE(notified_at, ?)
		WHERE id = ? AND read_at IS NULL`, at, at, id); err != nil {
		return requestClaim{}, err
	}
	return c, tx.Commit()
}

// Record completion and deliver the answer in the same transaction.
func (s *LocalStore) reply(ctx context.Context, self LocalAgent, requestID, replyID, body string, attempt int) (string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var to string
	err = tx.QueryRowContext(ctx, `
		UPDATE local_requests SET reply_id = ?
		WHERE request_id = ? AND claimed_by = ? AND attempt = ? AND claim_until > unixepoch('subsec') AND reply_id IS NULL
		RETURNING asker`, replyID, requestID, self.ID, attempt).Scan(&to)
	if errors.Is(err, sql.ErrNoRows) {
		return "", errors.New("no matching active claim: check local pending and the attempt number from local claim")
	}
	if err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, insertLocalMessage, replyID, self.Name, to, body, now()); err != nil {
		return "", err
	}
	return to, tx.Commit()
}

func cmdLocalRequests(action string, args []string) error {
	fs := flag.NewFlagSet("local "+action, flag.ExitOnError)
	as := fs.String("as", "", "override mailbox name")
	dir := fs.String("dir", "", "state directory (default ~/.local/share/agent-relay/local)")
	asJSON := fs.Bool("json", false, "output JSON")
	var sent bool
	var ttl time.Duration
	if action == "pending" {
		fs.BoolVar(&sent, "sent", false, "show questions this mailbox asked")
	} else {
		fs.DurationVar(&ttl, "ttl", 30*time.Minute, "time before another listener can claim this request")
	}
	_ = fs.Parse(args)
	if action == "claim" && fs.NArg() != 1 {
		return errors.New("usage: agent-relay local claim [--ttl 30m] <request-id>")
	}
	if action == "pending" && fs.NArg() != 0 {
		return errors.New("usage: agent-relay local pending [--sent]")
	}
	stateDir, err := localStateDir(*dir)
	if err != nil {
		return err
	}
	store, err := OpenLocalStore(stateDir)
	if err != nil {
		return err
	}
	defer store.Close()
	ctx := context.Background()
	self, err := store.join(ctx, *as, localHookInput{})
	if err != nil {
		return err
	}
	if action == "claim" {
		id := fs.Arg(0)
		claim, err := store.claim(ctx, self, id, ttl)
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(claim)
		}
		fmt.Printf("claimed %s until %s (reply --attempt %d)\n", id, claim.ClaimUntil, claim.Attempt)
		return nil
	}
	requests, err := store.pending(ctx, self, sent)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(struct {
			Note     string           `json:"note"`
			Messages []pendingRequest `json:"messages"`
		}{untrustedMsg, requests})
	}
	if len(requests) == 0 {
		fmt.Printf("no pending requests (%s)\n", self.Name)
		return nil
	}
	fmt.Println("Note:", untrustedMsg)
	for _, r := range requests {
		state := "unclaimed"
		if r.ClaimedBy != "" {
			state = "claimed by " + r.ClaimedBy + " until " + r.ClaimUntil
		}
		fmt.Printf("\n[%s] %s → %s (id=%s, %s)\n%s\n", r.ReceivedAt, r.From, r.To, r.ID, state, r.Body)
	}
	return nil
}
