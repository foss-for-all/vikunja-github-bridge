package sync

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
)

// Content is what the bridge projects onto one side of the link. Hashing it
// before a write and comparing against what was last written detects the
// bridge's own output coming back (SPEC 9, third guard).
//
// SPEC 9 hashes title, body, state and labels. Assignees are included here as
// well: without them an assignment-only change hashes identically to the
// previous state and the write would be skipped, silently losing the
// assignment. Documented in docs/design-notes.md 6.
type Content struct {
	Title     string
	Body      string
	State     string
	Labels    []string
	Assignees []string
	// Bucket is set on the outbound side only. Without it, a card moved out of
	// a column the configuration does not map hashes the same as one moved
	// into a column that carries no label, and the second move is skipped.
	Bucket string
}

// Hash returns the canonical digest. The separator is a NUL so that content
// cannot be shifted between fields to collide.
func (c Content) Hash() string {
	var b strings.Builder
	for _, part := range []string{
		normalize(c.Title),
		normalize(c.Body),
		c.State,
		joinSorted(c.Labels),
		joinSorted(c.Assignees),
		c.Bucket,
	} {
		b.WriteString(part)
		b.WriteByte(0)
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

// normalize is the only definition of comparable text in this program. Markers
// are removed before hashing, because otherwise adding one changes the hash and
// the next event looks like a genuine change.
func normalize(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = StripGitHubMarker(s)
	s = StripVikunjaMarker(s)
	return strings.TrimSpace(s)
}

// joinSorted orders a set so that the hash does not depend on the order the API
// happened to return. The input is never mutated.
func joinSorted(in []string) string {
	if len(in) == 0 {
		return ""
	}
	out := slices.Clone(in)
	slices.Sort(out)
	return strings.Join(out, ",")
}
