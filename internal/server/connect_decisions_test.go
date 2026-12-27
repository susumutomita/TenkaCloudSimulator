package server

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestConnectDecisionsRoutesAndActionFields(t *testing.T) {
	const base = decisionPrefix + "us-east-1/instances"
	const insights = base + "/12345678-0000-4000-9000-123456789abc/insights"
	const sku = insights + "/item_1"
	const body = `{"action":"Accept","revision":"r-1"}`
	for _, tc := range []struct {
		method, path, body string
		status             int
	}{
		{"GET", base, "", 200}, {"GET", insights, "", 200}, {"GET", insights, body, 400},
		{"POST", sku, body, 200}, {"POST", sku, `{"action":"Accept","action":"Accept"}`, 400},
		{"POST", sku, `{"action":"Accept","revision":"r","stock":4}`, 400},
		{"POST", sku, `{"action":"Accept","Revision":"r"}`, 400},
		{"POST", sku, `{"action":"Accept","revision":""}`, 400},
		{"POST", sku, body + body, 400}, {"POST", sku, strings.Repeat(" ", 1024) + body, 400},
		{"POST", sku + "?actor=me", body, 404}, {"POST", sku + "%2fother", body, 404}, {"DELETE", sku, "", 404},
	} {
		r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		r.Header.Set("Content-Type", "application/json")
		if _, status := decisionRequest(r); status != tc.status {
			t.Fatalf("%s %s got %d, want %d", tc.method, tc.path, status, tc.status)
		}
	}
	r := httptest.NewRequest("GET", base, nil)
	r.Header.Set("X-Simulator-Principal", "simulator-admin")
	w := httptest.NewRecorder()
	connectDecisionsAPI(nil)(w, r)
	if w.Code != 403 || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal(w.Code, w.Header())
	}
}
