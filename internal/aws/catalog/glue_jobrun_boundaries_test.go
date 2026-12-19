package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestGlueJobRunRefusesDefinitionsItCannotRun(t *testing.T) {
	role := "glue-role"
	cases := map[string]func(map[string]any){
		"script mode":     func(j map[string]any) { j["JobMode"] = "SCRIPT" },
		"no job mode":     func(j map[string]any) { delete(j, "JobMode") },
		"python shell":    func(j map[string]any) { j["Command"].(map[string]any)["Name"] = "pythonshell" },
		"connections":     func(j map[string]any) { j["Connections"] = map[string]any{"Connections": []any{"c"}} },
		"security config": func(j map[string]any) { j["SecurityConfiguration"] = "sc" },
		"non overridable": func(j map[string]any) { j["NonOverridableArguments"] = map[string]any{"--a": "b"} },
		"notification":    func(j map[string]any) { j["NotificationProperty"] = map[string]any{"NotifyDelayAfter": 1} },
		"no nodes":        func(j map[string]any) { delete(j, "CodeGenConfigurationNodes") },
		"fourth node": func(j map[string]any) {
			j["CodeGenConfigurationNodes"].(map[string]any)["n4"] = map[string]any{"DropFields": map[string]any{"Name": "D", "Inputs": []any{"node-2"}, "Paths": []any{[]any{"id"}}}}
		},
		"json source": func(j map[string]any) {
			n := j["CodeGenConfigurationNodes"].(map[string]any)
			n["node-1"] = map[string]any{"S3JsonSource": map[string]any{"Name": "Source", "Paths": []any{"s3://in/f.json"}}}
		},
		"two members in node": func(j map[string]any) {
			j["CodeGenConfigurationNodes"].(map[string]any)["node-1"].(map[string]any)["S3JsonSource"] = map[string]any{"Name": "x", "Paths": []any{"s3://in/f"}}
		},
		"two sources": func(j map[string]any) {
			delete(j["CodeGenConfigurationNodes"].(map[string]any), "node-2")
			j["CodeGenConfigurationNodes"].(map[string]any)["node-2"] = map[string]any{"S3CsvSource": map[string]any{"Name": "Map", "Paths": []any{"s3://in/g.csv"}, "QuoteChar": "quote", "Separator": "comma"}}
		},
		"source option":      func(j map[string]any) { glueNode(j, "node-1", "S3CsvSource")["Recurse"] = true },
		"source compression": func(j map[string]any) { glueNode(j, "node-1", "S3CsvSource")["CompressionType"] = "gzip" },
		"source schema":      func(j map[string]any) { glueNode(j, "node-1", "S3CsvSource")["OutputSchemas"] = []any{} },
		"no header flag":     func(j map[string]any) { glueNode(j, "node-1", "S3CsvSource")["WithHeader"] = false },
		"header omitted":     func(j map[string]any) { delete(glueNode(j, "node-1", "S3CsvSource"), "WithHeader") },
		"quote disabled":     func(j map[string]any) { glueNode(j, "node-1", "S3CsvSource")["QuoteChar"] = "disabled" },
		"quote single":       func(j map[string]any) { glueNode(j, "node-1", "S3CsvSource")["QuoteChar"] = "single_quote" },
		"two paths": func(j map[string]any) {
			glueNode(j, "node-1", "S3CsvSource")["Paths"] = []any{"s3://in/a.csv", "s3://in/b.csv"}
		},
		"prefix path":          func(j map[string]any) { glueNode(j, "node-1", "S3CsvSource")["Paths"] = []any{"s3://in/dir/"} },
		"bucket only":          func(j map[string]any) { glueNode(j, "node-1", "S3CsvSource")["Paths"] = []any{"s3://in"} },
		"wildcard path":        func(j map[string]any) { glueNode(j, "node-1", "S3CsvSource")["Paths"] = []any{"s3://in/*.csv"} },
		"not s3":               func(j map[string]any) { glueNode(j, "node-1", "S3CsvSource")["Paths"] = []any{"https://in/a.csv"} },
		"double slash":         func(j map[string]any) { glueNode(j, "node-1", "S3CsvSource")["Paths"] = []any{"s3://in/a//b.csv"} },
		"empty name":           func(j map[string]any) { glueNode(j, "node-3", "S3DirectTarget")["Name"] = "" },
		"empty source name":    func(j map[string]any) { glueNode(j, "node-1", "S3CsvSource")["Name"] = "" },
		"mapping wrong input":  func(j map[string]any) { glueNode(j, "node-2", "ApplyMapping")["Inputs"] = []any{"node-3"} },
		"target wrong input":   func(j map[string]any) { glueNode(j, "node-3", "S3DirectTarget")["Inputs"] = []any{"node-1"} },
		"mapping reads itself": func(j map[string]any) { glueNode(j, "node-2", "ApplyMapping")["Inputs"] = []any{"node-2"} },
		// Inputs holds a node ID. The Name of the upstream node is not one.
		"mapping input is a display name": func(j map[string]any) { glueNode(j, "node-2", "ApplyMapping")["Inputs"] = []any{"Source"} },
		"target input is a display name":  func(j map[string]any) { glueNode(j, "node-3", "S3DirectTarget")["Inputs"] = []any{"Map"} },
		"unknown node id":                 func(j map[string]any) { glueNode(j, "node-3", "S3DirectTarget")["Inputs"] = []any{"node-9"} },
		"empty mapping":                   func(j map[string]any) { glueNode(j, "node-2", "ApplyMapping")["Mapping"] = []any{} },
		"all dropped": func(j map[string]any) {
			glueNode(j, "node-2", "ApplyMapping")["Mapping"] = []any{map[string]any{"FromPath": []any{"id"}, "Dropped": true}}
		},
		"nested path": func(j map[string]any) {
			glueNode(j, "node-2", "ApplyMapping")["Mapping"].([]any)[0].(map[string]any)["FromPath"] = []any{"a", "b"}
		},
		"children": func(j map[string]any) {
			glueNode(j, "node-2", "ApplyMapping")["Mapping"].([]any)[0].(map[string]any)["Children"] = []any{}
		},
		"duplicate from": func(j map[string]any) {
			m := glueNode(j, "node-2", "ApplyMapping")
			m["Mapping"] = append(m["Mapping"].([]any), map[string]any{"FromPath": []any{"id"}, "FromType": "int", "ToKey": "again", "ToType": "int"})
		},
		"duplicate to": func(j map[string]any) {
			glueNode(j, "node-2", "ApplyMapping")["Mapping"].([]any)[1].(map[string]any)["ToKey"] = "fruit_id"
		},
		"empty to": func(j map[string]any) {
			glueNode(j, "node-2", "ApplyMapping")["Mapping"].([]any)[0].(map[string]any)["ToKey"] = ""
		},
		"string to int": func(j map[string]any) {
			m := glueNode(j, "node-2", "ApplyMapping")["Mapping"].([]any)[1].(map[string]any)
			m["ToType"] = "int"
		},
		"long to int": func(j map[string]any) {
			m := glueNode(j, "node-2", "ApplyMapping")["Mapping"].([]any)[0].(map[string]any)
			m["FromType"], m["ToType"] = "long", "int"
		},
		"double": func(j map[string]any) {
			m := glueNode(j, "node-2", "ApplyMapping")["Mapping"].([]any)[0].(map[string]any)
			m["FromType"], m["ToType"] = "double", "double"
		},
		"upper case type": func(j map[string]any) {
			glueNode(j, "node-2", "ApplyMapping")["Mapping"].([]any)[0].(map[string]any)["FromType"] = "INT"
		},
		"target json":      func(j map[string]any) { glueNode(j, "node-3", "S3DirectTarget")["Format"] = "json" },
		"target parquet":   func(j map[string]any) { glueNode(j, "node-3", "S3DirectTarget")["Format"] = "parquet" },
		"target gzip":      func(j map[string]any) { glueNode(j, "node-3", "S3DirectTarget")["Compression"] = "gzip" },
		"target partition": func(j map[string]any) { glueNode(j, "node-3", "S3DirectTarget")["PartitionKeys"] = []any{[]any{"id"}} },
		"target policy": func(j map[string]any) {
			glueNode(j, "node-3", "S3DirectTarget")["SchemaChangePolicy"] = map[string]any{"EnableUpdateCatalog": false}
		},
		"target bucket":   func(j map[string]any) { glueNode(j, "node-3", "S3DirectTarget")["Path"] = "s3://out" },
		"target wildcard": func(j map[string]any) { glueNode(j, "node-3", "S3DirectTarget")["Path"] = "s3://out/a*" },
		"target not s3":   func(j map[string]any) { glueNode(j, "node-3", "S3DirectTarget")["Path"] = "/tmp/out" },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			g := newGlueRunHarness(t)
			g.s3.objects["in/fruit.csv"] = []byte(glueCSV)
			g.job(glueMutate(glueVisualJob(role), change))
			before := g.s3.count()
			r := g.start(map[string]any{"JobName": "visual"})
			expect(t, r, 400, "InvalidInputException")
			if g.runCount() != 0 || g.s3.count() != before || len(g.s3.written()) != 0 {
				t.Fatalf("a refused run changed state: runs %d accesses %v", g.runCount(), g.s3.accesses)
			}
			if strings.Contains(r.raw, "<") {
				t.Fatalf("message %s", r.raw)
			}
		})
	}
}

