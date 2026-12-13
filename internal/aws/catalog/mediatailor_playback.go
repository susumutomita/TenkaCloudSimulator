package catalog

import (
	"crypto/sha256"
	"encoding/hex"
	"net/url"
	"strings"
	"unicode"
)

// MediaTailor playback configurations keep the generic catalog rows (kind
// playbackConfiguration in aws_catalog_resources), so configurations stored
// before the playback data plane existed stay loadable. The handlers below
// add what the data plane needs: the endpoint prefixes the API returns, the
// IAM resource the service authorization reference names, the dependent
// TagResource action and the reserved aws: tag prefix.

const (
	mtModel = "mediatailor"
	// mtEndpointBase is where the simulator serves the playback data plane.
	// It is a path on the simulator's own origin: requests to it need the
	// signing service mediatailor (SigV4 or X-Simulator-Service), like every
	// other local catalog request.
	mtEndpointBase = "/_simulator/providers/aws"
	// mtNameLimit is the documented maximum length of a configuration name.
	mtNameLimit = 512
)

// mtAccountHash stands for the hashed account ID in AWS playback URLs; the
// simulator derives it from the configured account.
func mtAccountHash(account string) string {
	sum := sha256.Sum256([]byte("mediatailor:" + account))
	return hex.EncodeToString(sum[:16])
}

// mtWithEndpoints adds the playback endpoints of one configuration to its
// output. DashConfiguration.ManifestEndpointPrefix is not returned: the
// simulator's data plane serves HLS only.
func (q *request) mtWithEndpoints(config map[string]any) map[string]any {
	name, _ := config["Name"].(string)
	if name == "" {
		return config
	}
	hash := mtAccountHash(q.e.cfg.Account)
	escaped := url.PathEscape(name)
	config["PlaybackEndpointPrefix"] = mtEndpointBase
	config["SessionInitializationEndpointPrefix"] = mtEndpointBase + "/v1/session/" + hash + "/" + escaped + "/"
	config["HlsConfiguration"] = map[string]any{"ManifestEndpointPrefix": mtEndpointBase + "/v1/master/" + hash + "/" + escaped + "/"}
	return config
}

// mtPlayback serves the four playback configuration operations through the
// generic store and adds the computed endpoints to every configuration.
func (q *request) mtPlayback() (map[string]any, error) {
	if q.op.Name == "PutPlaybackConfiguration" {
		if err := q.mtTaggedUpdate(); err != nil {
			return nil, err
		}
	}
	out, err := q.executeKind()
	if err != nil {
		return nil, err
	}
	if items, ok := out["Items"].([]any); ok {
		for _, item := range items {
			if config, ok := item.(map[string]any); ok {
				q.mtWithEndpoints(config)
			}
		}
		return out, nil
	}
	return q.mtWithEndpoints(out), nil
}

// mtTaggedUpdate authorizes mediatailor:TagResource when a Put replaces an
// existing configuration with tags: the generic store checks the dependent
// action only when the configuration is created.
func (q *request) mtTaggedUpdate() error {
	tags, _ := q.input["Tags"].(map[string]any)
	if len(tags) == 0 {
		return nil
	}
	name, _ := q.input["Name"].(string)
	found, err := find(q.e.store.db, mtModel, q.region, "playbackConfiguration", "", name)
	if err != nil {
		// A new configuration is checked by the generic create.
		return nil
	}
	return q.authorizeAction("mediatailor:TagResource", found.ARN)
}

// mtTagResource refuses reserved tag keys before the generic tagging runs.
func (q *request) mtTagResource() (map[string]any, error) {
	if err := mtTagKeys(q.input); err != nil {
		return nil, err
	}
	return q.executeKind()
}

// mtTagKeys refuses tag keys that start with the reserved aws: prefix in
// any letter case, on creates and on TagResource.
func mtTagKeys(input map[string]any) error {
	tags, _ := input["Tags"].(map[string]any)
	for key := range tags {
		if strings.HasPrefix(strings.ToLower(key), "aws:") {
			return Failure("ValidationException", "Tag keys that start with aws: are reserved for AWS use.")
		}
	}
	return nil
}

// mtTagged runs the reserved tag check before an operation's own check.
func mtTagged(next func(map[string]any) error) func(map[string]any) error {
	return func(input map[string]any) error {
		if err := mtTagKeys(input); err != nil {
			return err
		}
		if next != nil {
			return next(input)
		}
		return nil
	}
}

// mtPlaybackInput checks the playback configuration members the data plane
// reads: the documented name and origin length limits, an absolute HTTP or
// HTTPS origin and ad decision server URL, and no control characters.
func mtPlaybackInput(input map[string]any) error {
	name, _ := input["Name"].(string)
	if name == "" || len([]rune(name)) > mtNameLimit || strings.ContainsFunc(name, unicode.IsControl) {
		return Failure("ValidationException", "Name must have 1 to 512 characters and no control characters.")
	}
	for _, member := range []string{"VideoContentSourceUrl", "AdDecisionServerUrl", "SlateAdUrl"} {
		value, present := input[member].(string)
		if !present {
			continue
		}
		if strings.ContainsFunc(value, unicode.IsControl) {
			return Failure("ValidationException", member+" must not contain control characters.")
		}
		parsed, err := url.Parse(value)
		if err != nil || parsed.Host == "" || parsed.Scheme != "http" && parsed.Scheme != "https" {
			return Failure("ValidationException", member+" must be an absolute HTTP or HTTPS URL.")
		}
	}
	return mediaTailorPlayback(input)
}
