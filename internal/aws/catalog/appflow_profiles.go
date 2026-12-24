package catalog

import (
	"maps"
	"slices"
	"strings"
)

// Amazon AppFlow connector profiles are stored configuration. The credentials
// of a request are validated and discarded, and nothing connects anywhere.

// appFlowProfiles is the published default quota per Region.
const appFlowProfiles = 100

// appFlowConnector requires the single member of a properties or credentials
// structure to belong to the connector type. The two spell some names in a
// different letter case (Servicenow and ServiceNow).
func appFlowConnector(connector, member string, value any) error {
	structure, _ := value.(map[string]any)
	for name := range structure {
		if len(structure) == 1 && strings.EqualFold(name, connector) {
			return nil
		}
	}
	return Failure("ValidationException", member+" must hold exactly the configuration of connectorType "+connector+".")
}

func appFlowProfile(document, config map[string]any) error {
	connector, _ := document["connectorType"].(string)
	if document["connectionMode"] == "Private" {
		return Failure("ValidationException", "Private connection mode is not supported: nothing connects to the connector, so it cannot use AWS PrivateLink.")
	}
	switch connector {
	case "CustomConnector":
		return Failure("ValidationException", "A CustomConnector profile needs a connector registered with RegisterConnector, which this simulator does not provide.")
	case "S3", "EventBridge", "LookoutMetrics", "Upsolver", "CustomerProfiles":
		return Failure("ValidationException", "Connector type "+connector+" has no connector profile.")
	}
	if err := appFlowConnector(connector, "connectorProfileProperties", config["connectorProfileProperties"]); err != nil {
		return err
	}
	if credentials, ok := config["connectorProfileCredentials"]; ok {
		return appFlowConnector(connector, "connectorProfileCredentials", credentials)
	}
	return nil
}

func appFlowProfileCreate(input map[string]any) error {
	if _, ok := input["connectorLabel"]; ok {
		return Failure("ValidationException", "connectorLabel is not supported: it is the label of a registered connector, and this simulator registers none.")
	}
	config, _ := input["connectorProfileConfig"].(map[string]any)
	return appFlowProfile(input, config)
}

// appFlowProfileUpdate checks the replacement against the stored type.
func appFlowProfileUpdate(document, supplied map[string]any) error {
	return appFlowProfile(document, supplied)
}

// appFlowTokenDigest identifies an AppFlow write for the replay of its
// clientToken. The credentials of a connector profile are left out: they are
// never stored, so they must not persist as a digest that a guess can match.
func appFlowTokenDigest(input map[string]any) string {
	config, _ := input["connectorProfileConfig"].(map[string]any)
	if _, ok := config["connectorProfileCredentials"]; ok {
		config, input = maps.Clone(config), maps.Clone(input)
		delete(config, "connectorProfileCredentials")
		input["connectorProfileConfig"] = config
	}
	return fingerprint(input, "clientToken")
}

// appFlowProfileNamed applies connectorProfileNames, which skips names that
// match no profile and selects every profile when it is empty.
func appFlowProfileNamed(name string, filter any) bool {
	names, _ := filter.([]any)
	return len(names) == 0 || slices.Contains(names, any(name))
}

// appFlowPassRoles checks iam:PassRole on the roles of a Redshift profile, as
// the service authorization reference lists for both writes.
func (q *request) appFlowPassRoles() error {
	config, _ := q.input["connectorProfileConfig"].(map[string]any)
	properties, _ := config["connectorProfileProperties"].(map[string]any)
	redshift, _ := properties["Redshift"].(map[string]any)
	for _, member := range []string{"roleArn", "dataApiRoleArn"} {
		if role, _ := redshift[member].(string); role != "" {
			if err := q.authorizeAction("iam:PassRole", role); err != nil {
				return err
			}
		}
	}
	return nil
}

// appFlowTaggable keeps connector profiles out of the tag operations: the
// service authorization reference gives them no tags.
func appFlowTaggable(input map[string]any) error {
	arn, _ := input["resourceArn"].(string)
	if parts := strings.SplitN(arn, ":", 6); len(parts) == 6 && strings.HasPrefix(parts[5], "connectorprofile/") {
		return Failure("ValidationException", "A connector profile cannot be tagged.")
	}
	return nil
}