// The visual-job API links nodes by their keys in CodeGenConfigurationNodes.
// Names are labels: they may contain spaces, repeat, or equal another node's
// key without changing which node an entry of Inputs means.
func TestGlueJobRunLinksNodesByNodeIDWhateverTheirNames(t *testing.T) {
	for name, names := range map[string][3]string{
		"labels with spaces":             {"S3 bucket", "Change Schema", "Amazon S3"},
		"one label three times":          {"Amazon S3", "Amazon S3", "Amazon S3"},
		"labels that are other node IDs": {"node-2", "node-3", "node-1"},
	} {
		t.Run(name, func(t *testing.T) {
			g := newGlueRunHarness(t)
			g.s3.objects["in/fruit.csv"] = []byte(glueCSV)
			g.job(glueMutate(glueVisualJob("glue-role"), func(j map[string]any) {
				glueNode(j, "node-1", "S3CsvSource")["Name"] = names[0]
				glueNode(j, "node-2", "ApplyMapping")["Name"] = names[1]
				glueNode(j, "node-3", "S3DirectTarget")["Name"] = names[2]
			}))
			id := g.startOK("visual")
			if run := g.run("visual", id); run["JobRunState"] != "SUCCEEDED" {
				t.Fatalf("run %v", run)
			}
			if got := string(g.s3.objects["out/fruit/run-"+id+"-part-r-00000"]); got != "fruit_id,label,quantity\n1,apple,3\n2,pear,2147483647\n3,fig,\n" {
				t.Fatalf("output %q", got)
			}
		})
	}
	// Other keys than node-1 to node-3 work the same way.
	g := newGlueRunHarness(t)
	g.s3.objects["in/fruit.csv"] = []byte(glueCSV)
	g.job(glueMutate(glueVisualJob("glue-role"), func(j map[string]any) {
		nodes := j["CodeGenConfigurationNodes"].(map[string]any)
		nodes["read_1"], nodes["Map-2"], nodes["write_3"] = nodes["node-1"], nodes["node-2"], nodes["node-3"]
		delete(nodes, "node-1")
		delete(nodes, "node-2")
		delete(nodes, "node-3")
		glueNode(j, "Map-2", "ApplyMapping")["Inputs"] = []any{"read_1"}
		glueNode(j, "write_3", "S3DirectTarget")["Inputs"] = []any{"Map-2"}
	}))
	if run := g.run("visual", g.startOK("visual")); run["JobRunState"] != "SUCCEEDED" {
		t.Fatalf("run %v", run)
	}
}

func TestGlueJobRunRefusesRequestMembersItWouldIgnore(t *testing.T) {
	cases := map[string]map[string]any{
		"arguments":         {"Arguments": map[string]any{"--k": "v"}},
		"retry id":          {"JobRunId": "jr_x"},
		"security":          {"SecurityConfiguration": "sc"},
		"max capacity":      {"MaxCapacity": 2.0},
		"allocated":         {"AllocatedCapacity": 2},
		"notification":      {"NotificationProperty": map[string]any{"NotifyDelayAfter": 1}},
		"session policy":    {"ExecutionRoleSessionPolicy": "{}"},
		"queuing":           {"JobRunQueuingEnabled": true},
		"timeout too large": {"Timeout": 10081},
		"timeout zero":      {"Timeout": 0},
		"bad worker":        {"WorkerType": "G.9X"},
	}
	for name, extra := range cases {
		t.Run(name, func(t *testing.T) {
			g := newGlueRunHarness(t)
			g.s3.objects["in/fruit.csv"] = []byte(glueCSV)
			g.job(glueVisualJob("glue-role"))
			input := map[string]any{"JobName": "visual"}
			for k, v := range extra {
				input[k] = v
			}
			r := g.start(input)
			if r.status != 400 {
				t.Fatalf("want 400, got %d %s", r.status, r.raw)
			}
			if g.runCount() != 0 || g.s3.count() != 0 {
				t.Fatalf("refusal changed state")
			}
		})
	}
	g := newGlueRunHarness(t)
	g.s3.objects["in/fruit.csv"] = []byte(glueCSV)
	g.job(glueVisualJob("glue-role"))
	r := g.start(map[string]any{"JobName": "visual", "Timeout": 10080, "WorkerType": "G.2X", "NumberOfWorkers": 4, "ExecutionClass": "STANDARD", "JobRunQueuingEnabled": false})
	expect(t, r, 200, "")
	run := g.run("visual", str(r.body["JobRunId"]))
	if run["Timeout"] != json.Number("10080") || run["WorkerType"] != "G.2X" || run["NumberOfWorkers"] != json.Number("4") || run["ExecutionClass"] != "STANDARD" {
		t.Fatalf("recorded members %v", run)
	}
}

