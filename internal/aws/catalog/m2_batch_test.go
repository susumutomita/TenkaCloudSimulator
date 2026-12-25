package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/mainframe"
)

const m2Doubles = `
       IDENTIFICATION DIVISION.
       PROGRAM-ID. DOUBLES.
       ENVIRONMENT DIVISION.
       INPUT-OUTPUT SECTION.
       FILE-CONTROL.
           SELECT AMOUNTS ASSIGN TO INFILE.
           SELECT RESULTS ASSIGN TO OUTFILE.
       DATA DIVISION.
       FILE SECTION.
       FD  AMOUNTS.
           COPY AMOUNT.
       FD  RESULTS.
       01  RESULT-RECORD              PIC 9(6).
       WORKING-STORAGE SECTION.
       01  WS-END                     PIC X VALUE "N".
       PROCEDURE DIVISION.
           OPEN INPUT AMOUNTS OUTPUT RESULTS
           PERFORM UNTIL WS-END = "Y"
               READ AMOUNTS
                   AT END MOVE "Y" TO WS-END
                   NOT AT END
                       COMPUTE RESULT-RECORD = AMOUNT-VALUE * 2
                       WRITE RESULT-RECORD
               END-READ
           END-PERFORM
           CLOSE AMOUNTS RESULTS
           DISPLAY "DOUBLED"
           STOP RUN.
`

// in.dat has the amounts 1, 20 and 300 in five digits, and the job doubles them.
const m2Doubled = "000002000040000600"

const m2DoublesJob = `//DOUBLES  JOB (ACCT),'DOUBLES',CLASS=B
//RUN      EXEC PGM=TWICE
//INFILE   DD DSN=DEMO.IN,DISP=SHR
//OUTFILE  DD DSN=&OUT,DISP=(NEW,CATLG),DCB=(RECFM=FB,LRECL=6)
//SYSOUT   DD SYSOUT=*
`

const m2BatchDefinition = `{"template-version":"2.0",
 "source-locations":[{"source-id":"s3-source","source-type":"s3","properties":{"s3-bucket":"batch-bucket","s3-key-prefix":"v1"}}],
 "definition":{"listeners":[{"port":5101,"type":"tn3270"}],
  "batch-settings":{"initiators":[{"classes":["A","B"],"description":"default"}],"jcl-file-location":"${s3-source}/jcl",
   "program-path":"/m2/mount/libs/loadlib:${s3-source}/cobol","aliases":[{"alias":"TWICE","program":"DOUBLES"}]}}}`

// m2BatchHarness has a local S3 and a log that the test looks into.
type m2BatchHarness struct {
	*m2Harness
	objects  map[string]string
	log      []string
	app, env string
}

func newM2BatchHarness(t *testing.T) *m2BatchHarness {
	h := &m2BatchHarness{m2Harness: newM2Harness(t), objects: map[string]string{
		"v1/jcl/doubles.jcl": m2DoublesJob, "v1/cobol/doubles.cbl": m2Doubles,
		"v1/cobol/amount.cpy": "       01  AMOUNT-RECORD.\n           05  AMOUNT-VALUE  PIC 9(5).\n",
		"in.dat":              "000010002000300", "in.txt": "00001\r\n2\n",
	}}
	h.engine.cfg.MainframeS3 = MainframeObjects{
		List: func(_ context.Context, _ *sql.Tx, _, bucket, key string, maxObjects, maxBytes int) (found []ComprehendS3Object, _ error) {
			for name, data := range h.objects {
				if rest, below := strings.CutPrefix(name, key); bucket == "batch-bucket" && below && (rest == "" || strings.HasSuffix(key, "/") && !strings.Contains(rest, "/")) {
					found = append(found, ComprehendS3Object{Key: name, Data: []byte(data)})
				}
			}
			if len(found) == 0 || len(found) > maxObjects {
				return nil, &ObjectRefusal{Message: fmt.Sprintf("%d objects at %s", len(found), key)}
			}
			return found, nil
		},
		Write: func(_ context.Context, _ *sql.Tx, _, bucket, key, _ string, data []byte) error {
			if bucket != "batch-bucket" {
				return &ObjectRefusal{Message: "no bucket"}
			}
			h.objects[key] = string(data)
			return nil
		},
	}
	h.engine.cfg.ContainerLog = func(_ context.Context, _ *sql.Tx, to ContainerLog) error {
		h.log = append(append(h.log, to.Group+" "+to.Stream), to.Messages...)
		return nil
	}
	h.env = str(h.ok("POST", "/environments", m2Env("batch"))["environmentId"])
	h.app = "/applications/" + str(h.ok("POST", "/applications", h.definition("doubles", m2BatchDefinition))["applicationId"])
	return h
}

