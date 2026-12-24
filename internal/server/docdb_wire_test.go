package server

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

type mongoClient struct {
	t *testing.T
	net.Conn
}

func (h *portHost) mongo(suffix string) *mongoClient {
	return &mongoClient{h.t, h.dial(h.port(suffix))}
}

// bsonOf encodes JSON. A string that starts with "base64:" becomes binary data.
func bsonOf(t *testing.T, in *json.Decoder, end json.Delim) []byte {
	out := make([]byte, 4)
	for i := 0; in.More(); i++ {
		name := strconv.Itoa(i)
		if end == '}' {
			key, _ := in.Token()
			name = key.(string)
		}
		token, err := in.Token()
		if err != nil {
			t.Fatal(err)
		}
		kind, value := byte(0x0a), []byte(nil)
		switch v := token.(type) {
		case json.Delim:
			kind, value = 0x03, bsonOf(t, in, v+2)
			if v == '[' {
				kind = 0x04
			}
		case bool:
			kind, value = 0x08, map[bool][]byte{true: {1}, false: {0}}[v]
		case json.Number:
			f, _ := v.Float64()
			kind, value = 0x01, binary.LittleEndian.AppendUint64(nil, math.Float64bits(f))
			if n, err := v.Int64(); err == nil && int64(int32(n)) == n {
				kind, value = 0x10, binary.LittleEndian.AppendUint32(nil, uint32(n))
			} else if err == nil {
				kind, value = 0x12, binary.LittleEndian.AppendUint64(nil, uint64(n))
			}
		case string:
			if data, found := strings.CutPrefix(v, "base64:"); found {
				raw, _ := base64.StdEncoding.DecodeString(data)
				kind, value = 0x05, append(binary.LittleEndian.AppendUint32(nil, uint32(len(raw))), append([]byte{4}, raw...)...)
			} else {
				kind, value = 0x02, append(binary.LittleEndian.AppendUint32(nil, uint32(len(v)+1)), v+"\x00"...)
			}
		}
		out = append(append(append(append(out, kind), name...), 0), value...)
	}
	_, _ = in.Token()
	out = append(out, 0)
	binary.LittleEndian.PutUint32(out, uint32(len(out)))
	return out
}

// textOf writes a document as JSON without quotes around names.
func textOf(in []byte, list bool) string {
	var parts []string
	for in = in[4 : len(in)-1]; len(in) > 0; {
		kind := in[0]
		name, rest, _ := bytes.Cut(in[1:], []byte{0})
		size, text := 0, "?"
		switch kind {
		case 0x01:
			size, text = 8, fmt.Sprintf("%.2f", math.Float64frombits(binary.LittleEndian.Uint64(rest)))
		case 0x02:
			size = 4 + int(binary.LittleEndian.Uint32(rest))
			text = string(rest[4 : size-1])
		case 0x03, 0x04:
			size = int(binary.LittleEndian.Uint32(rest))
			text = textOf(rest[:size], kind == 0x04)
		case 0x05:
			size = 5 + int(binary.LittleEndian.Uint32(rest))
			text = string(rest[5:size])
		case 0x07:
			size, text = 12, "id"
		case 0x08:
			size, text = 1, strconv.FormatBool(rest[0] == 1)
		case 0x09, 0x12:
			size, text = 8, strconv.FormatInt(int64(binary.LittleEndian.Uint64(rest)), 10)
		case 0x0a:
			text = "null"
		case 0x10:
			size, text = 4, strconv.Itoa(int(int32(binary.LittleEndian.Uint32(rest))))
		}
		if !list {
			text = string(name) + ":" + text
		}
		parts, in = append(parts, text), rest[size:]
	}
	if list {
		return "[" + strings.Join(parts, " ") + "]"
	}
	return "{" + strings.Join(parts, " ") + "}"
}