func TestGlueJobRunReportsDataProblemsAsFailedRunsWithoutOutput(t *testing.T) {
	cases := map[string]struct{ csv, message string }{
		"missing column":  {"id,name,note\n1,a,x\n", `Column "qty" is not`},
		"bad int":         {"id,name,qty,note\nx,a,2,n\n", `Row 1 column "id"`},
		"int overflow":    {"id,name,qty,note\n1,a,2147483648,n\n", `Row 1 column "qty"`},
		"ragged":          {"id,name,qty,note\n1,a,2\n", "Row 1 has 3 fields"},
		"duplicate head":  {"id,id,name,qty,note\n1,1,a,2,n\n", `repeats column "id"`},
		"line break":      {"id,name,qty,note\n1,\"a\nb\",2,n\n", "line break"},
		"bad quote":       {"id,name,qty,note\n1,a\"b,2,n\n", "malformed at row 1"},
		"no header":       {"", "no header row"},
		"byte order mark": {"\ufeffid,name,qty,note\n1,a,2,n\n", `Column "id" is not`},
		"spaced int":      {"id,name,qty,note\n 5,a,2,n\n", `Row 1 column "id"`},
		"not utf8":        {"id,name,qty,note\n1,\xff,2,n\n", "UTF-8"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			g := newGlueRunHarness(t)
			g.s3.objects["in/fruit.csv"] = []byte(c.csv)
			g.job(glueVisualJob("glue-role"))
			id := g.startOK("visual")
			run := g.run("visual", id)
			if run["JobRunState"] != "FAILED" || !strings.Contains(str(run["ErrorMessage"]), c.message) {
				t.Fatalf("run %v want message %q", run, c.message)
			}
			if len(g.s3.written()) != 0 {
				t.Fatalf("failed run wrote %v", g.s3.written())
			}
		})
	}
	t.Run("too many rows", func(t *testing.T) {
		g := newGlueRunHarness(t)
		g.s3.objects["in/fruit.csv"] = []byte("id,name,qty,note\n" + strings.Repeat("1,a,2,n\n", glueRunMaxRows+1))
		g.job(glueVisualJob("glue-role"))
		run := g.run("visual", g.startOK("visual"))
		if run["JobRunState"] != "FAILED" || !strings.Contains(str(run["ErrorMessage"]), "more than 10000") || len(g.s3.written()) != 0 {
			t.Fatalf("run %v", run)
		}
	})
	t.Run("exactly the row limit", func(t *testing.T) {
		g := newGlueRunHarness(t)
		g.s3.objects["in/fruit.csv"] = []byte("id,name,qty,note\n" + strings.Repeat("1,a,2,n\n", glueRunMaxRows))
		g.job(glueVisualJob("glue-role"))
		if run := g.run("visual", g.startOK("visual")); run["JobRunState"] != "SUCCEEDED" {
			t.Fatalf("run %v", run)
		}
	})
	t.Run("missing object", func(t *testing.T) {
		g := newGlueRunHarness(t)
		g.job(glueVisualJob("glue-role"))
		if run := g.run("visual", g.startOK("visual")); run["JobRunState"] != "FAILED" || !strings.Contains(str(run["ErrorMessage"]), "does not exist") {
			t.Fatalf("run %v", run)
		}
	})
	t.Run("source denied", func(t *testing.T) {
		g := newGlueRunHarness(t)
		g.s3.objects["in/fruit.csv"] = []byte(glueCSV)
		g.s3.denyRead["in"] = true
		g.job(glueVisualJob("glue-role"))
		if run := g.run("visual", g.startOK("visual")); run["JobRunState"] != "FAILED" || !strings.Contains(str(run["ErrorMessage"]), "Access denied") || len(g.s3.written()) != 0 {
			t.Fatalf("run %v", run)
		}
	})
	t.Run("target denied leaves no object", func(t *testing.T) {
		g := newGlueRunHarness(t)
		g.s3.objects["in/fruit.csv"] = []byte(glueCSV)
		g.s3.denyPut["out"] = true
		g.job(glueVisualJob("glue-role"))
		if run := g.run("visual", g.startOK("visual")); run["JobRunState"] != "FAILED" || !strings.Contains(str(run["ErrorMessage"]), "Access denied writing") || len(g.s3.written()) != 0 {
			t.Fatalf("run %v", run)
		}
	})
	t.Run("hook missing", func(t *testing.T) {
		g := newGlueRunHarness(t)
		g.engine.cfg.GlueObject = nil
		g.job(glueVisualJob("glue-role"))
		expect(t, g.start(map[string]any{"JobName": "visual"}), 400, "InvalidInputException")
		if g.runCount() != 0 {
			t.Fatal("run stored")
		}
	})
}

func TestGlueJobRunColumnOrderTypesAndSeparators(t *testing.T) {
	g := newGlueRunHarness(t)
	g.s3.objects["in/fruit.csv"] = []byte("qty;id;name\n007;-5;\"a;b\"\n;9223372036854775807;x\n")
	job := glueMutate(glueVisualJob("glue-role"), func(j map[string]any) {
		glueNode(j, "node-1", "S3CsvSource")["Separator"] = "semicolon"
		glueNode(j, "node-2", "ApplyMapping")["Mapping"] = []any{
			map[string]any{"FromPath": []any{"name"}, "FromType": "string", "ToKey": "n", "ToType": "string"},
			map[string]any{"FromPath": []any{"id"}, "FromType": "long", "ToKey": "i", "ToType": "string"},
			map[string]any{"FromPath": []any{"qty"}, "FromType": "int", "ToKey": "q", "ToType": "long"},
		}
		glueNode(j, "node-3", "S3DirectTarget")["Path"] = "s3://out/"
	})
	g.job(job)
	id := g.startOK("visual")
	want := "n,i,q\na;b,-5,7\nx,9223372036854775807,\n"
	if got := string(g.s3.objects["out/run-"+id+"-part-r-00000"]); got != want {
		t.Fatalf("output %q", got)
	}
	for name, sep := range map[string]string{"comma": ",", "pipe": "|", "tab": "\t", "ctrla": "\x01"} {
		g2 := newGlueRunHarness(t)
		g2.s3.objects["in/fruit.csv"] = []byte(strings.Join([]string{"id", "name"}, sep) + "\n" + strings.Join([]string{"1", "z"}, sep) + "\n")
		g2.job(glueMutate(glueVisualJob("glue-role"), func(j map[string]any) {
			glueNode(j, "node-1", "S3CsvSource")["Separator"] = name
			glueNode(j, "node-2", "ApplyMapping")["Mapping"] = []any{map[string]any{"FromPath": []any{"id"}, "FromType": "int", "ToKey": "id", "ToType": "int"}}
		}))
		id := g2.startOK("visual")
		if got := string(g2.s3.objects["out/fruit/run-"+id+"-part-r-00000"]); got != "id\n1\n" {
			t.Fatalf("%s: %q", name, got)
		}
	}
}

