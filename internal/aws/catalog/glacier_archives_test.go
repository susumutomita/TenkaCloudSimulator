package catalog

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
)

const glacierVaultARN = "arn:aws:glacier:us-east-1:000000000000:vaults/"

var glacierOpaqueID = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// glacierData is the deterministic content the botocore vectors were taken from.
func glacierData(n int) []byte {
	data := make([]byte, n)
	for i := range data {
		data[i] = byte(i*7 + i/251)
	}
	return data
}

// glacierDefinitionHash computes a tree hash top-down, unlike the engine: one
// chunk is its SHA-256, and more chunks hash the largest complete left
// subtree together with the rest.
func glacierDefinitionHash(data []byte) [sha256.Size]byte {
	if len(data) <= glacierMiB {
		return sha256.Sum256(data)
	}
	left := glacierMiB
	for left*2 < len(data) {
		left *= 2
	}
	a, b := glacierDefinitionHash(data[:left]), glacierDefinitionHash(data[left:])
	return sha256.Sum256(append(a[:], b[:]...))
}

func glacierHex(sum [sha256.Size]byte) string { return hex.EncodeToString(sum[:]) }

// glacierClient sends signed Glacier requests for one Region.
type glacierClient struct {
	*harness
	region string
}

func (c glacierClient) send(method, path string, body []byte, headers ...string) reply {
	c.t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, "glacier", c.region)
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	return c.do(req)
}

// upload sends an archive the way the SDK does, with both documented hashes.
func (c glacierClient) upload(vault string, body []byte, headers ...string) reply {
	c.t.Helper()
	headers = append([]string{"x-amz-sha256-tree-hash", glacierHex(glacierDefinitionHash(body)), "x-amz-content-sha256", glacierHex(sha256.Sum256(body))}, headers...)
	return c.send("POST", "/-/vaults/"+vault+"/archives", body, headers...)
}

func (c glacierClient) archive(vault string, body []byte, headers ...string) string {
	c.t.Helper()
	r := c.upload(vault, body, headers...)
	expect(c.t, r, 201, "")
	return r.header.Get("x-amz-archive-id")
}

func (c glacierClient) initiate(vault string, parameters map[string]any) reply {
	c.t.Helper()
	body, _ := json.Marshal(parameters)
	return c.send("POST", "/-/vaults/"+vault+"/jobs", body)
}

func (c glacierClient) job(vault string, parameters map[string]any) string {
	c.t.Helper()
	r := c.initiate(vault, parameters)
	expect(c.t, r, 202, "")
	return r.header.Get("x-amz-job-id")
}

func (c glacierClient) vault(name string) {
	c.t.Helper()
	expect(c.t, c.send("PUT", "/-/vaults/"+name, nil), 201, "")
}

func (c glacierClient) count(query string, args ...any) int {
	c.t.Helper()
	var n int
	if err := c.db.QueryRow(query, args...).Scan(&n); err != nil {
		c.t.Fatal(err)
	}
	return n
}

func (c glacierClient) pass(d time.Duration) { c.harness.now = c.harness.now.Add(d) }

func glacierEast(t *testing.T) glacierClient {
	t.Helper()
	return glacierClient{newHarness(t, glacier), "us-east-1"}
}

func TestGlacierTreeHashEqualsBotocoreVectorsAroundChunkBoundaries(t *testing.T) {
	// botocore 1.41.6 botocore.utils.calculate_tree_hash over glacierData(n).
	vectors := map[int]string{
		1:                  "6e340b9cffb37a989ca544e6bb780a2c78901d3fb33738768511a30617afa01d",
		2:                  "2ecd8a6b7d2845546659ad4cf443533cf921b19dc81fa83934e83821b4dfdcb7",
		glacierMiB - 1:     "f026d0087f9ff402b3a63fa604c0f5943093fd9b7a0d1044c57dac59785d4e86",
		glacierMiB:         "07f4465ef6fe98070beaf8d8d01454b5d11f6cd4ff86a139d92cd031b46ddfdc",
		glacierMiB + 1:     "99541925ae307285cfcff8411df09bff987636d574e5e76fe6fd78ca5eea0300",
		2*glacierMiB - 1:   "48e01056da09dfcfc69e72f310c1f943ed5a4b8baffe1000f9daa0c9e3d10164",
		2 * glacierMiB:     "82be157f95369f60dadacc8d4ae2a3329d4e32576d8f81ce069e88bd851701aa",
		2*glacierMiB + 1:   "ca0ccaffa214e8fdcedf496b5a1e5531d5c535a8dc573f0fd61941d40e517df9",
		3 * glacierMiB:     "05c01ef64568b5e02d813a91598f5bc4309da1f087601068503b65375e26101a",
		3*glacierMiB + 100: "2d3caf601743df46d6462c9f4677714de14bafc8aa3e44b10dd29d7057d0113b",
		4*glacierMiB - 1:   "5b7836f940aeac6bf6de2f957721d2a0d928b0ecb69e62f6a74113b7ccb7e0cc",
		4 * glacierMiB:     "691cca4f23eb9b5ddbf45d91900417d56f480bc4e1281384ac30ca432a513abc",
	}
	data := glacierData(4 * glacierMiB)
	for size, want := range vectors {
		if got := glacierTreeHash(data[:size]); got != want || glacierHex(glacierDefinitionHash(data[:size])) != want {
			t.Errorf("tree hash of %d bytes = %s, want %s", size, got, want)
		}
	}
	// Five to seven chunks promote an unpaired digest at different levels.
	long := glacierData(7 * glacierMiB)
	for _, size := range []int{4*glacierMiB + 1, 5 * glacierMiB, 6*glacierMiB - 3, 7 * glacierMiB} {
		if got, want := glacierTreeHash(long[:size]), glacierHex(glacierDefinitionHash(long[:size])); got != want {
			t.Errorf("tree hash of %d bytes = %s, want %s", size, got, want)
		}
	}
}

func TestGlacierRangeAlignmentFollowsTheDocumentedRules(t *testing.T) {
	const mib = glacierMiB
	total := int64(6*mib + 100) // seven chunks, the last one short
	for _, test := range []struct {
		start, end      int64
		megabyte, nodes bool
	}{
		{0, total - 1, true, true},           // the whole data
		{0, mib - 1, true, true},             // one chunk
		{mib, 2*mib - 1, true, true},         // one chunk at an odd index
		{0, 2*mib - 1, true, true},           // two chunks from a multiple of two
		{2 * mib, 4*mib - 1, true, true},     // two chunks from a multiple of two
		{mib, 3*mib - 1, true, false},        // two chunks from an odd index
		{0, 4*mib - 1, true, true},           // four chunks
		{0, 3*mib - 1, true, false},          // three chunks are no node
		{4 * mib, total - 1, true, true},     // the short right subtree
		{6 * mib, total - 1, true, true},     // the last short chunk
		{4 * mib, 6*mib - 1, true, true},     // two chunks inside the right subtree
		{5 * mib, total - 1, true, false},    // to the end, but from an odd index
		{2 * mib, total - 1, true, false},    // to the end, but wider than its start allows
		{0, 6*mib - 1, true, false},          // six chunks are no node
		{1, mib - 1, false, false},           // does not start on a megabyte
		{0, mib - 2, false, false},           // ends inside a chunk
		{0, mib, false, false},               // ends one byte into the next chunk
		{6 * mib, 6*mib + 50, false, false},  // ends inside the last chunk
		{6*mib + 1, total - 1, false, false}, // starts inside the last chunk
		{3 * mib, 4*mib - 1, true, true},     // one chunk
		{4 * mib, 5*mib - 1, true, true},     // one chunk
	} {
		if got := glacierMegabyteAligned(test.start, test.end, total); got != test.megabyte {
			t.Errorf("megabyte aligned %d-%d = %v", test.start, test.end, got)
		}
		if got := glacierTreeHashAligned(test.start, test.end, total); got != test.nodes {
			t.Errorf("tree-hash aligned %d-%d = %v", test.start, test.end, got)
		}
	}
	// Every aligned range hashes to the tree hash of exactly those bytes.
	data := glacierData(int(total))
	whole := glacierTreeHash(data)
	left, right := glacierDefinitionHash(data[:4*mib]), glacierDefinitionHash(data[4*mib:])
	if glacierHex(sha256.Sum256(append(left[:], right[:]...))) != whole {
		t.Fatal("the aligned halves do not combine into the whole tree hash")
	}
}

