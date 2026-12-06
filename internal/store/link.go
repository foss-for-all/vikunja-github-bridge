package store

import (
	"database/sql"
	"errors"
	"time"
)

// ErrNoLink is returned when no link exists for the given issue or task.
var ErrNoLink = errors.New("no link")

// Link ties a GitHub issue to a Vikunja task. The two hashes record what the
// bridge last wrote to each side, which is the final loop guard (SPEC 9).
type Link struct {
	Repo        string
	IssueNumber int64
	ProjectID   int64
	TaskID      int64
	GHHash      string
	VKHash      string
	UpdatedAt   time.Time
}

const linkColumns = `repo, issue_number, project_id, task_id, gh_hash, vk_hash, updated_at`

func scanLink(row interface{ Scan(...any) error }) (*Link, error) {
	var (
		l              Link
		ghHash, vkHash sql.NullString
		updated        int64
	)
	err := row.Scan(&l.Repo, &l.IssueNumber, &l.ProjectID, &l.TaskID, &ghHash, &vkHash, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNoLink
	}
	if err != nil {
		return nil, err
	}
	l.GHHash, l.VKHash = ghHash.String, vkHash.String
	l.UpdatedAt = time.Unix(updated, 0).UTC()
	return &l, nil
}

func (s *Store) LinkByIssue(repo string, issueNumber int64) (*Link, error) {
	return scanLink(s.db.QueryRow(
		`SELECT `+linkColumns+` FROM link WHERE repo = ? AND issue_number = ?`, repo, issueNumber))
}

func (s *Store) LinkByTask(taskID int64) (*Link, error) {
	return scanLink(s.db.QueryRow(
		`SELECT `+linkColumns+` FROM link WHERE task_id = ?`, taskID))
}

// SaveLink inserts or replaces the link for (repo, issue_number).
func (s *Store) SaveLink(l *Link) error {
	updated := l.UpdatedAt
	if updated.IsZero() {
		updated = time.Now()
	}
	_, err := s.db.Exec(`INSERT INTO link (`+linkColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(repo, issue_number) DO UPDATE SET
			project_id = excluded.project_id,
			task_id    = excluded.task_id,
			gh_hash    = excluded.gh_hash,
			vk_hash    = excluded.vk_hash,
			updated_at = excluded.updated_at`,
		l.Repo, l.IssueNumber, l.ProjectID, l.TaskID,
		nullable(l.GHHash), nullable(l.VKHash), updated.UTC().Unix())
	return err
}

// DeleteLink drops the mapping. The Vikunja task is never removed with it: a
// deleted GitHub issue must not destroy work that cannot be recovered
// (SPEC 7).
func (s *Store) DeleteLink(repo string, issueNumber int64) error {
	_, err := s.db.Exec(`DELETE FROM link WHERE repo = ? AND issue_number = ?`, repo, issueNumber)
	return err
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// deadLetterDedupe is how long an identical failure is considered the same
// incident.
const deadLetterDedupe = 24 * time.Hour

// AddDeadLetter records work that will not be retried. The payload is kept so
// an operator can see exactly what failed.
//
// An item that fails permanently is retried on every reconcile, because the
// cursor deliberately does not advance past it (SPEC 10). Recording it each
// time would grow the table without adding information, so an identical
// failure inside the dedupe window is counted as the same one. Reported is
// false when nothing was inserted.
func (s *Store) AddDeadLetter(source, payload, errText string) (bool, error) {
	cutoff := time.Now().UTC().Add(-deadLetterDedupe).Unix()
	var n int
	err := s.db.QueryRow(
		`SELECT count(*) FROM dead_letter
		 WHERE source = ? AND payload = ? AND err = ? AND failed_at >= ?`,
		source, payload, errText, cutoff).Scan(&n)
	if err != nil {
		return false, err
	}
	if n > 0 {
		return false, nil
	}
	_, err = s.db.Exec(
		`INSERT INTO dead_letter (source, payload, err, failed_at) VALUES (?, ?, ?, ?)`,
		source, payload, errText, time.Now().UTC().Unix())
	return err == nil, err
}

// DeadLetterCount feeds the ghvk_dead_letter_total metric.
func (s *Store) DeadLetterCount() (int64, error) {
	var n int64
	err := s.db.QueryRow(`SELECT count(*) FROM dead_letter`).Scan(&n)
	return n, err
}