func TestGlueJobRunAuthorizationPrecedesDisclosureAndMutation(t *testing.T) {
	g := newGlueRunHarness(t)
	g.s3.objects["in/fruit.csv"] = []byte(glueCSV)
	g.job(glueVisualJob("glue-role"))
	id := g.startOK("visual")
	reads := g.s3.count()
	for _, op := range []string{"StartJobRun", "GetJobRun", "GetJobRuns"} {
		for _, job := range []string{"visual", "missing"} {
			g.policy.deny["glue:"+op] = true
			input := map[string]any{"JobName": job}
			if op == "GetJobRun" {
				input["RunId"] = id
			}
			r := g.json1("glue", op, input)
			expect(t, r, 403, "")
			if r.code() == "EntityNotFoundException" || strings.Contains(r.raw, id) {
				t.Fatalf("%s disclosed before authorization: %s", op, r.raw)
			}
			delete(g.policy.deny, "glue:"+op)
		}
	}
	if g.runCount() != 1 || g.s3.count() != reads {
		t.Fatalf("a denied call changed state: runs %d accesses %d", g.runCount(), g.s3.count())
	}
	last := g.policy.calls[len(g.policy.calls)-1]
	if !strings.HasSuffix(last, "glue:GetJobRuns arn:aws:glue:us-east-1:000000000000:job/missing") {
		t.Fatalf("authorization resource %s", last)
	}
	g.policy.deny["glue:StartJobRun arn:aws:glue:us-east-1:000000000000:job/visual"] = true
	expect(t, g.start(map[string]any{"JobName": "visual"}), 403, "")
	expect(t, g.json1("glue", "GetJobRuns", map[string]any{"JobName": "visual"}), 200, "")
	delete(g.policy.deny, "glue:StartJobRun arn:aws:glue:us-east-1:000000000000:job/visual")
	g.policy.err = fmt.Errorf("policy store unavailable")
	if r := g.start(map[string]any{"JobName": "visual"}); r.status != 500 || g.runCount() != 1 {
		t.Fatalf("policy failure: %d %s", r.status, r.raw)
	}
}

func TestGlueJobRunLookupsAndRegionIsolation(t *testing.T) {
	g := newGlueRunHarness(t)
	g.s3.objects["in/fruit.csv"] = []byte(glueCSV)
	g.job(glueVisualJob("glue-role"))
	other := glueVisualJob("glue-role")
	other["Name"] = "second"
	g.job(other)
	id := g.startOK("visual")
	expect(t, g.start(map[string]any{"JobName": "missing"}), 400, "EntityNotFoundException")
	expect(t, g.json1("glue", "GetJobRun", map[string]any{"JobName": "missing", "RunId": id}), 400, "EntityNotFoundException")
	expect(t, g.json1("glue", "GetJobRun", map[string]any{"JobName": "visual", "RunId": "jr_unknown"}), 400, "EntityNotFoundException")
	expect(t, g.json1("glue", "GetJobRun", map[string]any{"JobName": "second", "RunId": id}), 400, "EntityNotFoundException")
	expect(t, g.json1("glue", "GetJobRuns", map[string]any{"JobName": "missing"}), 400, "EntityNotFoundException")
	if list := g.json1("glue", "GetJobRuns", map[string]any{"JobName": "second"}); len(list.body["JobRuns"].([]any)) != 0 {
		t.Fatalf("second job lists %v", list.raw)
	}
	// The same job name in another Region is a different job with its own runs.
	req := g.json1("glue", "GetJobRun", map[string]any{"JobName": "visual", "RunId": id})
	expect(t, req, 200, "")
	g.engine.cfg.Regions = []string{"us-east-1", "ap-northeast-1"}
	tokyo := g.jsonIn("ap-northeast-1", "glue", "GetJobRun", map[string]any{"JobName": "visual", "RunId": id})
	expect(t, tokyo, 400, "EntityNotFoundException")
	expect(t, g.jsonIn("ap-northeast-1", "glue", "StartJobRun", map[string]any{"JobName": "visual"}), 400, "EntityNotFoundException")
	expect(t, g.jsonIn("ap-northeast-1", "glue", "CreateJob", glueVisualJob("glue-role")), 200, "")
	expect(t, g.jsonIn("ap-northeast-1", "glue", "GetJobRun", map[string]any{"JobName": "visual", "RunId": id}), 400, "EntityNotFoundException")
	if list := g.jsonIn("ap-northeast-1", "glue", "GetJobRuns", map[string]any{"JobName": "visual"}); len(list.body["JobRuns"].([]any)) != 0 {
		t.Fatalf("tokyo lists %v", list.raw)
	}
	g.s3.objects["in/fruit.csv"] = []byte(glueCSV)
	expect(t, g.jsonIn("ap-northeast-1", "glue", "StartJobRun", map[string]any{"JobName": "visual"}), 200, "")
	last := g.s3.accesses[len(g.s3.accesses)-1]
	if !strings.HasPrefix(last, "ap-northeast-1 true") {
		t.Fatalf("hook region %s", last)
	}
	if list := g.json1("glue", "GetJobRuns", map[string]any{"JobName": "visual"}); len(list.body["JobRuns"].([]any)) != 1 {
		t.Fatalf("us-east-1 lists %v", list.raw)
	}
}