func TestGlacierUploadArchiveStoresTheBodyAndReturnsTheDocumentedHeaders(t *testing.T) {
	c := glacierEast(t)
	c.vault("v")
	body := append([]byte{0, 255, '\n', ' '}, glacierData(glacierMiB+17)...)
	r := c.upload("v", body, "x-amz-archive-description", "first ~ archive")
	expect(t, r, 201, "")
	id, hash := r.header.Get("x-amz-archive-id"), glacierHex(glacierDefinitionHash(body))
	if len(id) != 138 || !glacierOpaqueID.MatchString(id) || r.header.Get("Location") != "/000000000000/vaults/v/archives/"+id || r.header.Get("x-amz-sha256-tree-hash") != hash {
		t.Fatalf("upload headers %v", r.header)
	}
	// Every upload is a new archive, even with the same bytes; white space alone is an archive.
	again := c.archive("v", body)
	blank := c.archive("v", []byte("\n"))
	if again == id || blank == id || blank == again {
		t.Fatalf("archive IDs repeat: %s %s %s", id, again, blank)
	}
	// The tree hash may be sent in upper case, and the linear hash may be left out.
	upper := c.send("POST", "/000000000000/vaults/v/archives", []byte("abc"), "x-amz-sha256-tree-hash", strings.ToUpper(glacierHex(sha256.Sum256([]byte("abc")))))
	expect(t, upper, 201, "")
	var stored, description string
	var size int
	if err := c.db.QueryRow("SELECT hex(body), description, size FROM aws_glacier_archives WHERE id=? AND vault=?", id, glacierVaultARN+"v").Scan(&stored, &description, &size); err != nil {
		t.Fatal(err)
	}
	if stored != strings.ToUpper(hex.EncodeToString(body)) || description != "first ~ archive" || size != len(body) || c.count("SELECT count(*) FROM aws_glacier_archives") != 4 {
		t.Fatalf("stored archive description %q size %d", description, size)
	}
	// The vault reports its last inventory, so an upload alone changes nothing there.
	vault := c.send("GET", "/-/vaults/v", nil)
	if vault.body["NumberOfArchives"].(json.Number) != "0" || vault.body["LastInventoryDate"] != nil {
		t.Fatalf("vault before any inventory %v", vault.body)
	}
}

func TestGlacierUploadArchiveRefusalsStoreNothing(t *testing.T) {
	c := glacierEast(t)
	c.vault("v")
	body := []byte("archive")
	tree, linear := glacierHex(glacierDefinitionHash(body)), glacierHex(sha256.Sum256(body))
	for _, test := range []struct {
		name, path string
		body       []byte
		headers    []string
		status     int
		code       string
	}{
		{"no tree hash", "/-/vaults/v/archives", body, nil, 400, "MissingParameterValueException"},
		{"tree hash of other bytes", "/-/vaults/v/archives", body, []string{"x-amz-sha256-tree-hash", glacierHex(sha256.Sum256([]byte("other")))}, 400, "InvalidParameterValueException"},
		{"tree hash that is not a hash", "/-/vaults/v/archives", body, []string{"x-amz-sha256-tree-hash", "not-a-hash"}, 400, "InvalidParameterValueException"},
		{"linear hash of other bytes", "/-/vaults/v/archives", body, []string{"x-amz-sha256-tree-hash", tree, "x-amz-content-sha256", glacierHex(sha256.Sum256([]byte("other")))}, 400, "InvalidParameterValueException"},
		{"unsigned payload marker", "/-/vaults/v/archives", body, []string{"x-amz-sha256-tree-hash", tree, "x-amz-content-sha256", "UNSIGNED-PAYLOAD"}, 400, "InvalidParameterValueException"},
		{"empty body", "/-/vaults/v/archives", nil, []string{"x-amz-sha256-tree-hash", glacierHex(sha256.Sum256(nil)), "x-amz-content-sha256", glacierHex(sha256.Sum256(nil))}, 400, "InvalidParameterValueException"},
		{"description of 1025 characters", "/-/vaults/v/archives", body, []string{"x-amz-sha256-tree-hash", tree, "x-amz-content-sha256", linear, "x-amz-archive-description", strings.Repeat("d", 1025)}, 400, "InvalidParameterValueException"},
		{"description with a tab", "/-/vaults/v/archives", body, []string{"x-amz-sha256-tree-hash", tree, "x-amz-archive-description", "a\tb"}, 400, "InvalidParameterValueException"},
		{"description outside ASCII", "/-/vaults/v/archives", body, []string{"x-amz-sha256-tree-hash", tree, "x-amz-archive-description", "café"}, 400, "InvalidParameterValueException"},
		{"description with DEL", "/-/vaults/v/archives", body, []string{"x-amz-sha256-tree-hash", tree, "x-amz-archive-description", "a\x7fb"}, 400, "InvalidParameterValueException"},
		{"another account", "/111111111111/vaults/v/archives", body, []string{"x-amz-sha256-tree-hash", tree}, 400, "InvalidParameterValueException"},
		{"invalid vault name", "/-/vaults/a%20b/archives", body, []string{"x-amz-sha256-tree-hash", tree}, 400, "InvalidParameterValueException"},
		{"vault that does not exist", "/-/vaults/missing/archives", body, []string{"x-amz-sha256-tree-hash", tree, "x-amz-content-sha256", linear}, 404, "ResourceNotFoundException"},
		{"one byte over the archive limit", "/-/vaults/v/archives", make([]byte, glacierArchiveBytes+1), []string{"x-amz-sha256-tree-hash", tree}, 400, "InvalidParameterValueException"},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := c.send("POST", test.path, test.body, test.headers...)
			expect(t, r, test.status, test.code)
			kind := "Client"
			if r.body["code"] != test.code || r.body["type"] != kind || str(r.body["message"]) == "" {
				t.Fatalf("error body %s", r.raw)
			}
			if r.header.Get("x-amz-archive-id") != "" || c.count("SELECT count(*) FROM aws_glacier_archives") != 0 || c.count("SELECT count(*) FROM aws_glacier_vault_writes") != 0 {
				t.Fatal("a refused upload stored an archive or marked the vault as written")
			}
		})
	}
	// The mismatch names the hash the service computed, and the longest description is accepted.
	mismatch := c.send("POST", "/-/vaults/v/archives", body, "x-amz-sha256-tree-hash", strings.Repeat("0", 64))
	if mismatch.body["message"] != "Checksum mismatch: expected "+tree {
		t.Fatalf("mismatch message %s", mismatch.raw)
	}
	expect(t, c.upload("v", body, "x-amz-archive-description", strings.Repeat("~", 1024)), 201, "")
	// A vault that never took an archive can still be deleted after the refusals.
	c.vault("untouched")
	expect(t, c.send("POST", "/-/vaults/untouched/archives", body), 400, "MissingParameterValueException")
	expect(t, c.send("DELETE", "/-/vaults/untouched", nil), 204, "")
}

func TestGlacierSimulatorLimitsRefuseTheNextArchiveOrJob(t *testing.T) {
	c := glacierEast(t)
	c.vault("full")
	for i := 0; i < glacierVaultArchives; i++ {
		c.archive("full", []byte{byte(i)})
	}
	over := c.upload("full", []byte("x"))
	expect(t, over, 400, "InvalidParameterValueException")
	if !strings.Contains(over.raw, "100 archives per vault") || c.count("SELECT count(*) FROM aws_glacier_archives") != glacierVaultArchives {
		t.Fatalf("archive count limit %s", over.raw)
	}
	// Another vault of the Region still has room for archives of the largest size.
	c.vault("large")
	big := glacierData(glacierArchiveBytes)
	for used := glacierVaultArchives; used+len(big) <= glacierRegionBytes; used += len(big) {
		c.archive("large", big)
	}
	// 100 bytes and seven 4 MiB archives leave less than 4 MiB of the 32 MiB.
	room := glacierRegionBytes - glacierVaultArchives - 7*glacierArchiveBytes
	expect(t, c.upload("large", big[:room+1]), 400, "InvalidParameterValueException")
	last := c.archive("large", big[:room-10])
	// Held job output counts against the same total, and an expired job frees it.
	refused := c.initiate("large", map[string]any{"Type": "archive-retrieval", "ArchiveId": last, "Tier": "Expedited"})
	expect(t, refused, 400, "InvalidParameterValueException")
	if !strings.Contains(refused.raw, "32 MiB") || c.count("SELECT count(*) FROM aws_glacier_jobs") != 0 {
		t.Fatalf("job output over the Region total %s", refused.raw)
	}
	small := c.archive("large", []byte("tiny"))
	c.job("large", map[string]any{"Type": "archive-retrieval", "ArchiveId": small, "Tier": "Expedited"})
	// Six bytes are free without the four bytes the job holds, two with them.
	expect(t, c.upload("large", []byte("123456")), 400, "InvalidParameterValueException")
	c.pass(2*time.Second + 24*time.Hour)
	c.archive("large", []byte("123456"))
	expect(t, c.upload("large", []byte("1")), 400, "InvalidParameterValueException")
	// The other Region has its own total.
	tokyo := glacierClient{c.harness, "ap-northeast-1"}
	tokyo.vault("large")
	tokyo.archive("large", big)
}

