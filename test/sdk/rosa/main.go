// Command rosa runs one real OpenShift Cluster Manager SDK call for test/e2e/rosa.py.
// The generated client builds and decodes the HTTP exchange. The transport supplies
// the test process's numeric loopback origin, path prefix and local authorization.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"time"

	cm "github.com/openshift-online/ocm-sdk-go/clustersmgmt/v1"
	ocm "github.com/openshift-online/ocm-sdk-go/errors"
)

const clusters = "/api/clusters_mgmt/v1/clusters"

type call struct {
	Port                            uint16
	Token, Action, ID, Name, Region string
	Page, Size, Compute             int
	MultiAZ, Preview                bool
}

type local struct {
	host, token string
	transport   http.Transport
}

func (l *local) RoundTrip(r *http.Request) (*http.Response, error) {
	q := r.Clone(r.Context())
	q.URL.Scheme, q.URL.Host = "http", l.host
	q.URL.Path = "/_simulator/providers/rosa" + r.URL.Path
	q.Header.Set("X-Simulator-Token", l.token)
	if q.Body != nil {
		q.Header.Set("Content-Type", "application/json")
	}
	return l.transport.RoundTrip(q)
}

type result map[string]any

func settings(c *cm.Cluster) result {
	return result{"id": c.ID(), "href": c.HREF(), "name": c.Name(), "product": c.Product().ID(), "region": c.Region().ID(),
		"account": c.AWS().AccountID(), "role": c.AWS().STS().RoleARN(), "multi": c.MultiAZ(), "compute": c.Nodes().Compute(),
		"state": c.State(), "status": c.Status().State(), "description": c.Status().Description(),
		"created": c.CreationTimestamp().UnixNano(), "runtime": c.API() != nil || c.Console() != nil}
}

func invoke(ctx context.Context, client *cm.ClustersClient, in call) result {
	var status int
	var err error
	var body *cm.Cluster
	out := result{}
	switch in.Action {
	case "add", "cancel", "expire":
		spec := cm.NewCluster().Name(in.Name).Product(cm.NewProduct().ID("rosa")).Region(cm.NewCloudRegion().ID(in.Region)).
			AWS(cm.NewAWS().AccountID("000000000000").STS(cm.NewSTS().RoleARN("arn:aws:iam::000000000000:role/demo-installer"))).
			MultiAZ(in.MultiAZ)
		if in.Compute != 0 {
			spec.Nodes(cm.NewClusterNodes().Compute(in.Compute))
		}
		cluster, e := spec.Build()
		if e != nil {
			panic(e)
		}
		response, e := client.Add().Parameter("dryRun", in.Preview).Body(cluster).SendContext(ctx)
		if in.Action != "add" && ctx.Err() != nil && errors.Is(e, ctx.Err()) {
			return result{"cancelled": ctx.Err().Error()}
		}
		status, body, err = response.Status(), response.Body(), e
	case "get":
		response, e := client.Cluster(in.ID).Get().SendContext(ctx)
		status, body, err = response.Status(), response.Body(), e
	case "list":
		response, e := client.List().Page(in.Page).Size(in.Size).SendContext(ctx)
		status, err = response.Status(), e
		if e == nil {
			out["page"], out["size"], out["total"] = response.Page(), response.Size(), response.Total()
			items := []result{}
			for _, c := range response.Items().Items() {
				items = append(items, settings(c))
			}
			out["items"] = items
		}
	case "scale":
		patch, e := cm.NewCluster().Nodes(cm.NewClusterNodes().Compute(in.Compute)).Build()
		if e != nil {
			panic(e)
		}
		response, e := client.Cluster(in.ID).Update().Body(patch).SendContext(ctx)
		status, body, err = response.Status(), response.Body(), e
	case "delete":
		response, e := client.Cluster(in.ID).Delete().DryRun(in.Preview).SendContext(ctx)
		status, err = response.Status(), e
	case "hibernate":
		response, e := client.Cluster(in.ID).Hibernate().SendContext(ctx)
		status, err = response.Status(), e
	default:
		panic("unknown SDK operation")
	}
	out["status"] = status
	if err != nil {
		var refused *ocm.Error
		if !errors.As(err, &refused) || refused.Status() != status || refused.Code() == "" || refused.Reason() == "" {
			panic(fmt.Sprintf("%s did not return a valid OCM error (HTTP %d, %T)", in.Action, status, err))
		}
		out["error"] = refused.Code()
	} else if body != nil {
		out["body"] = settings(body)
	}
	return out
}

func main() {
	var in call
	if json.NewDecoder(os.Stdin).Decode(&in) != nil || in.Port == 0 || in.Token == "" {
		panic("expected local SDK call on stdin")
	}
	timeout := 8 * time.Second
	if in.Action == "expire" {
		timeout = 0
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if in.Action == "cancel" {
		cancel()
	}
	wire := &local{host: "127.0.0.1:" + strconv.Itoa(int(in.Port)), token: in.Token}
	defer wire.transport.CloseIdleConnections()
	if err := json.NewEncoder(os.Stdout).Encode(invoke(ctx, cm.NewClustersClient(wire, clusters), in)); err != nil {
		panic(err)
	}
}