func TestGlueJobRunsPageNewestFirstAndRefuseForeignTokens(t *testing.T) {
	g := newGlueRunHarness(t)
	g.s3.objects["in/fruit.csv"] = []byte(glueCSV)
	g.job(glueVisualJob("glue-role"))
	other := glueVisualJob("glue-role")
	other["Name"] = "second"
	g.job(other)
	var ids []string
	for i := 0; i < 5; i++ {
		g.now = g.now.Add(time.Minute)
		ids = append(ids, g.startOK("visual"))
	}
	g.startOK("second")
	var seen []string
	token := ""
	for page := 0; ; page++ {
		input := map[string]any{"JobName": "visual", "MaxResults": 2}
		if token != "" {
			input["NextToken"] = token
		}
		r := g.json1("glue", "GetJobRuns", input)
		expect(t, r, 200, "")
		runs := r.body["JobRuns"].([]any)
		for _, run := range runs {
			seen = append(seen, str(run.(map[string]any)["Id"]))
		}
		if page == 0 && r.body["NextToken"] == nil {
			t.Fatal("first page must carry a token")
		}
		token, _ = r.body["NextToken"].(string)
		if token == "" {
			if page != 2 || len(runs) != 1 {
				t.Fatalf("last page %d holds %d", page, len(runs))
			}
			break
		}
	}
	for i, id := range seen {
		if id != ids[len(ids)-1-i] {
			t.Fatalf("order %v want newest first of %v", seen, ids)
		}
	}
	if len(seen) != 5 {
		t.Fatalf("saw %v", seen)
	}
	r := g.json1("glue", "GetJobRuns", map[string]any{"JobName": "visual", "MaxResults": 2})
	foreign := str(r.body["NextToken"])
	expect(t, g.json1("glue", "GetJobRuns", map[string]any{"JobName": "second", "NextToken": foreign}), 400, "InvalidInputException")
	expect(t, g.jsonIn("ap-northeast-1", "glue", "GetJobRuns", map[string]any{"JobName": "visual", "NextToken": foreign}), 400, "")
	expect(t, g.json1("glue", "GetJobRuns", map[string]any{"JobName": "visual", "NextToken": "garbage"}), 400, "InvalidInputException")
	expect(t, g.json1("glue", "GetJobRuns", map[string]any{"JobName": "visual", "NextToken": strings.Repeat("0", 32)}), 400, "InvalidInputException")
	if r := g.json1("glue", "GetJobRuns", map[string]any{"JobName": "visual", "MaxResults": 0}); r.status != 400 {
		t.Fatalf("MaxResults 0: %d", r.status)
	}
	if r := g.json1("glue", "GetJobRuns", map[string]any{"JobName": "visual", "MaxResults": 201}); r.status != 400 {
		t.Fatalf("MaxResults 201: %d", r.status)
	}
	all := g.json1("glue", "GetJobRuns", map[string]any{"JobName": "visual"})
	if len(all.body["JobRuns"].([]any)) != 5 || all.body["NextToken"] != nil {
		t.Fatalf("default page %s", all.raw)
	}
	// A token follows the job incarnation: a recreated job refuses the old token.
	expect(t, g.json1("glue", "DeleteJob", map[string]any{"JobName": "visual"}), 200, "")
	g.job(glueVisualJob("glue-role"))
	expect(t, g.json1("glue", "GetJobRuns", map[string]any{"JobName": "visual", "NextToken": foreign}), 400, "InvalidInputException")
}

func TestGlueJobRunsSurviveRestartAndFollowTheJobRow(t *testing.T) {
	g := newGlueRunHarness(t)
	g.s3.objects["in/fruit.csv"] = []byte(glueCSV)
	g.job(glueVisualJob("glue-role"))
	id := g.startOK("visual")
	reopened := glueRunHarnessOn(t, g.db)
	reopened.now = g.now
	if run := reopened.run("visual", id); run["JobRunState"] != "SUCCEEDED" {
		t.Fatalf("run after restart %v", run)
	}
	// Updating the job keeps its history.
	expect(t, reopened.json1("glue", "UpdateJob", map[string]any{"JobName": "visual", "JobUpdate": map[string]any{"Description": "d"}}), 200, "")
	reopened.run("visual", id)
	// Deleting it removes the runs in the same transaction, and a job created
	// again under the name starts without history.
	expect(t, reopened.json1("glue", "DeleteJob", map[string]any{"JobName": "visual"}), 200, "")
	if reopened.runCount() != 0 {
		t.Fatalf("runs kept after DeleteJob: %d", reopened.runCount())
	}
	reopened.job(glueVisualJob("glue-role"))
	expect(t, reopened.json1("glue", "GetJobRun", map[string]any{"JobName": "visual", "RunId": id}), 400, "EntityNotFoundException")
	// Rows of a deleted job that were left behind (written by hand) never show up under a new job.
	inject(t, g.db, fmt.Sprintf("INSERT INTO glue_job_runs VALUES('jr_stale','us-east-1','arn:aws:glue:us-east-1:000000000000:job/visual',0,%d,%d,'{}')", 999999, g.now.UnixMilli()))
	expect(t, reopened.json1("glue", "GetJobRun", map[string]any{"JobName": "visual", "RunId": "jr_stale"}), 400, "EntityNotFoundException")
}

func TestGlueJobRunHistoryExpiresAfterOneYearOnRead(t *testing.T) {
	g := newGlueRunHarness(t)
	g.s3.objects["in/fruit.csv"] = []byte(glueCSV)
	g.job(glueVisualJob("glue-role"))
	id := g.startOK("visual")
	g.now = g.now.Add(glueRunHistory - time.Millisecond)
	g.run("visual", id)
	g.now = g.now.Add(time.Millisecond)
	g.run("visual", id)
	g.now = g.now.Add(time.Millisecond)
	expect(t, g.json1("glue", "GetJobRun", map[string]any{"JobName": "visual", "RunId": id}), 400, "EntityNotFoundException")
	if list := g.json1("glue", "GetJobRuns", map[string]any{"JobName": "visual"}); len(list.body["JobRuns"].([]any)) != 0 {
		t.Fatalf("expired run listed: %s", list.raw)
	}
	if g.runCount() != 1 {
		t.Fatal("reading must not delete rows")
	}
	// Past a second year the next run purges the first and the history is the new run alone.
	g.now = g.now.Add(2 * glueRunHistory)
	second := g.startOK("visual")
	if g.runCount() != 1 {
		t.Fatalf("purge left %d rows", g.runCount())
	}
	g.run("visual", second)
	g.now = g.now.Add(glueRunHistory + time.Millisecond)
	expect(t, g.json1("glue", "GetJobRun", map[string]any{"JobName": "visual", "RunId": second}), 400, "EntityNotFoundException")
}

