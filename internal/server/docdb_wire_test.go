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
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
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

func (h *portHost) mongo(cluster string) *mongoClient {
	return &mongoClient{h.t, h.dial(h.port(":cluster:" + cluster))}
}

// bsonOf encodes JSON. A string that starts with "base64:" becomes binary data,
// and one that starts with "bson:" has the type and value of any element in hex.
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
			if data, found := strings.CutPrefix(v, "bson:"); found {
				raw, _ := hex.DecodeString(data)
				kind, value = raw[0], raw[1:]
			} else if data, found := strings.CutPrefix(v, "base64:"); found {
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

// mongoMessage has a header that says that size bytes follow it.
func mongoMessage(op uint32, size int, body []byte) []byte {
	head := binary.LittleEndian.AppendUint32(nil, uint32(16+size))
	head = binary.LittleEndian.AppendUint32(binary.LittleEndian.AppendUint64(head, 7), op)
	return append(head, body...)
}

// raw sends a message and returns the reply, or "gone" when there is none
// because the connection ended. The system can say that in several ways.
func (c *mongoClient) raw(op uint32, size int, body []byte) string {
	head := make([]byte, 16)
	_ = c.SetDeadline(time.Now().Add(20 * time.Second)) // for each reply, not for the test
	_, err := c.Write(mongoMessage(op, size, body))
	if err == nil {
		_, err = io.ReadFull(c, head)
	}
	if errors.Is(err, os.ErrDeadlineExceeded) {
		c.t.Fatal("no reply")
	}
	if err != nil {
		return "gone"
	}
	reply := make([]byte, binary.LittleEndian.Uint32(head)-16)
	if _, err := io.ReadFull(c, reply); err != nil {
		c.t.Fatal(err)
	}
	return textOf(reply[map[uint32]int{1: 20, 2013: 5}[binary.LittleEndian.Uint32(head[12:])]:], false)
}

// document encodes a command, in the database shop unless it names another.
func (c *mongoClient) document(command string) []byte {
	if !strings.Contains(command, `"$db"`) {
		command = strings.TrimSuffix(command, "}") + `,"$db":"shop"}`
	}
	return c.bson(command)
}

func (c *mongoClient) bson(document string) []byte {
	in := json.NewDecoder(strings.NewReader(document))
	in.UseNumber()
	_, _ = in.Token()
	return bsonOf(c.t, in, '}')
}

// message sends a command with flags and with further sections or a checksum.
func (c *mongoClient) message(flags byte, command, more string) string {
	body := append(append([]byte{flags, 0, 0, 0, 0}, c.document(command)...), more...)
	return c.raw(2013, len(body), body)
}

func (c *mongoClient) send(command string) string { return c.message(0, command, "") }

func repeated(n int, item func(int) string) string {
	items := make([]string, n)
	for i := range items {
		items[i] = item(i)
	}
	return strings.Join(items, ",")
}

// mongoWords stand for what would make a dialog hard to read.
var mongoWords = strings.NewReplacer(
	"SESSION", `"lsid":{"id":"base64:AAAAAAAAAAAAAAAAAAAAAA=="}`,
	"NAN", `"bson:01000000000000f87f"`,
	"MINKEY", `"bson:ff"`,
	"DECIMAL", `"bson:1301000000000000000000000000004030"`,
	"REGEX", `"bson:0b5e610000"`, // ^a
	"3KB", `"`+strings.Repeat("k", 3000)+`"`,
	"70KB", `"`+strings.Repeat("h", 70_000)+`"`,
	"1MB", `"`+strings.Repeat("m", 1<<20-100)+`"`,
	"DEEP", strings.Repeat(`{"a":`, 200)+"1"+strings.Repeat("}", 200),
	"64INDEXES", repeated(64, func(i int) string { return fmt.Sprintf(`{"key":{"f%d":1},"name":"f%d"}`, i, i) }),
	"501STAGES", repeated(501, func(int) string { return `{"$skip":0}` }),
	"33000IDS", repeated(33_000, strconv.Itoa),
)

// expect sends commands, one per line, each with a part of its reply.
func (c *mongoClient) expect(dialog string) {
	c.t.Helper()
	for _, line := range strings.FieldsFunc(dialog, func(r rune) bool { return r == '\n' }) {
		command, want, found := strings.Cut(strings.TrimSpace(line), " => ")
		if !found {
			continue
		}
		if got := c.send(mongoWords.Replace(command)); !strings.Contains(got, want) {
			c.t.Fatalf("%.300s\n got %.2000s\nwant %s", command, got, want)
		}
	}
}

func (c *mongoClient) signIn(user, secret string) string {
	return c.scram(user, secret, "c=biws,r=", "")
}

// scram is SCRAM-SHA-256. The last message of the client has the nonce between
// before and after. scram returns the last reply of the server.
func (c *mongoClient) scram(user, secret, before, after string) string {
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
	key, last := mac(salted, "Client Key"), before+challenge[2]+after
	signed := "n=" + user + ",r=client," + challenge[1] + "," + last
	stored := sha256.Sum256(key)
	subtle.XORBytes(key, key, mac(stored[:], signed))
	reply := sasl(`{"saslContinue":1,"conversationId":1`, last+",p="+base64.StdEncoding.EncodeToString(key))
	if want := "done:true payload:v=" + base64.StdEncoding.EncodeToString(mac(mac(salted, "Server Key"), signed)); strings.Contains(reply, "ok:1.00") && !strings.Contains(reply, want) {
		c.t.Fatal("the server did not prove that it knows the secret:", reply)
	}
	return reply
}

func (h *portHost) rds(query string) string {
	h.t.Helper()
	return h.aws(h.token, "rds", "2014-10-31", "Action="+query, 200)
}

func (h *portHost) documentDB(cluster, engine string, instances int) {
	h.t.Helper()
	h.rds("CreateDBCluster&MasterUsername=unused&DBClusterIdentifier=" + cluster + "&Engine=" + engine)
	for i := range instances {
		h.rds(fmt.Sprintf("CreateDBInstance&DBInstanceClass=db.r6g.large&DBClusterIdentifier=%s&DBInstanceIdentifier=%s-%d&Engine=%s", cluster, cluster, i, engine))
	}
}

// ready waits until a cluster serves clients and returns a signed-in one.
func (h *portHost) ready(cluster string) *mongoClient {
	h.t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if !strings.Contains(h.describeDB(cluster), "<Port>") {
			continue
		}
		if c := h.mongo(cluster); strings.Contains(c.signIn("TCSIMOPERATOR", h.token), "ok:1.00") {
			return c
		}
	}
	h.t.Fatal("the cluster does not serve clients")
	return nil
}

