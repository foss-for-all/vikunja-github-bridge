package store

import "time"

// SeenDelivery records a GitHub delivery id and reports whether it had already
// been recorded.
//
// The insert and the check are one statement on purpose: a SELECT followed by
// an INSERT lets a redelivery that arrives while the first is in flight slip
// through (SPEC 6).
func (s *Store) SeenDelivery(id string) (bool, error) {
	res, err := s.db.Exec(
		`INSERT OR IGNORE INTO seen_delivery (id, seen_at) VALUES (?, ?)`,
		id, time.Now().UTC().Unix())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 0, nil
}

// PurgeDeliveries drops rows older than the cutoff and returns how many went.
func (s *Store) PurgeDeliveries(cutoff time.Time) (int64, error) {
	res, err := s.db.Exec(`DELETE FROM seen_delivery WHERE seen_at < ?`, cutoff.UTC().Unix())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
