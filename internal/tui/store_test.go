package tui

import "testing"

func TestStore_SessionsSortedUpsertDelete(t *testing.T) {
	s := newStore()
	s.sessions = upsertSession(s.sessions, Session{ID: "ses_b", Title: "B"})
	s.sessions = upsertSession(s.sessions, Session{ID: "ses_a", Title: "A"})
	if len(s.sessions) != 2 || s.sessions[0].ID != "ses_a" || s.sessions[1].ID != "ses_b" {
		t.Fatalf("sessions not sorted-inserted: %+v", s.sessions)
	}
	// upsert replaces in place
	s.sessions = upsertSession(s.sessions, Session{ID: "ses_a", Title: "A2"})
	if len(s.sessions) != 2 || s.sessions[0].Title != "A2" {
		t.Fatalf("upsert did not replace: %+v", s.sessions)
	}
	s.sessions = removeSession(s.sessions, "ses_a")
	if len(s.sessions) != 1 || s.sessions[0].ID != "ses_b" {
		t.Fatalf("delete failed: %+v", s.sessions)
	}
}