func TestGlacierVaultHoldsAtMostFiftyJobsUntilTheyExpire(t *testing.T) {
	c := glacierEast(t)
	c.vault("v")
	for i := 0; i < glacierVaultJobs; i++ {
		c.job("v", map[string]any{"Type": "inventory-retrieval"})
	}
	over := c.initiate("v", map[string]any{"Type": "inventory-retrieval"})
	expect(t, over, 400, "InvalidParameterValueException")
	if !strings.Contains(over.raw, "50 jobs per vault") || c.count("SELECT count(*) FROM aws_glacier_jobs") != glacierVaultJobs {
		t.Fatalf("job count limit %s", over.raw)
	}
	c.vault("other")
	c.job("other", map[string]any{"Type": "inventory-retrieval"})
	c.pass(glacierInventoryDelay + 24*time.Hour)
	c.job("v", map[string]any{"Type": "inventory-retrieval"})
	if c.count("SELECT count(*) FROM aws_glacier_jobs") != 1 {
		t.Fatal("expired jobs were kept after a later write")
	}
}

func TestGlacierArchiveRetrievalJobFollowsTheSimulatorClock(t *testing.T) {
	for tier, delay := range map[string]time.Duration{"": 5 * time.Second, "Expedited": 2 * time.Second, "Standard": 5 * time.Second, "Bulk": 10 * time.Second} {
		t.Run("tier "+tier, func(t *testing.T) {
			c := glacierEast(t)
			c.vault("v")
			body := glacierData(glacierMiB + 5)
			archive := c.archive("v", body, "x-amz-archive-description", "kept")
			parameters := map[string]any{"Type": "archive-retrieval", "ArchiveId": archive, "Description": "fetch"}
			want := "Standard"
			if tier != "" {
				parameters["Tier"], want = tier, tier
			}
			started := c.initiate("v", parameters)
			expect(t, started, 202, "")
			id := started.header.Get("x-amz-job-id")
			if len(id) != 92 || !glacierOpaqueID.MatchString(id) || started.header.Get("Location") != "/000000000000/vaults/v/jobs/"+id || started.header.Get("x-amz-job-output-path") != "" {
				t.Fatalf("initiate headers %v", started.header)
			}
			hash := glacierHex(glacierDefinitionHash(body))
			progress := map[string]any{"JobId": id, "JobDescription": "fetch", "Action": "ArchiveRetrieval", "ArchiveId": archive, "VaultARN": glacierVaultARN + "v",
				"CreationDate": "2026-11-06T12:00:00.000Z", "Completed": false, "StatusCode": "InProgress", "StatusMessage": "Operation in progress.",
				"ArchiveSizeInBytes": json.Number(fmt.Sprint(len(body))), "ArchiveSHA256TreeHash": hash, "RetrievalByteRange": fmt.Sprintf("0-%d", len(body)-1), "Tier": want}
			c.pass(delay - time.Millisecond)
			described := c.send("GET", "/-/vaults/v/jobs/"+id, nil)
			expect(t, described, 200, "")
			if fmt.Sprint(described.body) != fmt.Sprint(progress) {
				t.Fatalf("job in progress\n got %v\nwant %v", described.body, progress)
			}
			early := c.send("GET", "/-/vaults/v/jobs/"+id+"/output", nil)
			expect(t, early, 400, "InvalidParameterValueException")
			if early.body["message"] != "The job is not currently available for download: "+id || strings.Contains(early.raw, string(body[:16])) {
				t.Fatalf("output before completion %s", early.raw)
			}
			c.pass(time.Millisecond)
			done := c.send("GET", "/-/vaults/v/jobs/"+id, nil)
			progress["Completed"], progress["StatusCode"], progress["StatusMessage"] = true, "Succeeded", "Succeeded"
			progress["CompletionDate"], progress["SHA256TreeHash"] = c.harness.now.Format(glacierTimeLayout), hash
			if fmt.Sprint(done.body) != fmt.Sprint(progress) {
				t.Fatalf("completed job\n got %v\nwant %v", done.body, progress)
			}
			output := c.send("GET", "/-/vaults/v/jobs/"+id+"/output", nil)
			expect(t, output, 200, "")
			if output.raw != string(body) || output.header.Get("Content-Type") != "application/octet-stream" || output.header.Get("Accept-Ranges") != "bytes" ||
				output.header.Get("x-amz-sha256-tree-hash") != hash || output.header.Get("x-amz-archive-description") != "kept" || output.header.Get("Content-Range") != "" ||
				output.header.Get("Content-Length") != fmt.Sprint(len(body)) {
				t.Fatalf("job output headers %v", output.header)
			}
			// The output is held for 24 hours after completion, then the job is gone.
			c.pass(24*time.Hour - time.Millisecond)
			expect(t, c.send("GET", "/-/vaults/v/jobs/"+id+"/output", nil), 200, "")
			c.pass(time.Millisecond)
			for _, path := range []string{"/-/vaults/v/jobs/" + id, "/-/vaults/v/jobs/" + id + "/output"} {
				gone := c.send("GET", path, nil)
				expect(t, gone, 404, "ResourceNotFoundException")
				if gone.body["message"] != "The job ID was not found: "+id {
					t.Fatalf("expired job %s", gone.raw)
				}
			}
			if list := c.send("GET", "/-/vaults/v/jobs", nil); len(list.body["JobList"].([]any)) != 0 {
				t.Fatalf("expired job is still listed %s", list.raw)
			}
		})
	}
}

func TestGlacierJobOutputRangesReturnAChecksumOnlyWhenTreeHashAligned(t *testing.T) {
	c := glacierEast(t)
	c.vault("v")
	const mib = glacierMiB
	body := glacierData(3*mib + 100)
	archive := c.archive("v", body)
	whole := c.job("v", map[string]any{"Type": "archive-retrieval", "ArchiveId": archive, "Tier": "Expedited"})
	// One megabyte from an even chunk is a node: its hash is known while the job is in progress.
	part := c.job("v", map[string]any{"Type": "archive-retrieval", "ArchiveId": archive, "Tier": "Expedited", "RetrievalByteRange": fmt.Sprintf("%d-%d", 2*mib, 3*mib-1)})
	// From the second megabyte to the end is megabyte aligned, but no node.
	loose := c.job("v", map[string]any{"Type": "archive-retrieval", "ArchiveId": archive, "Tier": "Expedited", "RetrievalByteRange": fmt.Sprintf("%d-%d", mib, len(body)-1)})
	partHash := glacierHex(glacierDefinitionHash(body[2*mib : 3*mib]))
	describedPart, describedLoose := c.send("GET", "/-/vaults/v/jobs/"+part, nil), c.send("GET", "/-/vaults/v/jobs/"+loose, nil)
	if describedPart.body["SHA256TreeHash"] != partHash || describedPart.body["RetrievalByteRange"] != "2097152-3145727" || describedPart.body["StatusCode"] != "InProgress" ||
		describedLoose.body["SHA256TreeHash"] != nil || c.send("GET", "/-/vaults/v/jobs/"+whole, nil).body["SHA256TreeHash"] != nil {
		t.Fatalf("range hashes in progress %v %v", describedPart.body, describedLoose.body)
	}
	c.pass(2 * time.Second)
	if c.send("GET", "/-/vaults/v/jobs/"+loose, nil).body["SHA256TreeHash"] != nil {
		t.Fatal("a range that is not tree-hash aligned gained a hash on completion")
	}
	for _, test := range []struct {
		job, header string
		from, to    int
		checksum    bool
	}{
		{whole, "bytes=0-1048575", 0, mib, true},
		{whole, "bytes=1048576-2097151", mib, 2 * mib, true},
		{whole, "bytes=0-2097151", 0, 2 * mib, true},
		{whole, fmt.Sprintf("bytes=%d-%d", 2*mib, len(body)-1), 2 * mib, len(body), true},
		{whole, fmt.Sprintf("bytes=0-%d", len(body)-1), 0, len(body), true},
		{whole, fmt.Sprintf("bytes=%d-%d", mib, len(body)-1), mib, len(body), false},
		{whole, "bytes=1048576-3145727", mib, 3 * mib, false},
		{whole, "bytes=5-10", 5, 11, false},
		{whole, "bytes=0-0", 0, 1, false},
		{part, "bytes=0-1048575", 2 * mib, 3 * mib, true},
		{part, "bytes=0-9", 2 * mib, 2*mib + 10, false},
		{loose, "bytes=0-1048575", mib, 2 * mib, false},
		{loose, fmt.Sprintf("bytes=0-%d", len(body)-mib-1), mib, len(body), false},
	} {
		r := c.send("GET", "/-/vaults/v/jobs/"+test.job+"/output", nil, "Range", test.header)
		expect(t, r, 206, "")
		slice := body[test.from:test.to]
		total := map[string]int{whole: len(body), part: mib, loose: len(body) - mib}[test.job]
		wantRange := "bytes " + strings.TrimPrefix(test.header, "bytes=") + "/" + fmt.Sprint(total)
		wantSum := ""
		if test.checksum {
			wantSum = glacierHex(glacierDefinitionHash(slice))
		}
		if r.raw != string(slice) || r.header.Get("Content-Range") != wantRange || r.header.Get("x-amz-sha256-tree-hash") != wantSum || r.header.Get("Content-Type") != "application/octet-stream" {
			t.Errorf("%s of %s: range %q checksum %q, want %q %q", test.header, test.job[:8], r.header.Get("Content-Range"), r.header.Get("x-amz-sha256-tree-hash"), wantRange, wantSum)
		}
	}
	// Whole downloads: a checksum for the aligned retrievals, none for the other.
	if got := c.send("GET", "/-/vaults/v/jobs/"+part+"/output", nil); got.status != 200 || got.raw != string(body[2*mib:3*mib]) || got.header.Get("x-amz-sha256-tree-hash") != partHash {
		t.Fatalf("aligned ranged retrieval %d %v", got.status, got.header)
	}
	if got := c.send("GET", "/-/vaults/v/jobs/"+loose+"/output", nil); got.status != 200 || got.raw != string(body[mib:]) || got.header.Get("x-amz-sha256-tree-hash") != "" {
		t.Fatalf("unaligned ranged retrieval %d %v", got.status, got.header)
	}
	for _, header := range []string{"bytes=10-5", fmt.Sprintf("bytes=0-%d", len(body)), "bytes=0-", "bytes=-5", "items=0-1", "bytes=0-1,3-4", "bytes=a-b"} {
		r := c.send("GET", "/-/vaults/v/jobs/"+whole+"/output", nil, "Range", header)
		expect(t, r, 400, "InvalidParameterValueException")
		if r.header.Get("Content-Range") != "" || strings.Contains(r.raw, string(body[:16])) {
			t.Fatalf("refused range %s returned data", header)
		}
	}
	for _, text := range []string{"5-10", "0-1048574", fmt.Sprintf("0-%d", len(body)), "1048576-1048575", "1048577-2097151", "bytes=0-1048575", "0-", "x", ""} {
		r := c.initiate("v", map[string]any{"Type": "archive-retrieval", "ArchiveId": archive, "RetrievalByteRange": text})
		expect(t, r, 400, "InvalidParameterValueException")
	}
	if c.count("SELECT count(*) FROM aws_glacier_jobs") != 3 {
		t.Fatal("a refused byte range created a job")
	}
}

