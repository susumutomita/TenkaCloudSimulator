package server

import (
	"bufio"
	"context"
	"database/sql"
	"fmt"
	"io"
	"net"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

type redisClient struct {
	t *testing.T
	net.Conn
	in *bufio.Reader
}

func (h *portHost) redis(suffix string) *redisClient {
	conn := h.dial(h.port(suffix))
	return &redisClient{t: h.t, Conn: conn, in: bufio.NewReader(conn)}
}

// reply reads one reply as text: aggregates in brackets, bulk strings bare.
func (c *redisClient) reply() string {
	line, err := c.in.ReadString('\n')
	if err != nil {
		return "EOF" // or a reset, when the server closed before it read everything
	}
	line = strings.TrimSuffix(line, "\r\n")
	n, _ := strconv.Atoi(line[1:])
	switch line[0] {
	case '$':
		if n < 0 {
			return "nil"
		}
		text := make([]byte, n+2)
		if _, err := io.ReadFull(c.in, text); err != nil {
			return err.Error()
		}
		return string(text[:n])
	case '*', '~', '%':
		if n < 0 {
			return "nil"
		}
		if line[0] == '%' {
			n *= 2
		}
		items := make([]string, n)
		for i := range items {
			items[i] = c.reply()
		}
		return "[" + strings.Join(items, " ") + "]"
	case '_':
		return "nil"
	}
	return line
}

func (c *redisClient) send(args ...string) string {
	command := fmt.Sprintf("*%d\r\n", len(args))
	for _, arg := range args {
		command += fmt.Sprintf("$%d\r\n%s\r\n", len(arg), arg)
	}
	if _, err := io.WriteString(c, command); err != nil {
		return "EOF"
	}
	return c.reply()
}

// expect sends commands, one per line, each with the start of its reply.
func (c *redisClient) expect(dialog string) {
	c.t.Helper()
	for _, line := range strings.Split(strings.TrimSpace(dialog), "\n") {
		command, want, _ := strings.Cut(strings.TrimSpace(line), " => ")
		if got := c.send(strings.Fields(command)...); got != want && !(strings.HasPrefix(want, "-") && strings.HasPrefix(got, want)) {
			c.t.Fatalf("%.200s\n got %.200q\nwant %q", command, got, want)
		}
	}
}

const cacheAPI = "2015-02-02"

func TestACacheServesRedisClients(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.sqlite")
	h := startPorts(t, path)
	describe := func(h *portHost) string {
		return h.aws(h.token, "elasticache", cacheAPI, "Action=DescribeCacheClusters&ShowCacheNodeInfo=true", 200)
	}
	const create = "Action=CreateCacheCluster&CacheClusterId=app&Engine=redis&CacheNodeType=cache.t3.micro"
	h.aws(h.token, "elasticache", cacheAPI, create, 200)
	h.aws(h.token, "elasticache", cacheAPI, "Action=CreateReplicationGroup&ReplicationGroupId=safe&ReplicationGroupDescription=d&TransitEncryptionEnabled=true&ClusterMode=enabled", 200)

	c := h.redis("cluster:app")
	if early := c.send("GET", "k"); !strings.HasPrefix(early, "-NOAUTH") {
		t.Fatal(early)
	}
	viewer := h.participant("viewer", `{"Effect":"Allow","Action":"elasticache:Describe*","Resource":"*"}`)
	c.expect("AUTH wrong => -WRONGPASS\nAUTH " + viewer + " => -NOPERM\nPING => -NOAUTH\nHELLO 3 => -NOAUTH\nHELLO 4 => -NOPROTO\nAUTH " + h.token + " => +OK")
	if ports := h.list(viewer); len(ports) != 0 {
		t.Fatal("a participant sees ports it may not use:", ports)
	}
	c.expect(`
		SET a 1 => +OK
		SET a 2 NX => nil
		SET a 2 XX GET => 1
		INCRBY a 40 => :42
		INCRBY a 9223372036854775807 => -ERR increment
		APPEND a x => :3
		INCR a => -ERR value is not an integer
		LPUSH a 1 => -WRONGTYPE
		EXPIRE a 100 => :1
		EXPIRE a 50 XX GT => :0
		EXPIRE a 50 NX GT => -ERR NX and XX
		TTL a => :100
		SET a b KEEPTTL => +OK
		TTL a => :100
		PERSIST a => :1
		TTL a => :-1
		SET a b PX 1 EX 1 => -ERR syntax
		EXPIRE a -1 => :1
		EXISTS a => :0
		MSET a 1 b 2 => +OK
		MGET a none b => [1 nil 2]
		GETRANGE a 0 -1 => 1
		INCRBY a +2 => -ERR value is not an integer
		RENAME a c => +OK
		KEYS [a-c] => [b c]
		RPUSH l 1 2 3 2 => :4
		LREM l -1 2 => :1
		LRANGE l 0 -1 => [1 2 3]
		LTRIM l 1 5 => +OK
		RPOP l 5 => [3 2]
		LPOP l => nil
		EXISTS l => :0
		HSET h f 1 g 2 => :2
		HINCRBY h f 5 => :6
		HGETALL h => [f 6 g 2]
		HDEL h f g => :2
		TYPE h => +none
		SADD s y x y => :2
		SMEMBERS s => [x y]
		SREM s x y => :2
		ZADD z 2 b 1 a 2 aa => :3
		ZADD z XX CH GT 1 b 5 a 5 new => :1
		ZRANGE z 0 -1 WITHSCORES => [aa 2 b 2 a 5]
		ZRANGE z (2 +inf BYSCORE => [a]
		ZREVRANGEBYSCORE z 5 0 LIMIT 1 1 => [b]
		ZADD z inf i => :1
		ZINCRBY z -inf i => -ERR resulting score
		ZPOPMAX z => [i inf]
		SELECT 1 => +OK
		DBSIZE => :0
		SELECT 0 => +OK
		EVAL x 0 => -ERR unknown command
		CLUSTER INFO => -ERR This instance
		HELLO 3 => [server redis version 7.1.0 proto :3 id :1 mode standalone role master modules []]
		ZRANGE z 0 0 WITHSCORES => [[aa ,2]]`)

	seen, cursor := "", "0"
	for range 4 {
		step := strings.FieldsFunc(c.send("SCAN", cursor, "COUNT", "1"), func(r rune) bool { return strings.ContainsRune("[] ", r) })
		if cursor = step[0]; len(step) > 1 {
			seen += step[1]
		}
		if cursor == "0" {
			break
		}
	}
	if seen != "bcz" || cursor != "0" {
		t.Fatal("SCAN in steps of one key:", seen, cursor)
	}

	// An EXEC runs as a whole, and not at all after another client changed a
	// watched key.
	other := h.redis("cluster:app")
	other.expect("AUTH any " + h.token + " => +OK\nWATCH b => +OK\nMULTI => +OK\nSET b lost => +QUEUED")
	c.expect("WATCH b => +OK\nMULTI => +OK\nINCR b => +QUEUED\nLPUSH b x => +QUEUED\nEXEC => [:3 -WRONGTYPE Operation against a key holding the wrong kind of value]")
	other.expect("EXEC => nil\nGET b => 3\nMULTI => +OK\nNOPE => -ERR unknown\nSET b lost => +QUEUED\nEXEC => -EXECABORT\nGET b => 3\nWATCH new => +OK")
	c.expect("SET new 1 => +OK\nDEL new => :1\nMULTI => +OK\nEXEC => []")
	other.expect("MULTI => +OK\nMULTI => -ERR MULTI calls\nSET new 2 => +QUEUED\nEXEC => nil\nSELECT 5 => +OK\nSET f 1 => +OK\nWATCH f => +OK")
	c.expect("SELECT 5 => +OK\nFLUSHDB => +OK\nSELECT 0 => +OK")
	other.expect("MULTI => +OK\nEXEC => nil")

	// Limits refuse a command as a whole.
	for i, mega := 0, strings.Repeat("m", 1<<20-16); i < 16; i++ {
		if got := c.send("SET", fmt.Sprint("big", i), mega); got != "+OK" && i < 15 {
			t.Fatal(i, got)
		}
	}
	other.expect("SELECT 0 => +OK\nWATCH small => +OK")
	if got := c.send("MSET", "small", "1", "large", strings.Repeat("m", 1<<19)); !strings.HasPrefix(got, "-OOM") || c.send("EXISTS", "small") != ":0" {
		t.Fatal(got)
	}
	other.expect("MULTI => +OK\nEXEC => []\nSELECT 5 => +OK") // small was not written
	if got := c.send(append([]string{"MGET"}, slices.Repeat([]string{"big0"}, 40)...)...); !strings.HasPrefix(got, "-ERR nothing was changed") {
		t.Fatal(len(got))
	}
	c.expect("APPEND big0 0123456789012345678 => -ERR The simulator holds\nUNLINK big0 big0 => :1")
	long := strings.Repeat("a", 1<<20-12)
	c.expect("SET kept 0123456789012345 => +OK\nRENAME kept " + long + " => -ERR The simulator holds\nGET kept => 0123456789012345")
	c.expect("SET " + long[:600_000] + " 1 => +OK\nMULTI => +OK\nDEL kept => +QUEUED" + strings.Repeat("\nKEYS * => +QUEUED", 120) + "\nEXEC => -ERR nothing was changed\nEXISTS kept => :1")
	other.expect("SET e 1 PX 1900 => +OK\nWATCH e => +OK")
	began := time.Now()
	c.expect("KEYS *" + long[:300_000] + "b => -ERR nothing was changed: in the simulator, a command or EXEC takes at most 2 seconds")
	if took := time.Since(began); took > 10*time.Second {
		t.Fatal("one command kept the store for", took)
	}
	c.expect("DEL " + long[:600_000] + " => :1")
	other.expect("MULTI => +OK\nEXEC => nil") // e expired

	port := h.port("cluster:app").Port
	cluster := h.redis("replicationgroup:safe") // over TLS
	cluster.expect("AUTH " + h.token + " => +OK\nCLUSTER KEYSLOT 123456789 => :12739\nMSET {k}a 1 {k}b 2 => +OK\nMGET a b => -CROSSSLOT\nSELECT 1 => -ERR SELECT")
	cluster.expect("MULTI => +OK\nSET a 1 => +QUEUED\nSET b 2 => +QUEUED\nEXEC => -CROSSSLOT\nMULTI => +OK\nSET a 1 => +QUEUED\nMGET a b => -CROSSSLOT\nEXEC => -EXECABORT\nEXISTS a => :0")
	if slots := cluster.send("CLUSTER", "SLOTS"); !strings.HasPrefix(slots, fmt.Sprintf("[[:0 :16383 [127.0.0.1 :%d ", h.port("replicationgroup:safe").Port)) {
		t.Fatal(slots)
	}

	cluster.expect("SET gone 1 PX 1 => +OK")

	// The endpoint and the keys outlive a restart, and end with the cache.
	h.stop()
	h = startPorts(t, path)
	c = h.redis("cluster:app")
	time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(3 * time.Second))) // creating lasts 3 seconds
	if h.port("cluster:app").Port != port || !strings.Contains(describe(h), fmt.Sprintf("<Port>%d</Port>", port)) {
		t.Fatal("the endpoint changed", describe(h))
	}
	c.expect("AUTH " + h.token + " => +OK\nGET b => 3")
	cluster = h.redis("replicationgroup:safe")
	cluster.expect("AUTH " + h.token + " => +OK\nSELECT 1 => -ERR SELECT")
	h.aws(h.token, "elasticache", cacheAPI, "Action=ModifyReplicationGroup&ReplicationGroupId=safe&ClusterMode=compatible", 200)
	for deadline := time.Now().Add(10 * time.Second); cluster.send("PING") != "EOF"; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) { // before the client itself gives up
			t.Fatal("a client stays in the cluster mode that ended")
		}
	}
	old := h.redis("cluster:app")
	old.expect("AUTH " + h.token + " => +OK")
	refused := func(c *redisClient) {
		if got := c.send("SET", "b", "late"); !strings.HasPrefix(got, "-NOAUTH the resource") && got != "EOF" {
			t.Fatal("a client writes to a deleted cache:", got)
		}
	}
	h.aws(h.token, "elasticache", cacheAPI, "Action=DeleteCacheCluster&CacheClusterId=app", 200)
	refused(c)
	h.aws(h.token, "elasticache", cacheAPI, create, 200)
	refused(old) // the new cache has the name, not the clients
	if strings.Contains(describe(h), "Endpoint") {
		t.Fatal("a creating cache shows an endpoint")
	}
	c = h.redis("cluster:app")
	for deadline := time.Now().Add(20 * time.Second); c.send("AUTH", h.token) != "+OK" && time.Now().Before(deadline); c = h.redis("cluster:app") {
		time.Sleep(50 * time.Millisecond) // the port of the deleted cache closes
	}
	c.expect("DBSIZE => :0\nSET last 1 => +OK")
	h.stop()
	db, err := sql.Open("sqlite3", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var left int
	if err := db.QueryRow("SELECT count(*) FROM aws_catalog_redis WHERE owner NOT IN (SELECT seq FROM aws_catalog_resources) OR expires_ms IS NOT NULL").Scan(&left); err != nil || left != 0 {
		t.Fatal("keys outlive their cache or their time:", left, err)
	}
}

