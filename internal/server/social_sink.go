package server

import (
	"context"
	"net/http"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

const (
	socialSinkPrefix  = "/_simulator/v1/social/sink/"
	socialInboundPath = "/_simulator/v1/social/inbound"
)

// socialSinkInspection serves the local WhatsApp messages of an AWS End User
// Messaging Social phone number.
func socialSinkInspection(engine *catalog.Engine) http.Handler {
	return operatorSink{prefix: socialSinkPrefix, name: "WhatsApp", clear: engine.SocialSinkClear,
		list: func(ctx context.Context, region, phone string) (any, error) {
			return engine.SocialSinkList(ctx, region, phone)
		}}
}