func TestGlacierInventoryJobReturnsTheSnapshotTakenWhenItWasInitiated(t *testing.T) {
	c := glacierEast(t)
	c.vault("v")
	first := c.archive("v", []byte("one"), "x-amz-archive-description", "first <&> \"archive\"")
	c.pass(time.Minute)
	second := c.archive("v", []byte("three"))
	c.pass(time.Minute)
	job := c.job("v", map[string]any{"Type": "inventory-retrieval", "Format": "JSON", "Description": "count"})
	taken := c.harness.now.Format(glacierTimeLayout)
	vault := c.send("GET", "/-/vaults/v", nil)
	if vault.body["NumberOfArchives"].(json.Number) != "2" || vault.body["SizeInBytes"].(json.Number) != "8" || vault.body["LastInventoryDate"] != taken {
		t.Fatalf("vault after the inventory %v", vault.body)
	}
	listed := c.send("GET", "/-/vaults", nil).body["VaultList"].([]any)[0].(map[string]any)
	if listed["NumberOfArchives"].(json.Number) != "2" || listed["LastInventoryDate"] != taken {
		t.Fatalf("listed vault %v", listed)
	}
	progress := map[string]any{"JobId": job, "JobDescription": "count", "Action": "InventoryRetrieval", "VaultARN": glacierVaultARN + "v", "CreationDate": taken,
		"Completed": false, "StatusCode": "InProgress", "StatusMessage": "Operation in progress.", "InventoryRetrievalParameters": map[string]any{"Format": "JSON"}}
	if got := c.send("GET", "/-/vaults/v/jobs/"+job, nil).body; fmt.Sprint(got) != fmt.Sprint(progress) {
		t.Fatalf("inventory job in progress\n got %v\nwant %v", got, progress)
	}
	// A later upload is not part of the inventory this job returns.
	third := c.archive("v", []byte("later"))
	c.pass(glacierInventoryDelay - time.Millisecond)
	expect(t, c.send("GET", "/-/vaults/v/jobs/"+job+"/output", nil), 400, "InvalidParameterValueException")
	c.pass(time.Millisecond)
	want := `{"VaultARN":"` + glacierVaultARN + `v","InventoryDate":"` + taken + `","ArchiveList":[` +
		`{"ArchiveId":"` + first + `","ArchiveDescription":"first <&> \"archive\"","CreationDate":"2026-11-06T12:00:00.000Z","Size":3,"SHA256TreeHash":"` + glacierHex(sha256.Sum256([]byte("one"))) + `"},` +
		`{"ArchiveId":"` + second + `","ArchiveDescription":"","CreationDate":"2026-11-06T12:01:00.000Z","Size":5,"SHA256TreeHash":"` + glacierHex(sha256.Sum256([]byte("three"))) + `"}]}`
	output := c.send("GET", "/-/vaults/v/jobs/"+job+"/output", nil)
	expect(t, output, 200, "")
	if output.raw != want || output.header.Get("Content-Type") != "application/json" || output.header.Get("x-amz-sha256-tree-hash") != "" || output.header.Get("x-amz-archive-description") != "" {
		t.Fatalf("inventory output %v\n got %s\nwant %s", output.header, output.raw, want)
	}
	done := c.send("GET", "/-/vaults/v/jobs/"+job, nil).body
	if done["InventorySizeInBytes"].(json.Number) != json.Number(fmt.Sprint(len(want))) || done["CompletionDate"] != c.harness.now.Format(glacierTimeLayout) || done["Tier"] != nil || done["ArchiveId"] != nil {
		t.Fatalf("completed inventory job %v", done)
	}
	ranged := c.send("GET", "/-/vaults/v/jobs/"+job+"/output", nil, "Range", "bytes=0-11")
	if ranged.status != 206 || ranged.raw != want[:12] || ranged.header.Get("Content-Range") != fmt.Sprintf("bytes 0-11/%d", len(want)) || ranged.header.Get("x-amz-sha256-tree-hash") != "" {
		t.Fatalf("inventory range %d %v %s", ranged.status, ranged.header, ranged.raw)
	}
	// The next inventory after a write has a new date and the third archive.
	next := c.job("v", map[string]any{"Type": "inventory-retrieval"})
	renewed := c.harness.now.Format(glacierTimeLayout)
	if renewed == taken || c.send("GET", "/-/vaults/v", nil).body["LastInventoryDate"] != renewed {
		t.Fatal("an inventory after an upload kept the previous date")
	}
	// Without a write since then, a later job returns the same inventory date.
	c.pass(time.Hour)
	unchanged := c.job("v", map[string]any{"Type": "inventory-retrieval"})
	c.pass(glacierInventoryDelay)
	for _, id := range []string{next, unchanged} {
		var inventory glacierInventory
		if err := json.Unmarshal([]byte(c.send("GET", "/-/vaults/v/jobs/"+id+"/output", nil).raw), &inventory); err != nil {
			t.Fatal(err)
		}
		if inventory.InventoryDate != renewed || len(inventory.ArchiveList) != 3 || inventory.ArchiveList[2].ArchiveId != third {
			t.Fatalf("inventory %+v", inventory)
		}
	}
	if got := c.send("GET", "/-/vaults/v", nil).body; got["LastInventoryDate"] != renewed || got["NumberOfArchives"].(json.Number) != "3" || got["SizeInBytes"].(json.Number) != "13" {
		t.Fatalf("vault after an inventory without writes %v", got)
	}
}

