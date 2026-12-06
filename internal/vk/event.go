// Package vk parses Vikunja webhook payloads and talks to the Vikunja REST API.
package vk

import (
	"encoding/json"
	"errors"
	"fmt"
)

var (
	ErrUnsupportedEvent = errors.New("unsupported event name")
	ErrMalformed        = errors.New("payload is missing required fields")
)

// EventTaskUpdated is the only event the bridge subscribes to. Bucket moves
// arrive as task.updated; the instance has no bucket specific event
// (docs/api-notes.md 5.3).
const EventTaskUpdated = "task.updated"

type Event struct {
	Name string
	Doer string
	Task Task
}

// Every field below the event name is optional and a missing one is reported
// rather than guessed.
type payload struct {
	EventName string `json:"event_name"`
	Time      string `json:"time"`
	Data      struct {
		Task *Task `json:"task"`
		Doer *User `json:"doer"`
	} `json:"data"`
}

// Parse decodes a Vikunja webhook body.
func Parse(body []byte) (*Event, error) {
	var p payload
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, err
	}
	if p.EventName != EventTaskUpdated {
		return nil, fmt.Errorf("%w: %s", ErrUnsupportedEvent, p.EventName)
	}
	if p.Data.Task == nil {
		return nil, fmt.Errorf("%w: no task", ErrMalformed)
	}
	if p.Data.Task.ID == 0 {
		return nil, fmt.Errorf("%w: task has no id", ErrMalformed)
	}

	ev := &Event{Name: p.EventName, Task: *p.Data.Task}
	// A missing doer cannot be treated as "not the bot": that would let the
	// bridge's own writes back in and start a loop. The caller drops it.
	if p.Data.Doer != nil {
		ev.Doer = p.Data.Doer.Username
	}
	return ev, nil
}