// raw sends one message that says it has size bytes after its header.
func (c *mongoClient) raw(size int, body []byte) string {
	head := binary.LittleEndian.AppendUint32(nil, uint32(16+size))
	head = binary.LittleEndian.AppendUint32(binary.LittleEndian.AppendUint64(head, 7), 2013)
	if _, err := c.Write(append(head, body...)); err != nil {
		return err.Error()
	}
	if _, err := io.ReadFull(c, head); err != nil {
		return err.Error()
	}
	reply := make([]byte, binary.LittleEndian.Uint32(head)-16)
	if _, err := io.ReadFull(c, reply); err != nil {
		return err.Error()
	}
	return textOf(reply[5:], false)
}

// send runs a command, in the database shop unless it names another.
func (c *mongoClient) send(command string) string {
	if !strings.Contains(command, `"$db"`) {
		command = strings.TrimSuffix(command, "}") + `,"$db":"shop"}`
	}
	in := json.NewDecoder(strings.NewReader(command))
	in.UseNumber()
	_, _ = in.Token()
	body := append(make([]byte, 5), bsonOf(c.t, in, '}')...)
	return c.raw(len(body), body)
}

// expect sends commands, one per line, each with a part of its reply.
func (c *mongoClient) expect(dialog string) {
	c.t.Helper()
	for _, line := range strings.FieldsFunc(dialog, func(r rune) bool { return r == '\n' }) {
		command, want, found := strings.Cut(strings.TrimSpace(line), " => ")
		if !found {
			continue
		}
		if got := c.send(command); !strings.Contains(got, want) {
			c.t.Fatalf("%s\n got %s\nwant %s", command, got, want)
		}
	}
}

// signIn is SCRAM-SHA-256. It returns the last reply of the server.
func (c *mongoClient) signIn(user, secret string) string {
	sasl := func(command, payload string) string {
		return c.send(command + `,"payload":"base64:` + base64.StdEncoding.EncodeToString([]byte(payload)) + `","$db":"admin"}`)
	}
	first := sasl(`{"saslStart":1,"mechanism":"SCRAM-SHA-256","options":{"skipEmptyExchange":true}`, "n,,n="+user+",r=client")
	challenge := regexp.MustCompile(`payload:(r=(client\S+),s=(\S+),i=(\d+)) `).FindStringSubmatch(first)
	if challenge == nil {
		return first
	}
	salt, _ := base64.StdEncoding.DecodeString(challenge[3])
	rounds, _ := strconv.Atoi(challenge[4])
	salted, err := pbkdf2.Key(sha256.New, secret, salt, rounds, 32)
	if err != nil {
		c.t.Fatal(err)
	}
	mac := func(key []byte, text string) []byte {
		h := hmac.New(sha256.New, key)
		h.Write([]byte(text))
		return h.Sum(nil)
	}
	key, last := mac(salted, "Client Key"), "c=biws,r="+challenge[2]
	signed := "n=" + user + ",r=client," + challenge[1] + "," + last
	stored := sha256.Sum256(key)
	subtle.XORBytes(key, key, mac(stored[:], signed))
	reply := sasl(`{"saslContinue":1,"conversationId":1`, last+",p="+base64.StdEncoding.EncodeToString(key))
	if want := "done:true payload:v=" + base64.StdEncoding.EncodeToString(mac(mac(salted, "Server Key"), signed)); strings.Contains(reply, "ok:1.00") && !strings.Contains(reply, want) {
		c.t.Fatal("the server did not prove that it knows the secret:", reply)
	}
	return reply
}

func (h *portHost) documentDB(engine string) {
	h.t.Helper()
	h.aws(h.token, "rds", "2014-10-31", "Action=CreateDBCluster&DBClusterIdentifier=app&MasterUsername=unused&Engine="+engine, 200)
	h.aws(h.token, "rds", "2014-10-31", "Action=CreateDBInstance&DBInstanceIdentifier=app-1&DBInstanceClass=db.r6g.large&DBClusterIdentifier=app&Engine="+engine, 200)
}

// ready waits until a cluster serves clients and returns a signed-in one.
func (h *portHost) ready() *mongoClient {
	h.t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if !strings.Contains(h.describeDB(), "<Port>") {
			continue
		}
		if c := h.mongo(":cluster:app"); strings.Contains(c.signIn("TCSIMOPERATOR", h.token), "ok:1.00") {
			return c
		}
	}
	h.t.Fatal("the cluster does not serve clients")
	return nil
}

