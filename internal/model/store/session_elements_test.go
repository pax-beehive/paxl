package store_test

import (
	"database/sql"
	"fmt"
	"time"

	"github.com/pax-oss/paxl/internal/model"
	"github.com/pax-oss/paxl/internal/model/store"
)

func (s *StoreSuite) TestUnchangedSessionElementsKeepCachedVersion() {
	_, err := s.store.UpsertSessions(s.ctx, &store.UpsertSessionsRequest{
		Agent:    model.AgentNameCodex,
		Sessions: []*model.Session{{NativeID: "unchanged", Title: "Unchanged history"}},
	})
	s.Require().NoError(err)
	req := &store.ReplaceSessionElementsRequest{
		SessionID: "codex:unchanged",
		Elements: []*model.Element{{
			Seq: 1, Type: "message", Role: "user", ContentText: "Keep this history",
			NormalizedRaw: map[string]any{"count": 42},
		}},
	}
	first, err := s.store.ReplaceSessionElements(s.ctx, req)
	s.Require().NoError(err)
	_, err = s.store.UpdateSessionLastSyncedAt(s.ctx, &store.UpdateSessionLastSyncedAtRequest{
		SessionID: req.SessionID, LastSyncedAt: "2000-01-01T00:00:00Z",
	})
	s.Require().NoError(err)

	second, err := s.store.ReplaceSessionElements(s.ctx, req)

	s.Require().NoError(err)
	s.Equal(
		first.SyncVersion,
		second.SyncVersion,
		"Unchanged history must reuse its cached version",
	)
	found, err := s.store.FindSession(s.ctx, &store.FindSessionRequest{ID: req.SessionID})
	s.Require().NoError(err)
	s.Equal(first.SyncVersion, found.Session.CurrentSyncVersion)
	s.NotEqual("2000-01-01T00:00:00Z", found.Session.LastSyncedAt)
	elements, err := s.store.Elements(s.ctx, &store.ElementsRequest{Session: found.Session})
	s.Require().NoError(err)
	s.Require().Len(elements.Elements, 1)
	s.Equal("Keep this history", elements.Elements[0].ContentText)
}

func (s *StoreSuite) TestUnchangedHistoryDoesNotDeleteOrInsertCachedMessages() {
	req := s.cachedHistoryRequest("no-rewrite", []*model.Element{historyElement()})
	first, err := s.store.ReplaceSessionElements(s.ctx, req)
	s.Require().NoError(err)
	db, err := sql.Open("sqlite", s.path)
	s.Require().NoError(err)
	defer func() { s.Require().NoError(db.Close()) }()
	_, err = db.ExecContext(s.ctx, `
		CREATE TRIGGER prevent_history_delete BEFORE DELETE ON session_elements
		BEGIN SELECT RAISE(ABORT, 'History must not be rewritten'); END;
		CREATE TRIGGER prevent_history_insert BEFORE INSERT ON session_elements
		BEGIN SELECT RAISE(ABORT, 'History must not be rewritten'); END;
	`)
	s.Require().NoError(err)

	second, err := s.store.ReplaceSessionElements(s.ctx, req)

	s.Require().NoError(err)
	s.Equal(first.SyncVersion, second.SyncVersion)
	search, err := s.store.SearchElements(s.ctx, &store.SearchElementsRequest{Query: "original"})
	s.Require().NoError(err)
	s.Require().Len(search.Results, 1)
	s.Equal(req.SessionID, search.Results[0].SessionID)
}

func (s *StoreSuite) TestChangesToAnyStoredHistoryFieldAreRefreshed() {
	for _, test := range []struct {
		name   string
		change func(*model.Element)
	}{
		{"sequence", func(e *model.Element) { e.Seq = 2 }},
		{"type", func(e *model.Element) { e.Type = "tool_call" }},
		{"role", func(e *model.Element) { e.Role = "assistant" }},
		{"model", func(e *model.Element) { e.Model = "other-model" }},
		{"start_time", func(e *model.Element) { e.StartedAt = "2026-06-20T02:00:00Z" }},
		{"completion_time", func(e *model.Element) { e.CompletedAt = "2026-06-20T02:00:01Z" }},
		{"duration", func(e *model.Element) { e.DurationMS = 999 }},
		{"usage", func(e *model.Element) { e.UsageJSON = `{"tokens":2}` }},
		{"content", func(e *model.Element) { e.ContentText = "Changed content" }},
		{"raw_payload", func(e *model.Element) { e.RawJSON = `{"id":"changed"}` }},
		{"normalized_payload", func(e *model.Element) { e.NormalizedRaw = map[string]any{"text": "changed"} }},
	} {
		s.Run(test.name, func() {
			req := s.cachedHistoryRequest("changed-"+test.name, []*model.Element{historyElement()})
			first, err := s.store.ReplaceSessionElements(s.ctx, req)
			s.Require().NoError(err)
			changed := historyElement()
			test.change(changed)
			req.Elements = []*model.Element{changed}

			second, err := s.store.ReplaceSessionElements(s.ctx, req)

			s.Require().NoError(err)
			s.NotEqual(first.SyncVersion, second.SyncVersion)
			found, err := s.store.FindSession(s.ctx, &store.FindSessionRequest{ID: req.SessionID})
			s.Require().NoError(err)
			stored, err := s.store.Elements(s.ctx, &store.ElementsRequest{Session: found.Session})
			s.Require().NoError(err)
			s.Require().Len(stored.Elements, 1)
			changed.SessionID, changed.SyncVersion = req.SessionID, second.SyncVersion
			s.Equal(changed, stored.Elements[0])
		})
	}
}