func TestMemoryDBUsersSignInWithIAMTokens(t *testing.T) {
	h := startPorts(t, filepath.Join(t.TempDir(), "state.sqlite"))
	call := func(operation, body string, want int) string {
		return h.json(h.token, "memorydb", "AmazonMemoryDB."+operation, body, want)
	}
	user := func(operation, access string) {
		call(operation, `{"UserName":"app","AccessString":"`+access+`","AuthenticationMode":{"Type":"iam"}}`, 200)
	}
	user("CreateUser", "off +@all ~*")
	call("CreateACL", `{"ACLName":"apps","UserNames":["app"]}`, 200)
	for deadline := time.Now().Add(20 * time.Second); !strings.Contains(call("DescribeACLs", `{"ACLName":"apps"}`, 200), `"active"`) && time.Now().Before(deadline); {
		time.Sleep(50 * time.Millisecond)
	}
	call("CreateCluster", `{"ClusterName":"db","NodeType":"db.t4g.small","ACLName":"apps","Engine":"valkey","EngineVersion":"7.2"}`, 200)

	var allowed atomic.Value
	allowed.Store([]string{"cluster/db"})
	credentials, err := h.access.sdk.Issue(aws.STSSessionRequest{Principal: "app", RoleARN: "arn:aws:iam::000000000000:role/app", RoleID: "AROA-app", SessionName: "drill", Duration: 15 * time.Minute,
		Validate: func(context.Context) error { return nil },
		Snapshot: func(context.Context) (core.Policy, error) {
			var resources core.StringList
			for _, resource := range allowed.Load().([]string) {
				resources = append(resources, "arn:aws:memorydb:us-east-1:000000000000:"+resource)
			}
			return core.Policy{Version: "2012-10-17", Statement: []core.Statement{{Effect: "Allow", Action: core.StringList{"memorydb:Connect"}, Resource: resources}}}, nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	token := func(cluster, name, expires string, age time.Duration) string {
		now := time.Now().UTC().Add(-age).Format("20060102T150405Z")
		scope := now[:8] + "/us-east-1/memorydb/aws4_request"
		query := "Action=connect&User=" + name + "&X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=" + url.QueryEscape(credentials.AccessKeyID+"/"+scope) + "&X-Amz-Date=" + now +
			"&X-Amz-Expires=" + expires + "&X-Amz-Security-Token=" + url.QueryEscape(credentials.SessionToken) + "&X-Amz-SignedHeaders=host"
		return cluster + "/?" + query + "&X-Amz-Signature=" + signCanonical(credentials.SecretAccessKey, now, scope, "GET\n/\n"+query+"\nhost:"+cluster+"\n\nhost\n")
	}
	valid := "AUTH app " + token("db", "app", "900", 0)
	forged := valid[:len(valid)-1] + map[bool]string{true: "1", false: "0"}[strings.HasSuffix(valid, "0")]
	c := h.redis("cluster/db")
	c.expect(valid + " => -NOPERM")
	allowed.Store([]string{"cluster/db", "user/app"})
	c.expect(valid + " => -WRONGPASS the user may not use this cache: its access string does not switch it on")
	user("UpdateUser", "on ~app:* %R~x +@all")
	c.expect(valid + " => -WRONGPASS the user may not use this cache: the simulator does not evaluate")
	user("UpdateUser", "on ~app:* +@all -@write +incr -flushall")
	c.expect("AUTH " + h.token + " => -WRONGPASS\nAUTH app " + h.token + " => -WRONGPASS\nAUTH other " + token("db", "app", "900", 0) + " => -WRONGPASS\nAUTH app " +
		token("other", "app", "900", 0) + " => -WRONGPASS\nAUTH app " + token("db", "app", "900", time.Hour) + " => -WRONGPASS\nAUTH app " + token("db", "app", "3600", 20*time.Minute) + " => -WRONGPASS\n" +
		forged + " => -WRONGPASS\n" + valid + " => +OK")
	c.expect("ACL WHOAMI => app\nINCR app:n => :1\nGET app:n => 1\nSET app:n 2 => -NOPERM\nGET other => -NOPERM\nMULTI => +OK\nAUTH app x => -ERR Command not allowed\nEXEC => -EXECABORT")
	c.expect("MULTI => +OK\nINCR app:n => +QUEUED\nSET app:n 5 => -NOPERM\nEXEC => -EXECABORT\nMULTI => +OK\nINCR app:n => +QUEUED")
	user("UpdateUser", "on ~app:* +get +incr +multi")
	c.expect("EXEC => -EXECABORT Transaction discarded because of: NOPERM\nGET app:n => 1\nMULTI => +OK\nDISCARD => -NOPERM")

	// What an operator changes applies to open connections, and ends them.
	other := h.redis("cluster/db")
	other.expect(valid + " => +OK")
	call("UpdateACL", `{"ACLName":"apps","UserNamesToRemove":["app"]}`, 200)
	other.expect("GET app:n => -NOAUTH the user may not use this cache\nPING => EOF")
	allowed.Store([]string{"user/app"})
	c.expect("GET app:n => -NOPERM\nPING => EOF")
}
