package aws

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
)

const pierName = "pier1.cloudfront.net"

// pierList has a distribution that needs an application at its origin.
var pierList = strings.NewReplacer("EDGEX1", "PIER1", "S3OriginConfig", "CustomOriginConfig").Replace(inventoryFixture)

// distributionServer is an emulator with the distribution PIER1 and nothing else.
func distributionServer(t *testing.T, viewer http.HandlerFunc) (*localEmulator, *atomic.Pointer[string]) {
	t.Helper()
	list := &atomic.Pointer[string]{}
	list.Store(&pierList)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == viewerListPath:
			_, _ = io.WriteString(w, *list.Load())
		case r.URL.Path == "/restapis":
			_, _ = io.WriteString(w, `{"item":[]}`)
		case r.URL.Path == "/v2/apis":
			_, _ = io.WriteString(w, `{"items":[]}`)
		case strings.HasSuffix(r.Header.Get("X-Amz-Target"), ".ListUserPools"):
			_, _ = io.WriteString(w, `{"UserPools":[]}`)
		case strings.HasPrefix(r.URL.Path, "/_aws/cloudfront/"):
			viewer(w, r)
		default:
			t.Errorf("unexpected request for %s", r.URL)
		}
	}))
	t.Cleanup(server.Close)
	return &localEmulator{host: server.Listener.Addr().String(), key: "example", secret: "synthetic", transport: server.Client().Transport.(*http.Transport).Clone()}, list
}

func namingRoutes(emulator *localEmulator) *ServiceRoutes {
	return &ServiceRoutes{emulator: emulator, viewers: true, browser: true, external: map[string]bool{"cloudfront": true},
		provisioner: &stackProvisioner{types: []string{"AWS::CloudFront::Distribution"}}}
}

func TestADistributionAnswersUnderItsName(t *testing.T) {
	emulator, list := distributionServer(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		seen, _ := json.Marshal([]string{r.Method, r.Host, r.RequestURI, r.Header.Get("Cookie"), r.Header.Get("X-Forwarded-For"), r.Header.Get("X-Forwarded-Host"), r.Header.Get("Authorization"), string(body)})
		w.Header().Set("Seen", string(seen))
		w.Header().Add("Set-Cookie", "berth=1; Path=/; Secure")
		w.Header().Add("Set-Cookie", "tide=2; Path=/; Secure")
		w.Header().Set("Location", "/berths")
		w.WriteHeader(http.StatusFound)
		_, _ = io.WriteString(w, "moved")
	})
	routes := namingRoutes(emulator)
	inventory, err := routes.BrowserInventory(t.Context())
	if err != nil || !slices.Equal(inventory.Names(), []string{pierName}) {
		t.Fatal(inventory, err)
	}
	ask := func(host, server, method, target, body string, header map[string]string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, target, strings.NewReader(body))
		r.Host, r.TLS = host, &tls.ConnectionState{ServerName: server}
		for name, value := range header {
			r.Header.Set(name, value)
		}
		w := httptest.NewRecorder()
		inventory.ServeHTTP(w, r)
		return w
	}
	w := ask(pierName, pierName, "POST", "/berths/a%2Fb?day=1&day=2;3", "boat=sloop", map[string]string{"Cookie": "berth=0", "X-Forwarded-For": "192.0.2.1", "Authorization": "Bearer harbor"})
	want := `["POST","` + pierName + `","/_aws/cloudfront/PIER1/berths/a%2Fb?day=1\u0026day=2;3","berth=0","192.0.2.1","","Bearer harbor","boat=sloop"]`
	if w.Code != http.StatusFound || w.Header().Get("Seen") != want || w.Body.String() != "moved" || w.Header().Get("Location") != "/berths" ||
		!slices.Equal(w.Header().Values("Set-Cookie"), []string{"berth=1; Path=/; Secure", "tide=2; Path=/; Secure"}) {
		t.Errorf("%d %v %s", w.Code, w.Header(), w.Body)
	}
	for name, test := range map[string]struct {
		host, server, target string
		want                 int
	}{
		"a path above the distribution":         {pierName, pierName, "/../EDGEX1/", 400},
		"an encoded path above it":              {pierName, pierName, "/a/%2e%2e/%2e%2e/EDGEX1/", 400},
		"a path with backslashes":               {pierName, pierName, "/a%5C..%5C..%5CEDGEX1", 400},
		"an absolute target":                    {pierName, pierName, "https://" + pierName + "/", 400},
		"a name that the certificate lacks":     {pierName, "books.example.test", "/", 400},
		"the name of an unknown distribution":   {"quay2.cloudfront.net", "quay2.cloudfront.net", "/", 404},
		"the name of the distribution as an ID": {"PIER1.cloudfront.net", "PIER1.cloudfront.net", "/", 404},
	} {
		if w := ask(test.host, test.server, "GET", test.target, "", nil); w.Code != test.want || w.Header().Get("Seen") != "" {
			t.Errorf("%s: %d %s", name, w.Code, w.Header().Get("Seen"))
		}
	}
	disabled := strings.Replace(pierList, "Enabled>true", "Enabled>false", 1)
	list.Store(&disabled)
	if inventory, err = routes.BrowserInventory(t.Context()); err != nil || len(inventory.Names()) != 0 {
		t.Errorf("a disabled distribution has a name: %v %v", inventory.Names(), err)
	}
	// Without the type, the distribution keeps the address of the emulator.
	list.Store(&pierList)
	routes.provisioner = nil
	if inventory, err = routes.BrowserInventory(t.Context()); err != nil || len(inventory.Names()) != 0 {
		t.Errorf("a distribution of the emulator has a name: %v %v", inventory.Names(), err)
	}
}

