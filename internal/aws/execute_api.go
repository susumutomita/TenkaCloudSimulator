package aws

import (
	"errors"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"time"
)

// LocalExecuteAPI pins the operator-selected local SDK identity to
// explicit AWS_IAM methods. This grants no SDK, role or simulator authority.
type LocalExecuteAPI struct {
	host, region, key, secret string
}

func NewLocalExecuteAPI(operatorToken, host, region string) (*LocalExecuteAPI, error) {
	addr, err := netip.ParseAddrPort(host)
	if err != nil || !addr.Addr().IsLoopback() || addr.Port() == 0 || !slices.Contains(Regions, region) {
		return nil, errors.New("expected a loopback invocation authority and supported region")
	}
	if len(operatorToken) < 32 || strings.ContainsAny(operatorToken, " \t\r\n") {
		return nil, errors.New("expected a private local SDK identity")
	}
	return &LocalExecuteAPI{host, region, "TCSIMOPERATOR", operatorToken}, nil
}

// Authorize supports the header-signed, query-free execute-api subset. No
// presigned URLs, unsigned bodies, temporary sessions or alternate authorities.
func (a *LocalExecuteAPI) Authorize(r *http.Request, body []byte) bool {
	if a == nil || r.Host != a.host || r.URL.RawQuery != "" || r.URL.ForceQuery || r.URL.RawPath != "" || r.Header.Get("X-Amz-Security-Token") != "" || r.Header.Get("X-Amz-Target") != "" {
		return false
	}
	s, err := readSignature(r)
	if err != nil || s.key != a.key || s.service != "execute-api" || s.region != a.region {
		return false
	}
	names, ok := strings.CutPrefix(s.headers, "content-type;")
	if ok && (len(r.Header.Values("Content-Type")) != 1 || r.Header.Get("Content-Type") == "") {
		return false
	}
	switch names {
	case "host;x-amz-date":
	case "host;x-amz-content-sha256;x-amz-date":
		if r.Header.Get("X-Amz-Content-Sha256") == "" {
			return false
		}
	default:
		return false
	}
	if len(r.Header.Values("X-Amz-Date")) != 1 || len(r.Header.Values("X-Amz-Content-Sha256")) > 1 {
		return false
	}
	stamp := r.Header.Get("X-Amz-Date")
	when, err := time.Parse("20060102T150405Z", stamp)
	if err != nil || when.Format("20060102") != s.date || time.Since(when).Abs() > 5*time.Minute {
		return false
	}
	return checkSignedPayload(r, s, a.secret, stamp, "", strings.Split(s.headers, ";"), body) == nil
}
