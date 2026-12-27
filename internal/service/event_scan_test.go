package service

import (
	"database/sql"
	"testing"
	"time"
)

// backend_events.work_item_id and work_version_id are nullable: intake and
// normalization events are written before a work item exists. Scanning them
// into plain strings turned every system-wide /history read into a 500, which
// is what this pins down.
func TestScanEventHandlesNullWorkItemAndVersion(t *testing.T) {
	createdAt := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)

	event, err := scanEvent(func(dest ...any) error {
		*(dest[0].(*string)) = "evt-1"
		*(dest[1].(*string)) = "intake_received"
		*(dest[2].(*sql.NullString)) = sql.NullString{}
		*(dest[3].(*sql.NullString)) = sql.NullString{}
		*(dest[4].(*[]byte)) = []byte(`{"source":"service"}`)
		*(dest[5].(*time.Time)) = createdAt
		return nil
	})
	if err != nil {
		t.Fatalf("scanEvent: %v", err)
	}

	if event.ID != "evt-1" || event.EventType != "intake_received" {
		t.Fatalf("unexpected event identity: %+v", event)
	}
	if event.WorkItemID != "" {
		t.Fatalf("work item id = %q, want empty for a NULL column", event.WorkItemID)
	}
	if event.WorkVersionID != nil {
		t.Fatalf("work version id = %v, want nil for a NULL column", *event.WorkVersionID)
	}
	if !event.CreatedAt.Equal(createdAt) {
		t.Fatalf("created at = %v, want %v", event.CreatedAt, createdAt)
	}
	if string(event.Payload) != `{"source":"service"}` {
		t.Fatalf("payload = %s", event.Payload)
	}
}

func TestScanEventKeepsWorkIDsWhenPresent(t *testing.T) {
	event, err := scanEvent(func(dest ...any) error {
		*(dest[0].(*string)) = "evt-2"
		*(dest[1].(*string)) = "work_version_persisted"
		*(dest[2].(*sql.NullString)) = sql.NullString{String: "work-1", Valid: true}
		*(dest[3].(*sql.NullString)) = sql.NullString{String: "version-1", Valid: true}
		*(dest[4].(*[]byte)) = nil
		*(dest[5].(*time.Time)) = time.Now()
		return nil
	})
	if err != nil {
		t.Fatalf("scanEvent: %v", err)
	}

	if event.WorkItemID != "work-1" {
		t.Fatalf("work item id = %q, want work-1", event.WorkItemID)
	}
	if event.WorkVersionID == nil || *event.WorkVersionID != "version-1" {
		t.Fatalf("work version id = %v, want version-1", event.WorkVersionID)
	}
	if event.Payload != nil {
		t.Fatalf("payload = %s, want nil for an empty column", event.Payload)
	}
}