// The AWS Emulator refuses a first value other than same-origin and none, and an
// Origin without a value. An origin must still learn that another site asks.
func TestADistributionServesViewersFromOtherSites(t *testing.T) {
	emulator, _ := distributionServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, strings.Join(r.Header.Values("Sec-Fetch-Site"), ",")+" "+strings.Join(r.Header.Values("Origin"), ","))
	})
	const own, other = "https://" + pierName, "https://other.example.test"
	for name, test := range map[string]struct {
		sites, origins []string
		want           string
	}{
		"a link on another site":                 {[]string{"cross-site"}, nil, "none,cross-site "},
		"a link on another host of the site":     {[]string{"same-site"}, nil, "none,same-site "},
		"a script of another site":               {[]string{"cross-site"}, []string{other}, "none,cross-site " + other},
		"a form of the distribution":             {[]string{"same-origin"}, []string{own}, "same-origin " + own},
		"an address that somebody typed":         {[]string{"none"}, nil, "none "},
		"a client without the header":            {nil, nil, " "},
		"its own page, without the header":       {nil, []string{own}, "same-origin " + own},
		"another page, without the header":       {nil, []string{other}, "none,cross-site " + other},
		"a page with the same name, without TLS": {nil, []string{"http://" + pierName}, "none,cross-site http://" + pierName},
		"a page without an origin":               {nil, []string{"null"}, "none,cross-site null"},
		"two origins":                            {nil, []string{own, other}, "none,cross-site " + own + "," + other},
		"an unknown word":                        {[]string{"harbor"}, nil, "none,harbor "},
		"an empty header":                        {[]string{""}, nil, "none, "},
		"two values":                             {[]string{"cross-site", "none"}, nil, "none,cross-site,none "},
	} {
		r := httptest.NewRequest("GET", "/berths", nil)
		r.Host = pierName
		if test.sites != nil {
			r.Header["Sec-Fetch-Site"] = test.sites
		}
		if test.origins != nil {
			r.Header["Origin"] = test.origins
		}
		w := httptest.NewRecorder()
		emulator.site(pierName, "PIER1").ServeHTTP(w, r)
		if w.Code != http.StatusOK || w.Body.String() != test.want {
			t.Errorf("%s: %d %q", name, w.Code, w.Body)
		}
	}
}

