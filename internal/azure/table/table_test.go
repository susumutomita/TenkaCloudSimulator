package table

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/dataplane"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/datatest"
)

type host struct {
	*datatest.Host
	t *testing.T
}

func newHost(t *testing.T) host {
	t.Helper()
	return host{datatest.New(t, "", func(db *sql.DB, cfg dataplane.Config) (http.Handler, error) {
		return New(db, Config{cfg, "acct", "local"})
	}), t}
}

func (h host) call(request, body string, headers ...string) *httptest.ResponseRecorder {
	h.t.Helper()
	method, path, _ := strings.Cut(request, " ")
	return h.Call(method+" /acct/"+path, body, append([]string{"x-ms-version: " + APIVersion}, headers...)...)
}

// want sends a request below the account and checks its answer.
func (h host) want(request, body string, status int, parts ...string) *httptest.ResponseRecorder {
	h.t.Helper()
	w := h.call(request, body)
	datatest.Check(h.t, request, w, status, parts...)
	return w
}

func key(partition, row string) string {
	return "Items(PartitionKey='" + partition + "',RowKey='" + row + "')"
}

// put stores an entity and returns its entity tag.
func (h host) put(partition, row, properties string) string {
	h.t.Helper()
	return h.want("PUT "+key(partition, row), "{"+properties+"}", 204).Header().Get("ETag")
}

func (h host) rows(query string) (rows string, w *httptest.ResponseRecorder) {
	h.t.Helper()
	w = h.want("GET Items()?"+query, "", 200)
	var page struct{ Value []struct{ RowKey string } }
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
		h.t.Fatal(err)
	}
	for _, item := range page.Value {
		rows += item.RowKey
	}
	return rows, w
}

// Only the owner calls the account. Its tables are created, listed in pages
// and deleted with their entities.
func TestTables(t *testing.T) {
	h := newHost(t)
	for subject, status := range map[string]int{"": 401, "other": 403} {
		h.Subject = subject
		h.want("GET Tables", "", status, "odata.error", "message")
		h.want("GET None()", "", status)
	}
	h.Subject = "owner"
	datatest.Check(t, "version", h.Call("GET /acct/Tables", ""), 400, "InvalidHeaderValue")
	datatest.Check(t, "account", h.Call("GET /other/Tables", "", "x-ms-version: "+APIVersion), 404, "ResourceNotFound")

	h.want("POST Tables", `{"TableName":"Items"}`, 201, `"TableName":"Items"`, `http://example.com/acct/$metadata#Tables/@Element`)
	h.want("POST Tables", `{"TableName":"ITEMS"}`, 409, "TableAlreadyExists")
	datatest.Check(t, "whole URL", h.Call("GET http://localhost:8080/acct/Tables", "", "x-ms-version: "+APIVersion), 200, `"http://localhost:8080/acct/$metadata#Tables"`)
	w := h.call("POST Tables", `{"TableName":"More"}`, "Prefer: return-no-content")
	if datatest.Check(t, "quiet creation", w, 204); w.Body.Len() != 0 || w.Header().Get("Preference-Applied") != "return-no-content" {
		t.Fatal(w.Header(), w.Body)
	}
	for body, code := range map[string]string{`{"TableName":"ab"}`: "OutOfRangeInput", `{"TableName":"1ab"}`: "InvalidResourceName", `{"TableName":"tables"}`: "InvalidResourceName",
		`{"TableName":"abc","x":1}`: "InvalidInput", `{"TableName":"abc","TableName":"abd"}`: "InvalidInput"} {
		h.want("POST Tables", body, 400, code)
	}
	datatest.Check(t, "levels", h.call("GET Tables", "", "Accept: application/json;odata=fullmetadata"), 200, `"odata.editLink":"Tables('Items')"`, `"odata.type":"acct.Tables"`, `"More"`)
	datatest.Check(t, "Atom", h.call("GET Tables", "", "Accept: application/atom+xml"), 400, "InvalidHeaderValue")
	h.want("GET Tables?$filter="+url.QueryEscape("TableName eq 'More'")+"&$format=application/json%3Bodata%3Dnometadata", "", 200, `{"value":[{"TableName":"More"}]}`)
	w = h.want("GET Tables?$top=1", "", 200, "Items")
	h.want("GET Tables?NextTableName="+w.Header().Get("x-ms-continuation-NextTableName"), "", 200, `"value":[{"TableName":"More"}]`)
	h.want("GET Tables('items')", "", 200, `"TableName":"Items"`)

	for request, want := range map[string]string{
		"PUT Tables": "405 MethodNotAllowed", "GET Items?comp=acl": "501 NotImplemented", "GET ?restype=service&comp=properties": "501 NotImplemented",
		"GET Items()?$orderby=RowKey": "400 UnsupportedQueryParameter", "GET Items()?$top=0": "400 OutOfRangeQueryParameterValue", "GET Items()?$top=x": "400 InvalidQueryParameterValue",
		"GET Items()?NextRowKey=x": "400 InvalidQueryParameterValue", "GET Items(1)": "400 InvalidInput", "GET Items/a": "400 InvalidUri", "GET None()": "404 TableNotFound",
		"DELETE Tables('None')": "404 TableNotFound", "GET It-ems()": "400 InvalidResourceName", "GET " + key("a", "b"): "404 ResourceNotFound",
	} {
		status, code, _ := strings.Cut(want, " ")
		w := h.call(request, "")
		if fmt.Sprint(w.Code) != status || w.Header().Get("x-ms-error-code") != code || !strings.Contains(w.Body.String(), code) {
			t.Errorf("%s: %d %s, want %s", request, w.Code, w.Body, want)
		}
	}
	h.put("p", "a", "")
	h.want("DELETE Tables('Items')", "", 204)
	h.want("POST Tables", `{"TableName":"Items"}`, 201)
	if rows, _ := h.rows(""); rows != "" {
		t.Fatal("a new table has the entities of a deleted one:", rows)
	}
}

