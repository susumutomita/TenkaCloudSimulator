package pubsub

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest/resttest"
)

func TestEveryMethod(t *testing.T) {
	c := newClient(t)
	c.call(200, "PUT", "topics/news", "{}")
	c.call(200, "PUT", "subscriptions/reader", `{"topic":"@topics/news"}`)
	c.call(200, "PUT", "snapshots/before", `{"subscription":"@subscriptions/reader"}`)
	c.call(200, "POST", "topics/news:publish", `{"messages":[{"data":"aGk="}]}`)
	resttest.EveryMethod(t, c.e.api, map[string]string{
		"topics": "news", "subscriptions": "reader", "snapshots": "before",
	}, func(method, target, body string) (int, string) {
		r := httptest.NewRequest(method, Prefix+"projects/demo/"+target, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		trimmed := c.e.trimmed
		c.db.Serve(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c.e.trimmed = trimmed
			c.e.ServeHTTP(w, r)
		}), w, r)
		return w.Code, w.Body.String()
	})
}