func TestAnswersOfCloudFrontHaveTheNameOfTheDistribution(t *testing.T) {
	const config = `<DistributionConfig><Origins><Items><Origin><Id>files</Id><DomainName>127.0.0.1:9000</DomainName></Origin></Items></Origins></DistributionConfig>`
	const address = `<DomainName>127.0.0.1:43210</DomainName>`
	one := func(id, domain string) string {
		return `<?xml version="1.0"?>` + "\n" + `<Distribution xmlns="http://cloudfront.amazonaws.com/doc/2020-05-31/"><Id>` + id + `</Id><Status>Deployed</Status>` + domain + config + `</Distribution>`
	}
	const name = `<DomainName>` + pierName + `</DomainName>`
	for title, test := range map[string][2]string{
		"one distribution":     {one("PIER1", address), one("PIER1", name)},
		"a list":               {strings.ReplaceAll(pierList, "</Items></DistributionList>", "<DistributionSummary><Id>QUAY2</Id>"+address+"</DistributionSummary></Items></DistributionList>"), strings.ReplaceAll(strings.Replace(pierList, "127.0.0.1:43210", pierName, 1), "</Items></DistributionList>", "<DistributionSummary><Id>QUAY2</Id><DomainName>quay2.cloudfront.net</DomainName></DistributionSummary></Items></DistributionList>")},
		"a name already":       {one("PIER1", `<DomainName>d1.cloudfront.net</DomainName>`), one("PIER1", `<DomainName>d1.cloudfront.net</DomainName>`)},
		"an unusual ID":        {one("pier/1", address), one("pier/1", address)},
		"another machine":      {one("PIER1", `<DomainName>192.0.2.1:443</DomainName>`), one("PIER1", `<DomainName>192.0.2.1:443</DomainName>`)},
		"another kind of data": {`<Origin><Id>PIER1</Id>` + address + `</Origin>`, `<Origin><Id>PIER1</Id>` + address + `</Origin>`},
		"no XML":               {"{}", "{}"},
		"an unfinished answer": {`<Distribution><Id>PIER1</Id>` + address, `<Distribution><Id>PIER1</Id>` + address},
	} {
		if got := string(nameDistributions([]byte(test[0]), nameAll)); got != test[1] {
			t.Errorf("%s: %s", title, got)
		}
	}
}

// A program can expect the address of the emulator for a site of static files.
func TestOnlyDistributionsWithAServerGetAName(t *testing.T) {
	site := func(id, domain string, origins ...string) string {
		text := `<Distribution><Id>` + id + `</Id><DomainName>` + domain + `</DomainName><DistributionConfig><Origins><Items>`
		for _, origin := range origins {
			text += `<Origin><Id>o</Id><DomainName>pier.example</DomainName><` + origin + `></` + origin + `></Origin>`
		}
		return text + `</Items></Origins></DistributionConfig></Distribution>`
	}
	const address = "127.0.0.1:43210"
	for title, test := range map[string]struct {
		want    string
		origins []string
	}{
		"files":            {address, []string{"S3OriginConfig"}},
		"more files":       {address, []string{"S3OriginConfig", "S3OriginConfig"}},
		"a server":         {pierName, []string{"CustomOriginConfig"}},
		"files and server": {pierName, []string{"S3OriginConfig", "CustomOriginConfig"}},
		"nothing known":    {pierName, nil},
	} {
		// The one before does not change the answer.
		before := site("QUAY2", address, "S3OriginConfig")
		if got := string(nameDistributions([]byte("<L>"+before+site("PIER1", address, test.origins...)+"</L>"), nameDynamic)); got != "<L>"+before+site("PIER1", test.want, test.origins...)+"</L>" {
			t.Errorf("%s: %s", title, got)
		}
	}
	routes := &ServiceRoutes{provisioner: &stackProvisioner{types: []string{"AWS::CloudFront::Distribution"}}, viewers: true}
	if routes.naming() != nameAll {
		t.Error("a distribution has no name")
	}
	if routes.KeepStaticAddresses(); routes.naming() != nameDynamic {
		t.Error("a site of static files has a name")
	}
}

func TestTheFrontNamesTheDistributionsOfTheEmulator(t *testing.T) {
	status := http.StatusOK
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, pierList)
	}))
	defer server.Close()
	routes := namingRoutes(&localEmulator{host: server.Listener.Addr().String(), key: "example", secret: "synthetic", transport: server.Client().Transport.(*http.Transport).Clone()})
	list := func() string {
		r := operatorRequest(t.Context(), "cloudfront", "", "")
		r.Method, r.URL.Path = http.MethodGet, viewerListPath
		w := httptest.NewRecorder()
		if !routes.Forward(w, r) || w.Code != status {
			t.Fatal(w.Code, w.Body)
		}
		return w.Body.String()
	}
	if got := list(); got != strings.Replace(pierList, "127.0.0.1:43210", pierName, 1) {
		t.Error(got)
	}
	status = http.StatusBadRequest
	if got := list(); got != pierList {
		t.Errorf("a failure was changed: %s", got)
	}
	status, routes.provisioner = http.StatusOK, nil
	if got := list(); got != pierList {
		t.Errorf("the address of the emulator was changed: %s", got)
	}
}

