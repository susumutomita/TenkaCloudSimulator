package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The caches of Amazon ElastiCache and Amazon MemoryDB that answer Redis
// clients. A cache listens as long as its row exists; its endpoint is shown
// when the port is open.

// redisSession12h is how long both services keep an IAM authenticated
// connection.
const redisSession12h = 12 * time.Hour

func redisPort(r row, action string, secure bool, end redisEndpoint) portTarget {
	end.cache = r
	mode := fmt.Sprint(end.engine, " ", end.version, " cluster=", end.cluster)
	return portTarget{id: redisPortID(r), protocol: "redis", region: r.Region, resource: r.ARN, action: action, secure: secure, mode: mode, serve: end.serve}
}

func redisPortID(r row) string { return r.ARN + "#" + strconv.FormatInt(r.Seq, 10) }

// redisAddress is the Endpoint member of a cache with an open port, or nil.
func (e *Engine) redisAddress(r row) map[string]any {
	port, open := e.cfg.Ports.endpoint(redisPortID(r))
	if !open {
		return nil
	}
	return map[string]any{"Address": portAddress, "Port": int64(port)}
}

// redisVersion is the version clients are told: the engine version of the
// cache, or the one whose commands the simulator follows.
func redisVersion(version string) string {
	if version == "" {
		version = "7.1"
	}
	version = strings.ReplaceAll(version, "x", "2") // 6.x names the last 6 release
	return version + strings.Repeat(".0", max(0, 2-strings.Count(version, ".")))
}

// redisLocalUser signs a client in with a credential of the simulator, which
// takes the place of the password. The identity needs the action on resources.
func redisLocalUser(action string, resources ...string) func(*portClient, string, string) (*redisUser, error) {
	return func(c *portClient, user, credential string) (*redisUser, error) {
		identity, err := c.password(user, credential)
		if err != nil {
			return nil, err
		}
		return &redisUser{name: "default", identity: identity, action: action, resources: resources,
			access: func(*sql.Tx, row) (*redisAccess, error) { return redisFullAccess(), nil }}, nil
	}
}

func elastiCachePorts(e *Engine, _ *binding) ([]portTarget, error) {
	const action = "elasticache:Connect"
	var targets []portTarget
	for _, kind := range []string{"cacheCluster", "replicationGroup"} {
		rows, err := listKind(e.store.db, "elasticache", kind)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			engine, _ := r.Document["Engine"].(string)
			if engine == "" && kind == "replicationGroup" {
				engine = "redis" // the default of CreateReplicationGroup
			}
			if engine != "redis" && engine != "valkey" {
				continue
			}
			version, _ := r.Document["EngineVersion"].(string)
			targets = append(targets, redisPort(r, action, r.Document["TransitEncryptionEnabled"] == true, redisEndpoint{
				engine: engine, version: redisVersion(version), cluster: r.Document["ClusterMode"] == "enabled", signIn: redisLocalUser(action, r.ARN)}))
		}
	}
	return targets, nil
}

// elastiCacheEndpoint adds the endpoint where the official description of a
// cluster or a replication group holds it.
func (q *request) elastiCacheEndpoint(kind string, r row, document map[string]any) {
	status := document[elastiCacheStatus[kind]]
	if status == "creating" || status == "deleting" {
		return
	}
	endpoint := q.e.redisAddress(r)
	switch {
	case endpoint == nil:
	case kind == "cacheCluster":
		if q.input["ShowCacheNodeInfo"] == true {
			document["CacheNodes"] = []any{map[string]any{"CacheNodeId": "0001", "CacheNodeStatus": "available", "CacheNodeCreateTime": document["CacheClusterCreateTime"], "Endpoint": endpoint}}
		}
	case kind == "replicationGroup" && r.Document["ClusterMode"] == "enabled":
		document["ConfigurationEndpoint"] = endpoint
		document["NodeGroups"] = []any{map[string]any{"NodeGroupId": "0001", "Status": "available", "Slots": fmt.Sprintf("0-%d", redisSlots-1)}}
	case kind == "replicationGroup":
		document["NodeGroups"] = []any{map[string]any{"NodeGroupId": "0001", "Status": "available", "PrimaryEndpoint": endpoint}}
	}
}

func memDBPorts(e *Engine, _ *binding) ([]portTarget, error) {
	const action = "memorydb:Connect"
	rows, err := listKind(e.store.db, "memorydb", "cluster")
	if err != nil {
		return nil, err
	}
	var targets []portTarget
	for _, r := range rows {
		cluster, err := memDBClusterOf(r)
		if err != nil {
			continue // every operation reports the damaged row
		}
		signIn := memDBUserSignIn(action, r)
		targets = append(targets, redisPort(r, action, cluster.TLSEnabled, redisEndpoint{engine: cluster.Engine, version: redisVersion(cluster.EngineVersion), cluster: true, signIn: signIn}))
	}
	return targets, nil
}