func (s *StoreSuite) TestEquivalentHistoryReusesCacheRegardlessOfOrderAndNilEntries() {
	firstElement, secondElement := historyElement(), historyElement()
	secondElement.Seq = 2
	req := s.cachedHistoryRequest("equivalent", []*model.Element{firstElement, secondElement})
	first, err := s.store.ReplaceSessionElements(s.ctx, req)
	s.Require().NoError(err)
	firstElement.Type = ""
	firstElement.SessionID, firstElement.SyncVersion = "ignored-input-session", 123
	req.Elements = []*model.Element{nil, secondElement, firstElement, nil}

	second, err := s.store.ReplaceSessionElements(s.ctx, req)

	s.Require().NoError(err)
	s.Equal(first.SyncVersion, second.SyncVersion)
}

func (s *StoreSuite) TestEmptyHistoryInitializesAndOnlyChangesWhenMessagesChange() {
	req := s.cachedHistoryRequest("empty-history", nil)
	previous := int64(0)
	for index, test := range []struct {
		elements []*model.Element
		changed  bool
	}{
		{nil, true},
		{[]*model.Element{nil}, false},
		{[]*model.Element{historyElement()}, true},
		{nil, true},
		{nil, false},
	} {
		s.Run(fmt.Sprint(index), func() {
			req.Elements = test.elements
			result, err := s.store.ReplaceSessionElements(s.ctx, req)
			s.Require().NoError(err)
			s.NotZero(result.SyncVersion)
			if test.changed {
				s.NotEqual(previous, result.SyncVersion)
			} else {
				s.Equal(previous, result.SyncVersion)
			}
			previous = result.SyncVersion
		})
	}
	search, err := s.store.SearchElements(s.ctx, &store.SearchElementsRequest{Query: "original"})
	s.Require().NoError(err)
	s.Empty(search.Results)
}

func (s *StoreSuite) TestDuplicateMessageSequencesFailWithoutDiscardingCachedHistory() {
	req := s.cachedHistoryRequest("duplicate-sequence", []*model.Element{historyElement()})
	first, err := s.store.ReplaceSessionElements(s.ctx, req)
	s.Require().NoError(err)
	req.Elements = []*model.Element{historyElement(), historyElement()}

	_, err = s.store.ReplaceSessionElements(s.ctx, req)

	s.Require().Error(err)
	found, err := s.store.FindSession(s.ctx, &store.FindSessionRequest{ID: req.SessionID})
	s.Require().NoError(err)
	s.Equal(first.SyncVersion, found.Session.CurrentSyncVersion)
	stored, err := s.store.Elements(s.ctx, &store.ElementsRequest{Session: found.Session})
	s.Require().NoError(err)
	s.Require().Len(stored.Elements, 1)
	s.Equal("Original searchable history", stored.Elements[0].ContentText)
}

func (s *StoreSuite) TestUnchangedCurrentHistoryStillRemovesStaleSearchRows() {
	req := s.cachedHistoryRequest("stale-search", []*model.Element{historyElement()})
	first, err := s.store.ReplaceSessionElements(s.ctx, req)
	s.Require().NoError(err)
	db, err := sql.Open("sqlite", s.path)
	s.Require().NoError(err)
	defer func() { s.Require().NoError(db.Close()) }()
	_, err = db.ExecContext(s.ctx, `
		INSERT INTO session_elements (session_id, sync_version, seq, type, content_text)
		VALUES (?, ?, 2, 'message', 'Obsoleteghost')
	`, req.SessionID, first.SyncVersion-1)
	s.Require().NoError(err)

	second, err := s.store.ReplaceSessionElements(s.ctx, req)

	s.Require().NoError(err)
	s.NotEqual(first.SyncVersion, second.SyncVersion)
	search, err := s.store.SearchElements(
		s.ctx,
		&store.SearchElementsRequest{Query: "Obsoleteghost"},
	)
	s.Require().NoError(err)
	s.Empty(search.Results)
}

func (s *StoreSuite) cachedHistoryRequest(
	nativeID string,
	elements []*model.Element,
) *store.ReplaceSessionElementsRequest {
	s.T().Helper()
	_, err := s.store.UpsertSessions(s.ctx, &store.UpsertSessionsRequest{
		Agent:    model.AgentNameCodex,
		Sessions: []*model.Session{{NativeID: nativeID, Title: "History test"}},
	})
	s.Require().NoError(err)
	return &store.ReplaceSessionElementsRequest{SessionID: "codex:" + nativeID, Elements: elements}
}

func historyElement() *model.Element {
	return &model.Element{
		Seq: 1, Type: "message", Role: "user", Model: "test-model",
		StartedAt: "2026-06-20T01:00:00Z", CompletedAt: "2026-06-20T01:00:01Z",
		DurationMS: int64(time.Second / time.Millisecond), UsageJSON: `{"tokens":1}`,
		ContentText: "Original searchable history", RawJSON: `{"id":"original"}`,
		NormalizedRaw: map[string]any{"text": "original"},
	}
}