func TestGlueJobRunHistoryIsBoundedWithoutDroppingRuns(t *testing.T) {
	g := newGlueRunHarness(t)
	g.s3.objects["in/fruit.csv"] = []byte(glueCSV)
	g.job(glueVisualJob("glue-role"))
	g.startOK("visual")
	var arn string
	var seq int64
	if err := g.db.QueryRow("SELECT job_arn,job_seq FROM glue_job_runs").Scan(&arn, &seq); err != nil {
		t.Fatal(err)
	}
	inject(t, g.db, fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<%d)
		INSERT INTO glue_job_runs SELECT 'jr_fill'||i,'us-east-1','%s',%d,100000+i,%d,'{}' FROM n`, glueRunsPerJob-1, arn, seq, g.now.UnixMilli()))
	before := g.runCount()
	r := g.start(map[string]any{"JobName": "visual"})
	expect(t, r, 400, "ResourceNumberLimitExceededException")
	if g.runCount() != before || len(g.s3.written()) != 1 {
		t.Fatalf("limit changed state: runs %d written %v", g.runCount(), g.s3.written())
	}
}

func TestGlueJobRunConcurrentStartsAreAllRecorded(t *testing.T) {
	g := newGlueRunHarness(t)
	g.s3.objects["in/fruit.csv"] = []byte(glueCSV)
	g.job(glueVisualJob("glue-role"))
	const n = 24
	var wg sync.WaitGroup
	ids := make([]string, n)
	statuses := make([]int, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := g.start(map[string]any{"JobName": "visual"})
			statuses[i], ids[i] = r.status, str(r.body["JobRunId"])
		}()
	}
	wg.Wait()
	unique := map[string]bool{}
	for i := range ids {
		if statuses[i] != 200 {
			t.Fatalf("start %d returned %d", i, statuses[i])
		}
		unique[ids[i]] = true
	}
	if len(unique) != n || g.runCount() != n || len(g.s3.written()) != n {
		t.Fatalf("runs %d unique %d objects %d", g.runCount(), len(unique), len(g.s3.written()))
	}
	r := g.json1("glue", "GetJobRuns", map[string]any{"JobName": "visual"})
	if len(r.body["JobRuns"].([]any)) != n {
		t.Fatalf("listed %s", r.raw)
	}
}

func TestGlueJobRunStoredRowsFromEarlierVersionsAreHandledNotTrusted(t *testing.T) {
	// A job stored by the generic Glue handler before runs existed has no
	// JobMode and may hold any shape of node; none of it may crash a start.
	g := newGlueRunHarness(t)
	g.s3.objects["in/fruit.csv"] = []byte(glueCSV)
	expect(t, g.json1("glue", "CreateJob", map[string]any{"Name": "legacy", "Role": "glue-role", "Command": map[string]any{"Name": "glueetl", "ScriptLocation": "s3://a/s.py"}}), 200, "")
	expect(t, g.start(map[string]any{"JobName": "legacy"}), 400, "InvalidInputException")
	damaged := map[string]string{
		"command is text":        `{"Name":"damaged","Command":"x","JobMode":"VISUAL"}`,
		"nodes are text":         `{"Name":"damaged","JobMode":"VISUAL","Command":{"Name":"glueetl"},"CodeGenConfigurationNodes":"x"}`,
		"node is text":           `{"Name":"damaged","JobMode":"VISUAL","Command":{"Name":"glueetl"},"CodeGenConfigurationNodes":{"a":"x","b":"x","c":"x"}}`,
		"member is text":         `{"Name":"damaged","JobMode":"VISUAL","Command":{"Name":"glueetl"},"CodeGenConfigurationNodes":{"a":{"S3CsvSource":"x"},"b":{"ApplyMapping":"x"},"c":{"S3DirectTarget":"x"}}}`,
		"separator damaged":      `{"Name":"damaged","JobMode":"VISUAL","Command":{"Name":"glueetl"},"CodeGenConfigurationNodes":{"a":{"S3CsvSource":{"Name":"A","Paths":["s3://i/k.csv"],"QuoteChar":"quote","Separator":"colon","WithHeader":true}},"b":{"ApplyMapping":{"Name":"B","Inputs":["a"],"Mapping":[{"FromPath":["id"],"FromType":"int","ToKey":"id","ToType":"int"}]}},"c":{"S3DirectTarget":{"Name":"C","Inputs":["b"],"Path":"s3://o/p","Format":"csv"}}}}`,
		"unknown member damaged": `{"Name":"damaged","JobMode":"VISUAL","Command":{"Name":"glueetl"},"CodeGenConfigurationNodes":{"a":{"S3CsvSource":{"Name":"A","Paths":["s3://i/k.csv"],"QuoteChar":"quote","WithHeader":true}},"b":{"ApplyMapping":{"Name":"B","Inputs":["a"],"Extra":1,"Mapping":[{"FromPath":["id"],"FromType":"int","ToKey":"id","ToType":"int"}]}},"c":{"S3DirectTarget":{"Name":"C","Inputs":["b"],"Path":"s3://o/p","Format":"csv"}}}}`,
		"paths are numbers":      `{"Name":"damaged","JobMode":"VISUAL","Command":{"Name":"glueetl"},"CodeGenConfigurationNodes":{"a":{"S3CsvSource":{"Name":"A","Paths":[1],"QuoteChar":"quote","WithHeader":true}},"b":{"ApplyMapping":{"Name":"B","Inputs":["a"],"Mapping":[1]}},"c":{"S3DirectTarget":{"Name":"C","Inputs":["b"],"Path":"s3://o/p","Format":"csv"}}}}`,
	}
	for name, document := range damaged {
		inject(t, g.db, "DELETE FROM aws_catalog_resources WHERE name='damaged'")
		inject(t, g.db, fmt.Sprintf("INSERT INTO aws_catalog_resources VALUES('glue','us-east-1','job','','damaged','damaged','arn:aws:glue:us-east-1:000000000000:job/damaged',%s,'{}',777,1)", sqlQuote(document)))
		if r := g.start(map[string]any{"JobName": "damaged"}); r.status != 400 {
			t.Fatalf("%s: %d %s", name, r.status, r.raw)
		}
	}
	if g.runCount() != 0 || g.s3.count() != 0 {
		t.Fatal("refused legacy rows changed state")
	}
}

func sqlQuote(text string) string { return "'" + strings.ReplaceAll(text, "'", "''") + "'" }

func TestGlueJobRunDamagedRunRowsFailLoudlyAndStayUnchanged(t *testing.T) {
	g := newGlueRunHarness(t)
	g.s3.objects["in/fruit.csv"] = []byte(glueCSV)
	g.job(glueVisualJob("glue-role"))
	id := g.startOK("visual")
	for name, damage := range map[string]string{
		"json":      "UPDATE glue_job_runs SET document='{'",
		"null":      "UPDATE glue_job_runs SET document='null'",
		"timestamp": `UPDATE glue_job_runs SET document='{"Id":"x","StartedOn":"nope","LastModifiedOn":"nope","CompletedOn":"nope"}'`,
	} {
		inject(t, g.db, damage)
		var snapshot string
		_ = g.db.QueryRow("SELECT document FROM glue_job_runs").Scan(&snapshot)
		for _, r := range []reply{g.json1("glue", "GetJobRun", map[string]any{"JobName": "visual", "RunId": id}), g.json1("glue", "GetJobRuns", map[string]any{"JobName": "visual"})} {
			if r.status != 500 {
				t.Fatalf("%s: %d %s", name, r.status, r.raw)
			}
		}
		var after string
		_ = g.db.QueryRow("SELECT document FROM glue_job_runs").Scan(&after)
		if after != snapshot {
			t.Fatalf("%s changed the row", name)
		}
	}
}

func TestGlueJobRunUnboundOperationsStayUnimplemented(t *testing.T) {
	g := newGlueRunHarness(t)
	for _, op := range []string{"BatchStopJobRun", "GetJobBookmark", "ResetJobBookmark", "StartCrawler", "StartTrigger", "GetPartitions", "StartWorkflowRun"} {
		r := g.json1("glue", op, map[string]any{"JobName": "visual"})
		expect(t, r, 501, "UnknownOperationException")
	}
}

func TestGlueJobRunHandlesEveryModelTimestampAsEpochSeconds(t *testing.T) {
	g := newGlueRunHarness(t)
	g.s3.objects["in/fruit.csv"] = []byte(glueCSV)
	g.job(glueVisualJob("glue-role"))
	g.startOK("visual")
	r := g.json1("glue", "GetJobRuns", map[string]any{"JobName": "visual"})
	run := r.body["JobRuns"].([]any)[0].(map[string]any)
	for _, member := range []string{"StartedOn", "LastModifiedOn", "CompletedOn"} {
		if _, ok := run[member].(json.Number); !ok || !strings.Contains(r.raw, `"`+member+`":1793`) {
			t.Fatalf("%s is %T in %s", member, run[member], r.raw)
		}
	}
}

const gluePolicyHead = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["glue:CreateJob","glue:UpdateJob","glue:GetJob","glue:StartJobRun"],"Resource":"*"}`

func TestGlueJobRoleNeedsPassRoleOnCreateAndUpdate(t *testing.T) {
	role := "arn:aws:iam::000000000000:role/glue-job"
	jobs := func(g *glueRunHarness) int {
		var n int
		if err := g.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE kind='job'").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	t.Run("implicit deny stores nothing", func(t *testing.T) {
		g := newGlueRunHarness(t)
		g.usePolicy(t, gluePolicyHead+`]}`)
		expect(t, g.json1("glue", "CreateJob", glueVisualJob(role)), 403, "")
		expect(t, g.json1("glue", "CreateJob", glueVisualJob("glue-job")), 403, "")
		if jobs(g) != 0 {
			t.Fatal("a refused CreateJob stored a job")
		}
	})
	t.Run("allow on that role only", func(t *testing.T) {
		g := newGlueRunHarness(t)
		g.usePolicy(t, gluePolicyHead+`,{"Effect":"Allow","Action":"iam:PassRole","Resource":"`+role+`"}]}`)
		expect(t, g.json1("glue", "CreateJob", glueVisualJob(role)), 200, "")
		other := glueVisualJob("arn:aws:iam::000000000000:role/other")
		other["Name"] = "other"
		expect(t, g.json1("glue", "CreateJob", other), 403, "")
		bare := glueVisualJob("glue-job")
		bare["Name"] = "bare"
		expect(t, g.json1("glue", "CreateJob", bare), 200, "")
		// UpdateJob without a Role needs no PassRole; with another Role it does and changes nothing when refused.
		expect(t, g.json1("glue", "UpdateJob", map[string]any{"JobName": "visual", "JobUpdate": map[string]any{"Description": "d"}}), 200, "")
		expect(t, g.json1("glue", "UpdateJob", map[string]any{"JobName": "visual", "JobUpdate": map[string]any{"Role": "other"}}), 403, "")
		got := g.json1("glue", "GetJob", map[string]any{"JobName": "visual"})
		if got.body["Job"].(map[string]any)["Role"] != role {
			t.Fatalf("a refused UpdateJob changed the role: %s", got.raw)
		}
		expect(t, g.json1("glue", "UpdateJob", map[string]any{"JobName": "visual", "JobUpdate": map[string]any{"Role": "glue-job"}}), 200, "")
	})
	t.Run("explicit deny wins over allow", func(t *testing.T) {
		g := newGlueRunHarness(t)
		g.usePolicy(t, gluePolicyHead+`,{"Effect":"Allow","Action":"iam:PassRole","Resource":"*"},{"Effect":"Deny","Action":"iam:PassRole","Resource":"`+role+`"}]}`)
		expect(t, g.json1("glue", "CreateJob", glueVisualJob(role)), 403, "")
		other := glueVisualJob("elsewhere")
		other["Name"] = "other"
		expect(t, g.json1("glue", "CreateJob", other), 200, "")
		expect(t, g.json1("glue", "UpdateJob", map[string]any{"JobName": "other", "JobUpdate": map[string]any{"Role": "glue-job"}}), 403, "")
		if jobs(g) != 1 {
			t.Fatalf("jobs %d", jobs(g))
		}
	})
	t.Run("the glue action is still required", func(t *testing.T) {
		g := newGlueRunHarness(t)
		g.usePolicy(t, `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"iam:PassRole","Resource":"*"}]}`)
		expect(t, g.json1("glue", "CreateJob", glueVisualJob(role)), 403, "")
		if jobs(g) != 0 {
			t.Fatal("job stored")
		}
	})
	t.Run("a role borrowed by a participant cannot start a copy", func(t *testing.T) {
		// Without PassRole the job never exists, so StartJobRun has nothing to run
		// with the borrowed role and nothing is written.
		g := newGlueRunHarness(t)
		g.s3.objects["in/fruit.csv"] = []byte(glueCSV)
		g.usePolicy(t, gluePolicyHead+`]}`)
		expect(t, g.json1("glue", "CreateJob", glueVisualJob(role)), 403, "")
		expect(t, g.start(map[string]any{"JobName": "visual"}), 400, "EntityNotFoundException")
		if g.s3.count() != 0 || len(g.s3.written()) != 0 {
			t.Fatalf("accesses %v", g.s3.accesses)
		}
	})
}