func (h *m2BatchHarness) definition(name, content string) map[string]any {
	return map[string]any{"name": name, "engineType": "microfocus", "definition": map[string]any{"content": content}}
}

func (h *m2BatchHarness) deploy(version int) string {
	return str(h.ok("POST", h.app+"/deployments", map[string]any{"environmentId": h.env, "applicationVersion": version, "clientToken": fmt.Sprint("deploy-", version)})["deploymentId"])
}

func m2Set(name, format, object string) map[string]any {
	return map[string]any{"importConfig": map[string]any{"dataSets": []any{map[string]any{"externalLocation": map[string]any{"s3Location": "s3://batch-bucket/" + object},
		"dataSet": map[string]any{"datasetName": name, "recordLength": map[string]any{"min": 5, "max": 5}, "datasetOrg": map[string]any{"ps": map[string]any{"format": format, "encoding": "A"}}}}}}}
}

func m2Job(file string, parameters map[string]any) map[string]any {
	job := map[string]any{"batchJobIdentifier": map[string]any{"fileBatchJobIdentifier": map[string]any{"fileName": file}}}
	if parameters != nil {
		job["jobParams"] = parameters
	}
	return job
}

func (h *m2BatchHarness) submit(output string) string {
	h.t.Helper()
	return str(h.ok("POST", h.app+"/batch-job", m2Job("doubles.jcl", map[string]any{"out": output}))["executionId"])
}

func (h *m2BatchHarness) work() {
	h.t.Helper()
	if worked, err := h.engine.runMainframeJob(context.Background()); err != nil || !worked {
		h.t.Fatalf("worked %v, %v", worked, err)
	}
}

func (h *m2BatchHarness) execution(id string) map[string]any {
	h.t.Helper()
	return h.ok("GET", h.app+"/batch-job-executions/"+id, nil)
}