func TestGlacierInitiateJobRefusesParametersItWouldNotActOn(t *testing.T) {
	c := glacierEast(t)
	c.vault("v")
	archive := c.archive("v", []byte("archive"))
	large := c.archive("v", glacierData(2*glacierMiB-1))
	retrieve := func(extra map[string]any) map[string]any {
		out := map[string]any{"Type": "archive-retrieval", "ArchiveId": archive}
		for k, v := range extra {
			out[k] = v
		}
		return out
	}
	inventory := func(extra map[string]any) map[string]any {
		out := map[string]any{"Type": "inventory-retrieval"}
		for k, v := range extra {
			out[k] = v
		}
		return out
	}
	for _, test := range []struct {
		name       string
		parameters map[string]any
		status     int
		code       string
	}{
		{"no Type", map[string]any{"ArchiveId": archive}, 400, "MissingParameterValueException"},
		{"empty Type", map[string]any{"Type": ""}, 400, "InvalidParameterValueException"},
		{"unknown Type", map[string]any{"Type": "archive"}, 400, "InvalidParameterValueException"},
		{"select", map[string]any{"Type": "select", "ArchiveId": archive}, 400, "InvalidParameterValueException"},
		{"retrieval without ArchiveId", map[string]any{"Type": "archive-retrieval"}, 400, "MissingParameterValueException"},
		{"retrieval of an unknown archive", map[string]any{"Type": "archive-retrieval", "ArchiveId": strings.Repeat("a", 138)}, 404, "ResourceNotFoundException"},
		{"unknown Tier", retrieve(map[string]any{"Tier": "Fast"}), 400, "InvalidParameterValueException"},
		{"empty Tier", retrieve(map[string]any{"Tier": ""}), 400, "InvalidParameterValueException"},
		{"retrieval with Format", retrieve(map[string]any{"Format": "JSON"}), 400, "InvalidParameterValueException"},
		{"retrieval with SNSTopic", retrieve(map[string]any{"SNSTopic": "arn:aws:sns:us-east-1:000000000000:t"}), 400, "InvalidParameterValueException"},
		{"retrieval with OutputLocation", retrieve(map[string]any{"OutputLocation": map[string]any{"S3": map[string]any{"BucketName": "b"}}}), 400, "InvalidParameterValueException"},
		{"retrieval with SelectParameters", retrieve(map[string]any{"SelectParameters": map[string]any{"Expression": "select 1"}}), 400, "InvalidParameterValueException"},
		{"retrieval with InventoryRetrievalParameters", retrieve(map[string]any{"InventoryRetrievalParameters": map[string]any{"Limit": "1"}}), 400, "InvalidParameterValueException"},
		{"retrieval range one byte past an unaligned archive end", map[string]any{"Type": "archive-retrieval", "ArchiveId": large, "RetrievalByteRange": fmt.Sprintf("0-%d", 2*glacierMiB-1)}, 400, "InvalidParameterValueException"},
		{"retrieval with a description of 1025 characters", retrieve(map[string]any{"Description": strings.Repeat("d", 1025)}), 400, "InvalidParameterValueException"},
		{"retrieval with a control character in the description", retrieve(map[string]any{"Description": "a\nb"}), 400, "InvalidParameterValueException"},
		{"inventory with ArchiveId", inventory(map[string]any{"ArchiveId": archive}), 400, "InvalidParameterValueException"},
		{"inventory with RetrievalByteRange", inventory(map[string]any{"RetrievalByteRange": "0-1048575"}), 400, "InvalidParameterValueException"},
		{"inventory with Tier", inventory(map[string]any{"Tier": "Standard"}), 400, "InvalidParameterValueException"},
		{"inventory as CSV", inventory(map[string]any{"Format": "CSV"}), 400, "InvalidParameterValueException"},
		{"inventory with a date range", inventory(map[string]any{"InventoryRetrievalParameters": map[string]any{"StartDate": "2026-01-01T00:00:00Z"}}), 400, "InvalidParameterValueException"},
		{"inventory with SNSTopic", inventory(map[string]any{"SNSTopic": "arn:aws:sns:us-east-1:000000000000:t"}), 400, "InvalidParameterValueException"},
		{"member outside the official shape", inventory(map[string]any{"Priority": "high"}), 400, "InvalidParameterValueException"},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := c.initiate("v", test.parameters)
			expect(t, r, test.status, test.code)
			if r.header.Get("x-amz-job-id") != "" || c.count("SELECT count(*) FROM aws_glacier_jobs") != 0 {
				t.Fatal("a refused job was stored")
			}
		})
	}
	// A refused inventory request takes no inventory either.
	if c.send("GET", "/-/vaults/v", nil).body["LastInventoryDate"] != nil || c.count("SELECT count(*) FROM aws_glacier_vault_writes") != 1 {
		t.Fatal("a refused job changed the vault inventory")
	}
	expect(t, c.send("POST", "/-/vaults/v/jobs", nil), 400, "MissingParameterValueException")
	expect(t, c.initiate("missing", inventory(nil)), 404, "ResourceNotFoundException")
	expect(t, c.initiate("v", retrieve(map[string]any{"Description": strings.Repeat("~", 1024), "Tier": "Bulk"})), 202, "")
}

func TestGlacierDeletedArchiveDoesNotChangeJobsAlreadyInitiated(t *testing.T) {
	c := glacierEast(t)
	c.vault("v")
	body := []byte("retrieved before the delete")
	archive := c.archive("v", body)
	completed := c.job("v", map[string]any{"Type": "archive-retrieval", "ArchiveId": archive, "Tier": "Expedited"})
	c.pass(2 * time.Second)
	running := c.job("v", map[string]any{"Type": "archive-retrieval", "ArchiveId": archive, "Tier": "Bulk"})
	expect(t, c.send("DELETE", "/-/vaults/v/archives/"+archive, nil), 204, "")
	if c.count("SELECT count(*) FROM aws_glacier_archives") != 0 {
		t.Fatal("the archive was not deleted")
	}
	// Deleting again, or deleting an ID the vault never held, is not an error.
	expect(t, c.send("DELETE", "/-/vaults/v/archives/"+archive, nil), 204, "")
	expect(t, c.send("DELETE", "/-/vaults/v/archives/never-stored", nil), 204, "")
	expect(t, c.send("DELETE", "/-/vaults/missing/archives/"+archive, nil), 404, "ResourceNotFoundException")
	if got := c.send("GET", "/-/vaults/v/jobs/"+completed+"/output", nil); got.status != 200 || got.raw != string(body) {
		t.Fatalf("completed job after the delete %d %s", got.status, got.raw)
	}
	if got := c.send("GET", "/-/vaults/v/jobs/"+running, nil).body; got["StatusCode"] != "InProgress" {
		t.Fatalf("running job after the delete %v", got)
	}
	c.pass(10 * time.Second)
	if got := c.send("GET", "/-/vaults/v/jobs/"+running+"/output", nil); got.status != 200 || got.raw != string(body) {
		t.Fatalf("job that was running at the delete %d %s", got.status, got.raw)
	}
	refused := c.initiate("v", map[string]any{"Type": "archive-retrieval", "ArchiveId": archive})
	expect(t, refused, 404, "ResourceNotFoundException")
	if refused.body["message"] != "The archive ID was not found: "+archive {
		t.Fatalf("retrieval of a deleted archive %s", refused.raw)
	}
	// An archive of another vault is not in this one.
	c.vault("w")
	foreign := c.archive("w", []byte("elsewhere"))
	expect(t, c.initiate("v", map[string]any{"Type": "archive-retrieval", "ArchiveId": foreign}), 404, "ResourceNotFoundException")
	expect(t, c.send("DELETE", "/-/vaults/v/archives/"+foreign, nil), 204, "")
	if c.count("SELECT count(*) FROM aws_glacier_archives WHERE id=?", foreign) != 1 {
		t.Fatal("a delete in one vault removed an archive of another vault")
	}
}

func TestGlacierDeleteVaultNeedsAnEmptyInventoryAndLeavesNoJobs(t *testing.T) {
	c := glacierEast(t)
	c.vault("v")
	c.vault("keep")
	kept := c.archive("keep", []byte("other vault"))
	keptJob := c.job("keep", map[string]any{"Type": "inventory-retrieval"})
	archive := c.archive("v", []byte("held"))
	refuse := func(reason string) {
		t.Helper()
		r := c.send("DELETE", "/-/vaults/v", nil)
		expect(t, r, 400, "InvalidParameterValueException")
		if !strings.HasPrefix(str(r.body["message"]), "Vault not empty or recently written to: "+glacierVaultARN+"v") || c.send("GET", "/-/vaults/v", nil).status != 200 {
			t.Fatalf("%s: %s", reason, r.raw)
		}
	}
	refuse("a vault holding an archive that was never inventoried")
	c.job("v", map[string]any{"Type": "inventory-retrieval"})
	refuse("a vault whose last inventory lists an archive")
	if c.count("SELECT count(*) FROM aws_glacier_archives WHERE id=?", archive) != 1 {
		t.Fatal("a refused vault delete removed the archive")
	}
	expect(t, c.send("DELETE", "/-/vaults/v/archives/"+archive, nil), 204, "")
	refuse("an empty vault that was written since its last inventory")
	c.job("v", map[string]any{"Type": "inventory-retrieval"})
	if c.count("SELECT count(*) FROM aws_glacier_jobs WHERE vault=?", glacierVaultARN+"v") != 2 {
		t.Fatal("the vault should hold two jobs before it is deleted")
	}
	expect(t, c.send("DELETE", "/-/vaults/v", nil), 204, "")
	if c.count("SELECT count(*) FROM aws_glacier_jobs WHERE vault=?", glacierVaultARN+"v")+c.count("SELECT count(*) FROM aws_glacier_archives WHERE vault=?", glacierVaultARN+"v")+
		c.count("SELECT count(*) FROM aws_glacier_vault_writes WHERE vault=?", glacierVaultARN+"v") != 0 {
		t.Fatal("a deleted vault left jobs, archives or a write marker")
	}
	// The other vault keeps its archive and job, and a new vault of the same name starts empty.
	if c.count("SELECT count(*) FROM aws_glacier_archives WHERE id=?", kept) != 1 || c.send("GET", "/-/vaults/keep/jobs/"+keptJob, nil).status != 200 {
		t.Fatal("deleting one vault changed another vault")
	}
	c.vault("v")
	again := c.send("GET", "/-/vaults/v", nil)
	if again.body["LastInventoryDate"] != nil || again.body["NumberOfArchives"].(json.Number) != "0" || len(c.send("GET", "/-/vaults/v/jobs", nil).body["JobList"].([]any)) != 0 {
		t.Fatalf("recreated vault %v", again.body)
	}
	expect(t, c.send("DELETE", "/-/vaults/v", nil), 204, "")
}