func (h *portHost) describeDB() string {
	return h.aws(h.token, "rds", "2014-10-31", "Action=DescribeDBClusters&DBClusterIdentifier=app", 200)
}

func TestADocumentDBClusterServesMongoClients(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.sqlite")
	h := startPorts(t, path)
	h.documentDB("docdb")
	if early := h.mongo(":cluster:app").send(`{"hello":1}`); !strings.Contains(early, "code:91") || strings.Contains(h.describeDB(), "<Port>") {
		t.Fatal("a creating cluster serves clients:", early, h.describeDB())
	}
	c := h.ready()

	stranger := h.mongo(":cluster:app")
	stranger.expect(`
		{"hello":1} => isWritablePrimary:true
		{"ping":1} => ok:1.00
		{"find":"c"} => code:13`)
	for _, user := range [][2]string{{"TCSIMOPERATOR", "wrong"}, {"TCSIMNOBODY", "wrong"}} {
		if got := h.mongo(":cluster:app").signIn(user[0], user[1]); got != "{ok:0.00 errmsg:Authentication failed. code:18}" {
			t.Fatal(user, got)
		}
	}
	var action atomic.Value
	action.Store("rds:DescribeDBClusters")
	key, err := h.access.sdk.Issue(aws.STSSessionRequest{Principal: "app", RoleARN: "arn:aws:iam::000000000000:role/app", RoleID: "AROA-app", SessionName: "drill", Duration: 15 * time.Minute,
		Validate: func(context.Context) error { return nil },
		Snapshot: func(context.Context) (core.Policy, error) {
			return core.Policy{Version: "2012-10-17", Statement: []core.Statement{{Effect: "Allow", Action: core.StringList{action.Load().(string)}, Resource: core.StringList{"arn:aws:rds:us-east-1:000000000000:cluster:app"}}}}, nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	if got := h.mongo(":cluster:app").signIn(key.AccessKeyID, key.SecretAccessKey); !strings.Contains(got, "code:13") {
		t.Fatal("an identity without permission signed in:", got)
	}
	action.Store("rds:ModifyDBCluster")
	app := h.mongo(":cluster:app")
	if got := app.signIn(key.AccessKeyID, key.SecretAccessKey); !strings.Contains(got, "ok:1.00") {
		t.Fatal(got)
	}

	c.expect(`
		{"insert":"c","documents":[{"_id":1,"n":1,"tags":["a","b"],"at":[{"x":1},{"x":5}]},{"_id":2,"n":2.5},{"_id":3,"n":null},{"_id":4}]} => {n:4 ok:1.00}
		{"find":"c","filter":{"tags":"b","at.x":{"$gt":4}},"projection":{"n":1}} => firstBatch:[{_id:1 n:1}]
		{"find":"c","filter":{"n":null},"projection":{"n":0}} => firstBatch:[{_id:3} {_id:4}]
		{"find":"c","filter":{"at.x":{"$elemMatch":{"$gt":1}}}} => firstBatch:[]
		{"find":"c","filter":{"at":{"$elemMatch":{"x":{"$gt":1,"$lt":6}}}},"projection":{"_id":1}} => firstBatch:[{_id:1}]
		{"find":"c","filter":{"$or":[{"n":{"$lt":2}},{"tags":{"$exists":false}}],"n":{"$not":{"$gt":2}}},"sort":{"_id":-1},"limit":2,"projection":{"_id":1}} => firstBatch:[{_id:4} {_id:3}]
		{"find":"c","filter":{"tags":{"$regex":"^B","$options":"i"}},"projection":{"_id":1}} => firstBatch:[{_id:1}]
		{"update":"c","updates":[{"q":{"_id":1},"u":{"$inc":{"n":1.5},"$push":{"tags":{"$each":["c","d"]}},"$set":{"at.0.x":9,"new.y":1}}}]} => {n:1 nModified:1 ok:1.00}
		{"find":"c","filter":{"_id":1}} => [{_id:1 n:2.50 tags:[a b c d] at:[{x:9} {x:5}] new:{y:1}}]
		{"update":"c","updates":[{"q":{"_id":1},"u":{"$pull":{"tags":{"$in":["a","b"]}},"$unset":{"at":1,"new.y":1}}},{"q":{"_id":9,"k":{"$gt":1}},"u":{"$setOnInsert":{"v":1}},"upsert":true}]} => {n:2 nModified:1 upserted:[{index:1 _id:9}] ok:1.00}
		{"find":"c","filter":{"_id":{"$in":[1,9]}}} => [{_id:1 n:2.50 tags:[c d] new:{}} {_id:9 v:1}]
		{"update":"c","updates":[{"q":{"_id":1},"u":{"$set":{"_id":5}}}]} => code:66
		{"update":"c","updates":[{"q":{"_id":1},"u":{"$set":{"a.b":5},"$inc":{"a":1}}}]} => code:40
		{"update":"c","updates":[{"q":{},"u":{"$inc":{"tags":1}},"multi":true}]} => {n:0 nModified:0 writeErrors:
		{"find":"c","filter":{"tags":1}} => firstBatch:[]
		{"findAndModify":"c","query":{"_id":9},"update":{"v":2},"new":true} => value:{_id:9 v:2}
		{"findAndModify":"c","query":{"v":2},"remove":true} => value:{_id:9 v:2}
		{"distinct":"c","key":"tags"} => values:[c d]
		{"count":"c","query":{"n":2.5}} => {n:2 ok:1.00}
		{"aggregate":"c","pipeline":[{"$group":{"_id":"$n","n":{"$sum":1},"ids":{"$push":"$_id"}}},{"$sort":{"n":-1,"_id":1}},{"$project":{"_id":0,"n":1,"ids":1}}],"cursor":{}} => firstBatch:[{n:2 ids:[3 4]} {n:2 ids:[1 2]}]
		{"delete":"c","deletes":[{"q":{"n":2.5},"limit":1}]} => {n:1 ok:1.00}

		{"createIndexes":"c","indexes":[{"key":{"mail":1},"name":"mail","unique":true,"sparse":true}]} => numIndexesAfter:2
		{"insert":"c","documents":[{"_id":10,"mail":["a","b"]},{"_id":11,"mail":"b"},{"_id":12,"mail":"d"}]} => {n:1 writeErrors:[{index:1 code:11000
		{"insert":"c","ordered":false,"documents":[{"_id":10},{"_id":11,"mail":"b"},{"_id":12,"mail":"d"}]} => {n:1 writeErrors:[{index:0 code:11000
		{"update":"c","updates":[{"q":{"_id":10},"u":{"$set":{"mail":"c"}}},{"q":{"_id":12},"u":{"$set":{"mail":"c"}}},{"q":{"_id":12},"u":{"$set":{"mail":"b"}}}],"ordered":false} => {n:2 nModified:2 writeErrors:[{index:1
		{"createIndexes":"c","indexes":[{"key":{"n":1},"name":"n","unique":true}]} => code:11000
		{"listIndexes":"c"} => name:mail unique:true sparse:true}]
		{"find":"c","filter":{},"hint":"mail"} => code:303
		{"insert":"c","documents":[{"_id":20}],"nothing":1} => code:303
		{"find":"c","filter":{"_id":20}} => firstBatch:[]
		{"insert":"c","documents":[{}],"writeConcern":{"w":3}} => code:96
		{"insert":"c","documents":[{}],"lsid":{"id":"base64:AAAAAAAAAAAAAAAAAAAAAA=="},"txnNumber":1,"startTransaction":true,"autocommit":false} => code:303
		{"mapReduce":"c"} => code:59

		{"insert":"r","documents":[{}],"lsid":{"id":"base64:AAAAAAAAAAAAAAAAAAAAAA=="},"txnNumber":5} => {n:1 ok:1.00}
		{"insert":"r","documents":[{}],"lsid":{"id":"base64:AAAAAAAAAAAAAAAAAAAAAA=="},"txnNumber":5} => {n:1 ok:1.00}
		{"insert":"r","documents":[{}],"lsid":{"id":"base64:AAAAAAAAAAAAAAAAAAAAAA=="},"txnNumber":4} => code:225
		{"count":"r"} => {n:1 ok:1.00}`)

	// A cursor belongs to its user, and to the cluster and the collection.
	id := regexp.MustCompile(` id:(\d+) `).FindStringSubmatch(c.send(`{"find":"c","batchSize":2}`))[1]
	if got := app.send(`{"getMore":` + id + `,"collection":"c"}`); !strings.Contains(got, "code:43") {
		t.Fatal("another user reads a cursor:", got)
	}
	c.expect(`
		{"getMore":` + id + `,"collection":"r"} => code:43
		{"getMore":` + id + `,"collection":"c","batchSize":1} => nextBatch:[{_id:4}] id:` + id + `
		{"getMore":` + id + `,"collection":"c"} => nextBatch:[{_id:10 mail:c} {_id:12 mail:b}] id:0
		{"getMore":` + id + `,"collection":"c"} => code:43`)

	action.Store("rds:DescribeDBClusters")
	if got := app.send(`{"count":"c"}`) + app.send(`{"ping":1}`); !strings.Contains(got, "code:13}") || !strings.HasSuffix(got, "EOF") {
		t.Fatal("a changed policy does not end the connection:", got)
	}

	// Documents outlive a restart, and end with the cluster.
	h.stop()
	h = startPorts(t, path)
	c = h.ready()
	c.expect(`{"count":"c"} => {n:5 ok:1.00}`)
	h.aws(h.token, "rds", "2014-10-31", "Action=StopDBCluster&DBClusterIdentifier=app", 200)
	if got := c.send(`{"count":"c"}`); !strings.Contains(got, "code:91") && !strings.Contains(got, "EOF") && !strings.Contains(got, "reset") {
		t.Fatal("a stopped cluster answers:", got)
	}
	time.Sleep(3100 * time.Millisecond) // stopping lasts 3 seconds
	h.aws(h.token, "rds", "2014-10-31", "Action=StartDBCluster&DBClusterIdentifier=app", 200)
	c = h.ready()
	c.expect(`{"count":"c"} => {n:5 ok:1.00}`)
	h.aws(h.token, "rds", "2014-10-31", "Action=DeleteDBInstance&DBInstanceIdentifier=app-1", 200)
	h.aws(h.token, "rds", "2014-10-31", "Action=DeleteDBCluster&DBClusterIdentifier=app&SkipFinalSnapshot=true", 200)
	if got := c.send(`{"insert":"c","documents":[{}]}`); !strings.Contains(got, "code:91") && !strings.Contains(got, "EOF") && !strings.Contains(got, "reset") {
		t.Fatal("a client writes to a deleted cluster:", got)
	}
	h.documentDB("docdb")
	h.ready().expect(`{"listDatabases":1,"$db":"admin"} => {databases:[] `)
	h.stop()
	db, err := sql.Open("sqlite3", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, table := range []string{"collections", "indexes", "documents", "keys", "writes"} {
		var left int
		if err := db.QueryRow("SELECT count(*) FROM aws_docdb_" + table).Scan(&left); err != nil || left != 0 {
			t.Fatal("a deleted cluster leaves data:", table, left, err)
		}
	}
}

func TestDocumentDBRefusesWhatCostsTooMuch(t *testing.T) {
	h := startPorts(t, filepath.Join(t.TempDir(), "state.sqlite"))
	h.documentDB("docdb")
	c := h.ready()
	if got := h.mongo(":cluster:app").raw(20<<10, nil); !strings.Contains(got, "larger than the simulator allows") {
		t.Fatal("a client that did not sign in sends much:", got)
	}
	if got := h.mongo(":cluster:app").raw(11, []byte{0, 0, 0, 0, 0, 200, 0, 0, 0, 3, 0}); !strings.Contains(got, "not valid BSON") {
		t.Fatal(got)
	}

	many := func(n int, item func(int) string) string {
		var items []string
		for i := range n {
			items = append(items, item(i))
		}
		return strings.Join(items, ",")
	}
	c.expect(`
		{"insert":"wide","documents":[{"_id":1,"e":[` + many(50_000, func(int) string { return "0" }) + `]},{"_id":2}]} => {n:2 ok
		{"aggregate":"wide","pipeline":[{"$project":{` + many(2000, func(i int) string { return fmt.Sprintf(`"e.f%d":"$_id"`, i) }) + `}}],"cursor":{}} => code:39
		{"insert":"wide","documents":[` + many(30, func(int) string { return "{}" }) + `]} => {n:30 ok
		{"aggregate":"wide","pipeline":[{"$group":{"_id":"$_id","f":{"$first":[` + many(100_000, func(int) string { return "0" }) + `]}}}],"cursor":{}} => code:39
		{"drop":"wide"} => ok:1.00
		{"distinct":"wide","key":"e"} => values:[]
		{"createIndexes":"wide","indexes":[{"key":{"` + strings.Repeat("k", 4096) + `":1},"name":"k"}]} => code:67`)

	mega := `"` + strings.Repeat("m", 1<<20-100) + `"`
	for i := range 16 {
		if got := c.send(fmt.Sprintf(`{"insert":"big","documents":[{"_id":%d,"m":%s}]}`, i, strings.Replace(mega, "m", string(rune('a'+i)), 1))); !strings.Contains(got, "{n:1 ok") && i < 15 {
			t.Fatal(i, got)
		}
	}
	c.expect(`
		{"insert":"big","documents":[{"m":` + mega + `}]} => code:14031
		{"insert":"big","documents":[{"m":` + strings.TrimSuffix(mega, `"`) + mega[1:] + `}]} => code:17419
		{"find":"big","filter":{"m":{"$regex":"(m|n)*x$"}}} => code:39
		{"aggregate":"big","pipeline":[{"$project":{"a":"$$ROOT","b":"$$ROOT"}}],"cursor":{}} => code:17419
		{"aggregate":"big","pipeline":[{"$group":{"_id":[` + many(3000, func(int) string { return `"$m"` }) + `]}}],"cursor":{}} => code:39
		{"aggregate":"big","pipeline":[{"$group":{"_id":1,"m":{"$push":[` + many(3000, func(int) string { return `"$m"` }) + `]}}}],"cursor":{}} => code:39
		{"distinct":"big","key":"m"} => distinct returns at most 3 MB
		{"update":"big","updates":[` + many(40, func(int) string { return `{"q":{"m":"none"},"u":{"$set":{"x":1}}}` }) + `,{"q":{"_id":1},"u":{"m":1}}]} => code:39
		{"update":"big","updates":[{"q":{"_id":1},"u":{"m":1}},` + many(40, func(int) string { return `{"q":{"m":"none"},"u":{"$set":{"x":1}}}` }) + `]} => code:39
		{"count":"big","query":{"m":1}} => {n:0 ok`)
	for i := range 40 {
		if got := c.send(`{"find":"big","batchSize":1}`); !strings.Contains(got, "ok:1.00") {
			if !strings.Contains(got, "cursors of a cluster") || i < 1 {
				t.Fatal(i, len(got))
			}
			return
		}
	}
	t.Fatal("no limit for cursors")
}

func TestNeptuneClustersHaveNoPort(t *testing.T) {
	h := startPorts(t, filepath.Join(t.TempDir(), "state.sqlite"))
	h.documentDB("neptune")
	time.Sleep(4500 * time.Millisecond) // creating lasts 3 seconds, and ports are matched each second
	if ports, cluster := h.list(h.token), h.describeDB(); len(ports) != 0 || !strings.Contains(cluster, "<Status>available</Status>") || strings.Contains(cluster, "Endpoint") {
		t.Fatal(ports, cluster)
	}
}