func TestGlueRunReportsTheSettingsOfItsJob(t *testing.T) {
	g := newGlueRunHarness(t)
	g.s3.objects["in/fruit.csv"] = []byte(glueCSV)
	job := glueMutate(glueVisualJob("glue-role"), func(j map[string]any) {
		j["ExecutionClass"], j["Timeout"], j["JobRunQueuingEnabled"], j["MaxRetries"] = "FLEX", 90, true, 3
	})
	g.job(job)
	run := g.run("visual", g.startOK("visual"))
	for member, want := range map[string]any{"ExecutionClass": "FLEX", "Timeout": json.Number("90"), "WorkerType": "G.1X", "NumberOfWorkers": json.Number("2"), "GlueVersion": "4.0", "JobRunQueuingEnabled": true, "Attempt": json.Number("0")} {
		if run[member] != want {
			t.Fatalf("%s is %v, want %v in %v", member, run[member], want, run)
		}
	}
	// The request overrides the job; a job without settings reports the documented timeout default.
	r := g.start(map[string]any{"JobName": "visual", "Timeout": 5, "WorkerType": "G.2X", "NumberOfWorkers": 7, "ExecutionClass": "STANDARD", "JobRunQueuingEnabled": false})
	expect(t, r, 200, "")
	run = g.run("visual", str(r.body["JobRunId"]))
	if run["Timeout"] != json.Number("5") || run["WorkerType"] != "G.2X" || run["NumberOfWorkers"] != json.Number("7") || run["ExecutionClass"] != "STANDARD" || run["JobRunQueuingEnabled"] != false {
		t.Fatalf("override %v", run)
	}
	plain := glueVisualJob("glue-role")
	plain["Name"] = "plain"
	delete(plain, "WorkerType")
	delete(plain, "NumberOfWorkers")
	delete(plain, "GlueVersion")
	g.job(plain)
	run = g.run("plain", g.startOK("plain"))
	if run["Timeout"] != json.Number("2880") || run["ExecutionClass"] != "STANDARD" || run["WorkerType"] != nil {
		t.Fatalf("defaults %v", run)
	}
}

