// Package sync holds the coalescing queue, the loop guards and the
// synchronisation rules.
package sync

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Artifact markers put a back reference into the objects themselves, so the
// link table can be rebuilt by scanning both sides if the database is lost
// (SPEC 4).
//
// Insertion always strips an existing marker first. Without that, every edit
// appends another one and the issue body fills up with them.

var (
	// Rendered as nothing in GitHub's markdown.
	ghMarkerRe = regexp.MustCompile(`\n*<!-- ghvk:task=(\d+) -->`)
	vkMarkerRe = regexp.MustCompile(`(?i)\n*<p><a href="[^"]*">GH#(\d+)</a></p>`)
)

// SetGitHubMarker returns body carrying exactly one marker for taskID.
func SetGitHubMarker(body string, taskID int64) string {
	body = strings.TrimRight(StripGitHubMarker(body), "\n")
	if body == "" {
		return fmt.Sprintf("<!-- ghvk:task=%d -->", taskID)
	}
	return fmt.Sprintf("%s\n\n<!-- ghvk:task=%d -->", body, taskID)
}

// GitHubMarker reports the task id recorded in an issue body.
func GitHubMarker(body string) (int64, bool) {
	return lastID(ghMarkerRe, body)
}

// StripGitHubMarker removes every marker, including duplicates left by an
// earlier version.
func StripGitHubMarker(body string) string {
	return strings.TrimRight(ghMarkerRe.ReplaceAllString(body, ""), "\n")
}

// SetVikunjaMarker returns description carrying exactly one link back to the
// issue. The description is HTML, not markdown.
func SetVikunjaMarker(description, issueURL string, issueNumber int64) string {
	description = strings.TrimRight(StripVikunjaMarker(description), "\n")
	marker := fmt.Sprintf(`<p><a href="%s">GH#%d</a></p>`, issueURL, issueNumber)
	if description == "" {
		return marker
	}
	return description + "\n" + marker
}

// VikunjaMarker reports the issue number recorded in a task description.
func VikunjaMarker(description string) (int64, bool) {
	return lastID(vkMarkerRe, description)
}

func StripVikunjaMarker(description string) string {
	return strings.TrimRight(vkMarkerRe.ReplaceAllString(description, ""), "\n")
}

// lastID takes the final match so that a stale marker preceding a current one
// does not win.
func lastID(re *regexp.Regexp, s string) (int64, bool) {
	m := re.FindAllStringSubmatch(s, -1)
	if len(m) == 0 {
		return 0, false
	}
	id, err := strconv.ParseInt(m[len(m)-1][1], 10, 64)
	if err != nil {
		return 0, false
	}
	return id, true
}
