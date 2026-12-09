package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/izzamoe/auto-deploy/internal/redact"
)

// Agent feedback (003 G, FR-060, FL5, FL15): a note an agent leaves for the owner.
const (
	// FeedbackMaxChars bounds one note.
	FeedbackMaxChars = 4000
	// FeedbackPerHour is the most notes one token may leave in a sliding hour.
	FeedbackPerHour = 10
	// FeedbackRetention is how long a note is kept (Q15).
	FeedbackRetention = 90 * 24 * time.Hour
)

// ErrFeedbackRateLimited: the token already left FeedbackPerHour notes in the last hour.
var ErrFeedbackRateLimited = errors.New("too much feedback from this token; try again later")

// ErrFeedbackInvalid: an empty or too long note, or a bad request id.
var ErrFeedbackInvalid = errors.New("invalid feedback")

var feedbackRequestIDPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

// FeedbackStore keeps the agent_feedback table.
type FeedbackStore struct {
	db  *sql.DB
	now func() time.Time
}

// NewFeedbackStore wraps db (the v4 migration creates the table).
func NewFeedbackStore(db *sql.DB) *FeedbackStore { return &FeedbackStore{db: db, now: time.Now} }

// Submit stores a note for the token, redacted. A repeat of the same (token, requestId) is not
// stored again: it returns the id of the first note and created=false (and does not count
// against the hourly limit). A note without a requestId is always new.
func (s *FeedbackStore) Submit(tokenID, requestID, text string) (id int64, created bool, err error) {
	text = strings.TrimSpace(text)
	if tokenID == "" || text == "" || utf8.RuneCountInString(text) > FeedbackMaxChars {
		return 0, false, ErrFeedbackInvalid
	}
	if requestID != "" && !feedbackRequestIDPattern.MatchString(requestID) {
		return 0, false, ErrFeedbackInvalid
	}
	if requestID != "" {
		var existing int64
		err := s.db.QueryRow(`SELECT id FROM agent_feedback WHERE token_id = ? AND request_id = ?`, tokenID, requestID).Scan(&existing)
		if err == nil {
			return existing, false, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return 0, false, fmt.Errorf("feedback_store: lookup: %w", err)
		}
	} else {
		// UNIQUE (token_id, request_id) would make two notes without an id collide on ''.
		var b [8]byte
		if _, err := rand.Read(b[:]); err != nil {
			return 0, false, fmt.Errorf("feedback_store: id: %w", err)
		}
		requestID = "auto-" + hex.EncodeToString(b[:])
	}
	now := s.now().UTC()
	var recent int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM agent_feedback WHERE token_id = ? AND created_at > ?`, tokenID, now.Add(-time.Hour)).Scan(&recent); err != nil {
		return 0, false, fmt.Errorf("feedback_store: count: %w", err)
	}
	if recent >= FeedbackPerHour {
		return 0, false, ErrFeedbackRateLimited
	}
	res, err := s.db.Exec(`INSERT INTO agent_feedback (token_id, request_id, text, created_at) VALUES (?, ?, ?, ?)`,
		tokenID, requestID, redact.Text(text), now)
	if err != nil {
		return 0, false, fmt.Errorf("feedback_store: insert: %w", err)
	}
	id, err = res.LastInsertId()
	if err != nil {
		return 0, false, fmt.Errorf("feedback_store: id: %w", err)
	}
	return id, true, nil
}

// Text returns the stored (redacted) text of a note.
func (s *FeedbackStore) Text(id int64) (string, error) {
	var t string
	if err := s.db.QueryRow(`SELECT text FROM agent_feedback WHERE id = ?`, id).Scan(&t); err != nil {
		return "", err
	}
	return t, nil
}

// Count is the number of notes held (tests and the owner's tooling).
func (s *FeedbackStore) Count() int {
	var n int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM agent_feedback`).Scan(&n)
	return n
}

// Sweep deletes the notes created before the given time and returns how many were removed.
func (s *FeedbackStore) Sweep(before time.Time) (int64, error) {
	res, err := s.db.Exec(`DELETE FROM agent_feedback WHERE created_at < ?`, before.UTC())
	if err != nil {
		return 0, fmt.Errorf("feedback_store: sweep: %w", err)
	}
	return res.RowsAffected()
}