func (h *portHost) describeDB(cluster string) string {
	return h.rds("DescribeDBClusters&DBClusterIdentifier=" + cluster)
}

// changeStore changes the database of a simulator that is stopped.
func changeStore(t *testing.T, path, statements string) {
	t.Helper()
	db, err := sql.Open("sqlite3", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(statements); err != nil {
		t.Fatal(err)
	}
}

func TestADocumentDBClusterServesMongoClients(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.sqlite")
	h := startPorts(t, path)
	h.documentDB("app", "docdb", 2)
	h.documentDB("five", "docdb&EngineVersion=5.0.0", 1)
	if early := h.mongo("app").send(`{"hello":1}`); !strings.Contains(early, "code:91") || strings.Contains(h.describeDB("app"), "<Port>") {
		t.Fatal("a creating cluster serves clients:", early, h.describeDB("app"))
	}
	c, five := h.ready("app"), h.ready("five")
	if instances := h.rds("DescribeDBInstances"); strings.Count(instances, "<Endpoint>") != 2 {
		t.Fatal("not only the writers have an endpoint:", instances)
	}

	h.mongo("app").expect(`
		{"hello":1} => isWritablePrimary:true
		{"hello":1,"apiVersion":"1"} => code:303
		{"hello":1,"loadBalanced":true} => code:303
		{"ping":1} => ok:1.00
		{"find":"c"} => code:13
		{"saslStart":1,"mechanism":"SCRAM-SHA-1","payload":"base64:biwsbj14LHI9eQ=="} => code:301
		{"saslStart":1,"mechanism":"SCRAM-SHA-256","payload":"base64:biwsbj14LHI9eQ=="} => done:false
		{"saslStart":1,"mechanism":"SCRAM-SHA-256","payload":"base64:biwsbj14LHI9eQ=="} => code:18
		{"ping":1} => gone`)
	for _, proof := range [][4]string{
		{"TCSIMOPERATOR", "wrong", "c=biws,r=", ""},
		{"TCSIMNOBODY", "wrong", "c=biws,r=", ""},
		{"TCSIMOPERATOR", h.token, "c=eSws,r=", ""}, // says that the server offered no channel binding
		{"TCSIMOPERATOR", h.token, "c=biws,r=", "x"},
	} {
		if got := h.mongo("app").scram(proof[0], proof[1], proof[2], proof[3]); got != "{ok:0.00 errmsg:Authentication failed. code:18}" {
			t.Fatal(proof, got)
		}
	}
	if got := c.signIn("TCSIMOPERATOR", h.token); !strings.Contains(got, "code:20") {
		t.Fatal("a client signs in for the second time:", got)
	}

	// Messages: OP_QUERY, a checksum, a flag that must be known, and sections.
	old := func(command string) string {
		body := append([]byte("\x00\x00\x00\x00shop.$cmd\x00\x00\x00\x00\x00\xff\xff\xff\xff"), c.document(command)...)
		return h.mongo("app").raw(2004, len(body), body)
	}
	silent := append([]byte{2, 0, 0, 0, 0}, c.document(`{"insert":"silent","documents":[{}]}`)...)
	find := append(make([]byte, 5), c.document(`{"find":"silent"}`)...)
	sequence := func(name, item string) string { // of one document
		rest := name + "\x00" + string(c.bson(item))
		return "\x01" + string(binary.LittleEndian.AppendUint32(nil, uint32(4+len(rest)))) + rest
	}
	for _, message := range [][2]string{
		{old(`{"isMaster":1}`), "ismaster:true"},
		{old(`{"count":"c"}`), "code:352"},
		{h.mongo("app").message(1, `{"ping":1}`, "none"), "checksum"},
		{h.mongo("app").message(4, `{"ping":1}`, ""), "flags"},
		{c.message(0, `{"insert":"sequence"}`, sequence("documents", `{"_id":1}`)), "{n:1 ok"},
		{h.mongo("app").message(0, `{"insert":"sequence","documents":[]}`, sequence("documents", `{}`)), "not valid BSON"},
		{c.raw(2013, len(silent), append(silent, mongoMessage(2013, len(find), find)...)), "firstBatch:[{_id:id}]"},
	} {
		if !strings.Contains(message[0], message[1]) {
			t.Fatal(message)
		}
	}
	// What is nested too deeply is refused alike in a list and in a sequence,
	// and the connection stays.
	for _, update := range [][2]string{
		{`{"q":{"_id":1},"u":DEEP}`, "{n:1 nModified:"},
		{`{"q":{"_id":1},"u":{"x":DEEP}}`, "{n:0 nModified:0 writeErrors:[{index:0 code:15"},
		{`{"q":{"_id":1},"u":{"$set":{"x":DEEP}}}`, "{ok:0.00 errmsg:A document is nested more than 200 levels deep. code:15"},
	} {
		item := mongoWords.Replace(update[0])
		for _, got := range []string{c.send(`{"update":"sequence","updates":[` + item + `]}`), c.message(0, `{"update":"sequence"}`, sequence("updates", item))} {
			if !strings.Contains(got, update[1]) {
				t.Fatal(update, got)
			}
			c.expect(`{"count":"sequence"} => {n:1 ok`)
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
	if got := h.mongo("app").signIn(key.AccessKeyID, key.SecretAccessKey); !strings.Contains(got, "code:13") {
		t.Fatal("an identity without permission signed in:", got)
	}
	action.Store("rds:ModifyDBCluster")
	app := h.mongo("app")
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
		{"insert":"c","documents":[{}],SESSION,"txnNumber":1,"startTransaction":true,"autocommit":false} => code:303
		{"mapReduce":"c"} => code:59

		{"insert":"r","documents":[{}],SESSION,"txnNumber":5} => {n:1 ok:1.00}
		{"insert":"r","documents":[{}],SESSION,"txnNumber":5} => {n:1 ok:1.00}
		{"insert":"r","documents":[{}],SESSION,"txnNumber":4} => code:225
		{"count":"r"} => {n:1 ok:1.00}
		{"insert":"r2","documents":[{"_id":1,"t":70KB}]} => {n:1 ok
		{"findAndModify":"r2","update":{"$set":{"x":1}},SESSION,"txnNumber":6} => updatedExisting:true
		{"findAndModify":"r2","update":{"$set":{"x":1}},SESSION,"txnNumber":6} => code:217
		{"delete":"r2","deletes":[{"q":{},"limit":0}],SESSION,"txnNumber":7} => code:301
		{"update":"r2","updates":[{"q":{},"u":{"$set":{"x":2}},"multi":true}],SESSION,"txnNumber":8} => code:301
		{"count":"r2",SESSION,"txnNumber":9} => code:301`)
	five.expect(`{"insert":"r","documents":[{}],SESSION,"txnNumber":1} => code:301`)
	c.expect(mongoSemantics)

	// A cursor belongs to its user, and to the cluster and the collection.
	open := func(c *mongoClient, collection string) string {
		return regexp.MustCompile(` id:(\d+) `).FindStringSubmatch(c.send(`{"find":"` + collection + `","batchSize":2}`))[1]
	}
	five.expect(`{"insert":"compared","documents":[{},{},{}]} => {n:3 ok`)
	id, killed, dropped, all, kept := open(c, "c"), open(c, "c"), open(c, "compared"), open(c, "groups"), open(five, "compared")
	for _, other := range []*mongoClient{app, five} {
		other.expect(`{"getMore":` + id + `,"collection":"c"} => code:43`)
	}
	c.expect(`
		{"killCursors":"c","cursors":[` + id + `],"nothing":1} => code:303
		{"killCursors":"c","cursors":[` + killed + `,` + killed + `]} => {cursorsKilled:[` + killed + `] cursorsNotFound:[` + killed + `]
		{"getMore":` + killed + `,"collection":"c"} => code:43
		{"drop":"compared"} => nIndexesWas:1
		{"getMore":` + dropped + `,"collection":"compared"} => code:43
		{"getMore":` + id + `,"collection":"r"} => code:43
		{"getMore":` + id + `,"collection":"c","batchSize":1} => nextBatch:[{_id:4}] id:` + id + `
		{"getMore":` + id + `,"collection":"c"} => nextBatch:[{_id:10 mail:c} {_id:12 mail:b}] id:0
		{"getMore":` + id + `,"collection":"c"} => code:43
		{"dropDatabase":1} => {dropped:shop ok
		{"getMore":` + all + `,"collection":"groups"} => code:43
		{"insert":"c","documents":[{}]} => {n:1 ok`)
	five.expect(`
		{"getMore":` + kept + `,"collection":"compared"} => nextBatch:[{_id:id}] id:0
		{"dropDatabase":1} => {dropped:shop ok`)

	action.Store("rds:DescribeDBClusters")
	app.expect(`
		{"count":"c"} => code:13}
		{"ping":1} => gone`)

	// Documents outlive a restart, and end with the cluster. The last write of a
	// session is forgotten after an hour, so its number starts anew.
	h.stop()
	changeStore(t, path, "UPDATE aws_docdb_writes SET at_ms=at_ms-3600001")
	h = startPorts(t, path)
	c = h.ready("app")
	c.expect(`
		{"count":"c"} => {n:1 ok
		{"insert":"c","documents":[{}],SESSION,"txnNumber":1} => {n:1 ok`)
	ended := func(command string) {
		t.Helper()
		if got := c.send(command); !strings.Contains(got, "code:91") && got != "gone" {
			t.Fatal("a cluster without an instance answers:", got)
		}
	}
	h.rds("StopDBCluster&DBClusterIdentifier=app")
	ended(`{"count":"c"}`)
	time.Sleep(3100 * time.Millisecond) // stopping lasts 3 seconds
	if ports := h.list(h.token); len(ports) != 1 {
		t.Fatal("a stopped cluster has a port:", ports)
	}
	h.rds("StartDBCluster&DBClusterIdentifier=app")
	c = h.ready("app")
	c.expect(`{"count":"c"} => {n:2 ok:1.00}`)
	h.rds("DeleteDBInstance&DBInstanceIdentifier=app-0")
	h.rds("DeleteDBInstance&DBInstanceIdentifier=app-1")
	h.rds("DeleteDBCluster&DBClusterIdentifier=app&SkipFinalSnapshot=true")
	ended(`{"insert":"c","documents":[{}]}`)
	h.documentDB("app", "docdb", 1)
	h.ready("app").expect(`{"listDatabases":1,"$db":"admin"} => {databases:[] `)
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

// mongoSemantics is what each operation makes of values and refuses. Every
// group has a collection of its own.
const mongoSemantics = `
	{"find":"c","readConcern":{"level":"snapshot"}} => code:303
	{"insert":"c","documents":[{}],"readConcern":{"level":"local"}} => code:303
	{"insert":"c","documents":[{}],"lsid":{"id":"base64:AA=="}} => lsid
	{"create":"c","$db":"admin"} => code:73
	{"create":"c"} => code:48

	{"insert":"changed","documents":[{"_id":9,"a":1}]} => {n:1 ok
	{"delete":"changed","deletes":[{"limit":0}]} => 'delete.q' is missing
	{"delete":"changed","deletes":[{"q":null,"limit":0}]} => code:40414
	{"delete":"changed","deletes":[{"q":{}}]} => 'delete.limit' is missing
	{"delete":"changed","deletes":[{"q":{},"limit":2}]} => code:2
	{"update":"changed","updates":[{"u":{"$set":{"x":1}},"multi":true}]} => 'update.q' is missing
	{"update":"changed","updates":[{"q":{}}]} => 'update.u' is missing
	{"aggregate":"changed","cursor":{}} => code:40414
	{"distinct":"changed"} => code:40414
	{"delete":"changed","deletes":[{"q":{},"limit":0}]} => {n:1 ok

	{"insert":"changed","documents":[{"a":1,"_id":1}]} => {n:1 ok
	{"insert":"changed","documents":[{"$a":1}]} => code:52
	{"insert":"changed","documents":[{"_id":[1]}]} => code:53
	{"insert":"changed","documents":[{"_id":3KB}]} => code:17280
	{"update":"changed","updates":[{"q":{},"u":{"b":1},"multi":true}]} => code:9
	{"update":"changed","updates":[{"q":{},"u":{"$set":{"a":1},"$setOnInsert":{"x":1},"$min":{"_id":5}}}]} => {n:1 nModified:0 ok
	{"update":"changed","updates":[{"q":{},"u":{"$set":{"n":9223372036854775807,"l":[1,2,3]}}}]} => nModified:1
	{"update":"changed","updates":[{"q":{},"u":{"$inc":{"n":1}}}]} => code:2
	{"update":"changed","updates":[{"q":{},"u":{"$min":{"a":0},"$max":{"n":0},"$pop":{"l":-1},"$addToSet":{"s":{"$each":[1,1.0,2]}}}}]} => nModified:1
	{"find":"changed"} => [{_id:1 a:0 l:[2 3] n:9223372036854775807 s:[1 2]}]
	{"update":"changed","updates":[{"q":{},"u":{"$unset":{"l.0":1,"n":1},"$pop":{"s":1}}}]} => nModified:1
	{"find":"changed"} => [{_id:1 a:0 l:[null 3] s:[1]}]
	{"update":"changed","updates":[{"q":{},"u":{"$set":{"l.20000":1}}}]} => code:2
	{"update":"changed","updates":[{"q":{},"u":{"$set":{"x.10":1,"x.1a":1,"x.9":1},"$inc":{"x.10":1}}}]} => code:40
	{"update":"changed","updates":[{"q":{"a":1,"$and":[{"a":1}]},"u":{"$set":{"x":1}},"upsert":true}]} => code:54
	{"insert":"changed","documents":[{"_id":7,"_id":8}]} => can't have multiple _id fields
	{"update":"changed","updates":[{"q":{"_id":5},"u":{"$set":{"_id":9}},"upsert":true}]} => code:66
	{"update":"changed","updates":[{"q":{"_id":5},"u":{"$unset":{"_id":1}},"upsert":true}]} => code:66
	{"update":"changed","updates":[{"q":{"_id":5},"u":{"_id":9},"upsert":true}]} => code:66
	{"findAndModify":"changed","query":{"_id":{"x":5}},"update":{"$setOnInsert":{"_id.x":9}},"upsert":true} => code:66
	{"update":"changed","updates":[{"q":{"_id":5},"u":{"$set":{"_id":5}},"upsert":true},{"q":{"a":5},"u":{"$set":{"_id":6}},"upsert":true}]} => upserted:[{index:0 _id:5} {index:1 _id:6}]
	{"update":"changed","updates":[{"q":{"_id":{"$in":[2]}},"u":{"$set":{"b":1}},"upsert":true},{"q":{"_id":{"$all":[3]}},"u":{"$set":{"b":1}},"upsert":true}]} => upserted:[{index:0 _id:2} {index:1 _id:3}]
	{"update":"changed","updates":[{"q":{"$or":[{"_id":4}],"b":{"$all":[8,9]}},"u":{"c":1},"upsert":true}]} => upserted:[{index:0 _id:4}]
	{"insert":"deep","documents":[DEEP]} => {n:1 ok
	{"findAndModify":"deep","remove":true} => {n:1} value:{

	{"createIndexes":"unique","indexes":[{"key":{"a":1,"b":1},"name":"a","unique":true}]} => numIndexesAfter:2
	{"insert":"unique","documents":[{"_id":1,"a":[]},{"_id":2},{"_id":3,"a":[]}]} => {n:2 writeErrors:[{index:2 code:11000
	{"update":"unique","updates":[{"q":{"_id":2},"u":{"$set":{"a":[]}}}]} => keyValue:{a:null b:null}
	{"insert":"unique","documents":[{"a":[1],"b":[1]}]} => code:171
	{"insert":"unique","documents":[{"a":3KB}]} => code:17280
	{"createIndexes":"unique","indexes":[{"key":{"b":1},"name":"a"}]} => code:86
	{"createIndexes":"unique","indexes":[{"key":{"b":1},"name":"b","v":4}]} => code:67
	{"createIndexes":"unique","indexes":[{"key":{"b":1},"name":"_id_"}]} => is reserved for the _id index
	{"createIndexes":"unique","indexes":[{"key":{"b":1},"name":"*"}]} => name '*' is not valid
	{"createIndexes":"unique","indexes":[{"key":{"_id":1},"name":"b","sparse":false}]} => code:197
	{"createIndexes":"unique","indexes":[{"key":{"_id":-1},"name":"b"}]} => must be {_id: 1}
	{"createIndexes":"unique","indexes":[{"key":{"_id":1},"name":"b","v":1}]} => numIndexesAfter:2
	{"createIndexes":"unique","indexes":[64INDEXES]} => code:67
	{"dropIndexes":"unique","index":"_id_"} => code:72
	{"dropIndexes":"unique","index":[{"a":1,"b":1}]} => code:14
	{"dropIndexes":"unique","index":["a","a"]} => code:27
	{"dropIndexes":"unique","index":["a","*"]} => code:27
	{"dropIndexes":"unique","index":["*"]} => nIndexesWas:2
	{"dropIndexes":"unique","index":"*"} => nIndexesWas:1
	{"insert":"c","documents":[{}],"$db":"size"} => {n:1 ok
	{"insert":"d","documents":[{}],"$db":"Size"} => code:13297
	{"dropDatabase":1,"$db":"size"} => dropped:size
	{"insert":"c","documents":[{"_id":1,"k":"a"}],"$db":"size"} => {n:1 ok
	{"createIndexes":"c","indexes":[{"key":{"k":1},"name":"k","unique":true}],"$db":"size"} => numIndexesAfter:2
	{"insert":"c","documents":[{"_id":2,"k":"b"}],"$db":"size"} => {n:1 ok
	{"listDatabases":1,"$db":"admin"} => {name:size sizeOnDisk:180 empty
	{"dropIndexes":"c","index":"k","$db":"size"} => nIndexesWas:2
	{"listDatabases":1,"$db":"admin"} => {name:size sizeOnDisk:46 empty

	{"insert":"compared","documents":[{"_id":1,"v":NAN},{"_id":2,"v":1},{"_id":"ab","v":[[{"b":1}],{"b":2},5,[7],1,1.0]}]} => {n:3 ok
	{"count":"compared","query":{"v":{"$gt":NAN}}} => {n:0 ok
	{"count":"compared","query":{"v":{"$lt":5}}} => {n:2 ok
	{"count":"compared","query":{"v":{"$gt":MINKEY}}} => {n:3 ok
	{"count":"compared","query":{"v":{"$type":[]}}} => code:9
	{"count":"compared","query":{"v":{"$type":50}}} => code:2
	{"count":"compared","query":{"v":{"$regex":"a{1000}a{1000}a{1000}a{1000}a{1000}a{1000}"}}} => code:2
	{"count":"compared","query":{"_id":{"$in":[REGEX]}}} => {n:1 ok
	{"count":"compared","query":{"_id":{"$in":[33000IDS]}}} => {n:2 ok
	{"count":"compared","skip":2} => {n:1 ok
	{"count":"compared","skip":1,"limit":1} => {n:1 ok
	{"find":"compared","skip":2,"projection":{"_id":1}} => firstBatch:[{_id:ab}]
	{"find":"compared","batchSize":1,"singleBatch":true} => id:0 ns
	{"find":"compared","projection":{"v":1,"x":0}} => code:31254
	{"find":"compared","projection":{"v":1,"v.b":1}} => code:31249
	{"find":"compared","sort":{"v.":1}} => code:40353
	{"find":"compared","sort":{"v..b":1}} => code:15998
	{"distinct":"compared","key":"v","query":{"_id":"ab"}} => values:[[{b:1}] {b:2} 5 [7] 1]

	{"aggregate":"compared","pipeline":[]} => code:9
	{"aggregate":"compared","pipeline":[501STAGES],"cursor":{}} => code:2
	{"aggregate":"compared","pipeline":[{"$match":{"_id":"ab"}},{"$project":{"x":"$v.b"}}],"cursor":{}} => [{_id:ab x:[2]}]
	{"insert":"groups","documents":[{"_id":1,"n":9223372036854775807},{"_id":2,"n":1},{"_id":3,"n":1}]} => {n:3 ok
	{"aggregate":"groups","pipeline":[{"$group":{"_id":null,"first":{"$first":"$_id"},"last":{"$last":"$_id"},"set":{"$addToSet":"$n"},"sum":{"$sum":"$n"}}}],"cursor":{}} => [{_id:null first:1 last:3 set:[9223372036854775807 1] sum:9223372036854775808.00}]
	{"aggregate":"groups","pipeline":[{"$group":{"_id":null,"_id":1}}],"cursor":{}} => code:15948
	{"aggregate":"groups","pipeline":[{"$group":{"_id":null,"sum":{"$sum":DECIMAL}}}],"cursor":{}} => code:303`

func TestDocumentDBRefusesWhatCostsTooMuch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.sqlite")
	h := startPorts(t, path)
	h.documentDB("app", "docdb", 1)
	c := h.ready("app")
	if got := h.mongo("app").raw(2013, 20<<10, nil); !strings.Contains(got, "larger than the simulator allows") {
		t.Fatal("a client that did not sign in sends much:", got)
	}
	if got := h.mongo("app").raw(2013, 11, []byte{0, 0, 0, 0, 0, 200, 0, 0, 0, 3, 0}); !strings.Contains(got, "not valid BSON") {
		t.Fatal(got)
	}

	c.expect(`
		{"insert":"wide","documents":[{"_id":1,"e":[` + repeated(50_000, func(int) string { return "0" }) + `]},{"_id":2}]} => {n:2 ok
		{"aggregate":"wide","pipeline":[{"$project":{` + repeated(2000, func(i int) string { return fmt.Sprintf(`"e.f%d":"$_id"`, i) }) + `}}],"cursor":{}} => code:39
		{"insert":"wide","documents":[` + repeated(30, func(int) string { return "{}" }) + `]} => {n:30 ok
		{"aggregate":"wide","pipeline":[{"$group":{"_id":"$_id","f":{"$first":[` + repeated(100_000, func(int) string { return "0" }) + `]}}}],"cursor":{}} => code:39
		{"drop":"wide"} => ok:1.00
		{"distinct":"wide","key":"e"} => values:[]
		{"createIndexes":"wide","indexes":[{"key":{"` + strings.Repeat("k", 4096) + `":1},"name":"k"}]} => code:67`)

	for i := range 16 {
		c.expect(fmt.Sprintf(`{"insert":"big","documents":[{"_id":%d,"m":%s}]} => {n:1 ok`, i, strings.Replace(mongoWords.Replace("1MB"), "m", string(rune('a'+i)), 1)))
	}
	c.expect(`
		{"insert":"big","documents":[{"m":1MB}]} => code:14031
		{"insert":"big","documents":[{"m":1MB,"n":1MB}]} => code:17419
		{"find":"big","filter":{"m":{"$regex":"(m|n)*x$"}}} => code:39
		{"aggregate":"big","pipeline":[{"$project":{"a":"$$ROOT","b":"$$ROOT"}}],"cursor":{}} => code:17419
		{"aggregate":"big","pipeline":[{"$group":{"_id":[` + repeated(3000, func(int) string { return `"$m"` }) + `]}}],"cursor":{}} => code:39
		{"aggregate":"big","pipeline":[{"$group":{"_id":1,"m":{"$push":[` + repeated(3000, func(int) string { return `"$m"` }) + `]}}}],"cursor":{}} => code:39
		{"distinct":"big","key":"m"} => distinct returns at most 3 MB
		{"update":"big","updates":[` + repeated(40, func(int) string { return `{"q":{"m":"none"},"u":{"$set":{"x":1}}}` }) + `,{"q":{"_id":1},"u":{"m":1}}]} => code:39
		{"update":"big","updates":[{"q":{"_id":1},"u":{"m":1}},` + repeated(40, func(int) string { return `{"q":{"m":"none"},"u":{"$set":{"x":1}}}` }) + `]} => code:39
		{"update":"big","updates":[` + repeated(10, func(int) string { return `{"q":{"_id":13},"u":{"$set":{"x":1}}}` }) + `]} => {n:10 nModified:1 ok
		{"count":"big","query":{"m":1}} => {n:0 ok
		{"count":"big","query":{"m":1},"maxTimeMS":1} => code:39
		{"delete":"big","deletes":[{"q":{"_id":{"$gt":13}},"limit":0}]} => {n:2 ok
		{"insert":"big","ordered":false,"documents":[{"_id":14,"m":1MB},{"_id":1,"m":1MB},{"_id":15,"m":1MB}]} => {n:2 writeErrors:[{index:1 code:11000`)
	if got := c.send(`{"find":"big","batchSize":9,"singleBatch":true}`); strings.Count(got, "_id:") != 3 {
		t.Fatal("a reply has not the 3 MB that it can have:", strings.Count(got, "_id:"))
	}
	opened := func(collection string) (n int) {
		for strings.Contains(c.send(`{"find":"`+collection+`","batchSize":1}`), "ok:1.00") {
			n++
		}
		return n
	}
	c.expect(`{"insert":"small","documents":[{},{}]} => {n:2 ok`)
	if big, small := opened("big"), opened("small"); big != 2 || small != 28 {
		t.Fatal("cursors of 15 MB and in all:", big, big+small)
	}

	// A store that is almost full: 9,999 documents of the cluster, 1,000 bytes
	// less than all clusters can hold, 200 collections and 1,000 indexes. The
	// snapshots (a negative owner) are full and do not count.
	h.stop()
	changeStore(t, path, `
		DELETE FROM aws_docdb_documents;
		CREATE TEMP TABLE n AS WITH n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<9999) SELECT i, (SELECT owner FROM aws_docdb_collections LIMIT 1) AS owner FROM n;
		INSERT INTO aws_docdb_documents(owner,collection,key,size,document) SELECT owner,-1,i,0,x'' FROM n;
		INSERT INTO aws_docdb_documents(owner,collection,key,size,document) VALUES(1<<40,-1,0,(64<<20)-1000,x''),(-(1<<40),-2,0,64<<20,x'');
		INSERT INTO aws_docdb_collections(owner,db,name) SELECT owner,'many',i FROM n WHERE i<=198;
		INSERT INTO aws_docdb_indexes(collection,name,spec) SELECT -1,i,x'0500000000' FROM n WHERE i<=1000;
		UPDATE aws_docdb_indexes SET collection=(SELECT max(id) FROM aws_docdb_collections)`)
	h = startPorts(t, path)
	h.ready("app").expect(`
		{"create":"more"} => at most 200 collections
		{"createIndexes":"big","indexes":[{"key":{"m":1},"name":"m"}]} => at most 1000 indexes
		{"insert":"big","documents":[{"m":3KB}]} => code:14031
		{"insert":"big","documents":[{},{}]} => {n:1 writeErrors:[{index:1 code:14031`)
}

func TestNeptuneClustersHaveNoPort(t *testing.T) {
	h := startPorts(t, filepath.Join(t.TempDir(), "state.sqlite"))
	h.documentDB("app", "neptune", 1)
	time.Sleep(4500 * time.Millisecond) // creating lasts 3 seconds, and ports are matched each second
	if ports, cluster := h.list(h.token), h.describeDB("app"); len(ports) != 0 || !strings.Contains(cluster, "<Status>available</Status>") || strings.Contains(cluster, "Endpoint") {
		t.Fatal(ports, cluster)
	}
}
