package server

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHealthAppointmentRequests(t *testing.T) {
	const base = healthAppointmentPrefix + "us-east-1/domains"
	const day = base + "/dom-12345678901234567/practice"
	const record = day + "/interactions"
	const book = `{"visitor":"Visitor1","slot":"09:00","action":"Book","revision":"r1"}`
	for _, tc := range []struct {
		method, path, body string
		status             int
	}{
		{"GET", base, "", 200}, {"GET", day, "", 200}, {"GET", day, book, 400},
		{"POST", day, `{"fixture":"TrainingDay"}`, 200}, {"POST", day + "/end", `{"revision":"v1"}`, 200},
		{"POST", record, book, 200}, {"POST", record, book + book, 400},
		{"POST", record, strings.Replace(book, "visitor", "Visitor", 1), 400},
		{"POST", record, strings.Replace(book, "slot", "visitor", 1), 400},
		{"POST", record, strings.Replace(book, "{", `{"notes":"unsupported",`, 1), 400},
		{"POST", record, strings.Repeat(" ", 1024) + book, 400},
		{"GET", record, "", 404}, {"POST", base, book, 404}, {"DELETE", day, "", 404},
		{"GET", day + "?id=1", "", 404}, {"GET", base + "?", "", 404}, {"POST", day + "/%65nd", `{"revision":"v1"}`, 404},
	} {
		r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		r.Header.Set("Content-Type", "application/json")
		if _, status := healthAppointmentRequest(r); status != tc.status {
			t.Fatalf("%s %s got %d, want %d", tc.method, tc.path, status, tc.status)
		}
	}
	r := httptest.NewRequest("GET", base, nil)
	r.Header.Set("X-Simulator-Principal", "simulator-admin")
	w := httptest.NewRecorder()
	healthAppointmentsAPI(nil)(w, r)
	if w.Code != 403 || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal(w.Code, w.Header())
	}
}
