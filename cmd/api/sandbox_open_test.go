package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestValidateDatabankID(t *testing.T) {
	valid := []string{"a", "ds-123", "DS_9", strings.Repeat("x", 128), "3f2a9c1e-5b7d-4e8a-9c21-7d4e5f6a8b90"}
	for _, id := range valid {
		if err := validateDatabankID(id); err != nil {
			t.Errorf("%q should be valid: %v", id, err)
		}
	}
	invalid := []string{"", strings.Repeat("x", 129), "a b", "../etc", "id;drop", "ds/1", "ünï"}
	for _, id := range invalid {
		if err := validateDatabankID(id); err == nil {
			t.Errorf("%q should be rejected", id)
		}
	}
}

func TestPickSandboxOpenBookingPrefersLiveThenStartingThenEarliestScheduled(t *testing.T) {
	base := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	scheduledLate := sandboxOpenBooking{ID: 1, Status: "scheduled", SlotStart: base.Add(48 * time.Hour)}
	scheduledSoon := sandboxOpenBooking{ID: 2, Status: "scheduled", SlotStart: base.Add(24 * time.Hour)}
	ready := sandboxOpenBooking{ID: 3, Status: "ready", SlotStart: base}
	active := sandboxOpenBooking{ID: 4, Status: "active", SlotStart: base}
	shuttingDown := sandboxOpenBooking{ID: 5, Status: "shutting_down", SlotStart: base.Add(-time.Hour)}
	completed := sandboxOpenBooking{ID: 6, Status: "completed", SlotStart: base.Add(-48 * time.Hour)}

	cases := []struct {
		name     string
		bookings []sandboxOpenBooking
		want     int64
	}{
		{"none", nil, 0},
		{"only finished", []sandboxOpenBooking{completed}, 0},
		{"earliest scheduled", []sandboxOpenBooking{scheduledLate, scheduledSoon}, 2},
		{"ready beats scheduled", []sandboxOpenBooking{scheduledSoon, ready}, 3},
		{"active beats ready", []sandboxOpenBooking{ready, active, scheduledSoon}, 4},
		{"shutting_down counts as live", []sandboxOpenBooking{ready, shuttingDown}, 5},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := pickSandboxOpenBooking(tc.bookings)
			if tc.want == 0 {
				if got != nil {
					t.Fatalf("want nil, got booking %d", got.ID)
				}
				return
			}
			if got == nil || got.ID != tc.want {
				t.Fatalf("want booking %d, got %#v", tc.want, got)
			}
		})
	}
}

func TestBuildSandboxOpenResponseStates(t *testing.T) {
	start := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	end := start.Add(4 * time.Hour)
	url := func(name string, _ *string) string { return "https://kf/" + name }

	if got := buildSandboxOpenResponse(nil, url); got != (SandboxOpenResponse{State: sandboxOpenNeedsBooking}) {
		t.Fatalf("needs_booking: %#v", got)
	}

	cases := []struct {
		status, state, url, slotStart string
	}{
		{"active", sandboxOpenLive, "https://kf/nb", ""},
		{"shutting_down", sandboxOpenLive, "https://kf/nb", ""},
		{"ready", sandboxOpenStarting, "https://kf/nb", ""},
		{"scheduled", sandboxOpenScheduled, "", start.Format(time.RFC3339)},
	}
	for _, tc := range cases {
		b := &sandboxOpenBooking{ID: 7, Status: tc.status, NotebookName: "nb", SlotStart: start, SlotEnd: end}
		got := buildSandboxOpenResponse(b, url)
		want := SandboxOpenResponse{State: tc.state, BookingID: 7, NotebookName: "nb", NotebookURL: tc.url, SlotStart: tc.slotStart, SlotEnd: end.Format(time.RFC3339)}
		if got != want {
			t.Errorf("%s: got %#v, want %#v", tc.status, got, want)
		}
	}
}

func TestOpenSandboxRejectsInvalidRequests(t *testing.T) {
	app := &application{}
	for _, body := range []string{`{}`, `{"databankId":""}`, `{"databankId":"bad id"}`, `not json`} {
		req := httptest.NewRequest(http.MethodPost, "/v1/sandbox/open", strings.NewReader(body))
		req = req.WithContext(context.WithValue(req.Context(), UserContextKey, UserInfo{Sub: "11111111-1111-1111-1111-111111111111"}))
		rec := httptest.NewRecorder()
		app.openSandbox(rec, req)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("body %s: status %d, want 422", body, rec.Code)
		}
	}
}

func TestOpenSandboxRequiresUser(t *testing.T) {
	rec := httptest.NewRecorder()
	(&application{}).openSandbox(rec, httptest.NewRequest(http.MethodPost, "/v1/sandbox/open", strings.NewReader(`{"databankId":"ds-1"}`)))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status %d, want 401", rec.Code)
	}
}

func TestIstWallClockKeepsClockTimeAndAddsOffset(t *testing.T) {
	stored := time.Date(2026, 12, 21, 16, 0, 0, 0, time.UTC) // how pgx returns a naive 16:00
	got := istWallClock(stored).Format(time.RFC3339)
	if got != "2026-12-21T16:00:00+05:30" {
		t.Fatalf("got %s, want 2026-12-21T16:00:00+05:30", got)
	}
}