// An entity keeps the types of its properties, and changes only on its condition.
func TestEntities(t *testing.T) {
	h := newHost(t)
	h.want("POST Tables", `{"TableName":"Items"}`, 201)
	all := `"PartitionKey":"o'c","RowKey":"","Text":"é😀","Text@odata.type":"Edm.String","Bin@odata.type":"Edm.Binary","Bin":"AQID","Yes":true,` +
		`"Time@odata.type":"Edm.DateTime","Time":"2026-01-02T03:04:05.25+01:00","Whole@odata.type":"Edm.Double","Whole":5,"Big":1.5e300,"Nan@odata.type":"Edm.Double","Nan":"NaN",` +
		`"Id@odata.type":"Edm.Guid","Id":"C9DA6455-213d-42c9-9a79-3e9149a57833","Small":-7,"Long@odata.type":"Edm.Int64","Long":"9007199254740993","Null":null,"Timestamp":"2000-01-01T00:00:00Z","odata.etag":"x"`
	stored := []string{`"Big":1.5e+300`, `"Bin":"AQID","Bin@odata.type":"Edm.Binary"`, `"Id":"c9da6455-213d-42c9-9a79-3e9149a57833","Id@odata.type":"Edm.Guid"`,
		`"Long":"9007199254740993","Long@odata.type":"Edm.Int64","Nan":"NaN","Nan@odata.type":"Edm.Double","PartitionKey":"o'c","RowKey":"","Small":-7,"Text":"é😀","Time":"2026-01-02T02:04:05.25Z","Time@odata.type":"Edm.DateTime",` +
			`"Timestamp":"2027-01-15T08:00:00Z","Whole":5.0,"Yes":true`, `$metadata#Items/@Element`}
	first := h.want("POST Items", "{"+all+"}", 201, stored...)
	tag := first.Header().Get("ETag")
	if tag != `W/"datetime'2027-01-15T08%3A00%3A00Z'"` || first.Header().Get("Location") != "http://example.com/acct/Items(PartitionKey='o%27%27c',RowKey='')" {
		t.Fatal(first.Header())
	}
	h.want("POST Items", "{"+all+"}", 409, "EntityAlreadyExists")
	h.Restart()
	if got := h.want("GET "+key("o''c", ""), "", 200, stored...).Header().Get("ETag"); got != tag {
		t.Fatal(got)
	}
	datatest.Check(t, "full metadata", h.call("GET "+key("o''c", "")+"?$select=Small,None", "", "Accept: application/json;odata=fullmetadata"), 200, `{"None":null,"Small":-7,`, `"odata.etag":"W/\"datetime'`)

	conditions := []struct {
		request, header string
		status          int
	}{
		{"PUT", `If-Match: W/"x"`, 412}, {"MERGE", `If-Match: W/"x"`, 412}, {"DELETE", `If-Match: W/"x"`, 412}, {"DELETE", "None: 1", 400}, {"PUT", "If-None-Match: *", 400}, {"PUT", "If-Match: x", 400},
		{"PATCH", "If-Match: " + tag, 204}, {"PATCH", "If-Match: " + tag, 412}, {"GET", "If-Match: *", 400},
	}
	for _, c := range conditions {
		body := ""
		if c.request[0] == 'P' || c.request[0] == 'M' {
			body = `{"Yes":false,"Text":null,"New":1}`
		}
		datatest.Check(t, c.request+" "+c.header, h.call(c.request+" "+key("o''c", ""), body, c.header), c.status)
	}
	h.want("GET "+key("o''c", ""), "", 200, `"New":1`, `"Text":"é😀"`, `"Yes":false`)
	last := h.put("o''c", "", `"Only":1`)
	datatest.Check(t, "replaced", h.call("GET "+key("o''c", ""), "", "Accept: application/json;odata=nometadata"), 200, `{"Only":1,"PartitionKey":"o'c","RowKey":"","Timestamp":"2027-01-15T08:00:00.0000002Z"}`)
	datatest.Check(t, "delete", h.call("DELETE "+key("o''c", ""), "", "If-Match: "+last), 204)
	for _, method := range []string{"PUT", "PATCH", "DELETE"} {
		body := "{}"
		if method == "DELETE" {
			body = ""
		}
		datatest.Check(t, method+" of nothing", h.call(method+" "+key("o''c", ""), body, "If-Match: *"), 404, "ResourceNotFound")
	}
	h.Now = h.Now.Add(-time.Hour)
	if again := h.put("o''c", "", ""); again <= last {
		t.Fatal("an entity tag is not later than the one before:", again, last)
	}
}

