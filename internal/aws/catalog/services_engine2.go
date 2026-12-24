package catalog

import "strings"

// Services that use engine vocabulary added after the first catalog
// services: optimistic concurrency tokens, members stored beside the
// official resource shape, reference paths with in-use deletion checks, ARN
// member placeholders and matched lookup members.

var networkFirewall = &Service{
	Model: "network-firewall", Title: "AWS Network Firewall", IAMPrefix: "network-firewall", Issues: []int{263},
	Resources: []*Resource{
		{Kind: "firewallPolicy", Shape: "FirewallPolicyResponse", Summary: "FirewallPolicyMetadata", ID: "uuid",
			ARN:       "arn:{partition}:network-firewall:{region}:{account}:firewall-policy/{name}",
			ARNMember: "FirewallPolicyArn", NameMember: "FirewallPolicyName", IDMember: "FirewallPolicyId", Unique: true, Limit: 20,
			Token: "UpdateToken", Beside: []string{"FirewallPolicy"}, InUse: "InvalidOperationException", TagOnCreate: "TagResource",
			Refs: map[string]string{"FirewallPolicy.StatelessRuleGroupReferences[].ResourceArn": "ruleGroup",
				"FirewallPolicy.StatefulRuleGroupReferences[].ResourceArn": "ruleGroup",
				"FirewallPolicy.TLSInspectionConfigurationArn":             "tlsInspectionConfiguration"},
			Generate: map[string]any{"FirewallPolicyStatus": "ACTIVE", "NumberOfAssociations": 0, "Name": "$name", "Arn": "$arn"}},
		{Kind: "ruleGroup", Shape: "RuleGroupResponse", Summary: "RuleGroupMetadata", ID: "uuid",
			ARN:       "arn:{partition}:network-firewall:{region}:{account}:{lower:Type}-rulegroup/{name}",
			ARNMember: "RuleGroupArn", NameMember: "RuleGroupName", IDMember: "RuleGroupId", Unique: true, Limit: 50,
			Token: "UpdateToken", Beside: []string{"RuleGroup"}, InUse: "InvalidOperationException", TagOnCreate: "TagResource",
			Generate: map[string]any{"RuleGroupStatus": "ACTIVE", "Name": "$name", "Arn": "$arn"}},
		{Kind: "tlsInspectionConfiguration", Shape: "TLSInspectionConfigurationResponse", Summary: "TLSInspectionConfigurationMetadata", ID: "uuid",
			ARN:       "arn:{partition}:network-firewall:{region}:{account}:tls-configuration/{name}",
			ARNMember: "TLSInspectionConfigurationArn", NameMember: "TLSInspectionConfigurationName", IDMember: "TLSInspectionConfigurationId", Unique: true, Limit: 20,
			Token: "UpdateToken", Beside: []string{"TLSInspectionConfiguration"}, InUse: "InvalidOperationException", TagOnCreate: "TagResource",
			Generate: map[string]any{"TLSInspectionConfigurationStatus": "ACTIVE", "NumberOfAssociations": 0, "Name": "$name", "Arn": "$arn"}},
		// Firewalls are served by the native handlers of network_firewall.go.
		{Kind: "firewall", Shape: "Firewall", Summary: "FirewallMetadata", ID: "uuid",
			ARN:       "arn:{partition}:network-firewall:{region}:{account}:firewall/{name}",
			ARNMember: "FirewallArn", NameMember: "FirewallName", IDMember: "FirewallId", Unique: true, Limit: nfFirewallQuota,
			Refs: map[string]string{"FirewallPolicyArn": "firewallPolicy"}},
	},
	Ops: []Op{
		{Name: "CreateFirewall", Kind: Native, Handle: networkFirewallFirewall},
		// Described so the generic catalog tab lists, reads and deletes firewalls
		// through these native handlers.
		{Name: "DescribeFirewall", Kind: Read, Resource: "firewall", Lookup: "FirewallName", LookupAlt: []string{"FirewallArn"}, Handle: networkFirewallFirewall, Described: true},
		{Name: "ListFirewalls", Kind: List, Resource: "firewall", Handle: networkFirewallFirewall, Described: true},
		{Name: "DeleteFirewall", Kind: Delete, Resource: "firewall", Lookup: "FirewallName", LookupAlt: []string{"FirewallArn"}, Handle: networkFirewallFirewall, Described: true},
		{Name: "AssociateFirewallPolicy", Kind: Native, Handle: networkFirewallFirewall},
		{Name: "AssociateSubnets", Kind: Native, Handle: networkFirewallFirewall},
		{Name: "DisassociateSubnets", Kind: Native, Handle: networkFirewallFirewall},
		{Name: "UpdateFirewallDescription", Kind: Native, Handle: networkFirewallFirewall},
		{Name: "UpdateFirewallDeleteProtection", Kind: Native, Handle: networkFirewallFirewall},
		{Name: "UpdateSubnetChangeProtection", Kind: Native, Handle: networkFirewallFirewall},
		{Name: "UpdateFirewallPolicyChangeProtection", Kind: Native, Handle: networkFirewallFirewall},
		{Name: "DescribeLoggingConfiguration", Kind: Native, Handle: networkFirewallFirewall},
		{Name: "UpdateLoggingConfiguration", Kind: Native, Handle: networkFirewallFirewall},
		{Name: "CreateFirewallPolicy", Kind: Create, Resource: "firewallPolicy", Accept: []string{"DryRun"}, Check: networkFirewallPolicy, Touch: []string{"LastModifiedTime"}},
		{Name: "DescribeFirewallPolicy", Kind: Read, Resource: "firewallPolicy", Lookup: "FirewallPolicyName", LookupAlt: []string{"FirewallPolicyArn"},
			Handle: networkFirewallPolicyAssociations, Described: true},
		{Name: "ListFirewallPolicies", Kind: List, Resource: "firewallPolicy"},
		{Name: "UpdateFirewallPolicy", Kind: Update, Resource: "firewallPolicy", Lookup: "FirewallPolicyName", LookupAlt: []string{"FirewallPolicyArn"}, Token: "UpdateToken",
			Accept: []string{"DryRun"}, Fields: []string{"FirewallPolicy", "Description", "EncryptionConfiguration"}, Check: networkFirewallPolicy, CheckReplacement: networkFirewallPolicyReplacement, Touch: []string{"LastModifiedTime"},
			Handle: networkFirewallPolicyAssociations, Described: true},
		{Name: "DeleteFirewallPolicy", Kind: Delete, Resource: "firewallPolicy", Lookup: "FirewallPolicyName", LookupAlt: []string{"FirewallPolicyArn"},
			Set: map[string]any{"FirewallPolicyStatus": "DELETING"}},
		{Name: "CreateRuleGroup", Kind: Create, Resource: "ruleGroup", Accept: []string{"DryRun", "AnalyzeRuleGroup"}, Check: networkFirewallRuleGroup, Touch: []string{"LastModifiedTime"}},
		{Name: "DescribeRuleGroup", Kind: Read, Resource: "ruleGroup", Lookup: "RuleGroupName", LookupAlt: []string{"RuleGroupArn"}, Match: []string{"Type"},
			Accept: []string{"AnalyzeRuleGroup"}, Check: networkFirewallRuleGroup},
		{Name: "ListRuleGroups", Kind: List, Resource: "ruleGroup", Filters: map[string]string{"Type": "Type"}, Accept: []string{"Scope"}, Check: networkFirewallScope},
		{Name: "UpdateRuleGroup", Kind: Update, Resource: "ruleGroup", Lookup: "RuleGroupName", LookupAlt: []string{"RuleGroupArn"}, Match: []string{"Type"}, Token: "UpdateToken",
			Accept: []string{"DryRun", "AnalyzeRuleGroup"}, Fields: []string{"RuleGroup", "Description", "EncryptionConfiguration", "SourceMetadata", "SummaryConfiguration"},
			Check: networkFirewallRuleGroup, Touch: []string{"LastModifiedTime"}},
		{Name: "DeleteRuleGroup", Kind: Delete, Resource: "ruleGroup", Lookup: "RuleGroupName", LookupAlt: []string{"RuleGroupArn"}, Match: []string{"Type"},
			Set: map[string]any{"RuleGroupStatus": "DELETING"}},
		{Name: "CreateTLSInspectionConfiguration", Kind: Create, Resource: "tlsInspectionConfiguration", Check: networkFirewallTLSConfiguration, Touch: []string{"LastModifiedTime"}},
		{Name: "DescribeTLSInspectionConfiguration", Kind: Read, Resource: "tlsInspectionConfiguration", Lookup: "TLSInspectionConfigurationName", LookupAlt: []string{"TLSInspectionConfigurationArn"}},
		{Name: "ListTLSInspectionConfigurations", Kind: List, Resource: "tlsInspectionConfiguration"},
		{Name: "UpdateTLSInspectionConfiguration", Kind: Update, Resource: "tlsInspectionConfiguration", Lookup: "TLSInspectionConfigurationName", LookupAlt: []string{"TLSInspectionConfigurationArn"},
			Token: "UpdateToken", Fields: []string{"TLSInspectionConfiguration", "Description", "EncryptionConfiguration"}, Check: networkFirewallEncryption, Touch: []string{"LastModifiedTime"}},
		{Name: "DeleteTLSInspectionConfiguration", Kind: Delete, Resource: "tlsInspectionConfiguration", Lookup: "TLSInspectionConfigurationName", LookupAlt: []string{"TLSInspectionConfigurationArn"},
			Set: map[string]any{"TLSInspectionConfigurationStatus": "DELETING"}},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn", Check: networkFirewallTags},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceArn"},
	},
	Questions: []Question{{Path: nfwEvaluatePath, Op: "DescribeFirewall", Required: []string{"firewall", "protocol", "source", "destination"}, Optional: []string{"host", "sni"}, Answer: (*request).nfwEvaluate}},
	Bounds: []string{
		"A firewall filters one local traffic path: a request from the internet to an internet-facing load balancer (/_elb/), when the EC2 route tables of the internet gateway and of the load balancer's subnet both name the same firewall endpoint. A dropped request answers HTTP 504 at once and never reaches the listener, a rejected one 502, and an asymmetric way or a policy that the simulator cannot evaluate 501. No other traffic is filtered, and nothing is decrypted. GET /_network-firewall/evaluate, which is not an AWS operation, computes from the stored policy whether one described connection would pass, be dropped, be rejected or raise an alert, and by which rule; a rule outside its documented grammar is refused with UnsupportedOperationException as not evaluated. DescribeFirewall reports READY and IN_SYNC with the endpoint IDs in SyncStates when every subnet mapping has its endpoint, which needs an EC2 subnet of the simulator in the firewall's VPC, and the policy can be evaluated; otherwise PROVISIONING and PENDING. CreateFirewall reports PROVISIONING and DeleteFirewall DELETING. UpdateLoggingConfiguration takes only the log type ALERT to an existing CloudWatch Logs log group, for which the caller also needs the logs: permissions that the developer guide lists, on the resource *; FLOW, TLS, S3, KinesisDataFirehose and the monitoring dashboard are refused with InvalidRequestException. DescribeFirewallMetadata, UpdateFirewallEncryptionConfiguration, UpdateFirewallAnalysisSettings, the Availability Zone and transit gateway operations, VPC endpoint associations, proxies, resource policies, analysis reports, flow operations, AWS managed rule groups and every other official operation return UnknownOperationException with HTTP 501.",
		"CreateFirewall needs a VpcId and at least one subnet mapping; subnet IDs must match subnet-[0-9a-f]+ (the official AzSubnet pattern) and appear once, a VPC or subnet that the simulator does not hold is accepted without an endpoint, and only the first subnet of an Availability Zone gets an endpoint, because the rule of one subnet per Availability Zone is not checked. TransitGatewayId, AvailabilityZoneMappings and a non-empty EnabledAnalysisTypes are refused with InvalidRequestException. DeleteProtection, SubnetChangeProtection and FirewallPolicyChangeProtection default to TRUE as the API reference documents; while one is TRUE, DeleteFirewall, AssociateSubnets or DisassociateSubnets, or AssociateFirewallPolicy answer InvalidOperationException (the simulator's reading of that error's description) and change nothing. A firewall keeps at least one subnet. At most 5 firewalls exist per Region (the documented default quota, LimitExceededException) and firewall names are unique per Region. A firewall's NumberOfAssociations is 0 and its EncryptionConfiguration defaults to AWS_OWNED_KMS_KEY.",
		"Firewall operations take FirewallName, FirewallArn or both (both must name the same firewall, otherwise InvalidRequestException); an ARN of another Region or account answers ResourceNotFoundException. Each is authorized on the firewall ARN before anything is read, and CreateFirewall and AssociateFirewallPolicy also on the firewall policy ARN; CreateFirewall also needs network-firewall:AssociateFirewallPolicy on the policy and, with tags, network-firewall:TagResource on the new firewall, and the policy, rule group and TLS inspection configuration creates with tags need network-firewall:TagResource on the new resource. ListRuleGroups and ListTLSInspectionConfigurations, which the reference also lists for CreateFirewallPolicy and UpdateFirewallPolicy, are not evaluated. Tag keys starting with aws: in any letter case are refused with InvalidRequestException. An UpdateToken that is supplied must equal the current one (InvalidTokenException); every change issues a new token. ListFirewalls returns every firewall when MaxResults is omitted, filters by VpcIds and continues with a NextToken bound to the Region and filter. A firewall policy reports NumberOfAssociations as the number of firewalls that use it, evaluated on read, and deleting a policy that a firewall uses fails with InvalidOperationException.",
		"Every create, describe and update returns an UpdateToken, and the update operations fail with InvalidTokenException and change nothing unless the UpdateToken they carry equals the current one; each successful update issues a new token. An update replaces the whole FirewallPolicy, RuleGroup or TLSInspectionConfiguration body it carries. A firewall policy update can replace an existing TLS inspection configuration, but cannot add one or remove it. Deleting a resource removes it at once and the response reports the status DELETING.",
		"A firewall policy may reference only rule groups and a TLS inspection configuration of this account that exist, stateless references must name STATELESS groups and stateful references STATEFUL groups, and deleting a rule group or TLS inspection configuration that a policy references fails with InvalidOperationException. Rule group capacity is stored as given and never consumed, so ConsumedCapacity, NumberOfAssociations of rule groups and the consumed capacities of policies are never reported. TLS inspection configurations keep their ACM certificate and certificate authority ARNs without resolving them, so no Certificates or CertificateAuthority status is reported.",
		"A rule group takes its rules in RuleGroup; the Rules string is refused, so Suricata rules are given as RuleGroup.RulesSource.RulesString and are stored without being parsed until an evaluation reads them. Stateless rules need unique priorities, one standard action and valid addresses, port ranges and TCP flag masks, domain list targets are names with an optional initial dot, and a policy needs one standard action in each stateless default, unique rule group priorities and a documented combination of stateful default actions (InvalidRequestException). The rule group ARN carries the lowercased Type (stateful-rulegroup or stateless-rulegroup), names are unique per Region across both types, and a Type sent beside a name or ARN must be the stored one or the group is not found. ListRuleGroups lists the account's own groups: Scope MANAGED and the managed type and subscription filters are refused.",
		"DryRun true and AnalyzeRuleGroup true are refused instead of being ignored; false is accepted. A CUSTOMER_KMS EncryptionConfiguration needs a KeyId, which is stored without resolving the key. At most 20 firewall policies, 50 rule groups and 20 TLS inspection configurations exist per Region as local limits, and ListTagsForResource returns every tag in one response and refuses MaxResults and NextToken.",
	},
}