func TestM2BatchJobFromDeploymentToExport(t *testing.T) {
	h := newM2BatchHarness(t)
	deployment := h.deploy(1)
	if again := h.deploy(1); again != deployment {
		t.Fatalf("the client token made %s and %s", deployment, again)
	}
	if got := h.ok("GET", h.app, nil); got["status"] != "Ready" || got["environmentId"] != h.env || fmt.Sprint(got["deployedVersion"].(map[string]any)["applicationVersion"]) != "1" {
		t.Fatalf("deployed %v", got)
	}
	if got := h.ok("GET", h.app+"/deployments/"+deployment, nil); got["status"] != "Succeeded" {
		t.Fatalf("deployment %v", got)
	}
	if got := h.ok("GET", "/applications?environmentId="+h.env, nil)["applications"].([]any); len(got) != 1 || got[0].(map[string]any)["deploymentStatus"] != "Deployed" {
		t.Fatalf("applications of the environment %v", got)
	}
	h.ok("POST", h.app+"/dataset-import-task", m2Set("DEMO.IN", "FB", "in.dat"))
	lines := h.ok("POST", h.app+"/dataset-import-task", m2Set("DEMO.LINES", "LSEQ", "in.txt"))
	if got := h.ok("GET", h.app+"/dataset-import-tasks/"+str(lines["taskId"]), nil); got["status"] != "Completed" {
		t.Fatalf("import %v", got)
	}
	h.ok("POST", h.app+"/start", nil)

	id := h.submit("DEMO.OUT")
	if got := h.execution(id); got["status"] != "Submitting" || got["jobName"] != "DOUBLES" || got["returnCode"] != nil {
		t.Fatalf("submitted %v", got)
	}
	// What the version was created with runs, not what is in the bucket now.
	h.objects["v1/cobol/doubles.cbl"] = "changed"
	h.now = h.now.Add(time.Minute)
	h.work()
	if got := h.execution(id); got["status"] != "Succeeded" || got["returnCode"] != "0" || fmt.Sprint(got["endTime"]) != m2Seconds(h.now) {
		t.Fatalf("ended %v\n%s", got, strings.Join(h.log, "\n"))
	}
	if !slices.Contains(h.log, "DOUBLED") || h.log[0] != "/aws/m2/"+strings.TrimPrefix(h.app, "/applications/")+"/BatchJobLogs DOUBLES/"+id {
		t.Fatalf("log %q", h.log)
	}
	h.ok("POST", h.app+"/dataset-export-task", map[string]any{"exportConfig": map[string]any{"dataSets": []any{
		map[string]any{"datasetName": "DEMO.OUT", "externalLocation": map[string]any{"s3Location": "s3://batch-bucket/out/"}},
		map[string]any{"datasetName": "DEMO.LINES", "externalLocation": map[string]any{"s3Location": "s3://batch-bucket/lines"}}}}})
	if h.objects["out/DEMO.OUT"] != m2Doubled || h.objects["lines"] != "000012    " {
		t.Fatalf("exported %q and %q", h.objects["out/DEMO.OUT"], h.objects["lines"])
	}
	if got := h.ok("GET", h.app+"/datasets/DEMO.OUT", nil); fmt.Sprintf("%v %v", got["recordLength"], got["fileSize"]) != "6 18" {
		t.Fatalf("details %v", got)
	}
	if got := h.ok("GET", h.app+"/datasets?nameFilter=DEMO.%25*T&maxResults=1", nil); len(got["dataSets"].([]any)) != 1 || got["nextToken"] != nil || got["dataSets"].([]any)[0].(map[string]any)["dataSetName"] != "DEMO.OUT" {
		t.Fatalf("filtered %v", got)
	}

	// The data set exists already, so the second job fails and the page has it first.
	h.now = h.now.Add(time.Minute)
	second := h.submit("DEMO.OUT")
	h.work()
	page := h.ok("GET", h.app+"/batch-job-executions?maxResults=1", nil)
	if newest := page["batchJobExecutions"].([]any)[0].(map[string]any); newest["executionId"] != second || newest["status"] != "Failed" || page["nextToken"] == nil {
		t.Fatalf("page %v", page)
	}
	for query, want := range map[string]string{"nextToken=" + str(page["nextToken"]): id, "status=Succeeded": id, "executionIds=" + second: second,
		"startedAfter=2026-11-06T12:01:30Z": second, "startedBefore=2026-11-06T12:01:30Z": id} {
		if got := h.ok("GET", h.app+"/batch-job-executions?"+query, nil)["batchJobExecutions"].([]any); len(got) != 1 || got[0].(map[string]any)["executionId"] != want {
			t.Errorf("%s: %v", query, got)
		}
	}

	// A running application and an environment in use are not deleted.
	expect(t, h.call("DELETE", h.app, nil), 409, "ConflictException")
	h.ok("POST", h.app+"/stop", nil)
	expect(t, h.call("DELETE", "/environments/"+h.env, nil), 409, "ConflictException")
	h.ok("DELETE", h.app+"/environment/"+h.env, nil)
	if got := h.ok("GET", "/applications", nil)["applications"].([]any)[0].(map[string]any); got["status"] != "Created" || got["deploymentStatus"] != nil {
		t.Fatalf("application without an environment %v", got)
	}
	h.ok("DELETE", "/environments/"+h.env, nil)
	h.ok("DELETE", h.app, nil)
	for _, table := range []string{"aws_m2_sources", "aws_m2_history", "aws_m2_data_sets"} {
		if left := h.count(table, "1"); left != 0 {
			t.Errorf("%s has %d rows of a deleted application", table, left)
		}
	}
}

