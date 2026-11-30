package server

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

func TestBudgetNoticesReadThroughConsoleSession(t *testing.T) {
	const path = budgetNoticesPath + "?budget=monthly"
	const arn = "arn:aws:budgets::000000000000:budget/monthly"

	openTeam := func(token string) (*httptest.Server, *sql.DB) {
		t.Helper()
		var db *sql.DB
		h, closeState, err := NewWithProviders(":memory:", ProviderConfig{
			CloudStorage:       DefaultCloudStorageConfig(),
			configureInstances: func(store *sql.DB, _ *aws.StackStore) error { db = store; return nil },
		})
		if err != nil {
			t.Fatal(err)
		}
		access, err := NewAccess(h, token, false)
		if err != nil {
			t.Fatal(err)
		}
		s := httptest.NewServer(access)
		t.Cleanup(func() {
			s.Close()
			if err := closeState(); err != nil {
				t.Error(err)
			}
		})
		return s, db
	}

	token, other := strings.Repeat("a", 64), strings.Repeat("b", 64)
	owner, db := openTeam(token)
	peer, _ := openTeam(other)
	headers := func(token string) map[string]string { return map[string]string{"X-Simulator-Token": token} }
	setup := func(s *httptest.Server, token, contents, recipient string) {
		t.Helper()
		h := headers(token)
		status(t, s, "PUT", "/owned-usage", "", 200, h)
		status(t, s, "PUT", "/owned-usage/record", contents, 200, h)
		h["Content-Type"] = "application/x-amz-json-1.1"
		h["X-Amz-Target"] = "AWSBudgetServiceGateway.CreateBudget"
		body := fmt.Sprintf(`{"AccountId":"000000000000","Budget":{"BudgetName":"monthly","BudgetType":"USAGE","TimeUnit":"MONTHLY","BudgetLimit":{"Amount":"2","Unit":"Bytes"}},"NotificationsWithSubscribers":[{"Notification":{"NotificationType":"ACTUAL","ComparisonOperator":"GREATER_THAN","ThresholdType":"ABSOLUTE_VALUE","Threshold":2},"Subscribers":[{"SubscriptionType":"EMAIL","Address":%q}]}]}`, recipient)
		status(t, s, "POST", "/", body, 200, h)
	}
	setup(owner, token, "123", "owner@example.test")
	setup(peer, other, "1234567", "peer@example.test")

	read := func(s *httptest.Server, h map[string]string, size int64, recipient string) []byte {
		t.Helper()
		response, data := call(t, s, "GET", path, "", h)
		var receipts struct{ Notifications []catalog.BudgetNotice }
		if response.StatusCode != http.StatusOK || response.Header.Get("Cache-Control") != "no-store" || response.Header.Get("X-Content-Type-Options") != "nosniff" || response.Header.Get("Content-Type") != "application/json" || json.Unmarshal(data, &receipts) != nil || len(receipts.Notifications) != 1 {
			t.Fatalf("receipt response %d %s", response.StatusCode, data)
		}
		got := receipts.Notifications[0]
		if got.Bytes != size || !slices.Equal(got.Recipients, []string{recipient}) || got.ID == 0 || got.At == "" || got.ActionID != "" {
			t.Fatalf("wrong local threshold receipt: %+v", got)
		}
		return data
	}
	grant := func(resource string) {
		t.Helper()
		policy := fmt.Sprintf(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"budgets:ViewBudget","Resource":%q}]}`, resource)
		status(t, owner, "PUT", "/_simulator/v1/iam/principals/reader/policy", policy, 200, headers(token))
	}
	grant(arn)
	raw := status(t, owner, "POST", "/_simulator/v1/access", `{"Principal":"reader"}`, 200, headers(token))
	var session struct{ AccessToken string }
	if json.Unmarshal(raw, &session) != nil || session.AccessToken == "" {
		t.Fatal("missing reader token")
	}
	owner.Client().CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	login, _ := call(t, owner, "POST", "/_simulator/login", "token="+session.AccessToken, map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	if login.StatusCode != http.StatusSeeOther || len(login.Cookies()) != 1 {
		t.Fatalf("login returned %d", login.StatusCode)
	}
	cookie := login.Cookies()[0]
	browser := map[string]string{"Cookie": cookie.Name + "=" + cookie.Value}
	previous := string(read(owner, browser, 3, "owner@example.test"))
	read(peer, headers(other), 7, "peer@example.test")
	status(t, peer, "GET", path, "", 401, headers(session.AccessToken))
	status(t, owner, "GET", path, "", 401, nil)
	status(t, owner, "GET", budgetNoticesPath+"?budget=other", "", 403, browser)
	status(t, owner, "GET", budgetNoticesPath+"?budget=other", "", 404, headers(token))
	for _, query := range []string{"", "?budget=", "?budget=a:b", "?budget=monthly&budget=other", "?budget=monthly&region=us-east-1"} {
		status(t, owner, "GET", budgetNoticesPath+query, "", 400, browser)
	}
	response, _ := call(t, owner, "POST", path, "", browser)
	if response.StatusCode != http.StatusMethodNotAllowed || response.Header.Get("Allow") != "GET" {
		t.Fatalf("wrong method response: %v", response)
	}
	// Budgets are global. A regional ARN grants no read, even in that region.
	grant("arn:aws:budgets:us-east-1:000000000000:budget/monthly")
	status(t, owner, "GET", path, "", 403, browser)
	grant(arn)
	var saved string
	if err := db.QueryRow("SELECT document FROM aws_budget_runtime WHERE budget_arn=?", arn).Scan(&saved); err != nil {
		t.Fatal(err)
	}
	set := func(doc string) {
		t.Helper()
		if _, err := db.Exec("UPDATE aws_budget_runtime SET document=? WHERE budget_arn=?", doc, arn); err != nil {
			t.Fatal(err)
		}
	}
	set("{")
	status(t, owner, "GET", path, "", 500, browser)
	set(saved)
	if got := string(read(owner, browser, 3, "owner@example.test")); got != previous {
		t.Fatal("repair changed the saved event")
	}
	removeBudget := func(s *httptest.Server, token string) {
		t.Helper()
		authority := headers(token)
		authority["Content-Type"] = "application/x-amz-json-1.1"
		authority["X-Amz-Target"] = "AWSBudgetServiceGateway.DeleteBudget"
		status(t, s, "POST", "/", `{"AccountId":"000000000000","BudgetName":"monthly"}`, 200, authority)
	}
	removeBudget(owner, token)
	status(t, owner, "GET", path, "", 404, browser)
	read(peer, headers(other), 7, "peer@example.test")
	removeBudget(peer, other)
	status(t, peer, "GET", path, "", 404, headers(other))
}

func TestBudgetNoticesRequireAnAuthenticatedActor(t *testing.T) {
	h, closeState, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := closeState(); err != nil {
			t.Error(err)
		}
	})
	r := httptest.NewRequest(http.MethodGet, budgetNoticesPath+"?budget=monthly", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 403 || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("unscoped request: %d %s", w.Code, w.Body.String())
	}
}
