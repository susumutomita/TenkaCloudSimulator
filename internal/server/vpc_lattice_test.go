package server

import (
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

// A real participant identity drives the VPC Lattice control plane and one
// request through the composed server: the token binds the identity, the
// identity policy and the auth policy both decide, and a restart keeps both.
func TestVPCLatticeParticipantRequestThroughTheServer(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	token := strings.Repeat("l", 32)
	access, closeStore := autoScalingComposedServer(t, path, token)
	call := func(token, method, path, body string, headers ...string) (*httptest.ResponseRecorder, map[string]any) {
		t.Helper()
		r := httptest.NewRequest(method, "http://127.0.0.1"+path, strings.NewReader(body))
		r.Header.Set("X-Simulator-Token", token)
		r.Header.Set("Content-Type", "application/json")
		for i := 0; i+1 < len(headers); i += 2 {
			r.Header.Set(headers[i], headers[i+1])
		}
		w := httptest.NewRecorder()
		access.ServeHTTP(w, r)
		decoded := map[string]any{}
		_ = json.Unmarshal(w.Body.Bytes(), &decoded)
		return w, decoded
	}
	lattice := func(token, method, path, body string) map[string]any {
		t.Helper()
		w, decoded := call(token, method, path, body, "X-Simulator-Service", "vpc-lattice")
		if w.Code < 200 || w.Code > 299 {
			t.Fatal(method, path, w.Code, w.Body.String())
		}
		return decoded
	}
	participant := func(name, policy string) string {
		t.Helper()
		if policy != "" {
			if w, _ := call(token, "PUT", "/_simulator/v1/iam/principals/"+name+"/policy", policy); w.Code >= 300 {
				t.Fatal(w.Code, w.Body.String())
			}
		}
		w, issued := call(token, "POST", "/_simulator/v1/access", `{"Principal":"`+name+`"}`)
		value, _ := issued["AccessToken"].(string)
		if w.Code != 200 || value == "" {
			t.Fatal(w.Code, w.Body.String())
		}
		return value
	}
	builder := participant("builder", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["vpc-lattice:*","vpc-lattice-svcs:Invoke"],"Resource":"*"},{"Effect":"Deny","Action":"vpc-lattice-svcs:Invoke","Resource":"*/private/*"}]}`)
	reader := participant("reader", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"vpc-lattice:Get*","Resource":"*"}]}`)

	network := lattice(builder, "POST", "/servicenetworks", `{"name":"shop-net"}`)["id"].(string)
	service := lattice(builder, "POST", "/services", `{"name":"shop","authType":"AWS_IAM"}`)
	serviceID, domain := service["id"].(string), service["dnsEntry"].(map[string]any)["domainName"].(string)
	listener := lattice(builder, "POST", "/services/"+serviceID+"/listeners", `{"name":"http","protocol":"HTTP","defaultAction":{"fixedResponse":{"statusCode":404}}}`)["id"].(string)
	if w, _ := call(reader, "POST", "/servicenetworkserviceassociations", `{"serviceNetworkIdentifier":"`+network+`","serviceIdentifier":"`+serviceID+`"}`, "X-Simulator-Service", "vpc-lattice"); w.Code != 403 {
		t.Fatal("a participant without the action created an association", w.Code, w.Body.String())
	}
	association := lattice(builder, "POST", "/servicenetworkserviceassociations", `{"serviceNetworkIdentifier":"`+network+`","serviceIdentifier":"`+serviceID+`","tags":{"team":"shop"}}`)["id"].(string)
	lattice(builder, "POST", "/servicenetworkvpcassociations", `{"serviceNetworkIdentifier":"`+network+`","vpcIdentifier":"vpc-0123456789abcdef0"}`)
	if got := lattice(reader, "GET", "/servicenetworkserviceassociations/"+association, ""); got["serviceId"] != serviceID {
		t.Fatal("association read by another participant", got)
	}
	policy, _ := json.Marshal(map[string]string{"policy": `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":["arn:aws:iam::000000000000:role/builder","arn:aws:iam::000000000000:role/reader"]},"Action":"vpc-lattice-svcs:Invoke","Resource":"*"}]}`})
	lattice(builder, "PUT", "/authpolicy/"+serviceID, string(policy))

	request := func(token, path string, headers ...string) *httptest.ResponseRecorder {
		w, _ := call(token, "GET", "/_vpc-lattice/us-east-1/vpc-0123456789abcdef0/"+domain+"/80"+path, "", append([]string{"X-Simulator-Service", "vpc-lattice"}, headers...)...)
		return w
	}
	check := func() {
		t.Helper()
		if w := request(builder, "/orders"); w.Code != 404 || w.Header().Get("X-Simulator-Lattice-Listener") != listener || w.Body.Len() != 0 {
			t.Fatal("allowed request", w.Code, w.Header(), w.Body.String())
		}
		if w := request(builder, "/private/keys"); w.Code != 403 || w.Header().Get("X-Simulator-Lattice-Auth-Denied-Reason") != "Identity" {
			t.Fatal("identity policy deny", w.Code, w.Header())
		}
		// The auth policy names reader, but reader's identity policy does not allow the request.
		if w := request(reader, "/orders"); w.Code != 403 || w.Header().Get("X-Simulator-Lattice-Auth-Denied-Reason") != "Identity" {
			t.Fatal("identity without the action", w.Code, w.Header())
		}
		if w := request(builder, "/orders", "X-Simulator-Principal", "simulator-admin"); w.Code != 403 || w.Header().Get("X-Simulator-Lattice-Listener") != "" {
			t.Fatal("a participant selected the administrator", w.Code, w.Header())
		}
		if w := request("", "/orders"); w.Code != 401 && w.Code != 403 {
			t.Fatal("a request without a token was served", w.Code)
		}
	}
	check()
	if err := closeStore(); err != nil {
		t.Fatal(err)
	}
	access, closeStore = autoScalingComposedServer(t, path, token)
	defer closeStore()
	// Access tokens are issued per process; the identities and their policies are stored.
	builder, reader = participant("builder", ""), participant("reader", "")
	check()
	// Narrowing the auth policy to reader turns builder's request into a service-level denial.
	policy, _ = json.Marshal(map[string]string{"policy": `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::000000000000:role/reader"},"Action":"vpc-lattice-svcs:Invoke","Resource":"*"}]}`})
	lattice(builder, "PUT", "/authpolicy/"+serviceID, string(policy))
	if w := request(builder, "/orders"); w.Code != 403 || w.Header().Get("X-Simulator-Lattice-Auth-Denied-Reason") != "Service" {
		t.Fatal("auth policy deny", w.Code, w.Header())
	}
}