// networkFirewallPolicyReplacement preserves whether TLS inspection was
// configured at creation. A valid replacement ARN is validated as a reference
// by the ordinary policy update path.
func networkFirewallPolicyReplacement(previous, next map[string]any) error {
	hasTLSInspection := func(document map[string]any) bool {
		policy, _ := document["FirewallPolicy"].(map[string]any)
		_, present := policy["TLSInspectionConfigurationArn"]
		return present
	}
	if hasTLSInspection(previous) != hasTLSInspection(next) {
		return Failure("InvalidRequestException", "TLS inspection configuration cannot be added to or removed from an existing firewall policy.")
	}
	return nil
}

// networkFirewallPolicy refuses a dry run, references whose ARN names the
// other rule group type and a policy without a documented evaluation order.
func networkFirewallPolicy(input map[string]any) error {
	if input["DryRun"] == true {
		return Failure("InvalidRequestException", "DryRun is not supported by the simulator.")
	}
	if policy, ok := input["FirewallPolicy"].(map[string]any); ok {
		for member, form := range map[string]string{"StatelessRuleGroupReferences": ":stateless-rulegroup/", "StatefulRuleGroupReferences": ":stateful-rulegroup/"} {
			for _, arn := range refValues(policy, member+"[].ResourceArn") {
				if !strings.Contains(arn, form) {
					return Failure("InvalidRequestException", member+" must reference rule groups of the matching type.")
				}
			}
		}
		if err := nfwCheck[nfwPolicy](policy); err != nil {
			return err
		}
	}
	if err := networkFirewallTags(input); err != nil {
		return err
	}
	return networkFirewallEncryption(input)
}