func TestGlacierCreateVaultForAnExistingVaultKeepsItsArchivesJobsAndInventory(t *testing.T) {
	c := glacierEast(t)
	c.vault("v")
	archive := c.archive("v", []byte("kept"), "x-amz-archive-description", "kept archive")
	job := c.job("v", map[string]any{"Type": "inventory-retrieval"})
	before := c.send("GET", "/-/vaults/v", nil).body
	if before["NumberOfArchives"].(json.Number) != "1" || before["SizeInBytes"].(json.Number) != "4" || before["LastInventoryDate"] == nil {
		t.Fatalf("vault after its inventory %v", before)
	}
	later := c.archive("v", []byte("after the inventory"))
	c.pass(time.Hour)
	c.vault("v")
	if after := c.send("GET", "/-/vaults/v", nil).body; fmt.Sprint(after) != fmt.Sprint(before) {
		t.Fatalf("a repeated CreateVault changed the vault\n got %v\nwant %v", after, before)
	}
	if c.count("SELECT count(*) FROM aws_glacier_archives WHERE vault=? AND id IN (?,?)", glacierVaultARN+"v", archive, later) != 2 ||
		c.count("SELECT count(*) FROM aws_glacier_vault_writes WHERE vault=?", glacierVaultARN+"v") != 1 {
		t.Fatal("a repeated CreateVault removed an archive or forgot the write since the last inventory")
	}
	output := c.send("GET", "/-/vaults/v/jobs/"+job+"/output", nil)
	if expect(t, output, 200, ""); !strings.Contains(output.raw, archive) || strings.Contains(output.raw, later) {
		t.Fatalf("inventory job after a repeated CreateVault %s", output.raw)
	}
	// The recreated name is the same vault: it still refuses to be deleted.
	expect(t, c.send("DELETE", "/-/vaults/v", nil), 400, "InvalidParameterValueException")
}

