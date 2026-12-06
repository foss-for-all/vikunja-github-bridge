package vk

// Field names follow the instance Swagger, not SPEC. See docs/api-notes.md.

type Task struct {
	ID          int64  `json:"id,omitempty"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	Done        bool   `json:"done,omitempty"`
	BucketID    int64  `json:"bucket_id,omitempty"`
	ProjectID   int64  `json:"project_id,omitempty"`
	Identifier  string `json:"identifier,omitempty"`
	Index       int64  `json:"index,omitempty"`
	Updated     string `json:"updated,omitempty"`

	// Read back from the API. Labels and assignees are written through their
	// own endpoints, never through the task body (docs/api-notes.md 1.3).
	Labels    []Label `json:"labels,omitempty"`
	Assignees []User  `json:"assignees,omitempty"`
}

type Label struct {
	ID    int64  `json:"id"`
	Title string `json:"title"`
}

// LabelIDs flattens the labels currently on a task.
func (t *Task) LabelIDs() []int64 {
	out := make([]int64, 0, len(t.Labels))
	for _, l := range t.Labels {
		out = append(out, l.ID)
	}
	return out
}

func (t *Task) AssigneeIDs() []int64 {
	out := make([]int64, 0, len(t.Assignees))
	for _, a := range t.Assignees {
		out = append(out, a.ID)
	}
	return out
}

// TaskPatch is a partial update. Every field is a pointer so that a zero value
// can be sent deliberately: {"done": false} must reach the API, while an
// omitted field must not.
type TaskPatch struct {
	Title       *string `json:"title,omitempty"`
	Description *string `json:"description,omitempty"`
	Done        *bool   `json:"done,omitempty"`
}

const ViewKindKanban = "kanban"

type View struct {
	ID              int64  `json:"id"`
	ProjectID       int64  `json:"project_id"`
	Title           string `json:"title"`
	Kind            string `json:"view_kind"`
	DefaultBucketID int64  `json:"default_bucket_id"`
	// Vikunja marks a task done by itself when it enters this bucket, so a
	// configured done bucket that differs from it desynchronises the two
	// (docs/api-notes.md 4.2).
	DoneBucketID int64 `json:"done_bucket_id"`
}

type Bucket struct {
	ID            int64   `json:"id"`
	Title         string  `json:"title"`
	ProjectViewID int64   `json:"project_view_id"`
	Position      float64 `json:"position"`
}

type User struct {
	ID       int64  `json:"id"`
	Username string `json:"username"`
}

func Ptr[T any](v T) *T { return &v }