// networkFirewallRuleGroup refuses a dry run, rule analysis, the Rules string
// and malformed stateless rules and domain names, and requires the RuleGroup
// body on create.
func networkFirewallRuleGroup(input map[string]any) error {
	if input["DryRun"] == true || input["AnalyzeRuleGroup"] == true {
		return Failure("InvalidRequestException", "DryRun and AnalyzeRuleGroup are not supported by the simulator.")
	}
	if _, ok := input["Rules"]; ok {
		return Failure("InvalidRequestException", "Rules is not supported by the simulator; give the rules in RuleGroup.RulesSource.RulesString.")
	}
	if _, typed := input["Capacity"]; typed && input["RuleGroup"] == nil {
		return Failure("InvalidRequestException", "A rule group needs a RuleGroup.")
	}
	if group, ok := input["RuleGroup"]; ok {
		if err := nfwCheck[nfwRuleGroup](group); err != nil {
			return err
		}
	}
	if err := networkFirewallTags(input); err != nil {
		return err
	}
	return networkFirewallEncryption(input)
}

// networkFirewallTLSConfiguration checks the tags and the encryption
// configuration of a TLS inspection configuration.
func networkFirewallTLSConfiguration(input map[string]any) error {
	if err := networkFirewallTags(input); err != nil {
		return err
	}
	return networkFirewallEncryption(input)
}