// memDBUserSignIn admits the default user while the cluster uses the
// open-access ACL, and the IAM users of its ACL otherwise.
func memDBUserSignIn(action string, cache row) func(*portClient, string, string) (*redisUser, error) {
	userARN := func(name string) string {
		return strings.TrimSuffix(cache.ARN, "cluster/"+cache.Name) + "user/" + name
	}
	return func(c *portClient, name, credential string) (*redisUser, error) {
		current, err := findARN(c.e.store.db, cache.Service, cache.ARN)
		if err != nil {
			return nil, err
		}
		cluster, err := memDBClusterOf(current)
		if err != nil {
			return nil, err
		}
		if cluster.ACLName == memDBOpenAccess {
			user, err := redisLocalUser(action, cache.ARN, userARN(memDBDefaultUser))(c, name, credential)
			if err == nil {
				user.access = memDBAccess(memDBDefaultUser)
			}
			return user, err
		}
		if strings.HasPrefix(cluster.EngineVersion, "6.") {
			return nil, errors.New("IAM authentication needs engine version 7.0 or later")
		}
		signature, err := redisIAMToken(credential, cache.Name, name, cache.Region, cache.Service)
		if err != nil {
			return nil, err
		}
		identity, err := c.e.cfg.Ports.identities.Signed(c.ctx, signature)
		if err != nil {
			return nil, err
		}
		return &redisUser{name: name, identity: identity, action: action, resources: []string{cache.ARN, userARN(name)}, until: time.Now().Add(redisSession12h), access: memDBAccess(name)}, nil
	}
}

// memDBAccess reads what a user of the cluster's ACL may do. It ends the
// connection of a user that left the ACL.
func memDBAccess(name string) func(*sql.Tx, row) (*redisAccess, error) {
	return func(tx *sql.Tx, cache row) (*redisAccess, error) {
		cluster, err := memDBClusterOf(cache)
		if err != nil {
			return nil, err
		}
		if cluster.ACLName == memDBOpenAccess || name == memDBDefaultUser {
			if cluster.ACLName != memDBOpenAccess || name != memDBDefaultUser {
				return nil, errRedisUser
			}
			return redisFullAccess(), nil
		}
		stored, err := findBy(tx, "memorydb", cache.Region, "acl", "", cluster.ACLName, "name")
		if err != nil {
			return nil, err
		}
		acl, err := memDBACLOf(stored)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(acl.UserNames, name) {
			return nil, errRedisUser
		}
		user, err := findBy(tx, "memorydb", cache.Region, "user", "", name, "name")
		if err != nil {
			return nil, err
		}
		text, _ := user.Document["AccessString"].(string)
		access, err := redisAccessFrom(text)
		if err == nil && !access.on {
			err = errors.New("its access string does not switch it on")
		}
		if err != nil {
			return nil, fmt.Errorf("%w: %w", errRedisUser, err)
		}
		return access, nil
	}
}

// redisIAMToken reads the authentication token of an IAM user: the presigned
// URL of a connect request without its scheme.
// https://docs.aws.amazon.com/memorydb/latest/devguide/auth-iam.html
func redisIAMToken(token, cluster, user, region, service string) (PortSignature, error) {
	invalid := errors.New("the password is not an IAM authentication token for this user and cluster")
	host, query, found := strings.Cut(token, "/?")
	if !found || !strings.EqualFold(host, cluster) {
		return PortSignature{}, invalid
	}
	values, err := url.ParseQuery(query)
	if err != nil {
		return PortSignature{}, invalid
	}
	for _, given := range values {
		if len(given) != 1 {
			return PortSignature{}, invalid
		}
	}
	scope := strings.Split(values.Get("X-Amz-Credential"), "/")
	lifetime, err := strconv.ParseUint(values.Get("X-Amz-Expires"), 10, 16)
	stamp := values.Get("X-Amz-Date")
	if err != nil || values.Get("Action") != "connect" || values.Get("User") != user || values.Get("X-Amz-Algorithm") != "AWS4-HMAC-SHA256" ||
		values.Get("X-Amz-SignedHeaders") != "host" || len(stamp) < 8 || !slices.Equal(scope, []string{scope[0], stamp[:8], region, service, "aws4_request"}) {
		return PortSignature{}, invalid
	}
	signed := slices.DeleteFunc(strings.Split(query, "&"), func(pair string) bool { return strings.HasPrefix(pair, "X-Amz-Signature=") })
	slices.Sort(signed)
	return PortSignature{AccessKeyID: scope[0], SessionToken: values.Get("X-Amz-Security-Token"), Region: region, Service: service, Time: stamp,
		Lifetime: time.Duration(lifetime) * time.Second, Method: "GET", Path: "/", Query: strings.Join(signed, "&"), Host: strings.ToLower(host), Signature: values.Get("X-Amz-Signature")}, nil
}