func TestM2BatchRequestsAreRefusedWithoutAChange(t *testing.T) {
	h := newM2BatchHarness(t)
	h.objects["v1/jcl/class.jcl"] = strings.Replace(m2DoublesJob, "CLASS=B", "CLASS=Z", 1)
	h.objects["v1/jcl/proc.jcl"] = strings.Replace(m2DoublesJob, "PGM=TWICE", "MYPROC", 1)
	h.objects["bad/jcl/a.jcl"], h.objects["bad/cobol/a.cbl"] = m2DoublesJob, strings.Replace(h.objects["v1/cobol/doubles.cbl"], `DISPLAY "DOUBLED"`, `CALL "OTHER"`, 1)
	h.objects["bad/cobol/amount.cpy"], h.objects["odd.dat"] = h.objects["v1/cobol/amount.cpy"], "1234567"
	h.ok("PATCH", h.app, map[string]any{"currentApplicationVersion": 1, "definition": map[string]any{"content": m2BatchDefinition}})
	plain := "/applications/" + str(h.ok("POST", "/applications", m2App("plain"))["applicationId"])
	start := func(change func(map[string]any)) map[string]any {
		job := m2Job("doubles.jcl", nil)
		change(job)
		return job
	}
	refusals := func(state string, cases map[string]struct {
		method, path string
		input        map[string]any
		status       int
		says         string
	}) {
		for name, test := range cases {
			t.Run(state+" "+name, func(t *testing.T) {
				codes := map[int]string{400: "ValidationException", 404: "ResourceNotFoundException", 409: "ConflictException"}
				before := fmt.Sprint(h.count("aws_m2_history", "1"), h.count("aws_m2_data_sets", "1"), h.count("aws_m2_application_versions", "1"), h.ok("GET", h.app, nil))
				r := h.call(test.method, test.path, test.input)
				expect(t, r, test.status, codes[test.status])
				if !strings.Contains(r.raw, test.says) {
					t.Errorf("the message %s lacks %q", r.raw, test.says)
				}
				if after := fmt.Sprint(h.count("aws_m2_history", "1"), h.count("aws_m2_data_sets", "1"), h.count("aws_m2_application_versions", "1"), h.ok("GET", h.app, nil)); after != before {
					t.Errorf("changed %s to %s", before, after)
				}
			})
		}
	}
	type refusal = struct {
		method, path string
		input        map[string]any
		status       int
		says         string
	}
	deployment := map[string]any{"environmentId": h.env, "applicationVersion": 2}
	refusals("before the deployment", map[string]refusal{
		"unsupported COBOL": {"POST", "/applications", h.definition("bad", strings.Replace(m2BatchDefinition, `"v1"`, `"bad"`, 1)), 400, "CALL"},
		"no such folder":    {"POST", "/applications", h.definition("none", strings.Replace(m2BatchDefinition, `"v1"`, `"none"`, 1)), 400, "objects at none"},
		"unknown source":    {"POST", "/applications", h.definition("id", strings.Replace(m2BatchDefinition, `${s3-source}/jcl`, `${other}/jcl`, 1)), 400, "source-id"},
		"no batch settings": {"POST", plain + "/deployments", map[string]any{"environmentId": h.env, "applicationVersion": 1}, 400, "batch-settings"},
		"no version":        {"POST", h.app + "/deployments", map[string]any{"environmentId": h.env, "applicationVersion": 9}, 404, "Version 9"},
		"no environment":    {"POST", h.app + "/deployments", map[string]any{"environmentId": "missing", "applicationVersion": 1}, 404, "missing"},
		"start":             {"POST", h.app + "/start", nil, 409, "Deploy"},
		"import":            {"POST", h.app + "/dataset-import-task", m2Set("DEMO.IN", "FB", "in.dat"), 409, "Deploy"},
		"not deployed":      {"DELETE", h.app + "/environment/" + h.env, nil, 404, "not deployed"},
	})
	h.ok("POST", h.app+"/deployments", deployment)
	other := h.ok("POST", "/environments", m2Env("other"))["environmentId"]
	refusals("deployed", map[string]refusal{
		"elsewhere": {"POST", h.app + "/deployments", map[string]any{"environmentId": other, "applicationVersion": 2}, 409, "deployed to the environment " + h.env},
		"stop":      {"POST", h.app + "/stop", nil, 409, "not running"},
		"job":       {"POST", h.app + "/batch-job", m2Job("doubles.jcl", nil), 409, "Start"},
		"format":    {"POST", h.app + "/dataset-import-task", m2Set("DEMO.IN", "VB", "in.dat"), 400, "VB"},
		"name":      {"POST", h.app + "/dataset-import-task", m2Set("demo in", "FB", "in.dat"), 400, "demo in"},
		"data sets": {"GET", h.app + "/datasets/DEMO.NONE", nil, 404, "DEMO.NONE"},
	})
	// The end of an import that fails is a task, as in AWS, and stores no data.
	odd := h.ok("POST", h.app+"/dataset-import-task", m2Set("DEMO.IN", "FB", "odd.dat"))
	if got := h.ok("GET", h.app+"/dataset-import-tasks", nil)["dataSetImportTasks"].([]any)[0].(map[string]any); got["taskId"] != odd["taskId"] || got["status"] != "Failed" ||
		!strings.Contains(str(got["statusReason"]), "no multiple of the record length") || h.count("aws_m2_data_sets", "1") != 0 {
		t.Fatalf("import %v", got)
	}
	h.ok("POST", h.app+"/start", nil)
	refusals("running", map[string]refusal{
		"deployment":  {"POST", h.app + "/deployments", deployment, 409, "Stop"},
		"removal":     {"DELETE", h.app + "/environment/" + h.env, nil, 409, "Stop"},
		"no file":     {"POST", h.app + "/batch-job", m2Job("other.jcl", nil), 404, "other.jcl"},
		"JCL":         {"POST", h.app + "/batch-job", m2Job("proc.jcl", nil), 400, "MYPROC"},
		"class":       {"POST", h.app + "/batch-job", m2Job("class.jcl", map[string]any{"OUT": "DEMO.OUT"}), 400, "class Z"},
		"symbol":      {"POST", h.app + "/batch-job", m2Job("doubles.jcl", map[string]any{"TOOLONGNAME": "x"}), 400, "TOOLONGNAME"},
		"symbol text": {"POST", h.app + "/batch-job", m2Job("doubles.jcl", map[string]any{"OUT": "A\n//X"}), 400, "printable"},
		"symbols":     {"POST", h.app + "/batch-job", m2Job("doubles.jcl", map[string]any{"OUT": "A", "out": "B"}), 400, "Two job parameters"},
		"secret":      {"POST", h.app + "/batch-job", start(func(j map[string]any) { j["authSecretsManagerArn"] = "arn:aws:secretsmanager:x:y:z" }), 400, "authSecretsManagerArn"},
		"script": {"POST", h.app + "/batch-job", start(func(j map[string]any) {
			j["batchJobIdentifier"] = map[string]any{"scriptBatchJobIdentifier": map[string]any{"scriptName": "a"}}
		}), 400, "fileBatchJobIdentifier"},
		"cancel": {"POST", h.app + "/batch-job-executions/none/cancel", nil, 404, "none"},
	})
	for range m2MaxWaitingJobs {
		h.submit("DEMO.OUT")
	}
	refusals("with waiting jobs", map[string]refusal{
		"another job": {"POST", h.app + "/batch-job", m2Job("doubles.jcl", nil), 409, "at most 10"},
		"stop":        {"POST", h.app + "/stop", nil, 409, "forceStop"},
		"import":      {"POST", h.app + "/dataset-import-task", m2Set("DEMO.IN", "FB", "in.dat"), 409, "did not finish"},
	})
	h.ok("POST", h.app+"/stop", map[string]any{"forceStop": true})
	if left := h.count("aws_m2_history", "status='Cancelled'"); left != m2MaxWaitingJobs {
		t.Fatalf("%d jobs were cancelled", left)
	}
}