// networkFirewallTags refuses tag keys with the aws: prefix, in any letter
// case. The Network Firewall Developer Guide: "The aws: prefix is
// prohibited for tags; it's reserved for AWS use." The pinned TagKey
// pattern ^.*$ does not exclude it.
func networkFirewallTags(input map[string]any) error {
	tags, _ := input["Tags"].([]any)
	for _, tag := range tags {
		pair, _ := tag.(map[string]any)
		if key, _ := pair["Key"].(string); strings.HasPrefix(strings.ToLower(key), "aws:") {
			return Failure("InvalidRequestException", "Tag keys must not start with aws:, which is reserved for AWS use.")
		}
	}
	return nil
}

// networkFirewallScope lists only the account's own rule groups.
func networkFirewallScope(input map[string]any) error {
	if input["Scope"] == "MANAGED" {
		return Failure("InvalidRequestException", "AWS managed rule groups are not supported by the simulator.")
	}
	return nil
}

// networkFirewallEncryption requires the key of a customer managed
// encryption configuration.
func networkFirewallEncryption(input map[string]any) error {
	if encryption, ok := input["EncryptionConfiguration"].(map[string]any); ok && encryption["Type"] == "CUSTOMER_KMS" && encryption["KeyId"] == nil {
		return Failure("InvalidRequestException", "A CUSTOMER_KMS encryption configuration needs a KeyId.")
	}
	return nil
}
