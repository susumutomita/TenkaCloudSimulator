package aws

import (
	"net/http"
	"net/url"
	"strings"
)

// DataChannelPath is where Session Manager serves the data channel of a session.
// https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_StartSession.html
const (
	DataChannelPath    = "/v1/data-channel/"
	dataChannelQuery   = "role=publish_subscribe"
	dataChannelService = "ssmmessages" // the name in the signature
)

// dataChannelURL is the StreamUrl for a client that signs its requests. It has the
// host that the client used, so it also works inside a virtual machine.
func dataChannelURL(r *http.Request, id string) string {
	u := url.URL{Scheme: "ws", Host: r.Host, Path: DataChannelPath + id, RawQuery: dataChannelQuery}
	if r.TLS != nil {
		u.Scheme = "wss"
	}
	return u.String()
}

func dataChannelRequest(r *http.Request) bool {
	id, found := strings.CutPrefix(r.URL.Path, DataChannelPath)
	return found && id != "" && len(id) <= 96 && !strings.Contains(id, "/") && r.Method == http.MethodGet && r.URL.RawQuery == dataChannelQuery && r.Header.Get("X-Amz-Target") == ""
}

// signedTwice is the path in a signature of any service but Amazon S3: the escaped
// path, escaped once more.
// https://docs.aws.amazon.com/IAM/latest/UserGuide/reference_sigv-create-signed-request.html
func signedTwice(path string) string {
	parts := strings.Split(path, "/")
	for i, part := range parts {
		parts[i] = strings.ReplaceAll(url.QueryEscape(part), "+", "%20")
	}
	return strings.Join(parts, "/")
}

// SSMDataStream is what the two ends of a data channel have agreed on. It outlives a
// connection, because the client goes on with its numbers after ResumeSession.
type SSMDataStream struct {
	Held     chan struct{} // has a value while a connection uses the rest
	Greeted  bool          // the client knows the kind of the session
	Sent     int64         // the number of the next message to the client
	Received int64         // the number of the next message from the client
	Pending  [][]byte      // the output that the client has not confirmed
}

// Stream returns the state that the connections of one session share.
func (c *SSMSessionChannel) Stream() *SSMDataStream { return &c.entry.stream }
