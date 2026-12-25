package catalog

import (
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// Amazon Connect Health (connecthealth, signed as health-agent): the domains
// and the subscriptions of the documentation agent. They are settings. The
// clinical operations (medical coding, patient insights, listening sessions,
// datasets and feedback) need models that do not exist here. They have no
// binding, so the engine answers them with 501 and never decodes their body: no
// clinical text is stored or logged.
// docs/aws-connect-health.md lists every choice.
const (
	connectHealthModel = "connecthealth"
	// "Domains per account: 10", not adjustable ("Quotas for Amazon Connect Health").
	connectHealthDomains = 10
)

// connectHealthRegions are those of "Amazon Connect Health endpoints and quotas".
var connectHealthRegions = map[string]bool{"us-east-1": true, "us-west-2": true, "eu-west-2": true}

var connectHealth = &Service{
	Model: connectHealthModel, Title: "Amazon Connect Health", IAMPrefix: "health-agent", Issues: []int{92},
	Resources: []*Resource{
		{Kind: "domain", Shape: "GetDomainOutput", Summary: "DomainSummary", ARN: "arn:{partition}:health-agent:{region}:{account}:domain/{id}", ID: "alnum:17:dom-",
			ARNMember: "arn", IDMember: "domainId", NameMember: "name", IdentityOnly: true, Limit: connectHealthDomains, Cascade: true, TagOnCreate: "TagResource",
			Generate: map[string]any{"status": "ACTIVE", "createdAt": "$now"}, InitDocument: connectHealthEncryption, CheckCreate: connectHealthRoom},
		// "Subscriptions are automatically created in activated mode."
		{Kind: "subscription", Shape: "SubscriptionDescription", Parent: "domain", ARN: "arn:{partition}:health-agent:{region}:{account}:domain/{parent}/subscription/{id}",
			ID: "alnum:21:sub-", ARNMember: "arn", IDMember: "subscriptionId", Limit: 1000,
			Generate: map[string]any{"domainId": "$parentId", "status": "ACTIVE", "createdAt": "$now", "lastUpdatedAt": "$now", "activatedAt": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateDomain", Kind: Create, Resource: "domain", Check: connectHealthNewDomain, Record: connectHealthKey,
			AuthorizeResource: func(*request, string) string { return "*" }},
		{Name: "GetDomain", Kind: Read, Resource: "domain", Lookup: "domainId"},
		{Name: "ListDomains", Kind: List, Resource: "domain", ListRequiresWildcard: true, Filters: map[string]string{"status": "status"}},
		{Name: "DeleteDomain", Kind: Delete, Resource: "domain", Lookup: "domainId", Set: map[string]any{"status": "DELETING"}},

		// The service authorization reference requires the domain and the
		// subscription for these, and the domain alone for the list.
		{Name: "CreateSubscription", Kind: Create, Resource: "subscription", Parent: "domainId", AuthorizeChain: true},
		{Name: "GetSubscription", Kind: Read, Resource: "subscription", Parent: "domainId", Lookup: "subscriptionId", AuthorizeChain: true},
		{Name: "ListSubscriptions", Kind: List, Resource: "subscription", Parent: "domainId", AuthorizeParent: true},
		{Name: "ActivateSubscription", Kind: Update, Resource: "subscription", Parent: "domainId", Lookup: "subscriptionId", AuthorizeChain: true,
			Record: connectHealthTurn("ACTIVE", "activatedAt")},
		{Name: "DeactivateSubscription", Kind: Update, Resource: "subscription", Parent: "domainId", Lookup: "subscriptionId", AuthorizeChain: true,
			Record: connectHealthTurn("INACTIVE", "deactivatedAt")},

		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn", Check: connectHealthTagged},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn", Check: connectHealthTagged},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn", Check: connectHealthTagged},
	},
	Bounds: []string{
		"Domains and subscriptions are records. No agent, web application, patient call, listening session or clinical model exists, so a subscription enables nothing and nothing is billed. The service must not be used for clinical decisions.",
		"StartMedicalCodingJob, GetMedicalCodingJob, StartPatientInsightsJob, GetPatientInsightsJob, StartMedicalScribeListeningSession, GetMedicalScribeListeningSession, CreateDataset, GetDataset, ListDatasets, DeleteDataset and SubmitFeedback return UnknownOperationException with HTTP 501. The simulator does not decode their request body, so no clinical text is stored or logged. Send synthetic text only.",
		"webAppSetupConfiguration of CreateDomain is refused with ValidationException: there is no web application, so the simulator has no idcApplicationId and no webAppUrl to report.",
		"kmsKeyArn must name an enabled key of this account and Region in the local AWS KMS. Then encryptionContext is CUSTOMER_MANAGED_KEY, otherwise AWS_OWNED_KEY. It tells the setting only: the records are stored like all others and are not encrypted with that key.",
		"A subscription starts ACTIVE, as the user guide says, with activatedAt equal to createdAt, a simulator choice. DeactivateSubscription makes it INACTIVE and ActivateSubscription ACTIVE again. Asking for the state that it has succeeds and changes nothing, a simulator choice. There is no free trial and no operation that deletes a subscription. The console has no button for the two operations: use the SDK or the API reference.",
		"DeleteDomain also deletes the subscriptions of the domain. It answers DELETING and the records are gone at once, so ListDomains with the status DELETING or DELETED is empty.",
		"An account holds 10 domains in all Regions together, the quota of the user guide, and a domain 1000 subscriptions, a simulator limit. One more answers ServiceQuotaExceededException with HTTP 402. Request rates are not limited.",
		"A denied request answers AccessDeniedException with HTTP 401, as the model says. IAM condition keys (aws:RequestTag, aws:ResourceTag, aws:TagKeys) are not evaluated. Only a domain has tags.",
		"The service is served in the Regions where AWS has an endpoint for it.",
	},
}

func connectHealthNewDomain(in map[string]any) error {
	if err := refuseMembers(in, "ValidationException", "the simulator has no web application for a domain.", "webAppSetupConfiguration"); err != nil {
		return err
	}
	return reservedTags(in["tags"])
}

// connectHealthTagged keeps tags on domains, the only resource type that the
// service authorization reference gives the tag actions.
func connectHealthTagged(in map[string]any) error {
	if _, below, _ := strings.Cut(dataText(in["resourceArn"]), ":domain/"); strings.Contains(below, "/") {
		return invalid("resourceArn: only a domain has tags.")
	}
	return reservedTags(in["tags"])
}

func connectHealthEncryption(document map[string]any) {
	document["encryptionContext"] = map[string]any{"encryptionType": "AWS_OWNED_KEY"}
	if key := document["kmsKeyArn"]; key != nil {
		document["encryptionContext"] = map[string]any{"encryptionType": "CUSTOMER_MANAGED_KEY", "kmsKeyArn": key}
	}
}

// connectHealthRoom counts the domains of every Region: the quota is per account.
func connectHealthRoom(tx querier, r row) error {
	var held int
	if err := tx.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service=? AND kind=?", r.Service, r.Kind).Scan(&held); err != nil {
		return err
	}
	if held >= connectHealthDomains {
		return &fault{kind: "limit", message: fmt.Sprintf("An account holds at most %d domains.", connectHealthDomains)}
	}
	return nil
}

// connectHealthKey requires that the key which a domain names can be used.
func connectHealthKey(q *request, tx *sql.Tx, r *row) error {
	key := dataText(r.Document["kmsKeyArn"])
	if key == "" {
		return nil
	}
	if q.e.cfg.KMSKey == nil {
		return invalid("kmsKeyArn: the local AWS KMS is not connected.")
	}
	arn, exists, enabled, err := q.e.cfg.KMSKey(q.ctx, tx, q.region, key)
	if err != nil {
		return err
	}
	if !exists || !enabled || arn != key {
		return invalid("kmsKeyArn: the key is not an enabled key of this account and Region.")
	}
	return nil
}

// connectHealthTurn moves a subscription to a state and notes when. A
// subscription that has the state already keeps its times.
func connectHealthTurn(status, stamp string) func(*request, *sql.Tx, *row) error {
	return func(q *request, _ *sql.Tx, r *row) error {
		if r.Document["status"] != status {
			now := q.now().Format(time.RFC3339Nano)
			r.Document["status"], r.Document[stamp], r.Document["lastUpdatedAt"] = status, now, now
		}
		return nil
	}
}