func TestGlacierStorageFaultsFailTheRequestAndKeepEarlierState(t *testing.T) {
	c := glacierEast(t)
	c.vault("fault")
	kept := c.archive("fault", []byte("kept"))
	exec := func(statement string) {
		t.Helper()
		if _, err := c.db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	state := func() string {
		t.Helper()
		var document string
		if err := c.db.QueryRow("SELECT document FROM aws_catalog_resources WHERE arn=?", glacierVaultARN+"fault").Scan(&document); err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(c.count("SELECT count(*) FROM aws_glacier_archives"), c.count("SELECT count(*) FROM aws_glacier_jobs"),
			c.count("SELECT count(*) FROM aws_glacier_vault_writes"), document)
	}
	abort := func(event string) string {
		return "CREATE TRIGGER glacier_fault BEFORE " + event + " BEGIN SELECT RAISE(ABORT,'injected failure'); END"
	}
	upload := func() reply { return c.upload("fault", []byte("new")) }
	remove := func() reply { return c.send("DELETE", "/-/vaults/fault/archives/"+kept, nil) }
	inventory := func() reply { return c.initiate("fault", map[string]any{"Type": "inventory-retrieval"}) }
	retrieve := func() reply {
		return c.initiate("fault", map[string]any{"Type": "archive-retrieval", "ArchiveId": kept})
	}
	jobs := func() reply { return c.send("GET", "/-/vaults/fault/jobs", nil) }
	vault := func() reply { return c.send("DELETE", "/-/vaults/fault", nil) }
	check := func(name, inject, heal string, calls ...func() reply) {
		t.Helper()
		before := state()
		exec(inject)
		for i, call := range calls {
			if r := call(); r.status != 500 || r.header.Get("X-Amzn-ErrorType") != "InternalFailure" || strings.Contains(r.raw, "injected") || strings.Contains(r.raw, "aws_glacier") {
				t.Errorf("%s: call %d returned %d %s", name, i, r.status, r.raw)
			}
		}
		exec(heal)
		if after := state(); after != before {
			t.Errorf("%s: state changed from %s to %s", name, before, after)
		}
	}
	// The vault was written and never inventoried: every step of an upload, an
	// inventory and a retrieval is undone when a later step fails.
	check("archive insert", abort("INSERT ON aws_glacier_archives"), "DROP TRIGGER glacier_fault", upload)
	check("job insert", abort("INSERT ON aws_glacier_jobs"), "DROP TRIGGER glacier_fault", inventory, retrieve)
	check("inventory date", abort("UPDATE ON aws_catalog_resources"), "DROP TRIGGER glacier_fault", inventory)
	check("inventory marker", abort("DELETE ON aws_glacier_vault_writes"), "DROP TRIGGER glacier_fault", inventory)
	job := c.job("fault", map[string]any{"Type": "inventory-retrieval"})
	output := func() reply { return c.send("GET", "/-/vaults/fault/jobs/"+job+"/output", nil) }
	describe := func() reply { return c.send("GET", "/-/vaults/fault/jobs/"+job, nil) }
	// After that inventory the vault has no write marker.
	check("write marker", abort("INSERT ON aws_glacier_vault_writes"), "DROP TRIGGER glacier_fault", upload, remove)
	check("jobs unavailable", "ALTER TABLE aws_glacier_jobs RENAME TO glacier_fault", "ALTER TABLE glacier_fault RENAME TO aws_glacier_jobs",
		upload, inventory, retrieve, jobs, describe, output)
	check("archives unavailable", "ALTER TABLE aws_glacier_archives RENAME TO glacier_fault", "ALTER TABLE glacier_fault RENAME TO aws_glacier_archives",
		upload, remove, inventory, retrieve, vault)
	check("write markers unavailable", "ALTER TABLE aws_glacier_vault_writes RENAME TO glacier_fault", "ALTER TABLE glacier_fault RENAME TO aws_glacier_vault_writes",
		inventory, vault)
	// Every request works again on the restored store.
	c.pass(glacierInventoryDelay)
	if r := output(); r.status != 200 || !strings.Contains(r.raw, kept) {
		t.Fatalf("inventory after the faults %d %s", r.status, r.raw)
	}
	expect(t, remove(), 204, "")
	expect(t, inventory(), 202, "")
	expect(t, vault(), 204, "")
}

func TestGlacierListJobsFiltersAndBindsItsMarker(t *testing.T) {
	c := glacierEast(t)
	c.vault("v")
	c.vault("w")
	archive := c.archive("v", []byte("archive"))
	fast := c.job("v", map[string]any{"Type": "archive-retrieval", "ArchiveId": archive, "Tier": "Expedited"})
	inventory := c.job("v", map[string]any{"Type": "inventory-retrieval"})
	slow := c.job("v", map[string]any{"Type": "archive-retrieval", "ArchiveId": archive, "Tier": "Bulk"})
	c.job("w", map[string]any{"Type": "inventory-retrieval"})
	c.pass(2 * time.Second)
	ids := func(r reply) string {
		t.Helper()
		expect(t, r, 200, "")
		var out []string
		for _, item := range r.body["JobList"].([]any) {
			out = append(out, item.(map[string]any)["JobId"].(string))
		}
		return strings.Join(out, ",")
	}
	list := func(query string) reply { return c.send("GET", "/-/vaults/v/jobs"+query, nil) }
	for query, want := range map[string]string{
		"":                                      fast + "," + inventory + "," + slow,
		"?completed=true":                       fast,
		"?completed=false":                      inventory + "," + slow,
		"?statuscode=Succeeded":                 fast,
		"?statuscode=InProgress":                inventory + "," + slow,
		"?statuscode=Failed":                    "",
		"?statuscode=InProgress&completed=true": "",
		"?limit=50":                             fast + "," + inventory + "," + slow,
	} {
		if got := ids(list(query)); got != want {
			t.Errorf("ListJobs%s = %s, want %s", query, got, want)
		}
	}
	page := list("?limit=2")
	marker := str(page.body["Marker"])
	if ids(page) != fast+","+inventory || marker == "" {
		t.Fatalf("first page %s", page.raw)
	}
	rest := list("?limit=2&marker=" + marker)
	if ids(rest) != slow || rest.body["Marker"] != nil {
		t.Fatalf("second page %s", rest.raw)
	}
	if exact := list("?limit=3"); exact.body["Marker"] != nil {
		t.Fatalf("a full last page returned a marker %s", exact.raw)
	}
	filtered := list("?limit=1&statuscode=InProgress")
	if ids(filtered) != inventory || ids(list("?limit=1&statuscode=InProgress&marker="+str(filtered.body["Marker"]))) != slow {
		t.Fatalf("filtered pages %s", filtered.raw)
	}
	// A marker continues only the vault and filters it was issued for.
	for _, path := range []string{
		"/-/vaults/w/jobs?limit=2&marker=" + marker,
		"/-/vaults/v/jobs?completed=false&marker=" + marker,
		"/-/vaults/v/jobs?statuscode=InProgress&marker=" + marker,
		"/-/vaults/v/jobs?marker=" + str(filtered.body["Marker"]),
		"/-/vaults/v/jobs?marker=" + strings.Repeat("0", 32),
		"/-/vaults/v/jobs?marker=short",
	} {
		expect(t, c.send("GET", path, nil), 400, "InvalidParameterValueException")
	}
	tokyo := glacierClient{c.harness, "ap-northeast-1"}
	tokyo.vault("v")
	expect(t, tokyo.send("GET", "/-/vaults/v/jobs?marker="+marker, nil), 400, "InvalidParameterValueException")
	for _, query := range []string{"?limit=0", "?limit=51", "?limit=two", "?limit=+2", "?limit=02", "?completed=yes", "?statuscode=succeeded"} {
		expect(t, list(query), 400, "InvalidParameterValueException")
	}
	if invalid := list("?statuscode=finished"); invalid.body["message"] != "The job status code is not valid: finished" {
		t.Fatalf("invalid status code %s", invalid.raw)
	}
	expect(t, c.send("GET", "/-/vaults/missing/jobs", nil), 404, "ResourceNotFoundException")
	expect(t, c.send("GET", "/-/vaults/v/jobs/"+strings.Repeat("j", 92), nil), 404, "ResourceNotFoundException")
	expect(t, c.send("GET", "/-/vaults/w/jobs/"+fast, nil), 404, "ResourceNotFoundException")
	expect(t, c.send("GET", "/-/vaults/w/jobs/"+fast+"/output", nil), 404, "ResourceNotFoundException")
	expect(t, c.send("GET", "/-/vaults/missing/jobs/"+fast, nil), 404, "ResourceNotFoundException")
	expect(t, c.send("GET", "/-/vaults/missing/jobs/"+fast+"/output", nil), 404, "ResourceNotFoundException")
}

func TestGlacierBytesPerHourPolicyLimitsStandardRetrievals(t *testing.T) {
	c := glacierEast(t)
	c.vault("v")
	archive := c.archive("v", glacierData(600))
	policy := func(rule map[string]any) reply {
		body, _ := json.Marshal(map[string]any{"Policy": map[string]any{"Rules": []any{rule}}})
		return c.send("PUT", "/-/policies/data-retrieval", body)
	}
	standard := map[string]any{"Type": "archive-retrieval", "ArchiveId": archive}
	// A retrieval before the policy exists still counts toward the last hour.
	c.job("v", standard)
	expect(t, policy(map[string]any{"Strategy": "BytesPerHour", "BytesPerHour": 0}), 400, "InvalidParameterValueException")
	expect(t, policy(map[string]any{"Strategy": "BytesPerHour", "BytesPerHour": 1200}), 204, "")
	c.pass(30 * time.Minute)
	c.job("v", standard)
	refused := c.initiate("v", standard)
	expect(t, refused, 400, "PolicyEnforcedException")
	if refused.body["code"] != "PolicyEnforcedException" || c.count("SELECT count(*) FROM aws_glacier_jobs") != 2 {
		t.Fatalf("policy refusal %s", refused.raw)
	}
	// Other tiers, inventories and the other Region are not limited by this policy.
	for _, tier := range []string{"Expedited", "Bulk"} {
		c.job("v", map[string]any{"Type": "archive-retrieval", "ArchiveId": archive, "Tier": tier})
	}
	c.job("v", map[string]any{"Type": "inventory-retrieval"})
	tokyo := glacierClient{c.harness, "ap-northeast-1"}
	tokyo.vault("v")
	elsewhere := tokyo.archive("v", glacierData(5000))
	tokyo.job("v", map[string]any{"Type": "archive-retrieval", "ArchiveId": elsewhere})
	expect(t, c.initiate("v", standard), 400, "PolicyEnforcedException")
	// The first retrieval leaves the hour: 600 bytes are free again, not 1200.
	c.pass(30 * time.Minute)
	c.job("v", standard)
	expect(t, c.initiate("v", standard), 400, "PolicyEnforcedException")
	// FreeTier and None limit nothing.
	for _, strategy := range []string{"FreeTier", "None"} {
		expect(t, policy(map[string]any{"Strategy": strategy}), 204, "")
		c.job("v", standard)
	}
}

func TestGlacierArchivesAndJobsStayInTheirRegion(t *testing.T) {
	c := glacierEast(t)
	tokyo := glacierClient{c.harness, "ap-northeast-1"}
	c.vault("shared")
	archive := c.archive("shared", []byte("virginia"))
	job := c.job("shared", map[string]any{"Type": "inventory-retrieval"})
	// The other Region has no such vault, and after creating one of the same name, none of its content.
	expect(t, tokyo.upload("shared", []byte("tokyo")), 404, "ResourceNotFoundException")
	expect(t, tokyo.send("GET", "/-/vaults/shared/jobs", nil), 404, "ResourceNotFoundException")
	tokyo.vault("shared")
	expect(t, tokyo.initiate("shared", map[string]any{"Type": "archive-retrieval", "ArchiveId": archive}), 404, "ResourceNotFoundException")
	expect(t, tokyo.send("GET", "/-/vaults/shared/jobs/"+job, nil), 404, "ResourceNotFoundException")
	expect(t, tokyo.send("DELETE", "/-/vaults/shared/archives/"+archive, nil), 204, "")
	if got := tokyo.send("GET", "/-/vaults/shared/jobs", nil); len(got.body["JobList"].([]any)) != 0 {
		t.Fatalf("the other Region lists jobs %s", got.raw)
	}
	other := tokyo.archive("shared", []byte("tokyo"))
	tokyo.job("shared", map[string]any{"Type": "inventory-retrieval"})
	if tokyo.send("GET", "/-/vaults/shared", nil).body["NumberOfArchives"].(json.Number) != "1" || c.send("GET", "/-/vaults/shared", nil).body["NumberOfArchives"].(json.Number) != "1" {
		t.Fatal("each Region should report its own one archive")
	}
	if c.count("SELECT count(*) FROM aws_glacier_archives WHERE id=? AND region='us-east-1'", archive) != 1 || c.count("SELECT count(*) FROM aws_glacier_archives WHERE id=? AND region='ap-northeast-1'", other) != 1 {
		t.Fatal("archives are not stored under their own Region")
	}
	// Emptying and deleting the vault in one Region leaves the other untouched.
	expect(t, tokyo.send("DELETE", "/-/vaults/shared/archives/"+other, nil), 204, "")
	tokyo.job("shared", map[string]any{"Type": "inventory-retrieval"})
	expect(t, tokyo.send("DELETE", "/-/vaults/shared", nil), 204, "")
	if c.count("SELECT count(*) FROM aws_glacier_archives") != 1 || c.count("SELECT count(*) FROM aws_glacier_jobs") != 1 || c.send("GET", "/-/vaults/shared/jobs/"+job, nil).status != 200 {
		t.Fatal("deleting the vault in one Region changed the other Region")
	}
}

func TestGlacierArchivesJobsAndMarkersSurviveARestart(t *testing.T) {
	c := glacierEast(t)
	c.vault("v")
	body := glacierData(glacierMiB + 3)
	archive := c.archive("v", body, "x-amz-archive-description", "persisted")
	done := c.job("v", map[string]any{"Type": "archive-retrieval", "ArchiveId": archive, "Tier": "Expedited"})
	inventory := c.job("v", map[string]any{"Type": "inventory-retrieval"})
	marker := str(c.send("GET", "/-/vaults/v/jobs?limit=1", nil).body["Marker"])
	c.pass(2 * time.Second)
	restarted, err := New(c.db, c.engine.cfg, []*Service{glacier})
	if err != nil {
		t.Fatal(err)
	}
	c.engine = restarted
	if got := c.send("GET", "/-/vaults/v/jobs/"+done+"/output", nil); got.status != 200 || got.raw != string(body) || got.header.Get("x-amz-archive-description") != "persisted" {
		t.Fatalf("job output after restart %d %v", got.status, got.header)
	}
	if got := c.send("GET", "/-/vaults/v/jobs/"+inventory, nil).body; got["StatusCode"] != "InProgress" {
		t.Fatalf("inventory job after restart %v", got)
	}
	page := c.send("GET", "/-/vaults/v/jobs?limit=1&marker="+marker, nil)
	expect(t, page, 200, "")
	if list := page.body["JobList"].([]any); len(list) != 1 || list[0].(map[string]any)["JobId"] != inventory {
		t.Fatalf("marker after restart %s", page.raw)
	}
	again := c.job("v", map[string]any{"Type": "archive-retrieval", "ArchiveId": archive, "Tier": "Expedited"})
	c.pass(2 * time.Second)
	if got := c.send("GET", "/-/vaults/v/jobs/"+again+"/output", nil); got.raw != string(body) {
		t.Fatal("the archive bytes did not survive the restart")
	}
	if got := c.send("GET", "/-/vaults/v", nil).body; got["NumberOfArchives"].(json.Number) != "1" || got["SizeInBytes"].(json.Number) != json.Number(fmt.Sprint(len(body))) {
		t.Fatalf("vault inventory after restart %v", got)
	}
}

func TestGlacierEngineDoesNotStartWhenAnArchiveTableCannotBeCreated(t *testing.T) {
	c := glacierEast(t)
	c.vault("v")
	// An index that carries the table's name blocks CREATE TABLE IF NOT EXISTS.
	if _, err := c.db.Exec("DROP TABLE aws_glacier_vault_writes; CREATE INDEX aws_glacier_vault_writes ON aws_glacier_jobs(created_ms)"); err != nil {
		t.Fatal(err)
	}
	if engine, err := New(c.db, c.engine.cfg, []*Service{glacier}); err == nil || engine != nil {
		t.Fatal("an engine started without the table that records vault writes")
	}
}

func TestGlacierAuthorizesEachOperationOnTheVaultBeforeDisclosure(t *testing.T) {
	c := glacierEast(t)
	c.vault("v")
	body := []byte("secret archive bytes")
	archive := c.archive("v", body, "x-amz-archive-description", "secret description")
	job := c.job("v", map[string]any{"Type": "archive-retrieval", "ArchiveId": archive, "Tier": "Expedited"})
	c.pass(2 * time.Second)
	parameters, _ := json.Marshal(map[string]any{"Type": "inventory-retrieval"})
	tree := glacierHex(sha256.Sum256(body))
	snapshot := func() string {
		return fmt.Sprint(c.count("SELECT count(*) FROM aws_glacier_archives"), c.count("SELECT count(*) FROM aws_glacier_jobs"),
			c.count("SELECT count(*) FROM aws_glacier_vault_writes"), c.count("SELECT sum(generation) FROM aws_catalog_resources"))
	}
	before := snapshot()
	for _, test := range []struct {
		action, method, path string
		body                 []byte
		allowed              int
	}{
		{"UploadArchive", "POST", "/-/vaults/%s/archives", body, 201},
		{"DeleteArchive", "DELETE", "/-/vaults/%s/archives/" + archive, nil, 204},
		{"InitiateJob", "POST", "/-/vaults/%s/jobs", parameters, 202},
		{"DescribeJob", "GET", "/-/vaults/%s/jobs/" + job, nil, 200},
		{"ListJobs", "GET", "/-/vaults/%s/jobs", nil, 200},
		{"GetJobOutput", "GET", "/-/vaults/%s/jobs/" + job + "/output", nil, 200},
		{"DeleteVault", "DELETE", "/-/vaults/%s", nil, 400},
	} {
		t.Run(test.action, func(t *testing.T) {
			// The same refusal for an existing and a missing vault discloses neither.
			for _, vault := range []string{"v", "absent"} {
				key := "glacier:" + test.action + " " + glacierVaultARN + vault
				c.policy.deny[key] = true
				c.policy.calls = nil
				r := c.send(test.method, fmt.Sprintf(test.path, vault), test.body, "x-amz-sha256-tree-hash", tree)
				delete(c.policy.deny, key)
				expect(t, r, 403, "AccessDeniedException")
				if r.header.Get("X-Simulator-IAM-Decision") != "explicit-deny" || len(c.policy.calls) != 1 || c.policy.calls[0] != "simulator-admin "+key {
					t.Fatalf("decision %q after %v", r.header.Get("X-Simulator-IAM-Decision"), c.policy.calls)
				}
				for _, secret := range []string{string(body), "secret description", archive, job, "x-amz-archive-id", "Vault not found"} {
					if strings.Contains(r.raw, secret) || strings.Contains(fmt.Sprint(r.header), secret) {
						t.Fatalf("denied %s disclosed %q: %s %v", test.action, secret, r.raw, r.header)
					}
				}
			}
			if after := snapshot(); after != before {
				t.Fatalf("denied %s changed state: %s, want %s", test.action, after, before)
			}
		})
	}
	// Allowed calls are evaluated for the same action and vault ARN.
	c.policy.calls = nil
	expect(t, c.send("GET", "/000000000000/vaults/v/jobs/"+job+"/output", nil), 200, "")
	if len(c.policy.calls) != 1 || c.policy.calls[0] != "simulator-admin glacier:GetJobOutput "+glacierVaultARN+"v" {
		t.Fatalf("authorization calls %v", c.policy.calls)
	}
	// Another principal is evaluated as itself.
	c.policy.calls = nil
	expect(t, c.send("GET", "/-/vaults/v/jobs", nil, "X-Simulator-Principal", "participant"), 200, "")
	if len(c.policy.calls) != 1 || c.policy.calls[0] != "participant glacier:ListJobs "+glacierVaultARN+"v" {
		t.Fatalf("authorization calls %v", c.policy.calls)
	}
	// An unavailable policy decision fails closed without an answer.
	c.policy.err = fmt.Errorf("policy store unavailable")
	failed := c.send("GET", "/-/vaults/v/jobs/"+job+"/output", nil)
	c.policy.err = nil
	if failed.status != 500 || strings.Contains(failed.raw, string(body)) {
		t.Fatalf("unavailable policy %d %s", failed.status, failed.raw)
	}
}

func TestGlacierOperationsOutsideTheWorkflowStayUnimplemented(t *testing.T) {
	c := glacierEast(t)
	c.vault("v")
	for _, test := range []struct{ method, path string }{
		{"POST", "/-/vaults/v/multipart-uploads"},
		{"GET", "/-/vaults/v/multipart-uploads"},
		{"PUT", "/-/vaults/v/multipart-uploads/upload"},
		{"GET", "/-/vaults/v/multipart-uploads/upload"},
		{"POST", "/-/vaults/v/multipart-uploads/upload"},
		{"DELETE", "/-/vaults/v/multipart-uploads/upload"},
		{"POST", "/-/vaults/v/tags?operation=add"},
		{"POST", "/-/vaults/v/tags?operation=remove"},
		{"GET", "/-/vaults/v/tags"},
		{"POST", "/-/vaults/v/lock-policy"},
		{"GET", "/-/vaults/v/lock-policy"},
		{"DELETE", "/-/vaults/v/lock-policy"},
		{"POST", "/-/vaults/v/lock-policy/lock"},
		{"PUT", "/-/vaults/v/access-policy"},
		{"GET", "/-/vaults/v/access-policy"},
		{"DELETE", "/-/vaults/v/access-policy"},
		{"PUT", "/-/vaults/v/notification-configuration"},
		{"GET", "/-/vaults/v/notification-configuration"},
		{"DELETE", "/-/vaults/v/notification-configuration"},
		{"GET", "/-/provisioned-capacity"},
		{"POST", "/-/provisioned-capacity"},
	} {
		expect(t, c.send(test.method, test.path, nil), 501, "UnknownOperationException")
	}
	if len(c.binding("glacier").model.Routes) != 33 || len(c.binding("glacier").ops) != 12 {
		t.Fatalf("glacier binds %d of %d official operations", len(c.binding("glacier").ops), len(c.binding("glacier").model.Routes))
	}
}

func TestGlacierDeleteArchiveOfAnArchiveThatWasNeverStoredLeavesTheInventoryCurrent(t *testing.T) {
	c := glacierEast(t)
	c.vault("v")
	c.job("v", map[string]any{"Type": "inventory-retrieval"})
	c.pass(time.Minute)
	expect(t, c.send("DELETE", "/-/vaults/v/archives/"+strings.Repeat("a", 138), nil), 204, "")
	if c.count("SELECT count(*) FROM aws_glacier_vault_writes") != 0 {
		t.Fatal("deleting an archive that was never stored marked the vault as written")
	}
	expect(t, c.send("DELETE", "/-/vaults/v", nil), 204, "")
}