func TestGlueRunAcceptsADroppedMappingThatNamesAToKey(t *testing.T) {
	g := newGlueRunHarness(t)
	g.s3.objects["in/fruit.csv"] = []byte(glueCSV)
	g.job(glueMutate(glueVisualJob("glue-role"), func(j map[string]any) {
		glueNode(j, "node-2", "ApplyMapping")["Mapping"].([]any)[3].(map[string]any)["ToKey"] = "note_out"
	}))
	id := g.startOK("visual")
	if run := g.run("visual", id); run["JobRunState"] != "SUCCEEDED" || strings.Contains(string(g.s3.objects["out/fruit/run-"+id+"-part-r-00000"]), "note_out") {
		t.Fatalf("run %v", run)
	}
}

func TestGlueFailedOutputWriteLeavesNoPartialObject(t *testing.T) {
	g := newGlueRunHarness(t)
	g.s3.objects["in/fruit.csv"] = []byte(glueCSV)
	inject(t, g.db, "CREATE TABLE glue_probe(v INTEGER)")
	// The hook stores a partial object, as an S3 write that fails halfway would, then reports a denied write.
	g.engine.cfg.GlueObject = func(ctx context.Context, tx *sql.Tx, r GlueObjectRequest) ([]byte, error) {
		if r.Write {
			if _, err := tx.ExecContext(ctx, "INSERT INTO glue_probe VALUES(1)"); err != nil {
				return nil, err
			}
			return nil, &GlueObjectError{"Access denied writing " + r.Bucket + "/" + r.Key}
		}
		return g.s3.hook(ctx, tx, r)
	}
	g.job(glueVisualJob("glue-role"))
	run := g.run("visual", g.startOK("visual"))
	if run["JobRunState"] != "FAILED" || !strings.Contains(str(run["ErrorMessage"]), "Access denied writing") {
		t.Fatalf("run %v", run)
	}
	var partial int
	if err := g.db.QueryRow("SELECT count(*) FROM glue_probe").Scan(&partial); err != nil || partial != 0 {
		t.Fatalf("partial output rows %d: %v", partial, err)
	}
	if g.runCount() != 1 {
		t.Fatalf("runs %d", g.runCount())
	}
}

func TestGlueJobRunStoreFaultFailsTheStartAndRecordsNothing(t *testing.T) {
	// A fault of the object store that is not a modeled object failure (a
	// broken disk, not a missing object) fails StartJobRun as an internal error
	// and undoes everything the run did, including what the store wrote.
	for name, write := range map[string]bool{"source read": false, "target write": true} {
		t.Run(name, func(t *testing.T) {
			g := newGlueRunHarness(t)
			g.s3.objects["in/fruit.csv"] = []byte(glueCSV)
			inject(t, g.db, "CREATE TABLE glue_probe(v INTEGER)")
			g.engine.cfg.GlueObject = func(ctx context.Context, tx *sql.Tx, r GlueObjectRequest) ([]byte, error) {
				if r.Write != write {
					return g.s3.hook(ctx, tx, r)
				}
				if _, err := tx.ExecContext(ctx, "INSERT INTO glue_probe VALUES(1)"); err != nil {
					return nil, err
				}
				return nil, errors.New("object store unavailable")
			}
			g.job(glueVisualJob("glue-role"))
			expect(t, g.start(map[string]any{"JobName": "visual"}), 500, "InternalServiceException")
			var probe int
			if err := g.db.QueryRow("SELECT count(*) FROM glue_probe").Scan(&probe); err != nil || probe != 0 {
				t.Fatalf("store writes kept: %d %v", probe, err)
			}
			if g.runCount() != 0 || len(g.s3.written()) != 0 {
				t.Fatalf("runs %d, written %v", g.runCount(), g.s3.written())
			}
			if list := g.json1("glue", "GetJobRuns", map[string]any{"JobName": "visual"}); len(list.body["JobRuns"].([]any)) != 0 {
				t.Fatalf("lists %s", list.raw)
			}
		})
	}
}

func TestGlueJobRunRefusesAStoredMappingEntryThatIsNotAnObject(t *testing.T) {
	g := newGlueRunHarness(t)
	g.s3.objects["in/fruit.csv"] = []byte(glueCSV)
	document := `{"Name":"damaged","JobMode":"VISUAL","Role":"glue-role","Command":{"Name":"glueetl"},"CodeGenConfigurationNodes":{"a":{"S3CsvSource":{"Name":"A","Paths":["s3://in/fruit.csv"],"QuoteChar":"quote","WithHeader":true}},"b":{"ApplyMapping":{"Name":"B","Inputs":["a"],"Mapping":["id"]}},"c":{"S3DirectTarget":{"Name":"C","Inputs":["b"],"Path":"s3://out/p","Format":"csv"}}}}`
	inject(t, g.db, fmt.Sprintf("INSERT INTO aws_catalog_resources VALUES('glue','us-east-1','job','','damaged','damaged','arn:aws:glue:us-east-1:000000000000:job/damaged',%s,'{}',777,1)", sqlQuote(document)))
	r := g.start(map[string]any{"JobName": "damaged"})
	expect(t, r, 400, "InvalidInputException")
	if !strings.Contains(r.raw, "Mapping entries must be objects.") {
		t.Fatalf("message %s", r.raw)
	}
	if g.runCount() != 0 || g.s3.count() != 0 {
		t.Fatal("refused start changed state")
	}
}
