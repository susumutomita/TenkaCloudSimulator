package vmwarecloud

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/test/storagefault"
)

type identity struct{}

// team is one simulator: a database and its provider.
type team struct {
	*testing.T
	db *storagefault.DB
	*Provider
}

func start(t *testing.T, db *storagefault.DB) *team {
	t.Helper()
	p, err := New(db.DB, Config{Owner: "owner", Subject: func(ctx context.Context) (string, bool) {
		subject, ok := ctx.Value(identity{}).(string)
		return subject, ok
	}, Subnets: func(_ context.Context, _ *sql.Tx, region string) ([]Subnet, error) {
		if region != "us-west-2" {
			return nil, nil
		}
		return []Subnet{{"subnet-a", "a", "10.20.0.0/26", "us-west-2a", "usw2-az1", "vpc-1", "10.20.0.0/16"}, {"subnet-b", "", "10.20.1.0/26", "us-west-2b", "usw2-az2", "vpc-1", "10.20.0.0/16"},
			{"subnet-small", "", "10.20.2.0/27", "us-west-2a", "usw2-az1", "vpc-1", "10.20.0.0/16"}}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	return &team{t, db, p}
}

func (s *team) as(subject, method, path, body string, want int) any {
	s.Helper()
	r := httptest.NewRequest(method, strings.ReplaceAll(path, "{org}", s.Organization()), strings.NewReader(body))
	if subject != "" {
		r = r.WithContext(context.WithValue(r.Context(), identity{}, subject))
	}
	w := httptest.NewRecorder()
	s.db.Serve(s, w, r)
	var answer any
	if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil || w.Code != want {
		s.Fatalf("%s %s %s: %d %s, want %d", method, path, body, w.Code, w.Body, want)
	}
	return answer
}

func (s *team) do(method, path, body string, want int) map[string]any {
	s.Helper()
	answer, _ := s.as("owner", method, path, body, want).(map[string]any)
	return answer
}

func (s *team) list(path string) []any {
	s.Helper()
	return s.as("owner", http.MethodGet, path, "", http.StatusOK).([]any)
}

const orgURL = "/vmc/api/orgs/{org}"

func (s *team) account() string {
	return s.list(orgURL + "/account-link/connected-accounts")[0].(map[string]any)["id"].(string)
}

// request is the body of an SDDC in one Availability Zone.
func (s *team) request(more string) string {
	return fmt.Sprintf(`{"name":"lab","provider":"AWS","region":"us-west-2","num_hosts":2,"host_instance_type":"i4i.metal","sddc_template_id":"","outpost_id":null,"account_link_sddc_config":[{"connected_account_id":%q,"customer_subnet_ids":["subnet-a"]}]%s}`, s.account(), more)
}

func TestSDDCIsConfiguration(t *testing.T) {
	s := start(t, storagefault.Open(t))
	made := s.do("POST", orgURL+"/sddcs", s.request(""), http.StatusCreated)
	sddc := orgURL + "/sddcs/" + made["resource_id"].(string)
	if made["status"] != "FAILED" || !strings.Contains(made["error_message"].(string), "no ESXi host") {
		t.Fatalf("The provisioning task is %v.", made)
	}
	got := s.do("GET", sddc, "", http.StatusOK)
	config := got["resource_config"].(map[string]any)
	first := config["clusters"].([]any)[0].(map[string]any)
	if got["sddc_state"] != "FAILED" || config["region"] != "US_WEST_2" || config["vc_url"] != nil || first["cluster_state"] != "FAILED" || len(first["esx_host_list"].([]any)) != 2 {
		t.Fatalf("The SDDC is %v.", got)
	}
	if link := s.list(orgURL + "/account-link/sddc-connections")[0].(map[string]any); link["state"] != "BROKEN" || link["subnet_id"] != "subnet-a" {
		t.Fatalf("The connection is %v.", link)
	}
	if renamed := s.do("PATCH", sddc, `{"name":"renamed"}`, http.StatusOK); renamed["name"] != "renamed" || renamed["version"] != 2.0 {
		t.Fatalf("The renamed SDDC is %v.", renamed)
	}

	added := s.do("POST", sddc+"/clusters", `{"num_hosts":3,"host_cpu_cores_count":16,"msft_license_config":{"windows_licensing":"ENABLED"}}`, http.StatusCreated)
	cluster := added["params"].(map[string]any)["clusterId"].(string)
	s.do("POST", sddc+"/esxs", fmt.Sprintf(`{"num_hosts":2,"cluster_id":%q}`, cluster), http.StatusCreated)
	s.do("POST", sddc+"/esxs?action=remove", fmt.Sprintf(`{"num_hosts":4,"cluster_id":%q}`, cluster), http.StatusBadRequest)
	if removed := s.do("POST", sddc+"/esxs?action=remove", fmt.Sprintf(`{"num_hosts":1,"cluster_id":%q}`, cluster), http.StatusCreated); removed["status"] != "FINISHED" {
		t.Fatalf("The removal is %v.", removed)
	}
	clusters := s.do("GET", sddc, "", http.StatusOK)["resource_config"].(map[string]any)["clusters"].([]any)
	if len(clusters) != 2 || len(clusters[1].(map[string]any)["esx_host_list"].([]any)) != 4 {
		t.Fatalf("The clusters are %v.", clusters)
	}
	s.do("DELETE", sddc+"/clusters/"+first["cluster_id"].(string), "", http.StatusBadRequest)

	// A restart keeps all of it. Another team has an organization of its own.
	again, other := start(t, s.db), start(t, storagefault.Open(t))
	if again.Organization() != s.Organization() || again.do("GET", sddc, "", http.StatusOK)["name"] != "renamed" {
		t.Fatal("The restart lost the SDDC.")
	}
	if other.Organization() == s.Organization() || len(other.list(orgURL+"/sddcs")) != 0 {
		t.Fatal("The other team sees the organization.")
	}
	other.do("GET", strings.ReplaceAll(sddc, "{org}", s.Organization()), "", http.StatusForbidden)

	s.do("DELETE", sddc+"/clusters/"+cluster, "", http.StatusOK)
	s.do("DELETE", sddc+"?retain_configuration=true", "", http.StatusBadRequest)
	gone := s.do("DELETE", sddc+"?retain_configuration=false&template_name=&force=false", "", http.StatusOK)
	if gone["status"] != "FINISHED" || len(s.list(orgURL+"/sddcs")) != 0 || len(s.list(orgURL+"/sddcs?includeDeleted=true")) != 1 || s.do("GET", sddc, "", http.StatusOK)["sddc_state"] != "DELETED" {
		t.Fatalf("The deletion is %v.", gone)
	}
	s.do("DELETE", sddc, "", http.StatusBadRequest)
	task := orgURL + "/tasks/" + made["id"].(string)
	if s.do("GET", task, "", http.StatusOK)["status"] != "FAILED" || len(s.list(orgURL+"/tasks")) != 6 {
		t.Fatal("The tasks are wrong.")
	}
	s.do("POST", task+"?action=cancel", "", http.StatusBadRequest)
}

func TestSubnetsAndMultiAZ(t *testing.T) {
	s := start(t, storagefault.Open(t))
	answer := s.do("GET", orgURL+"/account-link/compatible-subnets?region=US_WEST_2&linkedAccountId="+s.account(), "", http.StatusOK)
	subnets := answer["vpc_map"].(map[string]any)["vpc-1"].(map[string]any)["subnets"].([]any)
	if len(subnets) != 3 || subnets[0].(map[string]any)["compatible"] != true || subnets[2].(map[string]any)["compatible"] != false || subnets[2].(map[string]any)["note"] != tooSmall {
		t.Fatalf("The subnets are %v.", answer)
	}
	stretched := strings.Replace(s.request(`,"deployment_type":"MultiAZ"`), `"subnet-a"`, `"subnet-a","subnet-b"`, 1)
	sddc := orgURL + "/sddcs/" + s.do("POST", orgURL+"/sddcs", stretched, http.StatusCreated)["resource_id"].(string)
	hosts := s.do("GET", sddc+"/primarycluster", "", http.StatusOK)["esx_host_list"].([]any)
	if hosts[0].(map[string]any)["availability_zone"] == hosts[1].(map[string]any)["availability_zone"] {
		t.Fatalf("Both hosts are in one Availability Zone: %v", hosts)
	}
	s.do("POST", sddc+"/esxs", `{"num_hosts":1}`, http.StatusBadRequest)
	s.do("POST", sddc+"/esxs", `{"num_hosts":2}`, http.StatusCreated)
	// Removing two hosts of one zone would leave the cluster uneven.
	s.do("POST", sddc+"/esxs?action=remove", fmt.Sprintf(`{"num_hosts":2,"esxs":[%q,%q]}`, s.host(sddc, 0), s.host(sddc, 2)), http.StatusBadRequest)
	s.do("POST", sddc+"/esxs?action=remove", fmt.Sprintf(`{"num_hosts":2,"esxs":[%q,%q]}`, s.host(sddc, 0), s.host(sddc, 1)), http.StatusCreated)

	single := orgURL + "/sddcs/" + s.do("POST", orgURL+"/sddcs", `{"name":"one","provider":"AWS","region":"US_WEST_2","num_hosts":1,"sddc_type":"1NODE","account_link_config":{"delay_account_link":true}}`, http.StatusCreated)["resource_id"].(string)
	if got := s.do("GET", single, "", http.StatusOK); got["account_link_state"] != "DELAYED" {
		t.Fatalf("The single host SDDC is %v.", got)
	}
	s.do("POST", single+"/esxs", `{"num_hosts":1}`, http.StatusBadRequest)
	s.do("POST", single+"/clusters", `{"num_hosts":2}`, http.StatusBadRequest)
}

func (s *team) host(sddc string, i int) string {
	s.Helper()
	return s.do("GET", sddc+"/primarycluster", "", http.StatusOK)["esx_host_list"].([]any)[i].(map[string]any)["esx_id"].(string)
}

func TestRefusals(t *testing.T) {
	s := start(t, storagefault.Open(t))
	for _, more := range []string{`,"num_hosts":2`, `,"surprise":1`, `,"vpc_cidr":"10.0.0.0/16"`, `,"vpc_cidr":"10.2.0.0/24"`, `,"vpc_cidr":"8.8.0.0/16"`, `,"vpc_cidr":"10.20.0.0/16"`,
		`,"vxlan_subnet":"10.2.1.0/24"`, `,"size":"huge"`, `,"deployment_type":"MultiAZ"`, `,"sddc_type":"1NODE"`, `,"account_link_config":{"later":true}`} {
		s.do("POST", orgURL+"/sddcs", s.request(more), http.StatusBadRequest)
	}
	for old, wrong := range map[string]string{`"subnet-a"`: `"subnet-small"`, `"num_hosts":2`: `"num_hosts":17`, `us-west-2`: `eu-west-1`, `"name":"lab"`: `"name":""`} {
		s.do("POST", orgURL+"/sddcs", strings.Replace(s.request(""), old, wrong, 1), http.StatusBadRequest)
	}
	s.do("POST", orgURL+"/sddcs", s.request(`,"storage_capacity":15000`), http.StatusNotImplemented)
	if checked := s.do("POST", orgURL+"/sddcs?validateOnly=true", s.request(""), http.StatusCreated); checked["status"] != "FINISHED" || len(s.list(orgURL+"/sddcs")) != 0 {
		t.Fatalf("The check only is %v.", checked)
	}
	for range maxSDDCs {
		s.do("POST", orgURL+"/sddcs", s.request(""), http.StatusCreated)
	}
	if full := s.do("POST", orgURL+"/sddcs", s.request(""), http.StatusBadRequest); full["error_code"] != "LIMIT_EXCEEDED" {
		t.Fatalf("The limit answers %v.", full)
	}
	sddc := orgURL + "/sddcs/" + s.list(orgURL + "/sddcs")[0].(map[string]any)["id"].(string)
	refused := s.do("PUT", sddc+"/dns/private", "", http.StatusNotImplemented)
	if refused["error_code"] != "NOT_SUPPORTED" || refused["status"] != 501.0 || refused["retryable"] != false || len(refused["error_messages"].([]any)) != 1 {
		t.Fatalf("The refusal is %v.", refused)
	}
	s.do("GET", orgURL+"/subscriptions/offer-instances", "", http.StatusNotImplemented)
	s.do("PUT", sddc, "", http.StatusMethodNotAllowed)
	s.do("GET", orgURL+"/nothing", "", http.StatusNotFound)
	s.do("GET", orgURL+"/sddcs?unknown=1", "", http.StatusBadRequest)
	s.do("GET", orgURL+"/sddcs/unknown", "", http.StatusNotFound)

	// Only the owner belongs to the organization.
	if orgs := s.as("other", "GET", "/vmc/api/orgs", "", http.StatusOK).([]any); len(orgs) != 0 {
		t.Fatalf("Another identity sees %v.", orgs)
	}
	s.as("other", "GET", sddc, "", http.StatusForbidden)
	s.as("other", "DELETE", sddc+"/nothing", "", http.StatusForbidden)
	s.as("", "GET", "/vmc/api/orgs", "", http.StatusUnauthorized)
}

// The description names each operation once, so that a request finds the one
// that the console and the reference show.
func TestDescription(t *testing.T) {
	seen := map[string]bool{}
	for _, o := range operations {
		seen[o.Method+" "+o.Path] = true
		found, _, err := find(o.Method, strings.Split(strings.TrimPrefix(o.Path, "/"), "/"))
		if err != nil || found.Name != o.Name {
			t.Errorf("%s finds %v, %v.", o.Name, found, err)
		}
	}
	for _, name := range append(append([]string{}, needsSDDC...), notServed...) {
		if seen[name] {
			t.Errorf("%s is served and refused.", name)
		}
		seen[name] = true
	}
	if len(seen) != len(operations)+len(needsSDDC)+len(notServed) {
		t.Error("An operation is there twice.")
	}
	for _, resource := range Resources() {
		for _, action := range resource.Actions {
			path, _, _ := strings.Cut(action.Path, "?")
			if !seen[action.Method+" "+path] {
				t.Errorf("The console action %s has no operation.", action.ID)
			}
		}
	}
}
