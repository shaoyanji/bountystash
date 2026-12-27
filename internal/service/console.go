package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/shaoyanji/bountystash/internal/packets"
)

// ContactInput is one submission from the console's contact form, already
// trimmed and length-checked by the handler.
type ContactInput struct {
	Name       string
	Email      string
	Body       string
	Lang       string
	RemoteAddr string
	UserAgent  string
}

// ConsoleStats answers "is the engine behind the console alive", which is what
// /api/status reports and what the console's build check reads.
type ConsoleStats struct {
	WorkItems     int        `json:"work_items"`
	Messages      int        `json:"messages"`
	LatestEventAt *time.Time `json:"latest_event_at"`
}

// RecordContact stores the message before any delivery attempt. The returned id
// is what the delivery step updates, so a failed send is a column, not a lost
// message.
func (s *Service) RecordContact(ctx context.Context, in ContactInput) (string, error) {
	id, err := newUUID()
	if err != nil {
		return "", err
	}

	_, err = s.db.ExecContext(ctx, `
		INSERT INTO console_messages (id, name, email, body, lang, remote_addr, user_agent, delivery)
		VALUES ($1, $2, $3, $4, $5, $6, $7, 'stored')
	`, id, in.Name, in.Email, in.Body, in.Lang, in.RemoteAddr, in.UserAgent)
	if err != nil {
		return "", err
	}
	return id, nil
}

// MarkContactDelivery records what happened to the mail attempt: 'sent', or
// 'failed' with the reason. It never rewrites the message itself.
func (s *Service) MarkContactDelivery(ctx context.Context, id, delivery, failure string) error {
	var failureValue any
	if failure != "" {
		failureValue = failure
	}

	if _, err := s.db.ExecContext(ctx, `
		UPDATE console_messages
		SET delivery = $2, delivery_error = $3
		WHERE id = $1
	`, id, delivery, failureValue); err != nil {
		return err
	}
	return nil
}

// ConsoleStats counts what the console can see. It reads three tables and
// nothing else, so it is safe to poll.
func (s *Service) ConsoleStats(ctx context.Context) (ConsoleStats, error) {
	var (
		stats  ConsoleStats
		latest sql.NullTime
	)

	err := s.db.QueryRowContext(ctx, `
		SELECT
			(SELECT COUNT(*) FROM work_items),
			(SELECT COUNT(*) FROM console_messages),
			(SELECT MAX(created_at) FROM backend_events)
	`).Scan(&stats.WorkItems, &stats.Messages, &latest)
	if err != nil {
		return ConsoleStats{}, err
	}

	if latest.Valid {
		at := latest.Time
		stats.LatestEventAt = &at
	}
	return stats, nil
}

// ListPublicWork is the console's read surface. Private work is never listed,
// whatever the caller asks for.
func (s *Service) ListPublicWork(ctx context.Context, limit int) ([]WorkSummary, error) {
	limit = normalizeListLimit(limit)

	rows, err := s.db.QueryContext(ctx, `
		SELECT wi.id, wi.kind, wi.visibility, wi.status, wi.created_at, wv.packet
		FROM work_items AS wi
		JOIN work_versions AS wv
		  ON wv.work_item_id = wi.id
		 AND wv.id = wi.current_version_id
		WHERE wi.visibility = 'public'
		ORDER BY wi.created_at DESC
		LIMIT $1
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	return scanWorkSummaries(rows, limit)
}

// scanWorkSummaries turns rows shaped (id, kind, visibility, status, created_at,
// packet) into summaries. Three queries share that shape, so the scan lives in
// one place instead of drifting in three.
func scanWorkSummaries(rows *sql.Rows, limit int) ([]WorkSummary, error) {
	out := make([]WorkSummary, 0, limit)
	for rows.Next() {
		var (
			row       WorkSummary
			rawPacket []byte
		)
		if err := rows.Scan(&row.ID, &row.Kind, &row.Visibility, &row.Status, &row.CreatedAt, &rawPacket); err != nil {
			return nil, err
		}

		var packet packets.NormalizedPacket
		if err := json.Unmarshal(rawPacket, &packet); err != nil {
			return nil, err
		}
		row.Title = packet.Title
		out = append(out, row)
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// ConsoleMessage is one stored enquiry as the admin page shows it. DeliveryError
// is nil unless a mail attempt failed.
type ConsoleMessage struct {
	CreatedAt     time.Time
	Name          string
	Email         string
	Body          string
	Lang          string
	Delivery      string
	DeliveryError *string
}

// ListConsoleMessages is the admin read path: newest first, bounded, and
// read-only. Nothing here writes a delivery state back.
func (s *Service) ListConsoleMessages(ctx context.Context, limit int) ([]ConsoleMessage, error) {
	limit = normalizeListLimit(limit)

	rows, err := s.db.QueryContext(ctx, `
		SELECT created_at, name, email, body, lang, delivery, delivery_error
		FROM console_messages
		ORDER BY created_at DESC, id DESC
		LIMIT $1
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]ConsoleMessage, 0, limit)
	for rows.Next() {
		var (
			row     ConsoleMessage
			failure sql.NullString
		)
		if err := rows.Scan(&row.CreatedAt, &row.Name, &row.Email, &row.Body, &row.Lang, &row.Delivery, &failure); err != nil {
			return nil, err
		}
		if failure.Valid {
			reason := failure.String
			row.DeliveryError = &reason
		}
		out = append(out, row)
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}