func TestM2JobsThatAreCancelledOrInterrupted(t *testing.T) {
	h := newM2BatchHarness(t)
	h.deploy(1)
	h.ok("POST", h.app+"/dataset-import-task", m2Set("DEMO.IN", "FB", "in.dat"))
	h.ok("POST", h.app+"/start", nil)
	id := h.submit("DEMO.OUT")
	stopped := false
	entry, app, err := h.engine.m2Next(context.Background(), func() { stopped = true })
	if err != nil || entry == nil || h.execution(id)["status"] != "Running" {
		t.Fatalf("next %v %v", entry, err)
	}
	h.ok("POST", h.app+"/batch-job-executions/"+id+"/cancel", nil)
	expect(t, h.call("POST", h.app+"/batch-job-executions/"+id+"/cancel", nil), 409, "ConflictException")
	// The end of a cancelled job arrives late and must not count.
	result := mainframe.Result{Changed: map[string]*mainframe.DataSet{"DEMO.OUT": {Length: 1, Data: []byte("x")}}}
	if err := h.engine.m2Finish(context.Background(), entry.Seq, app, result); err != nil || !stopped || h.execution(id)["status"] != "Cancelled" || h.count("aws_m2_data_sets", "name='DEMO.OUT'") != 0 {
		t.Fatalf("cancelled: %v, stopped %v, %v", err, stopped, h.execution(id))
	}

	// A job that the simulator stopped in is still running in the store, and runs again.
	id = h.submit("DEMO.OUT")
	if _, _, err := h.engine.m2Next(context.Background(), func() {}); err != nil {
		t.Fatal(err)
	}
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	if worked, _ := h.engine.runMainframeJob(ended); worked || h.execution(id)["status"] != "Running" {
		t.Fatalf("a stopping simulator ended the job: %v", h.execution(id))
	}
	h.work()
	if got := h.execution(id); got["status"] != "Succeeded" {
		t.Fatalf("after the restart %v\n%s", got, strings.Join(h.log, "\n"))
	}
	// A log above the 64 KiB at which the containers of other services are cut is all there.
	id = h.submit("DEMO.OUT")
	if entry, app, err = h.engine.m2Next(context.Background(), func() {}); err != nil {
		t.Fatal(err)
	}
	line := strings.Repeat("x", 200)
	if err := h.engine.m2Finish(context.Background(), entry.Seq, app, mainframe.Result{Output: strings.Repeat(line+"\n", 400)}); err != nil || str(h.execution(id)["statusReason"]) != "" || h.log[len(h.log)-400] != line {
		t.Fatalf("a long log: %v, %v", err, h.execution(id))
	}
	// The second attempt is the last one.
	id = h.submit("DEMO.LAST")
	for range m2MaxAttempts {
		if _, _, err := h.engine.m2Next(context.Background(), func() {}); err != nil {
			t.Fatal(err)
		}
	}
	h.work()
	if got := h.execution(id); got["status"] != "Failed" || !strings.Contains(str(got["statusReason"]), "began 2 times") || h.count("aws_m2_data_sets", "name='DEMO.LAST'") != 0 {
		t.Fatalf("after two attempts %v", got)
	}
	// A job that cannot be read ends too, and stays readable.
	id = h.submit("DEMO.LOST")
	if _, err := h.engine.store.db.Exec("UPDATE aws_m2_history SET work='null' WHERE id=?", id); err != nil {
		t.Fatal(err)
	}
	h.work()
	if got := h.execution(id); got["status"] != "Failed" || !strings.Contains(str(got["statusReason"]), "cannot read") {
		t.Fatalf("an unreadable job %v", got)
	}
	if worked, err := h.engine.runMainframeJob(context.Background()); worked || err != nil {
		t.Fatalf("no job is left, but %v %v", worked, err)
	}
}

