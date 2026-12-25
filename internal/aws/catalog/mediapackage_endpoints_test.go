package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

const mpSecret = "arn:aws:secretsmanager:us-east-1:000000000000:secret:cdn-auth"
const mpRole = "arn:aws:iam::000000000000:role/mediapackage-cdn"

func (h *harness) mp(model, region, method, path string, input map[string]any) reply {
	h.t.Helper()
	b := h.binding(model)
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, b.signingName(), region)
	return h.do(req)
}

func (h *harness) mpCount(kind string) int {
	h.t.Helper()
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE kind=?", kind).Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

func mpManyTags(n int) map[string]any {
	tags := map[string]any{}
	for i := 0; i < n; i++ {
		tags[fmt.Sprintf("k%d", i)] = "v"
	}
	return tags
}

func mpEndpoint(id, channel string, extra map[string]any) map[string]any {
	input := map[string]any{"id": id, "channelId": channel, "hlsPackage": map[string]any{"segmentDurationSeconds": 6, "playlistWindowSeconds": 60}}
	for k, v := range extra {
		if v == nil {
			delete(input, k)
		} else {
			input[k] = v
		}
	}
	return input
}

func TestMediaPackageOriginEndpointLifecycleOverTheWire(t *testing.T) {
	h := newHarness(t, mediaPackage)
	expect(t, h.mp("mediapackage", "us-east-1", "POST", "/channels", map[string]any{"id": "live"}), 200, "")
	created := h.mp("mediapackage", "us-east-1", "POST", "/origin_endpoints", mpEndpoint("live-hls", "live", map[string]any{
		"description": "first", "tags": map[string]any{"team": "a"}, "authorization": map[string]any{"cdnIdentifierSecret": mpSecret, "secretsRoleArn": mpRole}}))
	expect(t, created, 200, "")
	body := created.body
	if body["arn"] != "arn:aws:mediapackage:us-east-1:000000000000:origin_endpoints/live-hls" || body["channelId"] != "live" || body["manifestName"] != "index" ||
		body["origination"] != "ALLOW" || body["startoverWindowSeconds"] != json.Number("0") || body["timeDelaySeconds"] != json.Number("0") ||
		body["description"] != "first" || body["tags"].(map[string]any)["team"] != "a" || body["hlsPackage"].(map[string]any)["segmentDurationSeconds"] != json.Number("6") {
		t.Fatalf("created endpoint %v", body)
	}
	if _, ok := body["url"]; ok {
		t.Fatal("a playback URL of an unknown listener")
	}
	if body["createdAt"] != h.now.Format("2006-01-02T15:04:05Z") {
		t.Fatalf("createdAt %v", body["createdAt"])
	}
	expect(t, h.mp("mediapackage", "us-east-1", "POST", "/origin_endpoints", mpEndpoint("live-dash", "live", map[string]any{"hlsPackage": nil, "dashPackage": map[string]any{"manifestWindowSeconds": 60}})), 200, "")
	expect(t, h.mp("mediapackage", "us-east-1", "POST", "/channels", map[string]any{"id": "other"}), 200, "")
	expect(t, h.mp("mediapackage", "us-east-1", "POST", "/origin_endpoints", mpEndpoint("other-hls", "other", nil)), 200, "")
	got := h.mp("mediapackage", "us-east-1", "GET", "/origin_endpoints/live-hls", nil)
	expect(t, got, 200, "")
	if got.body["description"] != "first" {
		t.Fatal(got.raw)
	}
	byChannel := h.mp("mediapackage", "us-east-1", "GET", "/origin_endpoints?channelId=live", nil)
	if list := byChannel.body["originEndpoints"].([]any); len(list) != 2 {
		t.Fatal(byChannel.raw)
	}
	first := h.mp("mediapackage", "us-east-1", "GET", "/origin_endpoints?maxResults=2", nil)
	token, _ := first.body["nextToken"].(string)
	if len(first.body["originEndpoints"].([]any)) != 2 || token == "" {
		t.Fatal(first.raw)
	}
	rest := h.mp("mediapackage", "us-east-1", "GET", "/origin_endpoints?maxResults=2&nextToken="+token, nil)
	if list := rest.body["originEndpoints"].([]any); len(list) != 1 || list[0].(map[string]any)["id"] != "other-hls" || rest.body["nextToken"] != nil {
		t.Fatal(rest.raw)
	}
	expect(t, h.mp("mediapackage", "us-east-1", "GET", "/origin_endpoints?channelId=live&nextToken="+token, nil), 422, "UnprocessableEntityException")
	expect(t, h.mp("mediapackage", "us-east-1", "GET", "/origin_endpoints?nextToken=bogus", nil), 422, "UnprocessableEntityException")
	expect(t, h.mp("mediapackage", "ap-northeast-1", "GET", "/origin_endpoints?nextToken="+token, nil), 422, "UnprocessableEntityException")

	// An update replaces every modifiable member; omitted ones return to defaults.
	updated := h.mp("mediapackage", "us-east-1", "PUT", "/origin_endpoints/live-hls", map[string]any{"dashPackage": map[string]any{"manifestWindowSeconds": 30}, "timeDelaySeconds": 10, "origination": "DENY"})
	expect(t, updated, 200, "")
	u := updated.body
	if u["description"] != nil || u["hlsPackage"] != nil || u["authorization"] != nil || u["timeDelaySeconds"] != json.Number("10") || u["origination"] != "DENY" ||
		u["dashPackage"].(map[string]any)["manifestWindowSeconds"] != json.Number("30") || u["channelId"] != "live" || u["tags"].(map[string]any)["team"] != "a" {
		t.Fatalf("updated endpoint %v", u)
	}
	expect(t, h.mp("mediapackage", "us-east-1", "PUT", "/origin_endpoints/live-hls", map[string]any{"manifestName": "main"}), 200, "")
	if d := h.mp("mediapackage", "us-east-1", "GET", "/origin_endpoints/live-hls", nil).body; d["manifestName"] != "main" || d["timeDelaySeconds"] != json.Number("0") || d["origination"] != "ALLOW" || d["dashPackage"] != nil {
		t.Fatalf("second update did not reset %v", d)
	}
	arn := "arn:aws:mediapackage:us-east-1:000000000000:origin_endpoints/live-hls"
	expect(t, h.mp("mediapackage", "us-east-1", "POST", "/tags/"+url.PathEscape(arn), map[string]any{"tags": map[string]any{"stage": "beta"}}), 204, "")
	if tags := h.mp("mediapackage", "us-east-1", "GET", "/tags/"+url.PathEscape(arn), nil).body["tags"].(map[string]any); len(tags) != 2 {
		t.Fatal(tags)
	}
	// A channel with endpoints cannot be deleted; the user guide requires deleting them first.
	expect(t, h.mp("mediapackage", "us-east-1", "DELETE", "/channels/live", nil), 422, "UnprocessableEntityException")
	for _, id := range []string{"live-hls", "live-dash"} {
		expect(t, h.mp("mediapackage", "us-east-1", "DELETE", "/origin_endpoints/"+id, nil), 202, "")
	}
	expect(t, h.mp("mediapackage", "us-east-1", "DELETE", "/origin_endpoints/live-hls", nil), 404, "NotFoundException")
	expect(t, h.mp("mediapackage", "us-east-1", "GET", "/origin_endpoints/live-hls", nil), 404, "NotFoundException")
	expect(t, h.mp("mediapackage", "us-east-1", "PUT", "/origin_endpoints/live-hls", map[string]any{}), 404, "NotFoundException")
	// The tag operations model no errors, so they answer the catalog defaults.
	expect(t, h.mp("mediapackage", "us-east-1", "GET", "/tags/"+url.PathEscape(arn), nil), 404, "ResourceNotFoundException")
	expect(t, h.mp("mediapackage", "us-east-1", "DELETE", "/channels/live", nil), 202, "")
	// Region isolation.
	expect(t, h.mp("mediapackage", "ap-northeast-1", "GET", "/origin_endpoints/other-hls", nil), 404, "NotFoundException")
	if list := h.mp("mediapackage", "ap-northeast-1", "GET", "/origin_endpoints", nil).body["originEndpoints"].([]any); len(list) != 0 {
		t.Fatal(list)
	}
	expect(t, h.mp("mediapackage", "ap-northeast-1", "POST", "/origin_endpoints", mpEndpoint("x", "other", nil)), 404, "NotFoundException")
}

func TestMediaPackageOriginEndpointRefusalsChangeNothing(t *testing.T) {
	h := newHarness(t, mediaPackage)
	expect(t, h.mp("mediapackage", "us-east-1", "POST", "/channels", map[string]any{"id": "live"}), 200, "")
	speke := map[string]any{"resourceId": "r", "roleArn": mpRole, "systemIds": []any{"81376844-f976-481e-a84e-cc25d39b0b33"}, "url": "https://keys.example.test"}
	cases := map[string]map[string]any{
		"hls drm":         mpEndpoint("e", "live", map[string]any{"hlsPackage": map[string]any{"encryption": map[string]any{"spekeKeyProvider": speke}}}),
		"dash drm":        mpEndpoint("e", "live", map[string]any{"hlsPackage": nil, "dashPackage": map[string]any{"encryption": map[string]any{"spekeKeyProvider": speke}}}),
		"mss drm":         mpEndpoint("e", "live", map[string]any{"hlsPackage": nil, "mssPackage": map[string]any{"encryption": map[string]any{"spekeKeyProvider": speke}}}),
		"cmaf drm":        mpEndpoint("e", "live", map[string]any{"hlsPackage": nil, "cmafPackage": map[string]any{"encryption": map[string]any{"spekeKeyProvider": speke}}}),
		"empty id":        mpEndpoint("", "live", nil),
		"slash id":        mpEndpoint("a/b", "live", nil),
		"control id":      mpEndpoint("a\x00", "live", nil),
		"control desc":    mpEndpoint("e", "live", map[string]any{"description": "d\n"}),
		"control list":    mpEndpoint("e", "live", map[string]any{"whitelist": []any{"10.0.0.0/8", "x\x01"}}),
		"reserved tag":    mpEndpoint("e", "live", map[string]any{"tags": map[string]any{"AWS:team": "a"}}),
		"bad secret":      mpEndpoint("e", "live", map[string]any{"authorization": map[string]any{"cdnIdentifierSecret": "secret", "secretsRoleArn": mpRole}}),
		"bad role":        mpEndpoint("e", "live", map[string]any{"authorization": map[string]any{"cdnIdentifierSecret": mpSecret, "secretsRoleArn": "role"}}),
		"missing channel": mpEndpoint("e", "none", nil),
		"control tag":     mpEndpoint("e", "live", map[string]any{"tags": map[string]any{"k": "v\x00"}}),
		"too many tags":   mpEndpoint("e", "live", map[string]any{"tags": mpManyTags(51)}),
	}
	for name, input := range cases {
		r := h.mp("mediapackage", "us-east-1", "POST", "/origin_endpoints", input)
		want := 422
		if name == "missing channel" {
			want = 404
		}
		if r.status != want && !(r.status == 400 && strings.Contains(name, "control")) {
			t.Fatalf("%s: %d %s", name, r.status, r.raw)
		}
	}
	if h.mpCount("originEndpoint") != 0 {
		t.Fatal("a refused create stored an endpoint")
	}
	expect(t, h.mp("mediapackage", "us-east-1", "POST", "/origin_endpoints", mpEndpoint("e", "live", nil)), 200, "")
	expect(t, h.mp("mediapackage", "us-east-1", "POST", "/origin_endpoints", mpEndpoint("e", "live", nil)), 422, "UnprocessableEntityException")
	expect(t, h.mp("mediapackage", "us-east-1", "PUT", "/origin_endpoints/e", map[string]any{"cmafPackage": map[string]any{"encryption": map[string]any{"spekeKeyProvider": speke}}}), 422, "UnprocessableEntityException")
	arn := "arn:aws:mediapackage:us-east-1:000000000000:origin_endpoints/e"
	expect(t, h.mp("mediapackage", "us-east-1", "POST", "/tags/"+url.PathEscape(arn), map[string]any{"tags": map[string]any{"aws:x": "y"}}), 400, "ValidationException")
	expect(t, h.mp("mediapackage", "us-east-1", "POST", "/channels", map[string]any{"id": "tagged", "tags": map[string]any{"Aws:x": "y"}}), 422, "UnprocessableEntityException")
	if d := h.mp("mediapackage", "us-east-1", "GET", "/origin_endpoints/e", nil).body; d["hlsPackage"] == nil || d["tags"] != nil {
		t.Fatalf("a refused update changed the endpoint: %v", d)
	}
	// Ten endpoints per channel, the documented quota, answer 429 beyond it.
	for i := 1; i < 10; i++ {
		expect(t, h.mp("mediapackage", "us-east-1", "POST", "/origin_endpoints", mpEndpoint(fmt.Sprintf("e%d", i), "live", nil)), 200, "")
	}
	expect(t, h.mp("mediapackage", "us-east-1", "POST", "/origin_endpoints", mpEndpoint("e10", "live", nil)), 429, "TooManyRequestsException")
	if h.mpCount("originEndpoint") != 10 {
		t.Fatal(h.mpCount("originEndpoint"))
	}
	// Fifty tags, the simulator limit, fit on an endpoint.
	expect(t, h.mp("mediapackage", "us-east-1", "POST", "/channels", map[string]any{"id": "tagged"}), 200, "")
	expect(t, h.mp("mediapackage", "us-east-1", "POST", "/origin_endpoints", mpEndpoint("fifty", "tagged", map[string]any{"tags": mpManyTags(50)})), 200, "")
	// Thirty channels per Region, the documented quota.
	for i := 2; i < 30; i++ {
		expect(t, h.mp("mediapackage", "us-east-1", "POST", "/channels", map[string]any{"id": fmt.Sprintf("c%d", i)}), 200, "")
	}
	expect(t, h.mp("mediapackage", "us-east-1", "POST", "/channels", map[string]any{"id": "c30"}), 429, "TooManyRequestsException")
}

func TestMediaPackageAuthorizationAndDependentActions(t *testing.T) {
	h := newHarness(t, mediaPackage)
	expect(t, h.mp("mediapackage", "us-east-1", "POST", "/channels", map[string]any{"id": "live"}), 200, "")
	arn := "arn:aws:mediapackage:us-east-1:000000000000:origin_endpoints/e"
	auth := map[string]any{"authorization": map[string]any{"cdnIdentifierSecret": mpSecret, "secretsRoleArn": mpRole}, "tags": map[string]any{"team": "a"}}
	for _, denied := range []string{"mediapackage:CreateOriginEndpoint *", "mediapackage:TagResource " + arn, "iam:PassRole " + mpRole} {
		h.policy.deny[denied] = true
		expect(t, h.mp("mediapackage", "us-east-1", "POST", "/origin_endpoints", mpEndpoint("e", "live", auth)), 403, "ForbiddenException")
		delete(h.policy.deny, denied)
		if h.mpCount("originEndpoint") != 0 {
			t.Fatalf("%s: denied create stored an endpoint", denied)
		}
	}
	// Implicit deny of the dependent action refuses too.
	h.engine.cfg.Authorize = func(ctx context.Context, principal, action, resource string) (string, error) {
		if action == "iam:PassRole" {
			return "implicitDeny", nil
		}
		return h.policy.authorize(ctx, principal, action, resource)
	}
	expect(t, h.mp("mediapackage", "us-east-1", "POST", "/origin_endpoints", mpEndpoint("e", "live", auth)), 403, "ForbiddenException")
	h.engine.cfg.Authorize = h.policy.authorize
	// Without tags or a role, neither dependent action is asked for.
	h.policy.deny["mediapackage:TagResource "+arn] = true
	h.policy.deny["iam:PassRole "+mpRole] = true
	expect(t, h.mp("mediapackage", "us-east-1", "POST", "/origin_endpoints", mpEndpoint("e", "live", nil)), 200, "")
	expect(t, h.mp("mediapackage", "us-east-1", "PUT", "/origin_endpoints/e", map[string]any{"authorization": auth["authorization"]}), 403, "ForbiddenException")
	expect(t, h.mp("mediapackage", "us-east-1", "PUT", "/origin_endpoints/e", map[string]any{"description": "no role"}), 200, "")
	delete(h.policy.deny, "iam:PassRole "+mpRole)
	expect(t, h.mp("mediapackage", "us-east-1", "PUT", "/origin_endpoints/e", map[string]any{"authorization": auth["authorization"]}), 200, "")
	// CreateChannel with tags needs mediapackage:TagResource on the new channel.
	h.policy.deny["mediapackage:TagResource arn:aws:mediapackage:us-east-1:000000000000:channels/tagged"] = true
	expect(t, h.mp("mediapackage", "us-east-1", "POST", "/channels", map[string]any{"id": "tagged", "tags": map[string]any{"team": "a"}}), 403, "ForbiddenException")
	expect(t, h.mp("mediapackage", "us-east-1", "POST", "/channels", map[string]any{"id": "tagged"}), 200, "")
	// A denied caller gets the same answer whether or not the endpoint exists.
	for _, id := range []string{"e", "missing"} {
		for _, op := range []string{"DescribeOriginEndpoint", "UpdateOriginEndpoint", "DeleteOriginEndpoint"} {
			target := "arn:aws:mediapackage:us-east-1:000000000000:origin_endpoints/" + id
			h.policy.deny["mediapackage:"+op+" "+target] = true
			method := map[string]string{"DescribeOriginEndpoint": "GET", "UpdateOriginEndpoint": "PUT", "DeleteOriginEndpoint": "DELETE"}[op]
			var input map[string]any
			if method == "PUT" {
				input = map[string]any{}
			}
			expect(t, h.mp("mediapackage", "us-east-1", method, "/origin_endpoints/"+id, input), 403, "ForbiddenException")
		}
	}
	h.policy.deny["mediapackage:ListOriginEndpoints"] = true
	expect(t, h.mp("mediapackage", "us-east-1", "GET", "/origin_endpoints", nil), 403, "ForbiddenException")
	if h.mpCount("originEndpoint") != 1 {
		t.Fatal("a denied delete removed the endpoint")
	}
}

func TestMediaPackageVODPackagingConfigurations(t *testing.T) {
	h := newHarness(t, mediaPackageVOD)
	vod := func(method, path string, input map[string]any) reply {
		return h.mp("mediapackage-vod", "us-east-1", method, path, input)
	}
	expect(t, vod("POST", "/packaging_groups", map[string]any{"id": "library"}), 200, "")
	config := func(id string, extra map[string]any) map[string]any {
		input := map[string]any{"id": id, "packagingGroupId": "library", "hlsPackage": map[string]any{"hlsManifests": []any{map[string]any{"manifestName": "main"}}}}
		for k, v := range extra {
			if v == nil {
				delete(input, k)
			} else {
				input[k] = v
			}
		}
		return input
	}
	created := vod("POST", "/packaging_configurations", config("hls", map[string]any{"tags": map[string]any{"team": "a"}}))
	expect(t, created, 200, "")
	if created.body["arn"] != "arn:aws:mediapackage-vod:us-east-1:000000000000:packaging-configurations/hls" || created.body["packagingGroupId"] != "library" ||
		created.body["hlsPackage"].(map[string]any)["hlsManifests"].([]any)[0].(map[string]any)["manifestName"] != "main" {
		t.Fatal(created.raw)
	}
	expect(t, vod("POST", "/packaging_configurations", config("dash", map[string]any{"hlsPackage": nil, "dashPackage": map[string]any{"dashManifests": []any{map[string]any{"manifestName": "d"}}}})), 200, "")
	speke := map[string]any{"roleArn": mpRole, "systemIds": []any{"81376844-f976-481e-a84e-cc25d39b0b33"}, "url": "https://keys.example.test"}
	for name, input := range map[string]map[string]any{
		"drm":           config("x", map[string]any{"hlsPackage": map[string]any{"hlsManifests": []any{}, "encryption": map[string]any{"spekeKeyProvider": speke}}}),
		"slash":         config("a/b", nil),
		"reserved tag":  config("x", map[string]any{"tags": map[string]any{"aws:t": "v"}}),
		"duplicate":     config("hls", nil),
		"missing group": config("x", map[string]any{"packagingGroupId": "none"}),
	} {
		r := vod("POST", "/packaging_configurations", input)
		if r.status != 422 && !(name == "missing group" && r.status == 404) {
			t.Fatalf("%s: %d %s", name, r.status, r.raw)
		}
	}
	if h.mpCount("packagingConfiguration") != 2 {
		t.Fatal("a refused create stored a configuration")
	}
	expect(t, vod("GET", "/packaging_configurations/hls", nil), 200, "")
	byGroup := vod("GET", "/packaging_configurations?packagingGroupId=library&maxResults=1", nil)
	token, _ := byGroup.body["nextToken"].(string)
	if len(byGroup.body["packagingConfigurations"].([]any)) != 1 || token == "" {
		t.Fatal(byGroup.raw)
	}
	second := vod("GET", "/packaging_configurations?packagingGroupId=library&maxResults=1&nextToken="+token, nil)
	if list := second.body["packagingConfigurations"].([]any); len(list) != 1 || list[0].(map[string]any)["id"] != "dash" {
		t.Fatal(second.raw)
	}
	expect(t, vod("GET", "/packaging_configurations?nextToken="+token, nil), 422, "UnprocessableEntityException")
	h.policy.deny["mediapackage-vod:ListPackagingConfigurations"] = true
	expect(t, vod("GET", "/packaging_configurations", nil), 403, "ForbiddenException")
	delete(h.policy.deny, "mediapackage-vod:ListPackagingConfigurations")
	if none := vod("GET", "/packaging_configurations?packagingGroupId=other", nil); len(none.body["packagingConfigurations"].([]any)) != 0 {
		t.Fatal(none.raw)
	}
	// A group with configurations cannot be deleted.
	expect(t, vod("DELETE", "/packaging_groups/library", nil), 422, "UnprocessableEntityException")
	// Ten configurations per group, the documented quota.
	for i := 2; i < 10; i++ {
		expect(t, vod("POST", "/packaging_configurations", config(fmt.Sprintf("c%d", i), nil)), 200, "")
	}
	expect(t, vod("POST", "/packaging_configurations", config("c10", nil)), 429, "TooManyRequestsException")
	arn := "arn:aws:mediapackage-vod:us-east-1:000000000000:packaging-configurations/c2"
	for _, denied := range []string{"mediapackage-vod:DescribePackagingConfiguration " + arn, "mediapackage-vod:DeletePackagingConfiguration " + arn} {
		h.policy.deny[denied] = true
	}
	expect(t, vod("GET", "/packaging_configurations/c2", nil), 403, "ForbiddenException")
	expect(t, vod("DELETE", "/packaging_configurations/c2", nil), 403, "ForbiddenException")
	h.policy.deny = map[string]bool{"mediapackage-vod:TagResource arn:aws:mediapackage-vod:us-east-1:000000000000:packaging-configurations/t": true}
	h.engine.store.db.Exec("DELETE FROM aws_catalog_resources WHERE kind='packagingConfiguration' AND id='c9'")
	expect(t, vod("POST", "/packaging_configurations", config("t", map[string]any{"tags": map[string]any{"k": "v"}})), 403, "ForbiddenException")
	h.policy.deny = map[string]bool{}
	rows, _ := list(h.db, "mediapackage-vod", "us-east-1", "packagingConfiguration", "")
	for _, r := range rows {
		expect(t, vod("DELETE", "/packaging_configurations/"+r.ID, nil), 202, "")
	}
	expect(t, vod("GET", "/packaging_configurations/hls", nil), 404, "NotFoundException")
	expect(t, vod("DELETE", "/packaging_groups/library", nil), 202, "")
	// Ten packaging groups per Region, the documented quota.
	for i := 0; i < 10; i++ {
		expect(t, vod("POST", "/packaging_groups", map[string]any{"id": fmt.Sprintf("g%d", i)}), 200, "")
	}
	expect(t, vod("POST", "/packaging_groups", map[string]any{"id": "g10"}), 429, "TooManyRequestsException")
}

func TestMediaPackageVODGroupPassesItsSecretsRole(t *testing.T) {
	h := newHarness(t, mediaPackageVOD)
	auth := map[string]any{"cdnIdentifierSecret": mpSecret, "secretsRoleArn": mpRole}
	for _, mode := range []string{"explicit", "implicit"} {
		if mode == "explicit" {
			h.policy.deny["iam:PassRole "+mpRole] = true
		} else {
			h.engine.cfg.Authorize = func(ctx context.Context, principal, action, resource string) (string, error) {
				if action == "iam:PassRole" {
					return "implicitDeny", nil
				}
				return h.policy.authorize(ctx, principal, action, resource)
			}
		}
		expect(t, h.mp("mediapackage-vod", "us-east-1", "POST", "/packaging_groups", map[string]any{"id": "g", "authorization": auth}), 403, "ForbiddenException")
		h.policy.deny = map[string]bool{}
		h.engine.cfg.Authorize = h.policy.authorize
	}
	if h.mpCount("packagingGroup") != 0 {
		t.Fatal("a group was stored without PassRole")
	}
	expect(t, h.mp("mediapackage-vod", "us-east-1", "POST", "/packaging_groups", map[string]any{"id": "g", "authorization": auth}), 200, "")
	h.policy.deny["iam:PassRole "+mpRole] = true
	expect(t, h.mp("mediapackage-vod", "us-east-1", "PUT", "/packaging_groups/g", map[string]any{"authorization": auth}), 403, "ForbiddenException")
	delete(h.policy.deny, "iam:PassRole "+mpRole)
	expect(t, h.mp("mediapackage-vod", "us-east-1", "PUT", "/packaging_groups/g", map[string]any{"authorization": auth}), 200, "")
	h.policy.deny["mediapackage-vod:TagResource arn:aws:mediapackage-vod:us-east-1:000000000000:packaging-groups/tagged"] = true
	expect(t, h.mp("mediapackage-vod", "us-east-1", "POST", "/packaging_groups", map[string]any{"id": "tagged", "tags": map[string]any{"k": "v"}}), 403, "ForbiddenException")
	expect(t, h.mp("mediapackage-vod", "us-east-1", "POST", "/packaging_groups", map[string]any{"id": "tagged"}), 200, "")
}

func TestMediaPackageStateSurvivesRestartAndConcurrentUpdates(t *testing.T) {
	h := newHarness(t, mediaPackage, mediaPackageVOD)
	// Rows the previous release stored through the generic channel operations.
	expect(t, h.mp("mediapackage", "us-east-1", "POST", "/channels", map[string]any{"id": "live", "description": "old"}), 200, "")
	expect(t, h.mp("mediapackage", "us-east-1", "POST", "/origin_endpoints", mpEndpoint("e", "live", nil)), 200, "")
	expect(t, h.mp("mediapackage-vod", "us-east-1", "POST", "/packaging_groups", map[string]any{"id": "library"}), 200, "")
	var wg sync.WaitGroup
	statuses := make(chan int, 20)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			statuses <- h.mp("mediapackage", "us-east-1", "PUT", "/origin_endpoints/e", map[string]any{"description": fmt.Sprintf("d%d", i)}).status
		}(i)
	}
	wg.Wait()
	close(statuses)
	for status := range statuses {
		if status != 200 {
			t.Fatalf("concurrent update answered %d", status)
		}
	}
	reopened, err := New(h.db, h.engine.cfg, []*Service{mediaPackage, mediaPackageVOD})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = reopened
	expect(t, h.mp("mediapackage", "us-east-1", "GET", "/channels/live", nil), 200, "")
	expect(t, h.mp("mediapackage", "us-east-1", "GET", "/origin_endpoints/e", nil), 200, "")
	expect(t, h.mp("mediapackage-vod", "us-east-1", "GET", "/packaging_groups/library", nil), 200, "")
}

func TestMediaPackageUnboundOperationsAnswer501(t *testing.T) {
	h := newHarness(t, mediaPackage, mediaPackageVOD)
	expect(t, h.mp("mediapackage", "us-east-1", "POST", "/harvest_jobs", map[string]any{}), 501, "UnknownOperationException")
	expect(t, h.mp("mediapackage", "us-east-1", "PUT", "/channels/live/configure_logs", map[string]any{}), 501, "UnknownOperationException")
	expect(t, h.mp("mediapackage-vod", "us-east-1", "POST", "/assets", map[string]any{}), 501, "UnknownOperationException")
	expect(t, h.mp("mediapackage-vod", "us-east-1", "GET", "/assets", nil), 501, "UnknownOperationException")
}
