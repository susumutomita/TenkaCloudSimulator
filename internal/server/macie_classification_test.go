package server

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func macieJSON(t *testing.T, data []byte) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("%v: %s", err, data)
	}
	return out
}

// A classification job runs against objects written through the S3 API of the
// same process, for the team that owns them, and its state survives a restart.
func TestMacieClassifiesNativeS3ObjectsPerTeamAndAcrossRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "owner.db")
	owner, closeOwner := openSESDomainClient(t, path, "a")
	peer, closePeer := openSESDomainClient(t, filepath.Join(t.TempDir(), "peer.db"), "b")
	defer closePeer()

	owner.call("s3", "PUT", "/macie-reports", "", 200)
	owner.call("s3", "PUT", "/macie-reports/hr/staff.txt", "employee EMP-1234\nemployee EMP-5678\n", 200)
	owner.call("s3", "PUT", "/macie-reports/notes.txt", "nothing here", 200)
	owner.call("s3", "PUT", "/macie-reports/staff.csv", "EMP-0001", 200)
	// The same bucket name with different content belongs to the other team's process.
	peer.call("s3", "PUT", "/macie-reports", "", 200)
	peer.call("s3", "PUT", "/macie-reports/peer.txt", "EMP-0000", 200)

	identifier := macieText(macieJSON(t, owner.call("macie2", "POST", "/custom-data-identifiers", `{"name":"employee","regex":"EMP-\\d{4}"}`, 200))["customDataIdentifierId"])
	job := func(token, bucket string) string {
		return fmt.Sprintf(`{"clientToken":%q,"jobType":"ONE_TIME","name":"scan","managedDataIdentifierSelector":"NONE","customDataIdentifierIds":[%q],
			"s3JobDefinition":{"bucketDefinitions":[{"accountId":"000000000000","buckets":[%q]}]}}`, token, identifier, bucket)
	}
	created := macieJSON(t, owner.call("macie2", "POST", "/jobs", job("one", "macie-reports"), 200))
	jobID, jobARN := macieText(created["jobId"]), macieText(created["jobArn"])

	check := func(c sesDomainClient) {
		t.Helper()
		described := macieJSON(t, c.call("macie2", "GET", "/jobs/"+jobID, "", 200))
		if described["jobStatus"] != "COMPLETE" || described["jobArn"] != jobARN {
			t.Fatalf("job %v", described)
		}
		ids := macieJSON(t, c.call("macie2", "POST", "/findings", `{}`, 200))["findingIds"].([]any)
		if len(ids) != 1 {
			t.Fatalf("findings %v", ids)
		}
		finding := macieJSON(t, c.call("macie2", "POST", "/findings/describe", fmt.Sprintf(`{"findingIds":[%q]}`, ids[0]), 200))["findings"].([]any)[0].(map[string]any)
		object := finding["resourcesAffected"].(map[string]any)["s3Object"].(map[string]any)
		result := finding["classificationDetails"].(map[string]any)["result"].(map[string]any)["customDataIdentifiers"].(map[string]any)
		if object["key"] != "hr/staff.txt" || result["totalCount"] != float64(2) {
			t.Fatalf("finding %v", finding)
		}
		buckets := macieJSON(t, c.call("macie2", "POST", "/datasources/s3", `{}`, 200))["buckets"].([]any)
		if len(buckets) != 1 || buckets[0].(map[string]any)["objectCount"] != float64(3) || buckets[0].(map[string]any)["classifiableObjectCount"] != float64(2) {
			t.Fatalf("buckets %v", buckets)
		}
	}
	check(owner)

	// The other team's process holds none of it.
	peer.call("macie2", "GET", "/jobs/"+jobID, "", 404)
	if ids := macieJSON(t, peer.call("macie2", "POST", "/findings", `{}`, 200))["findingIds"].([]any); len(ids) != 0 {
		t.Fatalf("the peer team lists %v", ids)
	}
	if buckets := macieJSON(t, peer.call("macie2", "POST", "/datasources/s3", `{}`, 200))["buckets"].([]any); len(buckets) != 1 || buckets[0].(map[string]any)["objectCount"] != float64(1) {
		t.Fatalf("the peer team's buckets %v", buckets)
	}
	peer.call("macie2", "POST", "/jobs", job("peer", "macie-reports"), 404) // the identifier belongs to the owner team

	// A participant is held to its identity policy, evaluated from stored IAM state outside the job's transaction.
	policy := func(document string) {
		t.Helper()
		owner.call("", "PUT", "/_simulator/v1/iam/principals/macie-analyst/policy", document, 200)
	}
	policy(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["macie2:DescribeClassificationJob","macie2:ListFindings"],"Resource":"*"}]}`)
	var session struct{ AccessToken string }
	if err := json.Unmarshal(owner.call("", "POST", "/_simulator/v1/access", `{"Principal":"macie-analyst"}`, 200), &session); err != nil || session.AccessToken == "" {
		t.Fatal("participant has no issued local token", err)
	}
	analyst := owner
	analyst.token = session.AccessToken
	analyst.call("macie2", "GET", "/jobs/"+jobID, "", 200)
	analyst.call("macie2", "POST", "/findings", `{}`, 200)
	for _, denied := range [][3]string{
		{"POST", "/jobs", job("analyst", "macie-reports")}, {"POST", "/jobs/list", `{}`}, {"POST", "/datasources/s3", `{}`},
		{"POST", "/findings/describe", `{"findingIds":["x"]}`}, {"POST", "/custom-data-identifiers/test", `{"regex":"a","sampleText":"a"}`},
	} {
		if body := analyst.call("macie2", denied[0], denied[1], denied[2], 403); strings.Contains(string(body), "macie-reports") {
			t.Fatalf("%s %s discloses a bucket: %s", denied[0], denied[1], body)
		}
	}
	policy(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"macie2:*","Resource":"*"},{"Effect":"Deny","Action":"macie2:TagResource","Resource":"*"}]}`)
	tagged := strings.Replace(job("analyst-tagged", "macie-reports"), `"jobType"`, `"tags":{"team":"blue"},"jobType"`, 1)
	analyst.call("macie2", "POST", "/jobs", tagged, 403)
	second := macieText(macieJSON(t, analyst.call("macie2", "POST", "/jobs", job("analyst", "macie-reports"), 200))["jobId"])
	if jobs := macieJSON(t, analyst.call("macie2", "POST", "/jobs/list", `{}`, 200))["items"].([]any); len(jobs) != 2 {
		t.Fatalf("jobs after a denied tagged create: %v", jobs)
	}
	policy(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"macie2:*","Resource":"*"},{"Effect":"Deny","Action":"macie2:DescribeClassificationJob","Resource":"` + jobARN + `"}]}`)
	analyst.call("macie2", "GET", "/jobs/"+jobID, "", 403)
	analyst.call("macie2", "GET", "/jobs/"+second, "", 200)

	if err := closeOwner(); err != nil {
		t.Fatal(err)
	}
	reopened, closeReopened := openSESDomainClient(t, path, "a")
	defer closeReopened()
	reopened.call("macie2", "GET", "/jobs/"+second, "", 200)
	if ids := macieJSON(t, reopened.call("macie2", "POST", "/findings", `{"findingCriteria":{"criterion":{"classificationDetails.jobId":{"eq":["`+jobID+`"]}}}}`, 200))["findingIds"].([]any); len(ids) != 1 {
		t.Fatalf("findings of the first job after restart: %v", ids)
	}
	// Unbound operations stay unimplemented through the whole server.
	reopened.call("macie2", "PATCH", "/jobs/"+jobID, `{"jobStatus":"CANCELLED"}`, 501)
}

func macieText(value any) string {
	text, _ := value.(string)
	return text
}
