// Package licensemanager serves the bounded regional v1 configuration API.
package licensemanager

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
)

const (
	protobuf = "type.googleapis.com/google.cloud.licensemanager.v1."
	perUser  = "LICENSE_TYPE_PER_MONTH_PER_USER"
)

var (
	idPattern  = regexp.MustCompile("^[a-z][a-z0-9-]{0,61}[a-z0-9]$|^[a-z]$")
	labelKey   = regexp.MustCompile("^[a-z][a-z0-9_-]{0,62}$")
	labelValue = regexp.MustCompile("^[a-z0-9_-]{0,63}$")
	reqID      = regexp.MustCompile("^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-4[0-9a-fA-F]{3}-[89abAB][0-9a-fA-F]{3}-[0-9a-fA-F]{12}$")
)

// The service supports the intersection of these documented regions and the host's locations.
var Regions = []string{"asia-northeast1", "europe-west1", "us-central1", "us-east1"}

type fault struct {
	code            int
	status, message string
}

func (f *fault) Error() string     { return f.message }
func invalid(message string) error { return &fault{400, "INVALID_ARGUMENT", message} }
func denied() error {
	return &fault{403, "PERMISSION_DENIED", "The configured project owner is required."}
}
func missing() error {
	return &fault{404, "NOT_FOUND", "The requested resource does not exist in this scope."}
}
func exists() error {
	return &fault{409, "ALREADY_EXISTS", "This configuration ID or regional product is already configured."}
}
func unavailable() error {
	return &fault{501, "UNIMPLEMENTED", "This method or option is outside the local License Manager API."}
}

type UserCount struct {
	UserCount int `json:"userCount"`
}
type Billing struct {
	UserCountBilling UserCount `json:"userCountBilling"`
}
type Configuration struct {
	Name        string            `json:"name"`
	DisplayName string            `json:"displayName"`
	Product     string            `json:"product"`
	LicenseType string            `json:"licenseType"`
	Current     Billing           `json:"currentBillingInfo"`
	Next        Billing           `json:"nextBillingInfo"`
	Labels      map[string]string `json:"labels,omitempty"`
	CreateTime  string            `json:"createTime"`
	UpdateTime  string            `json:"updateTime"`
	State       string            `json:"state"`
}

type input struct {
	Name        *string           `json:"name"`
	DisplayName *string           `json:"displayName"`
	Product     *string           `json:"product"`
	LicenseType *string           `json:"licenseType"`
	Current     *Billing          `json:"currentBillingInfo"`
	Next        *Billing          `json:"nextBillingInfo"`
	Labels      map[string]string `json:"labels"`
}

// Walk the small JSON tree first. The standard typed decoder otherwise accepts duplicate and case-insensitive fields.
func validateMembers(dec *json.Decoder, depth int) error {
	t, err := dec.Token()
	if err != nil {
		return err
	}
	if depth > 6 {
		return errors.New("nesting")
	}
	v, ok := t.(json.Delim)
	if !ok {
		if t == nil {
			return errors.New("null")
		}
		return nil
	}
	if v != '{' {
		return errors.New("object required")
	}
	keys := map[string]bool{}
	for dec.More() {
		k, err := dec.Token()
		if err != nil {
			return err
		}
		s, ok := k.(string)
		if !ok || keys[s] || len(keys) >= 64 {
			return errors.New("invalid key")
		}
		keys[s] = true
		if err := validateMembers(dec, depth+1); err != nil {
			return err
		}
	}
	_, err = dec.Token()
	return err
}
func parse(raw []byte) (input, error) {
	var v input
	bad := invalid("Supply one configuration object with supported fields.")
	if !jsonwire.ValidUnicode(raw) {
		return v, bad
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	if err := validateMembers(d, 0); err != nil {
		return v, bad
	}
	if _, err := d.Token(); err != io.EOF {
		return v, bad
	}
	var members map[string]json.RawMessage
	if json.Unmarshal(raw, &members) != nil || members == nil {
		return v, bad
	}
	for key, b := range members {
		switch key {
		case "name", "displayName", "product", "labels":
		case "licenseType":
			// GAPIC's REST transport requests integer enum encoding.
			if string(bytes.TrimSpace(b)) == "1" {
				members[key], _ = json.Marshal(perUser)
				raw, _ = json.Marshal(members)
			}
		case "currentBillingInfo", "nextBillingInfo":
			var nested map[string]map[string]json.RawMessage
			if json.Unmarshal(b, &nested) != nil || len(nested) != 1 || len(nested["userCountBilling"]) != 1 || nested["userCountBilling"]["userCount"] == nil {
				return v, bad
			}
		default:
			return v, bad
		}
	}
	d = json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&v); err != nil {
		return v, bad
	}
	if v.DisplayName != nil && (strings.TrimSpace(*v.DisplayName) == "" || utf8.RuneCountInString(*v.DisplayName) > 128) {
		return v, invalid("displayName must contain 1 to 128 characters.")
	}
	if v.LicenseType != nil && *v.LicenseType != perUser {
		return v, invalid("Only per-month, per-user license counts are supported.")
	}
	for _, b := range []*Billing{v.Current, v.Next} {
		if b != nil && (b.UserCountBilling.UserCount < 1 || b.UserCountBilling.UserCount > 5000) {
			return v, invalid("The license count must be between 1 and 5000.")
		}
	}
	for k, x := range v.Labels {
		if !labelKey.MatchString(k) || !labelValue.MatchString(x) {
			return v, invalid("Invalid label key or value.")
		}
	}
	return v, nil
}
func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }
