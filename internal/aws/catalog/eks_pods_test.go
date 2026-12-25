package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/tetratelabs/wazero/sys"

	pythonruntime "github.com/susumutomita/TenkaCloudSimulator/internal/workload/python"
)

// kube calls the Kubernetes API of the cluster c as a session of a role.
func (h *harness) kube(role, method, path, body string, want int) map[string]any {
	h.t.Helper()
	send := func(w http.ResponseWriter) {
		r := httptest.NewRequest(method, KubernetesPath+"us-east-1/c"+path, strings.NewReader(body))
		h.engine.ServeKubernetes(w, r.WithContext(WithKubernetesCaller(r.Context(), KubernetesCaller{"us-east-1", "c", "arn:aws:iam::000000000000:role/" + role, "me@x"})))
	}
	h.sweepFaults("kube "+method+" "+path, send)
	w := httptest.NewRecorder()
	send(w)
	answer := map[string]any{"text": w.Body.String()}
	if w.Code != want || strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") && json.Unmarshal(w.Body.Bytes(), &answer) != nil {
		h.t.Fatalf("%s %s: want %d, got %d %s", method, path, want, w.Code, w.Body)
	}
	return answer
}

func kubePodInput(name, labels string) string {
	return fmt.Sprintf(`{"metadata":{"name":%q,"labels":{%s}},"spec":{"restartPolicy":"Never","dnsPolicy":"ClusterFirst","containers":[
 {"name":"app","image":"python:3.12","command":["python3","-c"],"args":["work()"],"env":[{"name":"WORD","value":"x"}],"resources":{"requests":{"cpu":1}}}]}}`, name, labels)
}

func newEKSPodsHarness(t *testing.T) *harness {
	h := newEKSHarness(t)
	h.activeCluster("c", eksAPICluster)
	for role, policy := range map[string]string{"admin": "AmazonEKSClusterAdminPolicy cluster", "viewer": "AmazonEKSViewPolicy namespace app-*", "nobody": ""} {
		arn := "arn:aws:iam::000000000000:role/" + role
		expect(t, h.eks("POST", "/clusters/c/access-entries", map[string]any{"principalArn": arn}), 200, "")
		if part := strings.Fields(policy); policy != "" {
			scope := map[string]any{"type": part[1]}
			if len(part) > 2 {
				scope["namespaces"] = []any{part[2]}
			}
			expect(t, h.eks("POST", "/clusters/c/access-entries/"+strings.ReplaceAll(arn, "/", "%2F")+"/access-policies", map[string]any{"policyArn": eksPolicyPrefix + part[0], "accessScope": scope}), 200, "")
		}
	}
	for name, selector := range map[string]map[string]any{"first": {"namespace": "app-1"}, "second": {"namespace": "app*", "labels": map[string]any{"tier": "we?"}}} {
		expect(t, h.eks("POST", "/clusters/c/fargate-profiles", map[string]any{"fargateProfileName": name, "podExecutionRoleArn": "arn:aws:iam::000000000000:role/pods", "selectors": []any{selector}}), 200, "")
	}
	h.now = h.now.Add(eksSettle)
	h.kube("admin", "POST", "/api/v1/namespaces", `{"metadata":{"name":"app-1"}}`, 201)
	return h
}

// The access entry and its policies decide, and nothing is known without one.
func TestEKSAccessPoliciesDecideKubernetesRequests(t *testing.T) {
	h := newEKSPodsHarness(t)
	h.kube("stranger", "GET", "/version", "", 401)
	if version := h.kube("nobody", "GET", "/version", "", 200); version["minor"] != "36" {
		t.Fatal(version)
	}
	if served := h.kube("nobody", "GET", "/api/v1/", "", 200)["resources"].([]any); len(served) != 4 {
		t.Fatal(served)
	}
	denied := h.kube("nobody", "GET", "/api/v1/namespaces/default/pods", "", 403)
	if denied["message"] != `pods is forbidden: User "arn:aws:sts::000000000000:assumed-role/nobody/me-x" cannot list resource "pods" in API group "" in the namespace "default"` {
		t.Fatal(denied)
	}
	const pods = "/api/v1/namespaces/app-1/pods"
	h.kube("viewer", "GET", pods, "", 200)
	h.kube("viewer", "GET", "/api/v1/namespaces/app-1", "", 200)
	h.kube("viewer", "GET", "/api/v1/pods", "", 403)
	h.kube("viewer", "GET", "/api/v1/namespaces/default/pods", "", 403)
	h.kube("viewer", "POST", pods, kubePodInput("p", ""), 403)
	h.kube("viewer", "DELETE", "/api/v1/namespaces/app-1", "", 403)
	h.kube("admin", "DELETE", "/api/v1/namespaces/default", "", 403)

	// The names and the patterns of a scope are bounded before they are compared.
	patterns := slices.Repeat([]any{"*" + strings.Repeat("a", 61) + "b"}, eksScopeNamespaces)
	associate := func(patterns []any) reply {
		return h.eks("POST", "/clusters/c/access-entries/arn:aws:iam::000000000000:role%2Fviewer/access-policies",
			map[string]any{"policyArn": eksPolicyPrefix + "AmazonEKSViewPolicy", "accessScope": map[string]any{"type": "namespace", "namespaces": patterns}})
	}
	expect(t, associate(append(patterns, "app-*")), 400, "InvalidParameterException")
	expect(t, associate(append(patterns[1:], "app-*")), 200, "")
	h.kube("viewer", "GET", "/api/v1/namespaces/"+strings.Repeat("a", 33000)+"/pods", "", 404)
	h.kube("nobody", "GET", "/api/v1/namespaces/app-1/pods/"+strings.Repeat("a", 254), "", 404)
	h.kube("viewer", "GET", "/api/v1/namespaces/"+strings.Repeat("a", 63)+"/pods", "", 403)

	// What the simulator would not do is refused, never dropped.
	labels := ""
	for i := range kubeLabels {
		labels += fmt.Sprintf(`"l%d":"",`, i)
	}
	for _, change := range [][2]string{
		{`"containers"`, `"volumes":[{"name":"v"}],"containers"`}, {`"name":"app"`, `"name":"app","livenessProbe":{"httpGet":{}}`},
		{`"value":"x"`, `"valueFrom":{"fieldRef":{}}`}, {`"cpu":1`, `"nvidia.com/gpu":1`}, {`work()`, `$(WORD)`}, {`python:3.12`, `nginx`}, {`"Never"`, `"Always"`},
		{`"env"`, `"Env":[],"env"`}, {`"labels":{`, `"labels":{` + labels},
	} {
		h.kube("admin", "POST", pods, strings.Replace(kubePodInput("p", `"one":"more"`), change[0], change[1], 1), 422)
	}
	h.kube("admin", "POST", pods+"?dryRun=All", kubePodInput("p", ""), 400)
	h.kube("admin", "POST", pods, strings.Replace(kubePodInput("p", ""), `"spec"`, `"spec":{"volumes":[{}]},"spec"`, 1), 400)
	h.kube("admin", "POST", pods, strings.Repeat(" ", kubeBodyBytes)+kubePodInput("p", ""), 413)
	h.kube("admin", "GET", pods+"?watch=1", "", 405)
	h.kube("admin", "POST", pods, kubePodInput("p", ""), 201)
	if all := h.kube("admin", "GET", "/api/v1/pods", "", 200)["items"].([]any); len(all) != 1 {
		t.Fatal(all)
	}
	h.kube("admin", "DELETE", pods+"/p", "", 200)
	h.kube("admin", "GET", pods+"/p", "", 404)
}