func TestAStackLearnsTheNameOfItsDistribution(t *testing.T) {
	c := newFakeEmulator(t)
	channel := provisioningRoutes(t, c).channel
	ask := func(kind, physical string, properties map[string]any) customResponse {
		request := customRequest{RequestType: kind, StackId: testStack, LogicalResourceId: "SiteTenkaDomain", PhysicalResourceId: physical, ResourceType: provision.DomainType}
		properties["TenkaSeal"] = provision.RequestSeal("operator-secret", testStack, provision.DomainType, "SiteTenkaDomain")
		request.ResourceProperties, _ = json.Marshal(properties)
		id, data, err := channel.provision(t.Context(), "us-east-1", request)
		answer := customResponse{PhysicalResourceId: id, Data: data}
		if err != nil {
			answer.Reason = err.Error()
		}
		return answer
	}
	for _, kind := range []string{"Create", "Update"} {
		if got := ask(kind, "old", map[string]any{"DistributionId": "PIER1"}); got.Reason != "" || got.PhysicalResourceId != pierName || got.Data["DomainName"] != pierName {
			t.Errorf("%s: %+v", kind, got)
		}
	}
	if got := ask("Delete", pierName, map[string]any{}); got.Reason != "" || got.PhysicalResourceId != pierName || got.Data != nil {
		t.Errorf("%+v", got)
	}
	for _, id := range []any{"pier/1", "", nil, 7} {
		if got := ask("Create", "", map[string]any{"DistributionId": id}); !strings.Contains(got.Reason, "invalid distribution ID") {
			t.Errorf("%v: %+v", id, got)
		}
	}
}

func TestAStackLearnsTheIDOfAWAFResource(t *testing.T) {
	const id = "4f14f52e-5be8-47ba-8236-9ddb00211f58"
	channel := provisioningRoutes(t, newFakeEmulator(t)).channel
	for _, test := range []struct{ kind, reference, want string }{
		{"Create", "allowed|" + id + "|REGIONAL", id}, {"Update", "allowed|" + id + "|CLOUDFRONT", id},
		{"Create", id, ""}, {"Create", "allowed|" + id + "|OTHER", ""}, {"Update", "", ""}, {"Delete", "", "old"},
	} {
		properties, _ := json.Marshal(map[string]any{"Reference": test.reference,
			"TenkaSeal": provision.RequestSeal("operator-secret", testStack, provision.WAFIDType, "AllowedTenkaId")})
		physical, data, err := channel.provision(t.Context(), "us-east-1", customRequest{RequestType: test.kind, StackId: testStack,
			LogicalResourceId: "AllowedTenkaId", PhysicalResourceId: "old", ResourceType: provision.WAFIDType, ResourceProperties: properties})
		if physical != test.want || (err != nil) != (test.want == "") || test.want == id && data["Id"] != id {
			t.Errorf("%+v: %s %v %v", test, physical, data, err)
		}
	}
}

func TestNamesOfDistributionsNeedTheBrowserEntry(t *testing.T) {
	routes := &ServiceRoutes{external: map[string]bool{"cloudformation": true}, emulator: &localEmulator{}}
	if err := routes.ConfigureProvisioning([]string{"AWS::CloudFront::Distribution"}, nil); err == nil || !strings.Contains(err.Error(), "browser.endpoints") {
		t.Error(err)
	}
	if err := routes.ConfigureProvisioning([]string{"AWS::IAM::Role"}, nil); err != nil {
		t.Error(err)
	}
}

func TestABuildReachesTheDistributionsThatExist(t *testing.T) {
	emulator, list := distributionServer(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, r.Host+" "+r.URL.Path) })
	var sites siteNames
	handler := sites.or(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "other") }))
	ask := func(host string) string {
		r := httptest.NewRequest("GET", "/deck", nil)
		r.Host = host
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w.Body.String()
	}
	if got := ask(pierName); got != "other" {
		t.Errorf("before the first list: %s", got)
	}
	ctx, cancel := context.WithCancel(t.Context())
	learned := make(chan []string, 8)
	var following sync.WaitGroup
	following.Go(func() { sites.follow(ctx, namingRoutes(emulator), func(names []string) { learned <- names }) })
	defer following.Wait()
	defer cancel()
	next := func() []string {
		select {
		case names := <-learned:
			return names
		case <-time.After(20 * time.Second):
			t.Fatal("no name was learned")
			return nil
		}
	}
	if names := next(); !slices.Equal(names, []string{pierName}) {
		t.Error(names)
	}
	if got := ask(pierName); got != pierName+" /_aws/cloudfront/PIER1/deck" {
		t.Error(got)
	}
	if got := ask("sky.example.test"); got != "other" {
		t.Error(got)
	}
	both := strings.NewReplacer("Quantity>1", "Quantity>2", "</Items></DistributionList>", "<DistributionSummary><Id>QUAY2</Id><Enabled>true</Enabled></DistributionSummary></Items></DistributionList>").Replace(pierList)
	list.Store(&both)
	if names := next(); !slices.Equal(names, []string{"quay2.cloudfront.net"}) {
		t.Errorf("only new names are announced: %v", names)
	}
}

