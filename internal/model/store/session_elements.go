package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/pax-oss/paxl/internal/model"
)

// Compare the persisted representation so adapter defaults and JSON number
// types cannot turn unchanged history into a delete-and-reinsert operation.
type sessionElementData struct {
	Seq            int64
	Type           string
	Role           string
	Model          string
	StartedAt      string
	CompletedAt    string
	DurationMS     int64
	UsageJSON      string
	ContentText    string
	RawJSON        string
	NormalizedJSON string
}

func encodeSessionElement(element *model.Element) (*sessionElementData, error) {
	normalized, err := json.Marshal(element.NormalizedRaw)
	if err != nil {
		return nil, fmt.Errorf("encode normalized element: %w", err)
	}
	return &sessionElementData{
		Seq: element.Seq, Type: firstNonEmpty(element.Type, "message"),
		Role: element.Role, Model: element.Model,
		StartedAt: element.StartedAt, CompletedAt: element.CompletedAt,
		DurationMS: element.DurationMS, UsageJSON: element.UsageJSON,
		ContentText: element.ContentText, RawJSON: element.RawJSON,
		NormalizedJSON: string(normalized),
	}, nil
}

func (s *Store) reuseSessionElements(
	ctx context.Context,
	req *ReplaceSessionElementsRequest,
) (int64, bool, error) {
	var version int64
	err := s.db.QueryRowContext(ctx,
		`SELECT COALESCE(current_sync_version, 0) FROM sessions WHERE id = ?`, req.SessionID,
	).Scan(&version)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("read cached session version: %w", err)
	}
	if version == 0 {
		return 0, false, nil
	}
	unchanged, err := s.sessionElementsMatch(ctx, req, version)
	if err != nil {
		return 0, false, err
	}
	if !unchanged {
		return 0, false, nil
	}
	// Preserve the last successful sync time without rewriting history or FTS.
	// The version guard detects a concurrent refresh after the comparison.
	result, err := s.db.ExecContext(ctx, `
		UPDATE sessions SET last_synced_at = ?
		WHERE id = ? AND current_sync_version = ?
	`, time.Now().UTC().Format(time.RFC3339), req.SessionID, version)
	if err != nil {
		return 0, false, fmt.Errorf("refresh unchanged session sync time: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return 0, false, fmt.Errorf("read unchanged session update count: %w", err)
	}
	if affected == 0 {
		return 0, false, nil
	}
	return version, true, nil
}

func (s *Store) sessionElementsMatch(
	ctx context.Context,
	req *ReplaceSessionElementsRequest,
	version int64,
) (bool, error) {
	expected := make(map[int64]sessionElementData, len(req.Elements))
	for _, element := range req.Elements {
		if element == nil {
			continue
		}
		data, err := encodeSessionElement(element)
		if err != nil {
			return false, err
		}
		if _, duplicate := expected[data.Seq]; duplicate {
			return false, nil
		}
		expected[data.Seq] = *data
	}
	// Include older versions so a legacy cache with stale search rows still
	// takes the replacement path that removes those rows.
	rows, err := s.db.QueryContext(ctx, `
		SELECT sync_version, seq, type, COALESCE(role, ''), COALESCE(model, ''),
			COALESCE(started_at, ''), COALESCE(completed_at, ''), COALESCE(duration_ms, 0),
			COALESCE(usage_json, ''), COALESCE(content_text, ''),
			COALESCE(raw_json, ''), COALESCE(normalized_json, '')
		FROM session_elements WHERE session_id = ?
	`, req.SessionID)
	if err != nil {
		return false, fmt.Errorf("read cached session elements: %w", err)
	}
	defer closeRows(rows)
	for rows.Next() {
		var storedVersion int64
		var data sessionElementData
		if err := rows.Scan(
			&storedVersion, &data.Seq, &data.Type, &data.Role, &data.Model,
			&data.StartedAt, &data.CompletedAt, &data.DurationMS, &data.UsageJSON,
			&data.ContentText, &data.RawJSON, &data.NormalizedJSON,
		); err != nil {
			return false, fmt.Errorf("scan cached session element: %w", err)
		}
		want, found := expected[data.Seq]
		if !found || storedVersion != version || want != data {
			return false, nil
		}
		delete(expected, data.Seq)
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("read cached session element rows: %w", err)
	}
	return len(expected) == 0, nil
}
