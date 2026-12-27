package licensemanager

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"github.com/susumutomita/TenkaCloudSimulator/test/storagefault"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type actorKey struct{}
type harness struct {
	t     *testing.T
	h     *Handler
	db    *sql.DB
	scope string
	cfg   Config
}

func project(t *testing.T, db *sql.DB, id, number, owner string, enable bool, now *time.Time) *harness {
	t.Helper()
	cfg := Config{Project: id, Number: number, Owner: owner, Enable: enable, Subject: func(ctx context.Context) (string, bool) { v, ok := ctx.Value(actorKey{}).(string); return v, ok }, Now: func() time.Time { return *now }}
	if enable {
		cfg.Products = []string{"local-training-product"}
	}
	e, err := New(db, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return &harness{t: t, h: &Handler{Engine: e}, db: db, scope: "projects/" + id + "/locations/us-central1", cfg: cfg}
}
func (h *harness) send(actor, method, path string, body string, want int) map[string]any {
	h.t.Helper()
	r := httptest.NewRequest(method, Prefix+path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r = r.WithContext(context.WithValue(r.Context(), actorKey{}, actor))
	w := httptest.NewRecorder()
	storagefault.Serve(h.db, h.h, w, r)
	if w.Code != want {
		h.t.Errorf("%s %s returned %d, expected %d: %s", method, path, w.Code, want, w.Body.String())
		return nil
	}
	var result map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		h.t.Fatal(err)
	}
	return result
}
func (h *harness) req(method, path, body string, want int) map[string]any {
	h.t.Helper()
	return h.send(h.cfg.Owner, method, path, body, want)
}
func form(scope, product string, count int) string {
	v := map[string]any{"displayName": "Training configuration", "product": scope + "/products/" + product, "licenseType": perUser, "labels": map[string]string{"team": "blue"}, "currentBillingInfo": Billing{UserCount{count}}, "nextBillingInfo": Billing{UserCount{count}}}
	b, _ := json.Marshal(v)
	return string(b)
}
func TestRegionalLicenseConfigurationLifecycle(t *testing.T) {
	store := storagefault.Open(t)
	defer store.Close()
	db := store.Database()
	now := time.Date(2026, 10, 12, 12, 0, 0, 0, time.UTC)
	a := project(t, db, "project-one", "123456789123", "team-a", false, &now)
	list := a.scope + "/configurations"
	name := list + "/config-a"
	a.req("GET", list, "", 403)
	a = project(t, db, "project-one", "123456789123", "team-a", true, &now)
	peer := project(t, db, "project-two", "123456789124", "team-b", true, &now)
	a.send("other", "GET", list, "", 403)
	peer.req("GET", list, "", 403)
	if !a.h.Enabled() || len(a.h.Products()) != 2 {
		t.Fatal("host product enrollment missing")
	}
	key := "01105d4c-6507-4217-9876-1b574a7de104"
	path := list + "?configurationId=config-a&requestId=" + key
	body := form(a.scope, "office-2021", 5000)
	created := a.req("POST", path, body, 200)
	op := created["name"].(string)
	if created["done"] != false || created["response"] != nil {
		t.Fatal(created)
	}
	finished := a.req("GET", op, "", 200)
	out := finished["response"].(map[string]any)
	if finished["done"] != true || out["@type"] != protobuf+"Configuration" || out["name"] != name || out["state"] != "STATE_ACTIVE" || finished["metadata"].(map[string]any)["target"] != name {
		t.Fatal(finished)
	}
	if a.req("POST", path, body, 200)["name"] != op {
		t.Fatal("request retry produced a different operation")
	}
	a.req("POST", path, strings.Replace(body, "Training", "Changed", 1), 400)
	a.req("POST", list+"?configurationId=different", body, 409)
	for _, n := range []int{0, 5001} {
		a.req("POST", list+"?configurationId=outside", form(a.scope, "local-training-product", n), 400)
	}
	a.req("POST", list+"?configurationId=unknown", form(a.scope, "not-enrolled", 1), 400)
	a.req("POST", list+"?configurationId=foreign", form(peer.scope, "office-2021", 1), 400)
	a.req("POST", list+"?configurationId=local-extra", form(a.scope, "local-training-product", 1), 200)
	peer.req("POST", peer.scope+"/configurations?configurationId=config-a", form(peer.scope, "office-2021", 2), 200)
	west := strings.Replace(a.scope, "us-central1", "europe-west1", 1)
	a.req("POST", west+"/configurations?configurationId=config-a", form(west, "office-2021", 10), 200)
	page := a.req("GET", list+"?pageSize=1", "", 200)
	if len(page["configurations"].([]any)) != 1 {
		t.Fatal(page)
	}
	token := page["nextPageToken"].(string)
	a.req("GET", west+"/configurations?pageToken="+token, "", 400)
	peer.req("GET", peer.scope+"/configurations?pageToken="+token, "", 400)
	next := a.req("GET", list+"?pageSize=1&pageToken="+token, "", 200)
	if len(next["configurations"].([]any)) != 1 || next["nextPageToken"] != nil {
		t.Fatal(next)
	}
	a.req("PATCH", name+"?updateMask=currentBillingInfo", `{"currentBillingInfo":{"userCountBilling":{"userCount":3}}}`, 400)
	a.req("PATCH", name+"?updateMask=nextBillingInfo", `{"nextBillingInfo":{"userCountBilling":{"userCount":3}}}`, 200)
	a.req("PATCH", name+"?updateMask=product", `{"product":"other"}`, 400)
	a.req("PATCH", name+"?updateMask=labels", `{"labels":{"bad":"yes","bad":"no"}}`, 400)
	before := a.req("GET", name, "", 200)
	amount := func(m map[string]any, k string) float64 {
		return m[k].(map[string]any)["userCountBilling"].(map[string]any)["userCount"].(float64)
	}
	if amount(before, "currentBillingInfo") != 5000 || amount(before, "nextBillingInfo") != 3 {
		t.Fatal(before)
	}
	now = now.AddDate(0, 1, 0)
	a = project(t, db, "project-one", "123456789123", "team-a", false, &now)
	if amount(a.req("GET", name, "", 200), "currentBillingInfo") != 3 || a.req("GET", op, "", 200)["response"].(map[string]any)["updateTime"] != out["updateTime"] {
		t.Fatal("durability or historical operation changed")
	}
	a.req("DELETE", op, "", 200)
	a.req("GET", op, "", 404)
	a.req("GET", name, "", 200)
	del := a.req("DELETE", name, "", 200)
	if a.req("GET", del["name"].(string), "", 200)["response"].(map[string]any)["@type"] != "type.googleapis.com/google.protobuf.Empty" {
		t.Fatal(del)
	}
	a.req("GET", name, "", 404)
	peer.req("GET", peer.scope+"/configurations/config-a", "", 200)
	a.req("POST", list+"?configurationId=recreated", body, 200)
	if got := a.req("GET", name+"/instances", "", 404); got["error"] == nil {
		t.Fatal(got)
	}
	a.req("POST", list+"/recreated:deactivate", "", 501)
	a.req("GET", a.scope+"/products/office-2021", "", 501)
	a.req("GET", strings.Replace(list, "us-central1", "global", 1), "", 400)
	a.req("GET", list+"?filter=state", "", 501)
}
func TestQuotaConcurrentAdmissionAndRollback(t *testing.T) {
	s, err := core.New(filepath.Join(t.TempDir(), "faults.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now()
	a := project(t, s.Database(), "training-one", "111111111111", "owner", true, &now)
	coll := a.scope + "/configurations"
	body := form(a.scope, "office-2021", 1)
	var wg sync.WaitGroup
	results := make(chan int, 2)
	for _, id := range []string{"first", "second"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := httptest.NewRequest("POST", Prefix+coll+"?configurationId="+id, strings.NewReader(body))
			r = r.WithContext(context.WithValue(r.Context(), actorKey{}, "owner"))
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			a.h.ServeHTTP(w, r)
			results <- w.Code
		}()
	}
	wg.Wait()
	close(results)
	counts := map[int]int{}
	for s := range results {
		counts[s]++
	}
	if counts[200] != 1 || counts[409] != 1 {
		t.Fatal(counts)
	}
	rows := a.req("GET", coll, "", 200)["configurations"].([]any)
	name := rows[0].(map[string]any)["name"].(string)
	if _, err = a.db.Exec("CREATE TRIGGER stop_receipt BEFORE INSERT ON gcp_lm_operations BEGIN SELECT RAISE(ABORT, 'fault'); END"); err != nil {
		t.Fatal(err)
	}
	a.req("DELETE", name, "", 500)
	a.req("GET", name, "", 200)
	if n := len(a.req("GET", a.scope+"/operations", "", 200)["operations"].([]any)); n != 1 {
		t.Fatal(n)
	}
	if _, err = a.db.Exec("DROP TRIGGER stop_receipt"); err != nil {
		t.Fatal(err)
	}
	a.req("DELETE", name, "", 200)
	a.req("GET", name, "", 404)
}

func TestOfficialNumericEnumsAndForgottenOperationRetry(t *testing.T) {
	s, err := core.New(filepath.Join(t.TempDir(), "gapic.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now()
	a := project(t, s.Database(), "training-one", "111111111111", "owner", true, &now)
	coll := a.scope + "/configurations"
	alt := "%24alt=json%3Benum-encoding%3Dint"
	path := coll + "?configurationId=office&requestId=92ce12b3-0dd2-4248-8924-ae2487819857&" + alt
	raw := strings.Replace(form(a.scope, "office-2021", 1), `"licenseType":"`+perUser+`"`, `"licenseType":1`, 1)
	first := a.req("POST", path, raw, 200)
	op := first["name"].(string)
	res := a.req("GET", op+"?"+alt, "", 200)["response"].(map[string]any)
	if res["licenseType"] != float64(1) || res["state"] != float64(1) {
		t.Fatal(res)
	}
	list := a.req("GET", coll+"?"+alt, "", 200)
	if list["configurations"].([]any)[0].(map[string]any)["licenseType"] != float64(1) {
		t.Fatal(list)
	}
	a.req("DELETE", op, "", 200)
	a.req("GET", op, "", 404)
	if n := len(a.req("GET", a.scope+"/operations", "", 200)["operations"].([]any)); n != 0 {
		t.Fatal(n)
	}
	retry := a.req("POST", path, raw, 200)
	if retry["name"] != op || retry["done"] != true {
		t.Fatal(retry)
	}
	if n := len(a.req("GET", coll, "", 200)["configurations"].([]any)); n != 1 {
		t.Fatal(n)
	}
}

func TestConfigurationInputAndUpdateMasks(t *testing.T) {
	s, err := core.New(filepath.Join(t.TempDir(), "validation.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now()
	h := project(t, s.Database(), "training-one", "111111111111", "owner", true, &now)
	list := h.scope + "/configurations"
	target := list + "/sample"
	make := list + "?configurationId=sample"
	for _, raw := range []string{"", `{`, `[]`, `true`, `null`, `{}{}`, `{"name":null}`, `{"labels":{"a":{"b":{"c":{"d":{"e":{"f":{"g":1}}}}}}}}`, `{"displayName":"\uD800"}`, `{"unknown":"x"}`, `{"name":12}`, `{"licenseType":"LICENSE_TYPE_BRING_YOUR_OWN_LICENSE"}`, `{"displayName":" "}`, `{"labels":{"Bad":"label"}}`, `{"currentBillingInfo":{"userCountBilling":{"unknown":3}}}`, `{"name":"wrong"}`, `{}`} {
		require := h.req("POST", make, raw, 400)
		if require["error"].(map[string]any)["status"] != "INVALID_ARGUMENT" {
			t.Fatal(raw, require)
		}
	}
	h.req("POST", make, strings.Repeat(" ", (32<<10)+1), 400)
	r := httptest.NewRequest("POST", Prefix+make, strings.NewReader("{}"))
	r = r.WithContext(context.WithValue(r.Context(), actorKey{}, "owner"))
	w := httptest.NewRecorder()
	h.h.ServeHTTP(w, r)
	if w.Code != 400 {
		t.Fatal(w.Code)
	}
	h.req("POST", list+"?configurationId=Bad", "{}", 400)
	h.req("GET", list, "{}", 400)
	h.req("GET", list+"/invalid@", "", 400)
	h.req("PUT", list, "", 501)
	for _, q := range []string{"configurationId=x", "requestId=a", "updateMask=name", "pageSize=-2", "pageSize=not-int", "pageSize=2&pageSize=3", "pageToken=short", "pageToken=" + strings.Repeat("a", 1025), "unknown=1", "alt=xml", "bad=%XX"} {
		h.req("GET", list+"?"+q, "", 400)
	}
	h.req("POST", make+"&requestId=00000000-0000-0000-0000-000000000000", form(h.scope, "office-2021", 1), 400)
	aliased := strings.ReplaceAll(h.scope, h.cfg.Project, h.cfg.Number)
	h.req("POST", strings.Replace(make, h.cfg.Project, h.cfg.Number, 1), form(aliased, "office-2021", 10), 200)
	h.req("GET", target+"?pageSize=1", "", 400)
	h.req("PATCH", target, `{"displayName":"partial"}`, 400)
	h.req("PATCH", target+"?updateMask=name", `{"name":"elsewhere"}`, 400)
	h.req("PATCH", target+"?updateMask=state", `{}`, 400)
	h.req("PATCH", target+"?updateMask=displayName,displayName", `{"displayName":"next"}`, 400)
	h.req("PATCH", target+"?updateMask=displayName", `{}`, 400)
	h.req("PATCH", target+"?updateMask=nextBillingInfo", `{}`, 400)
	h.req("PATCH", target+"?updateMask=nextBillingInfo.userCountBilling.userCount", `{"nextBillingInfo":{"userCountBilling":{"userCount":12}}}`, 200)
	saved := h.req("GET", target, "", 200)
	if !strings.Contains(string(mustMarshal(t, saved["currentBillingInfo"])), "12") {
		t.Fatal(saved)
	}
	h.req("PATCH", target, strings.Replace(form(h.scope, "office-2021", 13), "Training configuration", "Full replacement", 1), 200)
	h.req("PATCH", target+"?updateMask=labels", `{}`, 200)
	if h.req("GET", target, "", 200)["displayName"] != "Full replacement" {
		t.Fatal("mask changed the wrong field")
	}
	const nonOwner = "other"
	h.send(nonOwner, "GET", target, "", 403)
}
func mustMarshal(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestDurableOperationLimitsAndInterruptedPublication(t *testing.T) {
	s, err := core.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now()
	h := project(t, s.Database(), "training-one", "111111111111", "owner", true, &now)
	coll := h.scope + "/configurations"
	target := coll + "/sample"
	if _, err = h.db.Exec("CREATE TRIGGER pause_publish BEFORE UPDATE OF ended ON gcp_lm_operations BEGIN SELECT RAISE(ABORT, 'injected'); END"); err != nil {
		t.Fatal(err)
	}
	admission := h.req("POST", coll+"?configurationId=sample", form(h.scope, "office-2021", 1), 200)
	original := admission["name"].(string)
	h.req("GET", original, "", 500)
	if _, err = h.db.Exec("DROP TRIGGER pause_publish"); err != nil {
		t.Fatal(err)
	}
	if h.req("GET", original, "", 200)["done"] != true {
		t.Fatal("did not recover pending operation")
	}
	for i := 1; i < 256; i++ {
		h.req("PATCH", target+"?updateMask=displayName", `{"displayName":"At limit"}`, 200)
	}
	h.req("PATCH", target+"?updateMask=displayName", `{"displayName":"Rejected"}`, 429)
	if h.req("GET", target, "", 200)["displayName"] != "At limit" {
		t.Fatal("quota failure changed the configuration")
	}
	h.req("DELETE", original, "", 200)
	h.req("PATCH", target+"?updateMask=displayName", `{"displayName":"Retry"}`, 200)
	// Fill the independently bounded number of retained UUID receipts while disposing every public handle.
	page := h.req("GET", h.scope+"/operations?pageSize=100", "", 200)
	for _, v := range page["operations"].([]any) {
		h.req("DELETE", v.(map[string]any)["name"].(string), "", 200)
	}
	for i := 0; i < 1024; i++ {
		id := fmt.Sprintf("92ce12b3-0dd2-4248-8924-%012x", i)
		op := h.req("PATCH", target+"?updateMask=displayName&requestId="+id, `{"displayName":"Bounded"}`, 200)
		h.req("DELETE", op["name"].(string), "", 200)
	}
	path := target + "?updateMask=displayName&requestId=92ce12b3-0dd2-4248-8924-fffb00000002"
	h.req("PATCH", path, `{"displayName":"Delayed"}`, 429)
	now = now.Add(time.Hour)
	h.req("PATCH", path, `{"displayName":"Delayed"}`, 200)
	var hidden int
	if err = h.db.QueryRow("SELECT count(*) FROM gcp_lm_hidden_operations").Scan(&hidden); err != nil || hidden != 0 {
		t.Fatal("expired private retry records not collected", hidden, err)
	}
}

func TestLicenseManagerEnrollmentAndStoredDamage(t *testing.T) {
	s, err := core.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	db := s.Database()
	now := time.Now()
	h := project(t, db, "first-project", "100000000001", "owner", true, &now)
	for _, change := range []func(*Config){
		func(c *Config) { c.Owner = "different" }, func(c *Config) { c.Number = "100000000002" }, func(c *Config) { c.Project = "" },
		func(c *Config) { c.Enable = false }, func(c *Config) { c.Products = []string{"wrong/id"} }, func(c *Config) { c.Products = make([]string, 16) },
	} {
		c := h.cfg
		change(&c)
		if _, err := New(db, c); err == nil {
			t.Fatal("invalid or rebound enrollment accepted")
		}
	}
	c := h.cfg
	c.Now = nil
	c.Products = make([]string, 15)
	for i := range c.Products {
		c.Products[i] = fmt.Sprintf("new-product-%d", i)
	}
	if _, err := New(db, c); err == nil {
		t.Fatal("incremental enrollment exceeded the total product limit")
	}
	if got := project(t, db, "first-project", "100000000001", "owner", false, &now).h.Products(); len(got) != 2 {
		t.Fatal("partially enrolled product IDs", got)
	}
	coll := h.scope + "/configurations"
	name := coll + "/first"
	h.req("POST", coll+"?configurationId=first", form(h.scope, "office-2021", 1), 200)
	var saved []byte
	var period string
	if err := db.QueryRow("SELECT doc,month FROM gcp_lm_configurations WHERE name=?", name).Scan(&saved, &period); err != nil {
		t.Fatal(err)
	}
	for _, edit := range []string{"json!", "{}", strings.Replace(string(saved), `"STATE_ACTIVE"`, `"DAMAGED"`, 1), strings.Replace(string(saved), `"createTime":"`, `"createTime":"bad`, 1), strings.Replace(string(saved), `"updateTime":"`, `"updateTime":"bad`, 1)} {
		if _, err := db.Exec("UPDATE gcp_lm_configurations SET doc=? WHERE name=?", edit, name); err != nil {
			t.Fatal(err)
		}
		rsp := h.req("GET", coll, "", 500)
		if rsp["configurations"] != nil || rsp["nextPageToken"] != nil {
			t.Fatal("corrupt list leaked rows", rsp)
		}
	}
	if _, err := db.Exec("UPDATE gcp_lm_configurations SET doc=?,month='not-a-month' WHERE name=?", saved, name); err != nil {
		t.Fatal(err)
	}
	h.req("GET", name, "", 500)
	if _, err := db.Exec("UPDATE gcp_lm_configurations SET month=? WHERE name=?", period, name); err != nil {
		t.Fatal(err)
	}
	h.req("GET", name, "", 200)
	if _, err := db.Exec("CREATE TRIGGER reject_request BEFORE INSERT ON gcp_lm_requests BEGIN SELECT RAISE(ABORT, 'private fixture'); END"); err != nil {
		t.Fatal(err)
	}
	path := name + "?updateMask=displayName&requestId=92ce12b3-0dd2-4248-8924-ae2487819858"
	h.req("PATCH", path, `{"displayName":"Must roll back"}`, 500)
	if h.req("GET", name, "", 200)["displayName"] != "Training configuration" {
		t.Fatal("resource survived failed request receipt")
	}
	if _, err := db.Exec("DROP TRIGGER reject_request"); err != nil {
		t.Fatal(err)
	}
	h.req("PATCH", path, `{"displayName":"Must roll back"}`, 200)
}

func TestCorruptOperationDoesNotPublishPartialResults(t *testing.T) {
	s, err := core.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now()
	h := project(t, s.Database(), "training-one", "111111111111", "owner", true, &now)
	coll := h.scope + "/configurations"
	first := h.req("POST", coll+"?configurationId=sample", form(h.scope, "office-2021", 1), 200)["name"].(string)
	second := h.req("DELETE", coll+"/sample", "", 200)["name"].(string)
	for _, pair := range [][2]string{{first, `{}`}, {first, `bad json`}, {second, `{"@type":"not-Empty"}`}} {
		var original []byte
		if err := h.db.QueryRow("SELECT result FROM gcp_lm_operations WHERE name=?", pair[0]).Scan(&original); err != nil {
			t.Fatal(err)
		}
		if _, err := h.db.Exec("UPDATE gcp_lm_operations SET result=? WHERE name=?", pair[1], pair[0]); err != nil {
			t.Fatal(err)
		}
		if r := h.req("GET", h.scope+"/operations", "", 500); r["operations"] != nil || r["nextPageToken"] != nil {
			t.Fatal("partial results escaped", r)
		}
		if _, err := h.db.Exec("UPDATE gcp_lm_operations SET result=? WHERE name=?", original, pair[0]); err != nil {
			t.Fatal(err)
		}
		h.req("GET", pair[0], "", 200)
	}
}
