package aws

import (
	"encoding/json"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// A forward action runs the registered native Lambda function, with the
// permission that registering it added to the function's own policy, and only
// while that permission and the registration exist.
func TestLatticeForwardsToTheRegisteredLambdaFunction(t *testing.T) {
	db, functions, identities := lambdaState(t)
	permissions, err := NewLambdaPermissionStore(db.Database())
	if err != nil {
		t.Fatal(err)
	}
	var gateway *Gateway
	services := slices.DeleteFunc(catalog.Services(), func(s *catalog.Service) bool { return s.Model != "vpc-lattice" })
	engine, err := catalog.New(db.Database(), catalog.Config{Regions: Regions, Account: "000000000000", DefaultPrincipal: core.Administrator,
		Authorize: identities.DecisionContext, LatticeLambda: LatticeLambda(func() *Gateway { return gateway })}, services)
	if err != nil {
		t.Fatal(err)
	}
	gateway = &Gateway{Store: db, Identities: identities, Lambdas: functions, LambdaPermissions: permissions, Catalog: engine, CatalogOwns: engine.Owns}
	builder, err := core.ParsePolicy([]byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"vpc-lattice:*","Resource":"*"}]}`))
	if err != nil || identities.Set("builder", builder) != nil {
		t.Fatal("builder identity", err)
	}
	send := func(principal, method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://127.0.0.1"+path, strings.NewReader(body))
		for name, value := range map[string]string{"X-Simulator-Service": "vpc-lattice", "X-Simulator-Region": "us-east-1", "X-Simulator-Principal": principal, "Content-Type": "application/json", "X-Simulator-Token": "secret"} {
			r.Header.Set(name, value)
		}
		w := httptest.NewRecorder()
		gateway.ServeHTTP(w, r)
		return w
	}
	call := func(principal string, status int, method, path, body string) map[string]any {
		t.Helper()
		w, out := send(principal, method, path, body), map[string]any{}
		if w.Code != status {
			t.Fatalf("%s %s: want %d, got %d %s", method, path, status, w.Code, w.Body.String())
		}
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return out
	}
	admin := core.Administrator
	source := "import json\ndef handler(event, context):\n    return {'statusCode': 201, 'isBase64Encoded': False, 'headers': {'X-App-Kind': 'orders'}, 'body': json.dumps(event)}\n"
	function := LambdaFunction{Name: "orders", Region: "us-east-1", Role: "arn:aws:iam::000000000000:role/executor", Handler: "app.handler", Timeout: 10, Code: elbZIP(t, source)}
	if err := functions.save(&function, true, ""); err != nil {
		t.Fatal(err)
	}

	service := call(admin, 201, "POST", "/services", `{"name":"shop","authType":"AWS_IAM"}`)
	id, domain := service["id"].(string), service["dnsEntry"].(map[string]any)["domainName"].(string)
	call(admin, 200, "PUT", "/authpolicy/"+id, `{"policy":"{\"Statement\":[{\"Effect\":\"Allow\",\"Principal\":\"*\",\"Action\":\"*\",\"Resource\":\"*\"}]}"}`)
	network := call(admin, 201, "POST", "/servicenetworks", `{"name":"shop-net"}`)["id"].(string)
	call(admin, 200, "POST", "/servicenetworkserviceassociations", `{"serviceNetworkIdentifier":"`+network+`","serviceIdentifier":"`+id+`"}`)
	call(admin, 200, "POST", "/servicenetworkvpcassociations", `{"serviceNetworkIdentifier":"`+network+`","vpcIdentifier":"vpc-0123456789abcdef0"}`)
	group := call(admin, 201, "POST", "/targetgroups", `{"name":"orders","type":"LAMBDA","config":{"lambdaEventStructureVersion":"V2"}}`)
	addresses := call(admin, 201, "POST", "/targetgroups", `{"name":"addresses","type":"IP","config":{"port":80,"protocol":"HTTP","vpcIdentifier":"vpc-0123456789abcdef0"}}`)
	listener := func(group any) string {
		return `{"name":"http","protocol":"HTTP","defaultAction":{"forward":{"targetGroups":[{"targetGroupIdentifier":"` + group.(string) + `"}]}}}`
	}
	call(admin, 400, "POST", "/services/"+id+"/listeners", listener(addresses["id"]))
	call(admin, 404, "POST", "/services/"+id+"/listeners", listener("tg-00000000000000000"))
	call(admin, 201, "POST", "/services/"+id+"/listeners", listener(group["id"]))

	targets, orders := "/targetgroups/"+group["id"].(string), "/_vpc-lattice/us-east-1/vpc-0123456789abcdef0/"+domain+"/80/orders?id=1&id=2"
	named := `{"targets":[{"id":"` + lambdaARN("us-east-1", "orders") + `"}]}`
	call(admin, 503, "POST", orders, "")
	call(admin, 400, "POST", "/targetgroups/"+addresses["id"].(string)+"/registertargets", named)
	call(admin, 400, "POST", targets+"/registertargets", strings.Replace(named, "orders", "missing", 1))
	call("builder", 403, "POST", targets+"/registertargets", named) // Without lambda:AddPermission.
	if policy, _, err := permissions.Policy(t.Context(), "us-east-1", "orders"); err != nil || len(policy.Statement) != 0 {
		t.Fatal("a refused registration changed the function's policy", policy, err)
	}
	call(admin, 200, "POST", targets+"/registertargets", named)
	if items := call("builder", 200, "POST", targets+"/listtargets", `{}`)["items"].([]any); len(items) != 1 || items[0].(map[string]any)["status"] != "UNAVAILABLE" {
		t.Fatal("registered targets", items)
	}
	if arns := call(admin, 200, "GET", targets, "")["serviceArns"].([]any); len(arns) != 1 || arns[0] != service["arn"] {
		t.Fatal("services of the target group", arns)
	}
	call(admin, 409, "DELETE", targets, "")

	w := send(admin, "POST", orders, `{"item":"tea"}`)
	var event struct {
		Version, Path, Method, Body string
		QueryStringParameters       map[string][]string
		RequestContext              struct {
			TargetGroupArn string
			Identity       map[string]string
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &event); err != nil || w.Code != 201 || w.Header().Get("X-App-Kind") != "orders" || event.Version != "2.0" || event.Path != "/orders?id=1&id=2" || event.Method != "POST" ||
		event.Body != `{"item":"tea"}` || !slices.Equal(event.QueryStringParameters["id"], []string{"1", "2"}) || event.RequestContext.TargetGroupArn != group["arn"] ||
		event.RequestContext.Identity["type"] != "AWS_IAM" || strings.Contains(w.Body.String(), "secret") {
		t.Fatal("forwarded request", w.Code, w.Header(), w.Body.String(), err)
	}
	call("builder", 403, "POST", orders, "") // Its identity policy has no vpc-lattice-svcs:Invoke.
	if err := permissions.Remove(t.Context(), "us-east-1", "orders", "vpc-lattice-"+group["id"].(string), ""); err != nil {
		t.Fatal(err)
	}
	call(admin, 502, "POST", orders, "")
	call(admin, 200, "POST", targets+"/deregistertargets", named)
	call(admin, 503, "POST", orders, "")
}