func TestEKSPodsRunStopAndEnd(t *testing.T) {
	h := newEKSPodsHarness(t)
	program := &batchProgram{}
	h.engine.cfg.ContainerPython = func(context.Context) (ContainerRunner, error) { return program, nil }
	const pods = "/api/v1/namespaces/app-1/pods"
	work := func() {
		t.Helper()
		for {
			if worked, err := h.engine.runEKSPod(t.Context()); err != nil {
				t.Fatal(err)
			} else if !worked {
				return
			}
		}
	}
	// is compares the phase, the profile and the state of the container of a Pod.
	is := func(path, want string) {
		t.Helper()
		p := h.kube("admin", "GET", path, "", 200)
		got := fmt.Sprint(lookupPath(p, "status.phase"), " ", p["metadata"].(map[string]any)["labels"].(map[string]any)[eksFargateLabel])
		for _, c := range refItems(p, "status.containerStatuses[]") {
			for state, detail := range c.(map[string]any)["state"].(map[string]any) {
				got += fmt.Sprint(" ", state, " ", detail.(map[string]any)["reason"], " ", detail.(map[string]any)["exitCode"])
			}
		}
		if got != want {
			t.Fatalf("%s: want %s, got %s", path, want, got)
		}
	}

	// Without a profile a Pod waits; of two profiles the first by name takes it.
	unmatched := h.kube("admin", "POST", "/api/v1/namespaces/default/pods", kubePodInput("p", `"tier":"web"`), 201)
	if condition := refItems(unmatched, "status.conditions[]")[0].(map[string]any); condition["reason"] != "Unschedulable" || condition["message"] != "no nodes available to schedule pods" {
		t.Fatal(unmatched)
	}
	h.kube("admin", "POST", pods, kubePodInput("p", `"tier":"web"`), 201)
	h.kube("admin", "POST", pods, kubePodInput("p", ""), 409)
	is(pods+"/p", "Pending first waiting ContainerCreating <nil>")
	h.kube("admin", "GET", pods+"/p/log", "", 400)

	// A profile that is deleted stops its Pod, and the other profile runs it.
	runs := 0
	program.run = func(ctx context.Context, in pythonruntime.Invocation) error {
		if runs++; runs == 2 {
			return sys.NewExitError(3)
		}
		if in.Environment["WORD"] != "x" || !in.Background {
			t.Errorf("invocation %v", in)
		}
		is(pods+"/p", "Running first running <nil> <nil>")
		expect(t, h.eks("DELETE", "/clusters/c/fargate-profiles/first", nil), 200, "")
		is(pods+"/p", "Pending <nil>")
		<-ctx.Done()
		return ctx.Err()
	}
	work()
	is(pods+"/p", "Failed second terminated Error 3")
	if log := h.kube("viewer", "GET", pods+"/p/log?container=app&tailLines=1", "", 200); runs != 2 || log["text"] != "second\n" {
		t.Fatal(runs, log)
	}

	// A deleted Pod and a deleted namespace stop their program.
	for _, path := range []string{pods + "/q", "/api/v1/namespaces/app-1"} {
		h.kube("admin", "POST", pods, kubePodInput("q", `"tier":"web"`), 201)
		program.run = func(ctx context.Context, _ pythonruntime.Invocation) error {
			h.kube("admin", "DELETE", path, "", 200)
			<-ctx.Done()
			return ctx.Err()
		}
		work()
		h.kube("admin", "GET", pods+"/q", "", 404)
	}

	// A run that a stop of the simulator interrupted ends at the next start. So
	// does a Pod that this release cannot run, and the next one still runs.
	h.kube("admin", "POST", "/api/v1/namespaces", `{"metadata":{"name":"app-1"}}`, 201)
	for _, name := range []string{"r", "s", "t"} {
		h.kube("admin", "POST", pods, kubePodInput(name, `"tier":"web"`), 201)
	}
	if _, err := h.db.Exec(`UPDATE aws_eks_pods SET phase='Running', document=json_set(document,'$.status.phase','Running') WHERE name='r';
UPDATE aws_eks_pods SET document=json_set(document,'$.spec.containers[0].image','python:3.12.0') WHERE name='s'`); err != nil {
		t.Fatal(err)
	}
	program.run = func(context.Context, pythonruntime.Invocation) error { return sys.NewExitError(0) }
	work()
	is(pods+"/r", "Failed second terminated Error 137")
	is(pods+"/s", "Failed second terminated StartError 128")
	is(pods+"/t", "Succeeded second terminated Completed 0")

	// The cluster goes after its profiles, with every namespace and Pod.
	expect(t, h.eks("DELETE", "/clusters/c", nil), 409, "ResourceInUseException")
	h.now = h.now.Add(eksSettle)
	expect(t, h.eks("DELETE", "/clusters/c/fargate-profiles/second", nil), 200, "")
	h.now = h.now.Add(eksSettle)
	expect(t, h.eks("DELETE", "/clusters/c", nil), 200, "")
	var left int
	if err := h.db.QueryRow("SELECT (SELECT count(*) FROM aws_eks_pods)+(SELECT count(*) FROM aws_eks_namespaces)").Scan(&left); err != nil || left != 0 {
		t.Fatal(left, err)
	}
}
