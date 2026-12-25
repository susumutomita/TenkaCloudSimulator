// Package monitoring stores the points of user-defined metrics and returns them,
// aligned and reduced if a request asks for it: metric descriptors and time
// series of the Cloud Monitoring API v3. The catalog holds alerting policies,
// notification channels and uptime checks, which nothing evaluates.
package monitoring

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/budget"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// Prefix is the provider-relative path of the API.
const Prefix = "/monitoring/v3/"

const maxBody = 4 << 20

// Config is host composition; no request selects the project or its owner.
type Config struct {
	Project, Number, Owner string
	Subject                func(context.Context) (string, bool)
	Now                    func() time.Time
}

type Engine struct {
	db      *sql.DB
	api     rest.API
	number  string
	reading budget.Turn // is held by the requests that read points
}

func New(db *sql.DB, config Config) (*Engine, error) {
	if db == nil || config.Number == "" {
		return nil, errors.New("Cloud Monitoring requires a database and the number of the project")
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	e := &Engine{db: db, number: config.Number, reading: make(budget.Turn, 2)}
	e.api = rest.API{Name: "Cloud Monitoring", Prefix: Prefix, Methods: e.methods(), Unserved: unserved,
		ValidID: func(_, id string) bool { return typeName.MatchString(id) },
		Config:  rest.Config{Project: config.Project, Owner: config.Owner, Subject: config.Subject, Now: config.Now}}
	if err := e.api.Check(); err != nil {
		return nil, err
	}
	_, err := db.Exec(schema)
	return e, err
}

func (e *Engine) methods() map[string]rest.Method {
	list := []string{"filter", "pageSize", "pageToken"}
	return map[string]rest.Method{
		"POST timeSeries":            {ID: "projects.timeSeries.create", Permission: "monitoring.timeSeries.create", Body: maxBody, Serve: e.write},
		"GET timeSeries":             {ID: "projects.timeSeries.list", Permission: "monitoring.timeSeries.list", Query: listParameters, Serve: e.list},
		"POST metricDescriptors":     {ID: "projects.metricDescriptors.create", Permission: "monitoring.metricDescriptors.create", Body: 256 << 10, Serve: e.createDescriptor},
		"GET metricDescriptors":      {ID: "projects.metricDescriptors.list", Permission: "monitoring.metricDescriptors.list", Query: append(list, "activeOnly"), Serve: e.listDescriptors},
		"GET metricDescriptors/*":    {ID: "projects.metricDescriptors.get", Permission: "monitoring.metricDescriptors.get", Serve: e.getDescriptor},
		"DELETE metricDescriptors/*": {ID: "projects.metricDescriptors.delete", Permission: "monitoring.metricDescriptors.delete", Serve: e.deleteDescriptor},

		"GET monitoredResourceDescriptors":   {ID: "projects.monitoredResourceDescriptors.list", Permission: "monitoring.monitoredResourceDescriptors.list", Query: list, Serve: e.listResources},
		"GET monitoredResourceDescriptors/*": {ID: "projects.monitoredResourceDescriptors.get", Permission: "monitoring.monitoredResourceDescriptors.get", Serve: e.getResource},
	}
}

// Methods lists the served methods.
func Methods() []string {
	api := rest.API{Methods: new(Engine).methods()}
	return api.IDs()
}

var unserved = map[string]string{
	"POST timeSeries:query":         "The simulator does not run queries in MQL, which Google has deprecated. Use timeSeries.list.",
	"POST timeSeries:createService": "Only services of Google write the metrics of Google. Use timeSeries.create for user-defined metrics.",
}

var ours = regexp.MustCompile(`^projects/[^/]+/(timeSeries|metricDescriptors|monitoredResourceDescriptors)([/:]|$)`)

// Owns reports whether a request is about metrics. The catalog serves the rest
// of the API under the same prefix.
func Owns(r *http.Request) bool {
	path, under := strings.CutPrefix(r.URL.EscapedPath(), Prefix)
	return under && ours.MatchString(path)
}

// ServeHTTP gives the request the form that package rest reads. The type of a
// metric, which has slashes in the path, becomes one ID. The fields of a
// grouping, which can be repeated in a query, become one JSON list.
func (e *Engine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	r = r.WithContext(r.Context()) // a copy, whose URL can change
	at := *r.URL
	r.URL = &at
	if before, id, found := strings.Cut(at.EscapedPath(), "/metricDescriptors/"); found {
		if name, err := url.PathUnescape(id); err == nil {
			at.RawPath = before + "/metricDescriptors/" + strings.ReplaceAll(url.PathEscape(name), ":", "%3A")
		}
	}
	if values, err := url.ParseQuery(at.RawQuery); err == nil {
		for _, name := range []string{"aggregation.groupByFields", "secondaryAggregation.groupByFields"} {
			if fields := values[name]; fields != nil {
				list, _ := json.Marshal(fields) // cannot fail: these are texts
				values.Set(name, string(list))
			}
		}
		at.RawQuery = values.Encode()
	}
	e.api.ServeHTTP(w, r)
}