// Every limit and every wrong value has the refusal of the protocol.
func TestEntityRefusals(t *testing.T) {
	h := newHost(t)
	h.want("POST Tables", `{"TableName":"Items"}`, 201)
	many := func(n int) string {
		names := []string{}
		for i := range n {
			names = append(names, fmt.Sprintf(`"P%d":1`, i))
		}
		return strings.Join(names, ",")
	}
	text := func(n int) string { return strings.Repeat("é", n) }
	h.put("p", "large", `"A":"`+text(32<<10)+`",`+many(251))
	for properties, code := range map[string]string{
		`"RowKey":"a"`: "PropertiesNeedValue", `"PartitionKey":1,"RowKey":"a"`: "InvalidInput", `"PartitionKey":"a/b","RowKey":"a"`: "OutOfRangeInput",
		`"PartitionKey":"p","RowKey":"` + text(1025) + `"`: "PropertyValueTooLarge",
	} {
		h.want("POST Items", "{"+properties+"}", 400, code)
	}
	for properties, code := range map[string]string{
		`"A":1,"A":2`: "DuplicatePropertiesSpecified", `"A-B":1`: "PropertyNameInvalid", `"` + text(256) + `":1`: "PropertyNameTooLong", many(253): "TooManyProperties", many(600): "TooManyProperties",
		`"A":"` + text(32<<10+1) + `"`: "PropertyValueTooLarge", `"A@odata.type":"Edm.Binary","A":"` + strings.Repeat("AAAA", 21846) + `"`: "PropertyValueTooLarge",
		`"A":{}`: "InvalidInput", `"A":2147483648`: "InvalidInput", `"A@odata.type":"Edm.Int64","A":5`: "InvalidInput", `"A@odata.type":"Edm.Int32","A":"5"`: "InvalidInput",
		`"A@odata.type":"Edm.Guid","A":"x"`: "InvalidInput", `"A@odata.type":"Edm.Byte","A":"x"`: "InvalidInput", `"A@odata.type":1,"A":"x"`: "InvalidInput", `"A":1e999`: "InvalidInput",
		`"A@odata.type":"Edm.DateTime","A":"1600-12-31"`: "OutOfRangeInput", `"RowKey":"b"`: "InvalidInput",
	} {
		h.want("PUT "+key("p", "a"), "{"+properties+"}", 400, code)
	}
	large := []string{}
	for i := range 16 {
		large = append(large, fmt.Sprintf(`"T%d":"%s"`, i, text(32<<10)))
	}
	h.want("PUT "+key("p", "a"), "{"+strings.Join(large, ",")+"}", 400, "EntityTooLarge")
	h.want("PUT "+key("p", "a"), "[]", 400, "InvalidInput")
	h.want("PUT "+key("p", "a"), "{} {}", 400, "InvalidInput")
	h.want("PUT "+key("p", "a"), strings.Repeat(" ", maxRequest+1), 413, "RequestBodyTooLarge")
	datatest.Check(t, "text", h.call("PUT "+key("p", "a"), "x", "Content-Type: text/plain"), 400, "InvalidHeaderValue")
	if rows, _ := h.rows("$select=RowKey"); rows != "large" {
		t.Fatal("a refused entity was stored:", rows)
	}
	if _, err := h.DB().Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?) INSERT INTO azure_table_entities SELECT 1,'q',i,1,1,'{}' FROM n`, maxEntities-1); err != nil {
		t.Fatal(err)
	}
	h.want("PUT "+key("p", "a"), "{}", 409, "QuotaExceeded")
	h.put("p", "large", "") // a full account still takes changes
	for _, query := range []string{"DELETE FROM azure_table_entities WHERE row_key<>'1'", fmt.Sprintf("UPDATE azure_table_entities SET size=%d", maxStoredBytes),
		fmt.Sprintf("WITH RECURSIVE n(i) AS (SELECT 2 UNION ALL SELECT i+1 FROM n WHERE i<%d) INSERT INTO azure_tables(name) SELECT 'T'||i FROM n", maxTables)} {
		if _, err := h.DB().Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	h.want("PUT "+key("p", "a"), "{}", 409, "QuotaExceeded")
	h.want("POST Tables", `{"TableName":"More"}`, 409, "QuotaExceeded")
}

// A filter selects by typed values, and a page ends at $top or at its size.
func TestQueries(t *testing.T) {
	h := newHost(t)
	h.want("POST Tables", `{"TableName":"Items"}`, 201)
	h.put("p", "a", `"N":1,"S":"x","B":true,"T@odata.type":"Edm.DateTime","T":"2026-01-01"`)
	h.put("p", "b", `"N":2,"S":"o'k","L@odata.type":"Edm.Int64","L":"5","G@odata.type":"Edm.Guid","G":"C9DA6455-213d-42c9-9a79-3e9149a57833"`)
	h.put("q", "c", `"N":10,"D":2.5,"X@odata.type":"Edm.Binary","X":"/w=="`)
	for filter, want := range map[string]string{
		"": "abc", "N gt 1": "bc", "2 gt N": "a", "N ge 2 and N le 2": "b", "N lt 2 or N eq 10": "ac", "not (N eq 1)": "bc", "S ne 'x'": "b", "S eq 'o''k'": "b", "B": "a", "not B": "bc", "B eq false": "",
		"T lt datetime'2026-01-01T00:00:01Z'": "a", "L eq 5": "", "L eq 5L": "b", "D gt 2": "", "D gt 2.0": "c", "G eq guid'c9da6455-213d-42c9-9a79-3e9149a57833'": "b", "X eq X'ff'": "c",
		"PartitionKey eq 'p' and RowKey ge 'b'": "b", "Timestamp ge datetime'2027-01-15T08:00:00Z'": "abc", "N eq 1 or N eq 2 and S eq 'x'": "a", "(N eq 1 or N eq 2) and S eq 'x'": "a", "n eq 1": "",
	} {
		if rows, _ := h.rows("$filter=" + url.QueryEscape(filter)); rows != want {
			t.Errorf("%s: %q, want %q", filter, rows, want)
		}
	}
	for _, filter := range []string{"N eq", "N eq 1 and", "(N eq 1", "N eq 1)", "N eq M", "1 eq 1", "N eq 'x", "N has 1", "N EQ 1", "N eq date'2026-01-01'", "N eq X'f'", "startswith(S,'x')",
		"N eq 1" + strings.Repeat(" or N eq 1", 15), strings.Repeat("(", 33) + "B" + strings.Repeat(")", 33), "S eq '" + strings.Repeat("x", maxFilterBytes) + "'"} {
		h.want("GET Items()?$filter="+url.QueryEscape(filter), "", 400, "odata.error")
	}
	rows, w := h.rows("$top=2")
	next := url.Values{"NextPartitionKey": {w.Header().Get("x-ms-continuation-NextPartitionKey")}, "NextRowKey": {w.Header().Get("x-ms-continuation-NextRowKey")}}
	if rest, end := h.rows("$top=2&" + next.Encode()); rows != "ab" || rest != "c" || len(end.Header().Values("x-ms-continuation-NextRowKey")) > 0 {
		t.Fatal(rows, rest, end.Header())
	}
	for _, row := range []string{"d", "e", "f"} {
		if _, err := h.DB().Exec("INSERT INTO azure_table_entities VALUES(1,'r',?,1,?,'{}')", row, maxPageBytes/2); err != nil {
			t.Fatal(err)
		}
	}
	if rows, w := h.rows(""); rows != "abcd" || w.Header().Get("x-ms-continuation-NextRowKey") != continuation("e") {
		t.Fatal(rows, w.Header())
	}

	// Long names in $select make a page much larger than what is stored.
	if _, err := h.DB().Exec("WITH RECURSIVE n(i) AS (SELECT 10 UNION ALL SELECT i+1 FROM n WHERE i<39) INSERT INTO azure_table_entities SELECT 1,'s',i,1,9,'{}' FROM n"); err != nil {
		t.Fatal(err)
	}
	names := []string{"RowKey"}
	for i := range maxProperties - 1 {
		names = append(names, fmt.Sprintf("N%03d", i)+strings.Repeat("あ", maxNameLength-4))
	}
	long := "$filter=" + url.QueryEscape("PartitionKey eq 's'") + "&$select=" + url.QueryEscape(strings.Join(names, ","))
	first, w := h.rows(long)
	if size := w.Body.Len(); size > maxPageBytes+200 || size < maxPageBytes/2 {
		t.Fatal("a page has", size, "bytes")
	}
	next = url.Values{"NextPartitionKey": {w.Header().Get("x-ms-continuation-NextPartitionKey")}, "NextRowKey": {w.Header().Get("x-ms-continuation-NextRowKey")}}
	if second, end := h.rows(long + "&" + next.Encode()); len(first+second) != 60 || !strings.HasPrefix(second, fmt.Sprint(10+len(first)/2)) || len(end.Header().Values("x-ms-continuation-NextRowKey")) > 0 {
		t.Fatal(first, second, end.Header())
	}
}

// batch makes a change set of requests, "METHOD path" and body.
func batch(requests ...[2]string) string {
	var b strings.Builder
	b.WriteString("--b\r\nContent-Type: multipart/mixed; boundary=c\r\n\r\n")
	for i, request := range requests {
		method, path, _ := strings.Cut(request[0], " ")
		fmt.Fprintf(&b, "--c\r\nContent-Type: application/http\r\nContent-ID: %d\r\n\r\n%s http://example.com/acct/%s HTTP/1.1\r\nContent-Type: application/json\r\nPrefer: return-no-content\r\n", i, method, path)
		if method == "DELETE" {
			b.WriteString("If-Match: *\r\n")
		}
		b.WriteString("\r\n" + request[1] + "\r\n")
	}
	return b.String() + "--c--\r\n\r\n--b--\r\n"
}

// A change set is stored as a whole or not at all.
func TestBatches(t *testing.T) {
	h := newHost(t)
	h.want("POST Tables", `{"TableName":"Items"}`, 201)
	h.want("POST Tables", `{"TableName":"More"}`, 201)
	h.put("p", "old", `"N":1`)
	send := func(body string, status int, parts ...string) {
		t.Helper()
		datatest.Check(t, "batch", h.call("POST $batch", body, "Content-Type: multipart/mixed; boundary=b"), status, parts...)
	}
	insert := func(partition, row string) [2]string {
		return [2]string{"POST Items", `{"PartitionKey":"` + partition + `","RowKey":"` + row + `"}`}
	}
	send(batch(insert("p", "a"), [2]string{"PATCH " + key("p", "b"), `{"N":2}`}, [2]string{"DELETE " + key("p", "old"), ""}), 202,
		"--batchresponse_", "--changesetresponse_", "HTTP/1.1 204 No Content\r\nContent-Id: 0\r\n", "Etag: W/", "HTTP/1.1 204", "Content-Id: 1", "HTTP/1.1 204", "Content-Id: 2", "--changesetresponse_", "--batchresponse_")
	for _, c := range []struct {
		requests [][2]string
		answer   string
	}{
		{[][2]string{insert("p", "c"), insert("p", "a")}, `"code":"EntityAlreadyExists","message":{"lang":"en-US","value":"1:The`},
		{[][2]string{insert("p", "c"), insert("q", "c")}, `"value":"1:All changes`},
		{[][2]string{insert("p", "c"), {"POST More", `{"PartitionKey":"p","RowKey":"d"}`}}, `"value":"1:All changes`},
		{[][2]string{insert("p", "c"), {"DELETE " + key("p", "c"), ""}}, `InvalidDuplicateRow`},
		{[][2]string{insert("p", "c"), {"GET " + key("p", "a"), ""}}, `"value":"1:A change set holds only`},
		{[][2]string{insert("p", "c"), {"DELETE Tables('More')", ""}}, `"value":"1:`},
	} {
		send(batch(c.requests...), 202, "HTTP/1.1 4", c.answer)
	}
	var many [][2]string
	for i := range 101 {
		many = append(many, insert("p", fmt.Sprintf("m%03d", i)))
	}
	send(batch(many...), 202, "HTTP/1.1 400", `"value":"100:The batch`)
	if rows, _ := h.rows(""); rows != "ab" {
		t.Fatal("a refused change set left changes:", rows)
	}
	send(batch(many[:100]...), 202, "HTTP/1.1 204")
	send(batch(), 400, "InvalidInput")
	query := func(address string) string {
		return "--b\r\nContent-Type: application/http\r\n\r\nGET " + address + " HTTP/1.1\r\n\r\n--b--"
	}
	send(query(key("p", "b")), 202, "HTTP/1.1 200 OK", `"N":2`)
	send(query("http://example.com/acct/Items(PartitionKey='p', RowKey='b')"), 202, "HTTP/1.1 200 OK", `"N":2`) // as the official examples write it
	send(strings.Replace(query(key("p", "b")), "GET", "DELETE", 1), 202, "HTTP/1.1 400", "must be in a change set")
	send(query("http://other.example/acct/Items()"), 202, "HTTP/1.1 400", "InvalidUri")
	send(query("Items()?$select="+strings.Repeat("a", maxLine)), 202, "HTTP/1.1 400", "too long")
	send(strings.Replace(query("Items()"), " HTTP/1.1", "", 1), 202, "HTTP/1.1 400", "not an HTTP request")
	send(strings.Replace(batch(insert("p", "z")), "--b--", "--b\r\nContent-Type: application/http\r\n\r\nGET Items() HTTP/1.1\r\n\r\n--b--", 1), 400, "exactly one change set")
	datatest.Check(t, "JSON", h.call("POST $batch", "{}"), 400, "InvalidInput")
}

// A failure of the storage is never the answer that something does not exist,
// and the state file serves only the account it was made for.
func TestStorageFailures(t *testing.T) {
	h := newHost(t)
	h.want("POST Tables", `{"TableName":"Items"}`, 201)
	if _, err := New(h.DB(), Config{dataplane.Config{Owner: "other", Subject: func(context.Context) (string, bool) { return "", false }}, "acct", "local"}); err == nil {
		t.Fatal("another owner opened the account")
	}
	if _, err := h.DB().Exec("DROP TABLE azure_table_entities"); err != nil {
		t.Fatal(err)
	}
	h.want("GET "+key("p", "a"), "", 500, "InternalError")
	h.want("PUT "+key("p", "a"), "{}", 500, "InternalError")
	datatest.Check(t, "batch", h.call("POST $batch", batch([2]string{"PUT " + key("p", "a"), "{}"}), "Content-Type: multipart/mixed; boundary=b"), 500, "InternalError")
}