// TestM2ClientTokenNeedsNoSources repeats a request whose objects are gone.
func TestM2ClientTokenNeedsNoSources(t *testing.T) {
	h := newM2BatchHarness(t)
	input := h.definition("again", m2BatchDefinition)
	input["clientToken"] = "create-again"
	first := h.ok("POST", "/applications", input)
	clear(h.objects)
	if again := h.ok("POST", "/applications", input); again["applicationId"] != first["applicationId"] {
		t.Fatalf("the client token made %v and %v", first, again)
	}
}

func TestM2BatchPermissions(t *testing.T) {
	h := newM2BatchHarness(t)
	h.deploy(1)
	h.ok("POST", h.app+"/dataset-import-task", m2Set("DEMO.IN", "FB", "in.dat"))
	app, env := "arn:aws:m2:us-east-1:000000000000:app/"+strings.TrimPrefix(h.app, "/applications/"), "arn:aws:m2:us-east-1:000000000000:env/"+h.env
	export := map[string]any{"exportConfig": map[string]any{"dataSets": []any{map[string]any{"datasetName": "DEMO.IN", "externalLocation": map[string]any{"s3Location": "s3://batch-bucket/copy"}}}}}
	for _, test := range []struct {
		action, resource, method, path string
		input                          map[string]any
	}{
		{"s3:ListBucket", "arn:aws:s3:::batch-bucket", "POST", "/applications", h.definition("other", m2BatchDefinition)},
		{"s3:GetObject", "arn:aws:s3:::batch-bucket/v1/cobol/doubles.cbl", "POST", "/applications", h.definition("other", m2BatchDefinition)},
		{"s3:GetObject", "arn:aws:s3:::batch-bucket/v1/jcl/doubles.jcl", "PATCH", h.app, map[string]any{"currentApplicationVersion": 1, "definition": map[string]any{"content": m2BatchDefinition}}},
		{"m2:CreateDeployment", app, "POST", h.app + "/deployments", map[string]any{"environmentId": h.env, "applicationVersion": 1}},
		{"m2:CreateDeployment", env, "POST", h.app + "/deployments", map[string]any{"environmentId": h.env, "applicationVersion": 1}},
		{"m2:StartApplication", app, "POST", h.app + "/start", nil},
		{"m2:StartBatchJob", app, "POST", h.app + "/batch-job", m2Job("doubles.jcl", nil)},
		{"m2:GetDataSetDetails", app, "GET", h.app + "/datasets/DEMO.IN", nil},
		{"m2:CreateDataSetImportTask", app, "POST", h.app + "/dataset-import-task", m2Set("DEMO.TWO", "FB", "in.dat")},
		{"s3:GetObject", "arn:aws:s3:::batch-bucket/in.dat", "POST", h.app + "/dataset-import-task", m2Set("DEMO.TWO", "FB", "in.dat")},
		{"s3:PutObject", "arn:aws:s3:::batch-bucket/copy", "POST", h.app + "/dataset-export-task", export},
	} {
		h.engine.cfg.Authorize = func(_ context.Context, _, action, resource string) (string, error) {
			if action == test.action && resource == test.resource {
				return "explicit-deny", nil
			}
			return "allowed", nil
		}
		if r := h.call(test.method, test.path, test.input); r.status != 403 || r.code() != "AccessDeniedException" {
			t.Errorf("%s on %s: %d %s", test.action, test.resource, r.status, r.raw)
		}
	}
	if h.count("aws_m2_history", "1") != 2 || h.count("aws_m2_data_sets", "1") != 1 || h.objects["copy"] != "" {
		t.Error("a denied request changed something")
	}
}
