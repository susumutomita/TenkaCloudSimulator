package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/arm"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/blob"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/queue"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

const (
	subscription = "00000000-0000-4000-8000-000000000001"
	groups       = "/arm/subscriptions/" + subscription + "/resourceGroups/"
	accounts     = "/providers/Microsoft.Storage/storageAccounts/"
	version      = "?api-version=2026-09-01"
	storageV2    = `{"location":"eastus","kind":"StorageV2","sku":{"name":"Standard_LRS"}}`
)

type subject struct{}

// site is the simulator's Azure side over one database.
type site struct {
	t       *testing.T
	db      *core.Store
	handler http.Handler
}

func open(t *testing.T, path string) *site {
	t.Helper()
	db, err := core.New(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	who := func(ctx context.Context) (string, bool) { s, ok := ctx.Value(subject{}).(string); return s, ok }
	cfg := Config{Owner: "owner", Environment: "local", BlobPath: "/blob/", QueuePath: "/queue/"}
	engine, err := arm.New(db.Database(), arm.Config{Environment: "local", Subscription: subscription, Tenant: "00000000-0000-4000-8000-000000000000", Owner: "owner",
		Locations: []string{"eastus"}, BasePath: "/arm", Subject: who}, arm.Providers())
	if err != nil {
		t.Fatal(err)
	}
	cfg.Connect(engine)
	blobs, err := blob.NewOwnedHandler(db.Database(), blob.Config{Account: "first", Owner: "owner", Environment: "local", Others: true}, func(ctx context.Context) (blob.AuthenticatedActor, bool) {
		s, ok := who(ctx)
		return blob.AuthenticatedActor{ExerciseIdentity: s}, ok
	})
	if err != nil {
		t.Fatal(err)
	}
	queues, err := queue.NewOwnedHandler(db.Database(), queue.Config{Account: "first", Owner: "owner", Environment: "local", Others: cfg.Exists}, func(ctx context.Context) (queue.AuthenticatedActor, bool) {
		s, ok := who(ctx)
		return queue.AuthenticatedActor{ExerciseIdentity: s}, ok
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("/arm/", http.StripPrefix("/arm", engine))
	mux.Handle("/blob/", http.StripPrefix("/blob", blobs))
	mux.Handle("/queue/", http.StripPrefix("/queue", queues))
	return &site{t, db, mux}
}

func (s *site) as(who, method, path, body string, want int, code string) string {
	s.t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(context.WithValue(context.Background(), subject{}, who))
	if !strings.HasPrefix(path, "/arm/") {
		r.Header.Set("x-ms-version", "2023-11-03")
	}
	if strings.HasPrefix(path, "/blob/") && method == "PUT" && !strings.Contains(path, "restype") {
		r.Header.Set("x-ms-blob-type", "BlockBlob")
	}
	w := httptest.NewRecorder()
	s.handler.ServeHTTP(w, r)
	if w.Code != want || !strings.Contains(w.Body.String(), code) {
		s.t.Fatalf("%s %s: status %d, want %d %s: %s", method, path, w.Code, want, code, w.Body)
	}
	return w.Body.String()
}

func (s *site) do(method, path, body string, want int, code string) string {
	s.t.Helper()
	return s.as("owner", method, path, body, want, code)
}

func (s *site) group(name string) {
	s.t.Helper()
	s.do("PUT", groups+name+"?api-version=2025-04-01", `{"location":"eastus"}`, 201, "")
}

// names returns the names of a page and the path of the next one.
func (s *site) names(path string) (string, string) {
	s.t.Helper()
	var page struct {
		Value    []struct{ Name string }
		NextLink string
	}
	if err := json.Unmarshal([]byte(s.do("GET", path, "", 200, "")), &page); err != nil {
		s.t.Fatal(err)
	}
	var names []string
	for _, item := range page.Value {
		names = append(names, item.Name)
	}
	_, next, _ := strings.Cut(page.NextLink, "example.com")
	return strings.Join(names, " "), next
}

func TestAccountsHoldTheDataOfTheServices(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	s := open(t, path)
	s.group("one")
	account := groups + "one" + accounts + "second"
	made := s.do("PUT", account+version, storageV2, 200, "")
	for _, part := range []string{`"blob":"http://example.com/blob/second/"`, `"queue":"http://example.com/queue/second/"`, `"tier":"Standard"`, `"primaryLocation":"eastus"`} {
		if !strings.Contains(made, part) {
			t.Fatalf("the account lacks %s: %s", part, made)
		}
	}
	containers, queues := account+"/blobServices/default/containers", account+"/queueServices/default/queues"

	// The same names in two accounts are different containers and queues.
	s.do("PUT", "/blob/first/box?restype=container", "", 201, "")
	s.do("PUT", "/blob/first/box/a.txt", "first", 201, "")
	s.do("PUT", "/queue/first/jobs", "", 201, "")
	s.do("PUT", "/blob/second/box?restype=container", "", 201, "")
	s.do("PUT", "/blob/second/box/a.txt", "second", 201, "")
	s.do("PUT", "/queue/second/jobs", "", 201, "")
	s.do("POST", "/queue/second/jobs/messages", "<QueueMessage><MessageText>x</MessageText></QueueMessage>", 201, "")
	s.do("GET", "/blob/first/box/a.txt", "", 200, "first")
	s.do("GET", "/blob/second/box/a.txt", "", 200, "second")
	s.do("GET", "/queue/second/jobs/messages?peekonly=true", "", 200, "<MessageText>x<")
	s.do("GET", queues+"/jobs"+version, "", 200, `"approximateMessageCount":1`)

	// The catalog and the services change the same rows.
	s.do("PUT", containers+"/made"+version, `{"properties":{"metadata":{"team":"red"}}}`, 201, `"team":"red"`)
	s.do("PUT", containers+"/made"+version, `{"properties":{}}`, 200, `"team":"red"`)
	s.do("PATCH", containers+"/made"+version, `{"properties":{"metadata":{"team":"blue"}}}`, 200, `"team":"blue"`)
	s.do("PATCH", containers+"/none"+version, `{"properties":{}}`, 404, "ResourceNotFound")
	s.do("GET", "/blob/second?comp=list", "", 200, "<Name>made</Name>")
	s.do("PUT", queues+"/later"+version, `{}`, 200, "")
	s.do("PUT", "/queue/second/later", "", 204, "")
	if names, _ := s.names(containers + version); names != "box made" {
		t.Fatalf("containers %q", names)
	}
	if names, _ := s.names(queues + version); names != "jobs later" {
		t.Fatalf("queues %q", names)
	}

	again := open(t, path)
	again.do("GET", "/blob/second/box/a.txt", "", 200, "second")
	again.do("DELETE", containers+"/box"+version, "", 200, "")
	again.do("DELETE", containers+"/box"+version, "", 204, "")
	again.do("GET", "/blob/second/box/a.txt", "", 404, "ContainerNotFound")
	again.do("DELETE", queues+"/jobs"+version, "", 204, "")
	again.do("GET", "/queue/second/jobs/messages?peekonly=true", "", 404, "QueueNotFound")

	again.do("PUT", "/blob/second/made/b.txt", "b", 201, "")
	again.do("DELETE", account+version, "", 200, "")
	again.do("GET", "/blob/second/made/b.txt", "", 404, "ResourceNotFound")
	again.do("PUT", "/queue/second/later", "", 404, "ResourceNotFound")
	again.do("GET", containers+version, "", 404, "ParentResourceNotFound")
	again.do("PUT", account+version, storageV2, 200, "")
	if names, _ := again.names(containers + version); names != "" {
		t.Fatalf("a new account has the containers %q", names)
	}
	again.do("PUT", "/blob/second/made?restype=container", "", 201, "")
	again.do("PUT", "/queue/second/jobs", "", 201, "")
	again.do("DELETE", groups+"one?api-version=2025-04-01", "", 200, "")
	again.do("GET", "/blob/second?comp=list", "", 404, "ResourceNotFound")
	again.do("GET", "/blob/first/box/a.txt", "", 200, "first")
	var left int
	if err := again.db.Database().QueryRow("SELECT (SELECT count(*) FROM azure_blob_accounts)+(SELECT count(*) FROM azure_blob_containers)+(SELECT count(*) FROM azure_queues)").Scan(&left); err != nil || left != 3 {
		t.Fatalf("rows left %d, %v: want the account, container and queue of the first account", left, err)
	}
}

func TestAccountNames(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	s.group("one")
	s.group("two")
	check := "/arm/subscriptions/" + subscription + "/providers/Microsoft.Storage/checkNameAvailability" + version
	ask := func(name string) string { return `{"type":"Microsoft.Storage/storageAccounts","name":"` + name + `"}` }
	s.do("PUT", groups+"one"+accounts+"second"+version, storageV2, 200, "")
	s.do("PUT", groups+"two"+accounts+"second"+version, storageV2, 409, "StorageAccountAlreadyTaken")
	s.do("PUT", groups+"two"+accounts+"first"+version, storageV2, 409, "StorageAccountAlreadyTaken")
	s.do("GET", groups+"two"+accounts+"first"+version, "", 404, "ResourceNotFound")
	s.do("PUT", groups+"two"+accounts+"Third"+version, storageV2, 400, "InvalidResourceName")
	s.do("POST", check, ask("first"), 200, "AlreadyExists")
	s.do("POST", check, ask("second"), 200, "AlreadyExists")
	s.do("POST", check, ask("Third"), 200, "AccountNameInvalid")
	s.do("POST", check, ask("third"), 200, `"nameAvailable":true`)
}

func TestAccountsBelongToTheirOwner(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	s.group("one")
	s.do("PUT", groups+"one"+accounts+"second"+version, storageV2, 200, "")
	s.do("PUT", "/blob/second/box?restype=container", "", 201, "")
	// Another subject gets the same answer whether the account exists or not.
	for _, name := range []string{"second", "missing"} {
		s.as("guest", "GET", "/blob/"+name+"/box?restype=container&comp=list", "", 403, "AuthorizationPermissionMismatch")
		s.as("guest", "PUT", "/queue/"+name+"/jobs", "", 403, "AuthorizationFailure")
		s.as("guest", "GET", groups+"one"+accounts+name+"/blobServices/default/containers"+version, "", 403, "AuthorizationFailed")
	}
	s.do("POST", groups+"one"+accounts+"second/listKeys"+version, "", 501, "NotImplemented")
	s.do("POST", groups+"one"+accounts+"second/listAccountSas"+version, "{}", 501, "NotImplemented")
}

func TestAccountSettings(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	s.group("one")
	account := groups + "one" + accounts + "second"
	with := func(properties string) string {
		return strings.TrimSuffix(storageV2, "}") + `,"properties":{` + properties + `}}`
	}
	for _, properties := range []string{
		`"isHnsEnabled":true`, `"publicNetworkAccess":"Disabled"`, `"networkAcls":{"defaultAction":"Deny"}`,
		`"networkAcls":{"defaultAction":"Allow","ipRules":[{"value":"192.0.2.1"}]}`, `"keyPolicy":{"keyExpirationPeriodInDays":3}`,
		`"encryption":{"keySource":"Microsoft.Keyvault"}`, `"largeFileSharesState":"Enabled"`, `"dnsEndpointType":"AzureDnsZone"`,
	} {
		s.do("PUT", account+version, with(properties), 400, "InvalidRequestContent")
	}
	s.do("PUT", account+version, strings.Replace(storageV2, "StorageV2", "FileStorage", 1), 400, "InvalidRequestContent")
	s.do("PUT", account+version, strings.Replace(storageV2, "Standard_LRS", "Premium_LRS", 1), 400, "InvalidRequestContent")
	s.do("PUT", account+version, with(`"isHnsEnabled":false,"publicNetworkAccess":"Enabled","networkAcls":{"defaultAction":"Allow"},"minimumTlsVersion":"TLS1_2"`), 200, "TLS1_2")
	s.do("PATCH", account+version, `{"sku":{"name":"Standard_ZRS"}}`, 400, "conversion")
	s.do("PATCH", account+version, `{"sku":{"name":"Standard_GRS"},"tags":{"a":"b"}}`, 200, "Standard_GRS")

	service := account + "/blobServices/default"
	s.do("GET", service+version, "", 200, `"enabled":false`)
	s.do("PUT", service+version, `{"properties":{"isVersioningEnabled":true}}`, 400, "InvalidRequestContent")
	s.do("PUT", service+version, `{"properties":{"defaultServiceVersion":"2023-11-03"}}`, 400, "each request must name its version")
	s.do("PUT", account+version, with(`"encryption":{"keySource":"Microsoft.Storage","keyvaultproperties":{"keyname":"a"}}`), 400, "cannot name a key")
	s.do("PUT", service+version, `{"properties":{"deleteRetentionPolicy":{"enabled":true,"days":7}}}`, 400, "InvalidRequestContent")
	s.do("PUT", service+version, `{"properties":{"isVersioningEnabled":false}}`, 200, "")
	s.do("PUT", account+"/queueServices/default"+version, `{"properties":{"cors":{"corsRules":[{"allowedOrigins":["*"],"allowedMethods":["GET"],"maxAgeInSeconds":1,"exposedHeaders":[],"allowedHeaders":[]}]}}}`, 400, "InvalidRequestContent")
	containers := service + "/containers/"
	s.do("PUT", containers+"box"+version, `{"properties":{"publicAccess":"Blob"}}`, 400, "InvalidRequestContent")
	s.do("PUT", containers+"Box"+version, `{}`, 400, "InvalidResourceName")
	s.do("PUT", containers+"box"+version, `{"properties":{"metadata":{"not-a-name":"x"}}}`, 400, "InvalidMetadata")
	s.do("PUT", account+"/queueServices/default/queues/jobs"+version, `{"properties":{"metadata":{"a":"b"}}}`, 400, "InvalidRequestContent")
	s.do("PUT", account+"/queueServices/default/queues/a--b"+version, `{}`, 400, "InvalidResourceName")
}

func TestContainerPages(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	s.group("one")
	account := groups + "one" + accounts + "second"
	s.do("PUT", account+version, storageV2, 200, "")
	for i := range 5 {
		s.do("PUT", fmt.Sprintf("/blob/second/log%d?restype=container", i), "", 201, "")
		s.do("PUT", fmt.Sprintf("/queue/second/log%d", i), "", 201, "")
	}
	s.do("PUT", "/blob/second/other?restype=container", "", 201, "")
	s.do("PUT", "/queue/second/other", "", 201, "")
	for _, list := range []string{account + "/blobServices/default/containers", account + "/queueServices/default/queues"} {
		var pages []string
		for next := list + version + "&$filter=log&$maxpagesize=2"; next != ""; {
			var names string
			names, next = s.names(next)
			pages = append(pages, names)
		}
		if got := strings.Join(pages, "|"); got != "log0 log1|log2 log3|log4" {
			t.Fatalf("pages of %s: %q", list, got)
		}
		_, next := s.names(list + version + "&$filter=log&$maxpagesize=2")
		s.do("GET", strings.Replace(next, "filter=log", "filter=o", 1), "", 400, "InvalidSkipToken")
		s.do("GET", list+version+"&$maxpagesize=0", "", 400, "InvalidQueryParameterValue")
	}
}

// A failure of the data plane leaves the account in both places or in none.
func TestAccountAndDataChangeTogether(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	s.group("one")
	account := groups + "one" + accounts + "second"
	fault := func(name, on string) {
		if _, err := s.db.Database().Exec("CREATE TRIGGER " + name + " BEFORE " + on + " BEGIN SELECT RAISE(ABORT,'fault'); END"); err != nil {
			t.Fatal(err)
		}
	}
	clear := func(name string) {
		if _, err := s.db.Database().Exec("DROP TRIGGER " + name); err != nil {
			t.Fatal(err)
		}
	}
	fault("no_account", "INSERT ON azure_blob_accounts")
	s.do("PUT", account+version, storageV2, 500, "InternalServerError")
	s.do("GET", account+version, "", 404, "ResourceNotFound")
	clear("no_account")
	s.do("PUT", account+version, storageV2, 200, "")
	s.do("PUT", "/blob/second/box?restype=container", "", 201, "")
	s.do("PUT", "/queue/second/jobs", "", 201, "")
	for name, table := range map[string]string{"keep_queue": "azure_queues", "keep_container": "azure_blob_containers", "keep_account": "azure_blob_accounts"} {
		fault(name, "DELETE ON "+table)
		s.do("DELETE", account+version, "", 500, "InternalServerError")
		s.do("DELETE", groups+"one?api-version=2025-04-01", "", 500, "InternalServerError")
		s.do("GET", account+version, "", 200, "second")
		s.do("GET", "/blob/second?comp=list", "", 200, "<Name>box</Name>")
		s.do("GET", "/queue/second/jobs/messages?peekonly=true", "", 200, "")
		clear(name)
	}
	s.do("DELETE", account+version, "", 200, "")
}

// A template makes an account and a container, and reads the addresses of the
// services. A validation leaves neither.
func TestTemplateDeploysStorage(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	s.group("one")
	const deployment = groups + "one/providers/Microsoft.Resources/deployments/d"
	body := `{"properties":{"mode":"Incremental","template":{"$schema":"https://schema.management.azure.com/schemas/2019-04-01/deploymentTemplate.json#","contentVersion":"1.0.0.0","resources":[
 {"type":"Microsoft.Storage/storageAccounts","apiVersion":"2026-09-01","name":"third","location":"eastus","kind":"StorageV2","sku":{"name":"Standard_LRS"}},
 {"type":"Microsoft.Storage/storageAccounts/blobServices/containers","apiVersion":"2026-09-01","name":"third/Default/box","dependsOn":["third"],"properties":{"metadata":{"a":"b"}}}],
 "outputs":{"blob":{"type":"string","value":"[reference('third').primaryEndpoints.blob]"},"box":{"type":"object","value":"[reference(resourceId('Microsoft.Storage/storageAccounts/blobServices/containers', 'third', 'default', 'box'), '2026-09-01')]"}}}}}`
	const api = "?api-version=2026-06-01"
	s.do("POST", deployment+"/validate"+api, body, 200, "")
	s.do("GET", "/blob/third/box?restype=container", "", 404, "")
	made := s.do("PUT", deployment+api, body, 201, `"provisioningState":"Succeeded"`)
	for _, part := range []string{`"value":"http://example.com/blob/third/"`, `"metadata":{"a":"b"}`} {
		if !strings.Contains(made, part) {
			t.Fatalf("no %s in %s", part, made)
		}
	}
	s.do("PUT", "/blob/third/box/a.txt", "x", 201, "")
	s.do("POST", deployment+"/whatIf"+api, body, 200, `"changeType":"NoChange"`)
	s.do("GET", "/blob/third/box/a.txt", "", 200, "x")
	// The provider refuses a name when it reads the resource. That belongs to the resource.
	s.do("POST", deployment+"/validate"+api, strings.ReplaceAll(body, "/box\"", "/Box\""), 400, `"code":"InvalidTemplateDeployment"`)
}