// The build host starts with no host of its own. The container opens another
// port in place of 443, which needs more rights on this machine.
func TestABuildCallsADistributionByItsName(t *testing.T) {
	script := strings.TrimSuffix(nodeAgent(t), `")"`) + `;s#\"/etc/hosts\"#\"$dir/hosts\"#;s#server.listen(port,#server.listen(port === 443 ? 0 : port,#;s#ready(server.address().port)#ready((port === 443 \&\& fs.writeFileSync(\"$dir/port\", String(server.address().port)), server.address().port))#")"`
	for name, named := range map[string]bool{"with the names of Tenka": true, "with the addresses of the emulator": false} {
		t.Run(name, func(t *testing.T) {
			h, dir, _ := weatherBuild(t, script, time.Hour, nil)
			// The sessions of the build and the distributions have one emulator each.
			sessions := h.builds.routes.emulator
			emulator, _ := distributionServer(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, r.Host+" "+r.URL.Path) })
			if _, err := h.role(t.Context()); err != nil {
				t.Fatal(err)
			}
			h.builds.routes.emulator = emulator
			t.Cleanup(func() { h.Close(); h.builds.routes.emulator = sessions })
			if named {
				h.builds.routes.provisioner = &stackProvisioner{types: []string{"AWS::CloudFront::Distribution"}}
			}
			env, err := h.Open(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			port, err := os.ReadFile(filepath.Join(dir, "port"))
			if !named {
				if err == nil {
					t.Error("the container serves names without a need")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var hosts []byte
			for deadline := time.Now().Add(20 * time.Second); len(hosts) == 0 && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
				hosts, _ = os.ReadFile(filepath.Join(dir, "hosts"))
			}
			if string(hosts) != "127.0.0.1 "+pierName+"\n" {
				t.Errorf("hosts: %s", hosts)
			}
			var out strings.Builder
			code, err := h.Run(t.Context(), "/bin/sh", `curl --silent --show-error --noproxy "*" --cacert "$CA" --resolve "`+pierName+`:$PORT:127.0.0.1" --header "Host: `+pierName+`" "https://`+pierName+`:$PORT/deck" 2>&1`,
				map[string]string{"CA": strings.Replace(env["CURL_CA_BUNDLE"], "/codebuild/", dir+"/", 1), "PORT": string(port)}, &out)
			if code != 0 || err != nil || out.String() != pierName+" /_aws/cloudfront/PIER1/deck" {
				t.Errorf("%d %v %s", code, err, out.String())
			}
		})
	}
}

func TestTheBuildContainerLearnsNames(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("the main process of a build container needs node")
	}
	dir := t.TempDir()
	hosts := filepath.Join(dir, "hosts")
	if err := os.WriteFile(hosts, []byte("127.0.0.1 localhost\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reached := make(chan struct{}, 4)
	dial := func(context.Context) (net.Conn, error) { reached <- struct{}{}; return nil, io.EOF }
	process := exec.Command("node", "-e", strings.NewReplacer("/codebuild/", dir+"/", "/etc/hosts", hosts).Replace(buildAgentSource))
	agent, err := startAgent(process, io.Discard, []agentTarget{dial})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = agent.stdin.Close() }()
	if _, err := agent.configure(t.Context(), []int{0}, "", nil); err != nil {
		t.Fatal(err)
	}
	agent.serve([]string{pierName, "quay2.cloudfront.net"}, 0)
	if code, err := agent.run(t.Context(), agentCommand{"/bin/sh", "true", nil}, nil); code != 0 || err != nil {
		t.Fatal(code, err)
	}
	if text, _ := os.ReadFile(hosts); string(text) != "127.0.0.1 localhost\n127.0.0.1 "+pierName+"\n127.0.0.1 quay2.cloudfront.net\n" {
		t.Errorf("%s", text)
	}

	// An address with a port gets a listener. A port in use stays as it is.
	used, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer used.Close()
	free, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := free.Addr().String()
	_ = free.Close()
	agent.serve([]string{used.Addr().String(), address}, 0)
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if conn, err := net.Dial("tcp4", address); err == nil {
			_ = conn.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the container has no listener for the address")
		}
	}
	select {
	case <-reached:
	case <-time.After(20 * time.Second):
		t.Fatal("the listener leads nowhere")
	}
	if text, _ := os.ReadFile(hosts); strings.Contains(string(text), address) {
		t.Errorf("an address is no host name: %s", text)
	}
}
