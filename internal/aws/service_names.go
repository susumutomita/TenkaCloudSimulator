package aws

import (
	"crypto/tls"
	"net/http"
	"slices"
	"strings"
	"time"
)

// A program can call a service by its name in AWS, although AWS_ENDPOINT_URL
// names this simulator: an SDK that ignores the variable does, and so does a
// program that removes it for its own children. In the container of a function,
// these names lead here. The credentials of the function must not reach AWS.

// otherServiceHosts are the names in AWS that are not the signing name of their
// service. They come from the service models of the AWS SDK for Python.
var otherServiceHosts = strings.Fields(`
a2i-runtime.sagemaker account-access-runtime agent-registry-control agreement-marketplace api.detective api.ecr
api.ecr-public api.iotdeviceadvisor api.iotmanagedintegrations api.iotwireless api.mediatailor api.pricing
api.sagemaker api.tunneling.iot appconfigdata appstream2 bedrock-agent bedrock-agent-runtime
bedrock-agentcore-control bedrock-data-automation bedrock-data-automation-runtime bedrock-runtime
catalog.marketplace cloudhsmv2 contact-lens controlplane.payment-cryptography data-ats.iot data.iot data.jobs.iot
data.mediastore data.qapps dataplane.payment-cryptography edge.sagemaker email entitlement.marketplace
featurestore-runtime.sagemaker forecastquery identity-chime ivsrealtime mail-manager media-pipelines-chime
meetings-chime memory-db messaging-chime metering.marketplace metrics.sagemaker migrationhub-config models-v2-lex
models.lex oidc participant.connect personalize-events personalize-runtime pinpoint portal.sso runtime-v2-lex
runtime.lex runtime.sagemaker servicecatalog-appregistry sms-voice.pinpoint streaming-logs streams.dynamodb
sync-states voice-chime
`)

// globalServiceHosts have no Region in their names.
var globalServiceHosts = []string{"budgets", "cloudfront", "iam", "importexport", "route53", "sts", "waf"}

const serviceZone = ".amazonaws.com"

// serviceHosts are the names of the services of AWS that a container finds here.
// The name of a bucket can be any, and Amazon S3 also has the public files of
// others, so it is not among them.
func serviceHosts(region string) (names []string) {
	for _, service := range slices.Concat(signingNames, otherServiceHosts) {
		if service != "s3" {
			names = append(names, strings.ToLower(service)+"."+region+serviceZone)
		}
	}
	for _, service := range globalServiceHosts {
		names = append(names, service+serviceZone)
	}
	return names
}

// serviceCertificate certifies these names. One entry is enough for all names of
// the same domain.
func serviceCertificate(names []string) (authority string, secure *tls.Config, err error) {
	var zones []string
	for _, name := range names {
		if zone := "*" + name[strings.Index(name, "."):]; !slices.Contains(zones, zone) {
			zones = append(zones, zone)
		}
	}
	authority, certificate, err := hostCertificate(zones, time.Now())
	return authority, &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{certificate}}, err
}

// named answers the requests of a role for these names. A role signs the name
// with its request, and the AWS Emulator knows the services by it.
func (r *ServiceRoutes) named(names []string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if !slices.Contains(names, request.Host) {
			http.Error(w, "unknown service", http.StatusMisdirectedRequest)
			return
		}
		if !r.forwardRole(w, request) {
			cfnError(w, ssmFailure{"AccessDenied", "Invalid local role request."})
		}
	})
}
