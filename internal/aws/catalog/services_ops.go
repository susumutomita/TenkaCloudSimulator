package catalog

import (
	"fmt"
	"regexp"
)

// Reviewed bounded specifications for operations, governance, billing
// configuration and resilience tooling. Each binds only official operations
// whose effect is configuration metadata owned by the caller: no notification
// is sent, no chat or incident system is contacted, no experiment, assessment,
// deployment or report runs, and no billing, cost or usage data is read,
// computed or invented.

var accountManagement = &Service{
	Model: "account", Title: "AWS Account Management", IAMPrefix: "account", Issues: []int{186}, Global: true,
	Resources: []*Resource{
		{Kind: "account", Shape: "GetAccountInformationResponse", ID: "name", ARN: "arn:{partition}:account::{account}:account",
			NameMember: "AccountName", Singleton: true, Limit: 1},
		// One alternate contact per type; the type is the identity.
		{Kind: "alternateContact", Shape: "AlternateContact", ID: "name", ARN: "arn:{partition}:account::{account}:account/alternate-contact/{name}",
			NameMember: "AlternateContactType", Unique: true, Limit: 3},
	},
	Ops: []Op{
		{Name: "GetAccountInformation", Kind: Read, Resource: "account", Check: standaloneAccount, Handle: accountProfile},
		{Name: "PutAccountName", Kind: Put, Resource: "account", Check: standaloneAccount, Handle: accountProfile},
		{Name: "GetContactInformation", Kind: Read, Resource: "account", Check: standaloneAccount, Handle: accountProfile},
		{Name: "PutContactInformation", Kind: Put, Resource: "account", Check: standaloneAccount, Handle: accountProfile},
		{Name: "PutAlternateContact", Kind: Put, Resource: "alternateContact", Lookup: "AlternateContactType", Check: standaloneAccount},
		{Name: "GetAlternateContact", Kind: Read, Resource: "alternateContact", Lookup: "AlternateContactType", Check: standaloneAccount},
		{Name: "DeleteAlternateContact", Kind: Delete, Resource: "alternateContact", Lookup: "AlternateContactType", Check: standaloneAccount},
	},
	Bounds: []string{
		"The BILLING, OPERATIONS and SECURITY alternate contacts of the standalone simulator account are stored metadata: no email, call or notification is ever sent to them and the address and phone number are not verified.",
		"The account name and primary contact are stored globally in the team's database. A new local account records its creation time. An upgraded database omits the unknown historical date. An unset primary contact returns ResourceNotFoundException.",
		"Account operations use the standalone account ARN. Existing type-scoped alternate-contact policies continue to operate for that type, and an explicit denial on either ARN takes precedence. Organization AccountId arguments are refused. Primary email and Region opt-in and listing are unsupported.",
	},
}

// standaloneAccount refuses AccountId: AWS accepts it only from an
// organization's management or delegated administrator account.
func standaloneAccount(input map[string]any) error {
	if _, ok := input["AccountId"]; ok {
		return Failure("ValidationException", "The simulator account is standalone; omit AccountId to address the calling account.")
	}
	return nil
}

// chatbotChannelDefaults are the members of a Slack or Microsoft Teams channel
// configuration that the caller left out. The API reference says that
// AdministratorAccess "is applied by default" as the guardrail policy.
var chatbotChannelDefaults = map[string]any{"State": "ENABLED", "SnsTopicArns": []any{},
	"GuardrailPolicyArns": []any{"arn:aws:iam::aws:policy/AdministratorAccess"}}

var chatbot = &Service{
	Model: "chatbot", Title: "AWS Chatbot", IAMPrefix: "chatbot", Issues: []int{189}, Global: true,
	Resources: []*Resource{
		{Kind: "chimeWebhookConfiguration", Shape: "ChimeWebhookConfiguration", ID: "name",
			ARN:       "arn:{partition}:chatbot::{account}:chat-configuration/chime-webhook/{name}",
			ARNMember: "ChatConfigurationArn", NameMember: "ConfigurationName", Unique: true, Limit: 50, TagOnCreate: "TagResource",
			Generate: map[string]any{"State": "ENABLED"}},
		{Kind: "slackChannelConfiguration", Shape: "SlackChannelConfiguration", ID: "name",
			ARN:       "arn:{partition}:chatbot::{account}:chat-configuration/slack-channel/{name}",
			ARNMember: "ChatConfigurationArn", NameMember: "ConfigurationName", Unique: true, Limit: 50, TagOnCreate: "TagResource",
			Generate: chatbotChannelDefaults},
		{Kind: "teamsChannelConfiguration", Shape: "TeamsChannelConfiguration", ID: "name",
			ARN:       "arn:{partition}:chatbot::{account}:chat-configuration/ms-teams-channel/{name}",
			ARNMember: "ChatConfigurationArn", NameMember: "ConfigurationName", Unique: true, Limit: 50, TagOnCreate: "TagResource",
			Generate: chatbotChannelDefaults},
		{Kind: "customAction", Shape: "CustomAction", ID: "name", ARN: "arn:{partition}:chatbot::{account}:custom-action/{name}",
			ARNMember: "CustomActionArn", NameMember: "ActionName", Unique: true, Limit: 50, TagOnCreate: "TagResource"},
		{Kind: "accountPreferences", Shape: "AccountPreferences", Singleton: true, ID: "name",
			ARN: "arn:{partition}:chatbot::{account}:account-preferences", NameMember: "UserAuthorizationRequired"},
	},
	Ops: []Op{
		{Name: "CreateChimeWebhookConfiguration", Kind: Create, Resource: "chimeWebhookConfiguration", Accept: []string{"WebhookUrl"}},
		{Name: "DescribeChimeWebhookConfigurations", Kind: List, Resource: "chimeWebhookConfiguration", Filters: map[string]string{"ChatConfigurationArn": "ChatConfigurationArn"}},
		{Name: "UpdateChimeWebhookConfiguration", Kind: Update, Resource: "chimeWebhookConfiguration", Lookup: "ChatConfigurationArn", Accept: []string{"WebhookUrl"},
			Fields: []string{"WebhookDescription", "SnsTopicArns", "IamRoleArn", "LoggingLevel"}},
		{Name: "DeleteChimeWebhookConfiguration", Kind: Delete, Resource: "chimeWebhookConfiguration", Lookup: "ChatConfigurationArn"},
		{Name: "DescribeSlackWorkspaces", Kind: Native, Handle: chatbotDeclared},
		{Name: "CreateSlackChannelConfiguration", Kind: Create, Resource: "slackChannelConfiguration", AuthorizeResource: chatbotUnscoped, Check: chatbotGuardrails},
		{Name: "DescribeSlackChannelConfigurations", Kind: List, Resource: "slackChannelConfiguration", ListRequiresWildcard: true, Filters: map[string]string{"ChatConfigurationArn": "ChatConfigurationArn"}},
		{Name: "UpdateSlackChannelConfiguration", Kind: Update, Resource: "slackChannelConfiguration", Lookup: "ChatConfigurationArn", Check: chatbotGuardrails,
			Fields: []string{"SlackChannelId", "SlackChannelName", "SnsTopicArns", "IamRoleArn", "LoggingLevel", "GuardrailPolicyArns", "UserAuthorizationRequired"}},
		{Name: "DeleteSlackChannelConfiguration", Kind: Delete, Resource: "slackChannelConfiguration", Lookup: "ChatConfigurationArn"},
		{Name: "ListMicrosoftTeamsConfiguredTeams", Kind: Native, Handle: chatbotDeclared},
		{Name: "CreateMicrosoftTeamsChannelConfiguration", Kind: Create, Resource: "teamsChannelConfiguration", AuthorizeResource: chatbotUnscoped, Check: chatbotGuardrails},
		{Name: "GetMicrosoftTeamsChannelConfiguration", Kind: Read, Resource: "teamsChannelConfiguration", Lookup: "ChatConfigurationArn", AuthorizeResource: chatbotUnscoped},
		{Name: "ListMicrosoftTeamsChannelConfigurations", Kind: List, Resource: "teamsChannelConfiguration", ListRequiresWildcard: true, Filters: map[string]string{"TeamId": "TeamId"}},
		{Name: "UpdateMicrosoftTeamsChannelConfiguration", Kind: Update, Resource: "teamsChannelConfiguration", Lookup: "ChatConfigurationArn", Check: chatbotGuardrails,
			Fields: []string{"ChannelId", "ChannelName", "SnsTopicArns", "IamRoleArn", "LoggingLevel", "GuardrailPolicyArns", "UserAuthorizationRequired"}},
		{Name: "DeleteMicrosoftTeamsChannelConfiguration", Kind: Delete, Resource: "teamsChannelConfiguration", Lookup: "ChatConfigurationArn"},
		{Name: "AssociateToConfiguration", Kind: Native, Handle: chatbotAssociate},
		{Name: "DisassociateFromConfiguration", Kind: Native, Handle: chatbotAssociate},
		{Name: "ListAssociations", Kind: Native, Handle: chatbotAssociations},
		{Name: "CreateCustomAction", Kind: Create, Resource: "customAction"},
		{Name: "GetCustomAction", Kind: Read, Resource: "customAction", Lookup: "CustomActionArn"},
		{Name: "ListCustomActions", Kind: List, Resource: "customAction", ListValue: "CustomActionArn"},
		{Name: "UpdateCustomAction", Kind: Update, Resource: "customAction", Lookup: "CustomActionArn", Fields: []string{"Definition", "AliasName", "Attachments"}},
		{Name: "DeleteCustomAction", Kind: Delete, Resource: "customAction", Lookup: "CustomActionArn"},
		{Name: "GetAccountPreferences", Kind: Read, Resource: "accountPreferences"},
		{Name: "UpdateAccountPreferences", Kind: Update, Resource: "accountPreferences", Fields: []string{"UserAuthorizationRequired", "TrainingDataCollectionEnabled"}},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceARN"},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceARN"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceARN"},
	},
	Bounds: []string{
		"Amazon Chime webhook, Slack channel and Microsoft Teams channel configurations, their associations with custom actions, custom actions and account preferences are stored in the team's database. Nothing is ever posted to Amazon Chime, Slack, Microsoft Teams or any chat client, no command or custom action runs and no role is assumed: WebhookUrl is checked against the model pattern but neither stored nor contacted, as AWS never returns it.",
		"Local notification sink: when the simulator's own SNS service records a Publish to a topic, the same transaction records one delivery for every stored chat configuration (Amazon Chime webhook, Slack channel or Microsoft Teams channel) whose SnsTopicArns names that exact topic ARN (any Region); a refused or failed publication records none, and a configuration whose stored document cannot be read fails the publication. No SNS subscription is created, so ListSubscriptionsByTopic does not show one. Deliveries start when the topic is named and stop when an update removes it. Each delivery holds its own copy of the message, subject, topic and publication time, so deleting the topic does not remove it; a configuration keeps its newest 100 deliveries and older ones are discarded (a simulator choice), and all of them are removed when the configuration is deleted. The kept copies of all configurations hold at most 64 MiB of message and subject bytes, the bound of the simulator's SNS message store; a Publish that would exceed it fails with LimitExceededException and records nothing. The team operator reads the kept deliveries of a configuration, newest first, at GET /_simulator/v1/chatbot/sink/{chime-webhook, slack-channel or ms-teams-channel}/{ConfigurationName}/notifications (a simulator endpoint, not an AWS API), and truncated says whether older ones were discarded. SNS topic ARNs are not checked for existence, as the API reference does not say they must exist; a topic of another account or one that does not exist simply never delivers.",
		"Creating a chat configuration, and updating one with IamRoleArn, checks iam:PassRole on IamRoleArn, and creating a chat configuration or a custom action with Tags checks chatbot:TagResource, as the service authorization reference lists; the role is not assumed. AccessDeniedException is HTTP 403 as the Common Errors page lists.",
		"Slack workspaces and Microsoft Teams teams are synthetic: AWS authorizes one through OAuth with the chat service, which the simulator never contacts, so the operator declares them in a JSON file named with --chatbot-workspaces-file and no participant can add one. DescribeSlackWorkspaces and ListMicrosoftTeamsConfiguredTeams answer the file's entries with State ENABLED, and creating a channel configuration in any other workspace, team or tenant answers InvalidRequestException. SlackTeamName, and TeamName when the caller leaves it out, come from the file. The channel is not looked up: SlackChannelId, ChannelId and their names are stored as given, a name never given is left out, and an update that moves to another channel without a name drops the old one. A configuration stays when a later start no longer declares its workspace. The configuration type ms-teams-channel in the ARN of a Teams configuration is taken from the API paths, because no AWS document read for this change shows such an ARN.",
		"GuardrailPolicyArns is stored with a Slack or Teams channel configuration, and arn:aws:iam::aws:policy/AdministratorAccess is stored when a create leaves it out, as the API reference says it is applied by default. An ARN that is not an IAM ARN or names an AWS service role policy is refused; the policy is not checked for existence. Guardrail policies restrict what channel members run, and no channel member and no command exists here, so they are stored and never evaluated; the same holds for UserAuthorizationRequired.",
		"AssociateToConfiguration links a stored custom action to a stored Slack or Teams channel configuration and ListAssociations lists the links in the order they were made; an Amazon Chime webhook configuration is refused, because custom actions are available only in Slack and Microsoft Teams configurations (custom actions page of the admin guide). Associating a linked pair again changes nothing and succeeds, disassociating a pair that is not linked is refused, and deleting either end removes the link (the API reference states none of the three). Both AssociateToConfiguration and DisassociateFromConfiguration check their action on the configuration ARN and on the custom action ARN.",
		"Slack and Microsoft Teams user identities (a chat user mapped to a role) and the removal of a workspace or team authorization return UnknownOperationException with HTTP 501: no chat user exists, and the operator's file holds the authorizations. Organization chat applications policies are not evaluated, so State is always ENABLED.",
		"GetAccountPreferences omits preferences that were never updated instead of reporting service defaults.",
	},
}

var licenseManager = &Service{
	Model: "license-manager", Title: "AWS License Manager", IAMPrefix: "license-manager", Issues: []int{200},
	Resources: []*Resource{
		{Kind: "licenseConfiguration", Shape: "GetLicenseConfigurationResponse", Summary: "LicenseConfiguration", ID: "hex:32:lic-",
			ARN:       "arn:{partition}:license-manager:{region}:{account}:license-configuration:{id}",
			ARNMember: "LicenseConfigurationArn", IDMember: "LicenseConfigurationId", NameMember: "Name", Limit: 25, IdentityOnly: true, TagOnCreate: "TagResource",
			Aliases: map[string]string{"LicenseConfigurationStatus": "Status"},
			Generate: map[string]any{"Status": "AVAILABLE", "OwnerAccountId": "$account", "ConsumedLicenses": 0,
				"ConsumedLicenseSummaryList": []any{}, "ManagedResourceSummaryList": []any{}}},
	},
	Ops: []Op{
		{Name: "CreateLicenseConfiguration", Kind: Create, Resource: "licenseConfiguration", AuthorizeResource: lmWildcard},
		{Name: "GetLicenseConfiguration", Kind: Read, Resource: "licenseConfiguration", Lookup: "LicenseConfigurationArn", Check: lmCheckConfigurationARNs},
		{Name: "ListLicenseConfigurations", Kind: List, Resource: "licenseConfiguration", Names: "LicenseConfigurationArns", Check: lmCheckConfigurationARNs, ListRequiresWildcard: true},
		{Name: "UpdateLicenseConfiguration", Kind: Update, Resource: "licenseConfiguration", Lookup: "LicenseConfigurationArn", Check: lmCheckConfigurationARNs,
			Fields: []string{"LicenseConfigurationStatus", "LicenseRules", "LicenseCount", "LicenseCountHardLimit", "Name", "Description",
				"ProductInformationList", "DisassociateWhenNotFound", "LicenseExpiry"}, CheckUpdate: lmCheckUpdate},
		{Name: "DeleteLicenseConfiguration", Kind: Delete, Resource: "licenseConfiguration", Lookup: "LicenseConfigurationArn", Check: lmCheckConfigurationARNs, CheckInUse: lmInUse},
		{Name: "UpdateLicenseSpecificationsForResource", Kind: Native, Handle: lmOperation},
		{Name: "ListLicenseSpecificationsForResource", Kind: Native, Handle: lmOperation, Check: lmCheckResourceARN},
		{Name: "ListAssociationsForLicenseConfiguration", Kind: Native, Handle: lmOperation, Check: lmCheckConfigurationARNs},
		{Name: "ListUsageForLicenseConfiguration", Kind: Native, Handle: lmOperation, Check: lmCheckConfigurationARNs},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceArn"},
	},
	Bounds: []string{
		"License configurations are stored in each Region (at most 25, the documented default quota) and are named only by their ARN. No instance, host, AMI or database is discovered or launched, and license rules, product information filters, DisassociateWhenNotFound and LicenseExpiry are stored but never evaluated.",
		"UpdateLicenseSpecificationsForResource records synthetic associations: the caller names an EC2 instance ARN of this account and Region or an AMI ARN of this Region, and the simulator does not check that the resource exists. Each associated instance counts as one running instance consuming one license; an AMI consumes none. Associations are not connected to the simulator's EC2 instances: an associated AMI does not track instances launched from it (CloudFormation AWS::EC2::Instance refuses LicenseSpecifications), and terminating an instance or deleting a stack does not lower the count. Instances are associated only with configurations that count Instance and have no license rules, because the simulator knows no vCPU, core, socket or tenancy. Hosts, RDS and Systems Manager resources are refused with InvalidParameterValueException.",
		"Removals apply before additions in one transaction, and a refused request changes nothing. A deactivated configuration accepts no new association; one that is already associated or not associated, a repeated configuration, an empty request and more than 10 configurations on one resource (the documented quota) are refused with InvalidParameterValueException; at most 10,000 associations per Region are stored (a simulator bound). With LicenseCountHardLimit and LicenseCount set, an instance association that would exceed the count is refused with LicenseUsageException (the hard limit refuses associations, never an instance launch); a soft limit lets ConsumedLicenses exceed LicenseCount. Lowering LicenseCount later is accepted and only blocks new instances.",
		"ConsumedLicenses and the consumed and managed resource summaries are derived from the stored associations on each read. DeleteLicenseConfiguration refuses a configuration with associations, and deactivating one or adding license rules to one with associated instances is refused, both with InvalidParameterValueException. ListUsageForLicenseConfiguration lists instances only and omits ResourceStatus; its filters resourceArn, resourceType and resourceAccount take exactly one value (FilterLimitExceededException otherwise). AmiAssociationScope accepts cross-account for an AMI and is stored without effect, as the simulator has one account.",
		"The three association list operations page in association order with an opaque NextToken bound to the operation, Region and request; a page holds MaxResults and at most 100 items (the simulator's choice, as the API reference states no bound). CreateLicenseConfiguration, ListLicenseConfigurations and ListLicenseSpecificationsForResource are authorized on \"*\"; ListLicenseSpecificationsForResource refuses a ResourceArn that is not an ARN and returns an empty list for a resource without associations; the others are authorized on the license configuration, as the service authorization reference lists. A create that carries Tags is also authorized for license-manager:TagResource on the new configuration, as the reference lists. AccessDeniedException is returned with HTTP 400 and storage failures with ServerInternalException (HTTP 500), as the API reference documents.",
		"ListLicenseConfigurations selects by LicenseConfigurationArns only and refuses Filters; a missing ARN is refused instead of omitted.",
		"Seller-issued licenses, grants, tokens, checkouts, report generators, conversion tasks, asset groups, inventory, failure history and service settings return UnknownOperationException with HTTP 501.",
	},
}

var proton = &Service{
	Model: "proton", Title: "AWS Proton", IAMPrefix: "proton", Issues: []int{204},
	Resources: []*Resource{
		{Kind: "environmentTemplate", Shape: "EnvironmentTemplate", Summary: "EnvironmentTemplateSummary", ID: "name",
			ARN: "arn:{partition}:proton:{region}:{account}:environment-template/{name}", ARNMember: "arn", NameMember: "name", Unique: true, Limit: 100,
			Generate: map[string]any{"createdAt": "$now", "lastModifiedAt": "$now"}},
		{Kind: "serviceTemplate", Shape: "ServiceTemplate", Summary: "ServiceTemplateSummary", ID: "name",
			ARN: "arn:{partition}:proton:{region}:{account}:service-template/{name}", ARNMember: "arn", NameMember: "name", Unique: true, Limit: 100,
			Generate: map[string]any{"createdAt": "$now", "lastModifiedAt": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateEnvironmentTemplate", Kind: Create, Resource: "environmentTemplate"},
		{Name: "GetEnvironmentTemplate", Kind: Read, Resource: "environmentTemplate", Lookup: "name"},
		{Name: "ListEnvironmentTemplates", Kind: List, Resource: "environmentTemplate"},
		{Name: "UpdateEnvironmentTemplate", Kind: Update, Resource: "environmentTemplate", Lookup: "name", Fields: []string{"description", "displayName"}, Touch: []string{"lastModifiedAt"}},
		{Name: "DeleteEnvironmentTemplate", Kind: Delete, Resource: "environmentTemplate", Lookup: "name"},
		{Name: "CreateServiceTemplate", Kind: Create, Resource: "serviceTemplate"},
		{Name: "GetServiceTemplate", Kind: Read, Resource: "serviceTemplate", Lookup: "name"},
		{Name: "ListServiceTemplates", Kind: List, Resource: "serviceTemplate"},
		{Name: "UpdateServiceTemplate", Kind: Update, Resource: "serviceTemplate", Lookup: "name", Fields: []string{"description", "displayName"}, Touch: []string{"lastModifiedAt"}},
		{Name: "DeleteServiceTemplate", Kind: Delete, Resource: "serviceTemplate", Lookup: "name"},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	},
	Bounds: []string{
		"Environment and service templates are stored metadata without versions, so recommendedVersion is never set; no template bundle is read from Amazon S3 or a repository and the encryption key is not used.",
		"Template versions, environments, services, service instances, pipelines, components, repositories, sync configurations, deployments and account settings return UnknownOperationException with HTTP 501, so nothing is provisioned or deployed.",
		"ListTagsForResource returns every tag in one page and refuses maxResults and nextToken.",
	},
}

var resilienceHub = &Service{
	Model: "resiliencehub", Title: "AWS Resilience Hub", IAMPrefix: "resiliencehub", Issues: []int{205},
	Resources: []*Resource{
		{Kind: "resiliencyPolicy", Shape: "ResiliencyPolicy", ID: "uuid", ARN: "arn:{partition}:resiliencehub:{region}:{account}:resiliency-policy/{id}",
			ARNMember: "policyArn", NameMember: "policyName", Limit: 10, TagOnCreate: "TagResource",
			Generate: map[string]any{"creationTime": "$now"}},
		{Kind: "app", Shape: "App", Summary: "AppSummary", ID: "uuid", ARN: "arn:{partition}:resiliencehub:{region}:{account}:app/{id}",
			ARNMember: "appArn", NameMember: "name", Unique: true, Limit: 50, TagOnCreate: "TagResource",
			Refs:            map[string]string{"policyArn": "resiliencyPolicy"},
			Generate:        map[string]any{"creationTime": "$now", "status": "Active"},
			ProjectResponse: rhAppDefaults},
		// The rules run in the request that starts an assessment, so a stored
		// assessment is always a finished one.
		{Kind: "assessment", Shape: "AppAssessment", Summary: "AppAssessmentSummary", ID: "uuid", ARN: "arn:{partition}:resiliencehub:{region}:{account}:app-assessment/{id}",
			ARNMember: "assessmentArn", NameMember: "assessmentName", Limit: rhAssessments, TagOnCreate: "TagResource", CheckCreate: rhAssess,
			Generate: map[string]any{"startTime": "$now", "endTime": "$now", "assessmentStatus": "Success", "invoker": "User", "driftStatus": "NotChecked"}},
	},
	Ops: []Op{
		{Name: "CreateResiliencyPolicy", Kind: Create, Resource: "resiliencyPolicy", Check: rhARNs(resiliencyPolicyTargets)},
		{Name: "DescribeResiliencyPolicy", Kind: Read, Resource: "resiliencyPolicy", Lookup: "policyArn", Check: rhARNs(nil)},
		{Name: "ListResiliencyPolicies", Kind: List, Resource: "resiliencyPolicy", Filters: map[string]string{"policyName": "policyName"}, Check: rhARNs(nil)},
		{Name: "UpdateResiliencyPolicy", Kind: Update, Resource: "resiliencyPolicy", Lookup: "policyArn", Check: rhARNs(resiliencyPolicyTargets),
			Fields: []string{"dataLocationConstraint", "policy", "policyDescription", "policyName", "tier"}},
		{Name: "DeleteResiliencyPolicy", Kind: Delete, Resource: "resiliencyPolicy", Lookup: "policyArn", Accept: []string{"clientToken"}, Check: rhARNs(nil)},
		{Name: "CreateApp", Kind: Create, Resource: "app", Check: rhARNs(unscheduledAssessments), Handle: rhPassRole, Described: true},
		{Name: "DescribeApp", Kind: Read, Resource: "app", Lookup: "appArn", Check: rhARNs(nil)},
		{Name: "ListApps", Kind: List, Resource: "app", Filters: map[string]string{"name": "name", "appArn": "appArn", "awsApplicationArn": "awsApplicationArn"}, Check: rhARNs(nil)},
		{Name: "UpdateApp", Kind: Update, Resource: "app", Lookup: "appArn", Check: rhARNs(unscheduledAssessments), Handle: rhPassRole, Described: true,
			Fields: []string{"assessmentSchedule", "description", "eventSubscriptions", "permissionModel", "policyArn"}},
		{Name: "DeleteApp", Kind: Delete, Resource: "app", Lookup: "appArn", Accept: []string{"clientToken", "forceDelete"}, Check: rhARNs(nil)},
		{Name: "PutDraftAppVersionTemplate", Kind: Update, Resource: "app", Lookup: "appArn", Handle: rhPutDraftTemplate, Check: rhARNs(rhTemplateCheck)},
		{Name: "DescribeAppVersionTemplate", Kind: Read, Resource: "app", Lookup: "appArn", Handle: rhDescribeTemplate, Check: rhARNs(nil)},
		{Name: "PublishAppVersion", Kind: Update, Resource: "app", Lookup: "appArn", Handle: rhPublishVersion, Check: rhARNs(nil)},
		{Name: "ListAppVersions", Kind: Read, Resource: "app", Lookup: "appArn", Handle: rhListVersions, Check: rhARNs(nil)},
		{Name: "StartAppAssessment", Kind: Create, Resource: "assessment", AuthorizeResource: rhAssessedApp, Check: rhARNs(nil)},
		{Name: "DescribeAppAssessment", Kind: Read, Resource: "assessment", Lookup: "assessmentArn", AuthorizeResource: rhAssessedApp, Check: rhARNs(nil)},
		{Name: "ListAppAssessments", Kind: List, Resource: "assessment", ListRequiresWildcard: true, Check: rhARNs(nil),
			Filters: map[string]string{"appArn": "appArn", "assessmentName": "assessmentName", "complianceStatus": "complianceStatus", "invoker": "invoker"}},
		{Name: "DeleteAppAssessment", Kind: Delete, Resource: "assessment", Lookup: "assessmentArn", Accept: []string{"clientToken"}, AuthorizeResource: rhAssessedApp, Check: rhARNs(nil)},
		{Name: "ListAppComponentCompliances", Kind: Read, Resource: "assessment", Lookup: "assessmentArn", Handle: rhComponentCompliances, AuthorizeResource: rhAssessedApp, Check: rhARNs(nil)},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn", Check: rhARNs(nil)},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn", Check: rhARNs(nil)},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn", Check: rhARNs(nil)},
	},
	Bounds: []string{
		"Resiliency policies, applications and application versions are stored records. Nothing reads, resolves or imports an AWS resource. The Resilience Hub assessment estimates recovery times from the live configuration of each resource with rules AWS does not publish; the simulator does not imitate them.",
		"An assessment applies the simulator's own rules, not AWS's, to the topology template of one published version and the policy of its application, inside the StartAppAssessment request, so it is Success at once. Every message and description it returns starts with \"Simulator rule, not an AWS estimate:\" and every rtoReferenceId and rpoReferenceId with tenkacloud-simulator:. The rules: a DynamoDB table, S3 bucket or Lambda function counts 0 seconds for Hardware and AZ (several-zones); one of several EC2 instances of an Application Component counts 0 seconds for Hardware (second-resource); any other covered resource without data counts 3600 seconds RTO and 0 seconds RPO (rebuild); a resource with data (DynamoDB table, S3 bucket, EBS volume, RDS DB instance) whose Application Component names an AWS::Backup::BackupPlan counts 3600 seconds RTO and 86400 seconds RPO (restore), and without one no recovery (no-backup). The 3600 and 86400 seconds are assumptions of the simulator. An Application Component, and the application, count the worst of their parts, which is compared with the rtoInSecs and rpoInSecs of the policy.",
		"What the template does not show counts as absent: a DB instance counts as a single instance even if it would be Multi-AZ. What no rule covers is NotApplicable with a message that says why, never PolicyMet: a Region objective, any other resource type, a resource outside every Application Component, an Application Component without a resource, and a name in resourceNames that is no resource. A breach outranks both. Resources in excludedResources are left out. An application without a stored policy is MissingPolicy. A draft is refused with ValidationException. The rules report no cost, resiliencyScore, achievable values, drift (driftStatus is NotChecked), recommendations or AI summary, and the application itself reports no compliance.",
		"At most 200 assessments are kept per Region (ServiceQuotaExceededException), a simulator limit in place of the AWS quota of 200 per application and month; none expires after 365 days. An assessment keeps the version it assessed and a copy of the policy; ListAppComponentCompliances evaluates both again. ListAppAssessments filters by appArn, assessmentName, complianceStatus and invoker, oldest first; assessmentStatus and reverseOrder are refused with ValidationException. Deleting an application deletes its assessments.",
		"A local topology is the appTemplateBody of PutDraftAppVersionTemplate, a JSON document with the members the API reference lists (resources, appComponents, excludedResources, version, additionalInfo). It is stored and returned exactly as sent and replaces the previous draft. Unknown members, repeated keys, text after the document, a resource without logicalResourceId.identifier, type or name, an Application Component without name or type, resourceNames that is not an array of strings (the form of the second component of the reference's own sample), an excluded resource that names more than one source and an additionalInfo value that is not a string or a list of strings are refused with ValidationException; which members AWS itself requires in a template is not documented, so the required ones follow the required members of the API's LogicalResourceId, PhysicalResource and AppComponent shapes. resourceNames are not checked against resources.",
		"The service quotas of the AWS Resilience Hub endpoints and quotas page apply per Region: 10 resiliency policies and 50 applications (ServiceQuotaExceededException, HTTP 402), and per template 51,200 bytes, 400 resources, 200 Application Components and 5 Application Components per resource (ValidationException, because PutDraftAppVersionTemplate declares no quota error). Application names are unique in a Region (ConflictException).",
		"PublishAppVersion copies the draft into an immutable version, answers appVersion release and numbers versions from 1 as identifier; it is refused with ValidationException while no draft template is stored, because the simulator invents no initial template. DescribeAppVersionTemplate serves draft, release (the latest published version) and the decimal identifier of any published version; any other appVersion is ResourceNotFoundException. ListAppVersions lists published versions only, oldest first, the latest as release and earlier ones by their decimal identifier, filters creationTime between startTime and endTime inclusively at millisecond precision and returns at most maxResults (100 when omitted) per page. The numbering, the names of superseded versions, the absence of the draft from the list, the inclusive bounds and the default page size are simulator choices: the API reference does not state them.",
		"Simulator limits, not AWS quotas: an application keeps at most 100 published versions and all templates together at most 32 MiB; a publish or a draft beyond either is refused with ValidationException and changes nothing. Deleting an application deletes its draft and its versions.",
		"Authorization follows the Operations section of the service authorization reference: every operation checks the action of its own name, CreateApp, CreateResiliencyPolicy and StartAppAssessment with tags also check resiliencehub:TagResource on the new ARN, the other assessment operations are authorized on the ARN of the application (an unknown assessment on its own ARN) and ListAppAssessments on *, and CreateApp and UpdateApp with permissionModel.invokerRoleName also check iam:PassRole on arn:aws:iam::<account>:role/<invokerRoleName> (the iam:PassedToService condition is not evaluated, and crossAccountRoleArns, which name roles of other accounts, are stored without a check). Every member of the model's Arn shape must match the model's pattern or the request is refused with ValidationException before authorization and lookup, so a name is never accepted in place of an ARN. An application reports assessmentSchedule Disabled when none was set.",
		"Scheduled Daily assessments are refused and clearResiliencyPolicyArn is not supported; a referenced policyArn must name a stored policy, but deleting a policy does not check the applications that use it. No event is sent to the subscribed SNS topics. ListApps filters by name and ARNs only, and delete client tokens are accepted without replay.",
		"DescribeAppVersion, UpdateAppVersion, ImportResourcesToDraftAppVersion, resource mappings, input sources, Application Component and resource operations, resource resolution, recommendations, recommendation templates, suggested policies, grouping recommendations, drifts and metrics return UnknownOperationException with HTTP 501.",
	},
}

// resiliencyPolicyTargets requires the software, hardware and Availability
// Zone objectives every resiliency policy defines; Region is optional.
func resiliencyPolicyTargets(input map[string]any) error {
	policy, ok := input["policy"].(map[string]any)
	if !ok {
		return nil
	}
	for _, disruption := range []string{"Software", "Hardware", "AZ"} {
		if _, ok := policy[disruption]; !ok {
			return Failure("ValidationException", "A resiliency policy needs RTO and RPO targets for the Software, Hardware and AZ disruption types.")
		}
	}
	return nil
}

// unscheduledAssessments refuses scheduled assessments, which the simulator
// never runs.
func unscheduledAssessments(input map[string]any) error {
	if input["assessmentSchedule"] == "Daily" {
		return Failure("ValidationException", "Scheduled assessments are not run by the simulator; use the Disabled assessment schedule.")
	}
	return nil
}

var resourceExplorer = &Service{
	Model: "resource-explorer-2", Title: "AWS Resource Explorer", IAMPrefix: "resource-explorer-2", Issues: []int{206},
	Resources: []*Resource{
		{Kind: "index", Shape: "Index", ID: "uuid", ARN: "arn:{partition}:resource-explorer-2:{region}:{account}:index/{id}",
			ARNMember: "Arn", Limit: 1,
			Generate: map[string]any{"Type": "LOCAL", "State": "ACTIVE", "Region": "$region", "CreatedAt": "$now", "LastUpdatedAt": "$now"}},
		// The create request is the only official shape that carries the
		// view name that forms the view ARN.
		{Kind: "view", Shape: "CreateViewInput", Summary: "View", ID: "uuid", ARN: "arn:{partition}:resource-explorer-2:{region}:{account}:view/{name}/{id}",
			ARNMember: "ViewArn", NameMember: "ViewName", Unique: true, Limit: 100,
			Generate: map[string]any{"Owner": "$account", "Scope": "$fmt:arn:{partition}:iam::{account}:root", "LastUpdatedAt": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateIndex", Kind: Create, Resource: "index"},
		{Name: "ListIndexes", Kind: List, Resource: "index", Filters: map[string]string{"Type": "Type"}},
		{Name: "UpdateIndexType", Kind: Update, Resource: "index", Lookup: "Arn", Fields: []string{"Type"}, Touch: []string{"LastUpdatedAt"}},
		{Name: "DeleteIndex", Kind: Delete, Resource: "index", Lookup: "Arn", Set: map[string]any{"State": "DELETED"}},
		{Name: "CreateView", Kind: Create, Resource: "view", Check: createViewChecks},
		{Name: "GetView", Kind: Read, Resource: "view", Lookup: "ViewArn"},
		{Name: "ListViews", Kind: List, Resource: "view", ListValue: "ViewArn"},
		{Name: "BatchGetView", Kind: List, Resource: "view", Names: "ViewArns", Failures: "Errors",
			FailureItem: map[string]any{"ViewArn": "$name", "ErrorMessage": "The view does not exist."}},
		{Name: "UpdateView", Kind: Update, Resource: "view", Lookup: "ViewArn", Fields: []string{"IncludedProperties", "Filters"}, Touch: []string{"LastUpdatedAt"}, Check: reViewChecks},
		{Name: "DeleteView", Kind: Delete, Resource: "view", Lookup: "ViewArn"},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
		{Name: "Search", Kind: Native, Handle: (*request).reSearch},
		{Name: "ListResources", Kind: Native, Action: "Search", Handle: (*request).reSearch},
		{Name: "ListSupportedResourceTypes", Kind: Native, Handle: (*request).reSupportedTypes},
		{Name: "GetIndex", Kind: Native, Handle: (*request).reGetIndex},
		{Name: "AssociateDefaultView", Kind: Native, Handle: (*request).reAssociateDefaultView},
		{Name: "GetDefaultView", Kind: Native, Handle: (*request).reGetDefaultView},
		{Name: "DisassociateDefaultView", Kind: Native, Handle: (*request).reDisassociateDefaultView},
	},
	Bounds: []string{
		"Search and ListResources answer from the stored resources of this team at request time: no indexer runs and nothing is invented, so a resource appears exactly when its row exists in the read transaction. A stored resource is indexed when its ARN shape is a resource ARN format of its service in the AWS service authorization reference (resource_arn_formats.txt), so settings and objects without an official resource ARN, singleton kinds, kinds with the account after the type and child kinds sharing their parent's first segment are never listed; resources kept outside the shared table (Bedrock foundation models, Lightsail disks and static IPs, Savings Plans, Launch Wizard deployments, Data Pipeline pipelines, Well-Architected custom lenses and others) are not found and their types are not listed either, and a resource whose deletion has finished is not found while its record is still kept. The resource type is the ARN service and the first ARN resource segment after any leading slash (for example ssm-incidents:response-plan or signer:signing-profiles) and ListSupportedResourceTypes returns only those types, not AWS's own list. Resources of native services outside the catalog are read from their own stores in the same read transaction and reported with the type spelled on the official supported-resource-types page: S3 buckets (in the bucket's Region), DynamoDB tables, IAM roles, customer managed policies and instance profiles (Region global), EC2 VPCs, subnets, security groups, internet gateways, route tables, network ACLs, volumes and snapshots, Lambda functions, SQS queues, SNS topics, KMS keys, Secrets Manager secrets, CloudWatch Logs log groups, Systems Manager parameters and documents, Application Load Balancers and target groups, Route 53 hosted zones and CloudFront distributions (Region global), API Gateway REST APIs, CloudFormation stacks, Cognito user pools, CloudWatch alarms and WAF web ACLs (ResourceExplorerNativeTypes); tags are reported for S3 buckets, EC2 network resources, volumes and snapshots, Lambda functions, API Gateway REST APIs, CloudFormation stacks and WAF web ACLs, the stores that keep tags. Other native kinds are not indexed, among them EC2 instances, child objects such as API Gateway stages, log streams and Cognito groups, the built-in AWS managed IAM policy, SimpleDB domains and CodeStar Notifications rules. Catalog rows come first in creation order and native resources follow in ARN order, not by relevance; LastReportedAt is the time of the request; Search reaches at most 1,000 results and Count.Complete is false beyond that, while ListResources pages through every match; a default page holds 100 results, a simulator choice.",
		"A Region answers only with an index: a local index covers its own Region, an aggregator index covers every Region that has an index, global resources come with any index, and a Region without an index fails with ResourceNotFoundException (the error for that case is unverified). GetIndex derives ReplicatingFrom and ReplicatingTo from the stored indexes, an index is ACTIVE immediately, only one aggregator index may exist (the 24 hour wait after demotion is not enforced) and replication is instant because nothing is copied.",
		"The query subset is whitespace-separated terms of the form [-]filter:value[,value] with the filters accountid, id, region, resourcetype, service, tag (key=value, all, none), tag.key and tag.value; terms are ANDed, the values of a term ORed, a leading - negates, a value may be double-quoted or end in one * for a prefix match, and a backslash escapes one of space * \" - : = \\ and comma. Matching ignores case. Free-form keywords, quoted phrases, any other filter (application:, resourcetype.supports:), a * elsewhere and malformed text fail with ValidationException; an unsupported query never returns an empty or partial result. The view filter is ANDed with the query, and tag filters, like the tags property of a result, need a view whose IncludedProperties name tags, the only property supported.",
		"Search needs resource-explorer-2:Search on the view and ListResources uses the same action, as the service authorization reference lists. Without a ViewArn the Region's default view is used, and a Region with no default view, a deleted default view or a denied principal all answer UnauthorizedException (HTTP 401). AssociateDefaultView, GetDefaultView, DisassociateDefaultView, GetIndex and ListSupportedResourceTypes need no resource ARN; GetDefaultView and DisassociateDefaultView refuse a Region without a default view with ResourceNotFoundException (unverified), and DeleteView clears a default association. A NextToken is bound to the operation, Region, view generation and query text; it continues after a catalog row's sequence or, past the catalog rows, after a native resource's ARN.",
		"Views need no index to be created, every view has the account scope so Scope is refused, view filters are parsed when stored and refused outside the query subset, and an included property other than tags is refused. GetManagedView, ListManagedViews, GetServiceView, ListServiceViews, GetServiceIndex, ListServiceIndexes, ListStreamingAccessForServices, GetAccountLevelServiceConfiguration, CreateResourceExplorerSetup, GetResourceExplorerSetup, DeleteResourceExplorerSetup and ListIndexesForMembers return UnknownOperationException with HTTP 501: managed views, service views and streaming access are created by other AWS services, and no simulated service creates any; the API reference does not say whether GetServiceIndex and ListServiceIndexes report the account's own index or one owned by an AWS service; GetAccountLevelServiceConfiguration and ListIndexesForMembers need an AWS Organizations management account and members, while a team's simulator is one standalone account; and the Resource Explorer setup operations run asynchronous multi-Region tasks whose SKIPPED and FAILED outcomes the reference does not define. ListIndexes lists only the requested Region and its Regions member is refused.",
	},
}

// accountScopeView refuses organization and organizational-unit view scopes,
// which need AWS Organizations; every view has the account scope.
func accountScopeView(input map[string]any) error {
	if _, ok := input["Scope"]; ok {
		return Failure("ValidationException", "The simulator account is standalone, so every view has the account scope; omit Scope.")
	}
	return nil
}

var incidentManager = &Service{
	Model: "ssm-incidents", Title: "AWS Systems Manager Incident Manager", IAMPrefix: "ssm-incidents", Issues: []int{211}, Global: true,
	Resources: []*Resource{
		{Kind: "responsePlan", Shape: "GetResponsePlanOutput", Summary: "ResponsePlanSummary", ID: "name",
			ARN: "arn:{partition}:ssm-incidents::{account}:response-plan/{name}", ARNMember: "arn", NameMember: "name", Unique: true, Limit: 100,
			TagOnCreate: "TagResource"},
	},
	Ops: []Op{
		{Name: "CreateResponsePlan", Kind: Create, Resource: "responsePlan", Check: noIncidentIntegrations},
		{Name: "GetResponsePlan", Kind: Read, Resource: "responsePlan", Lookup: "arn"},
		{Name: "ListResponsePlans", Kind: List, Resource: "responsePlan"},
		{Name: "UpdateResponsePlan", Kind: Update, Resource: "responsePlan", Lookup: "arn", Accept: append([]string{"clientToken"}, incidentsTemplateMembers...),
			Check: noIncidentIntegrations, Record: incidentsTemplate, Fields: []string{"displayName", "chatChannel", "engagements", "actions"}},
		{Name: "DeleteResponsePlan", Kind: Delete, Resource: "responsePlan", Lookup: "arn", IdempotentDelete: true},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn", Check: incidentsTagTarget},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn", Check: incidentsTagTarget},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn", Check: incidentsTagTarget},
		{Name: "CreateReplicationSet", Kind: Native, Handle: incidentsCreateSet},
		{Name: "GetReplicationSet", Kind: Native, Handle: incidentsGetSet},
		{Name: "ListReplicationSets", Kind: Native, Handle: incidentsListSets},
		{Name: "UpdateReplicationSet", Kind: Native, Handle: incidentsUpdateSet},
		{Name: "UpdateDeletionProtection", Kind: Native, Handle: incidentsSetProtection},
		{Name: "DeleteReplicationSet", Kind: Native, Handle: incidentsDeleteSet},
		{Name: "StartIncident", Kind: Native, Handle: incidentsStart, Check: incidentsTrigger},
		{Name: "GetIncidentRecord", Kind: Native, Handle: incidentsGetRecord},
		{Name: "ListIncidentRecords", Kind: Native, Handle: incidentsListRecords},
		{Name: "UpdateIncidentRecord", Kind: Native, Handle: incidentsUpdateRecord},
		{Name: "DeleteIncidentRecord", Kind: Native, Handle: incidentsDeleteRecord},
		{Name: "CreateTimelineEvent", Kind: Native, Handle: incidentsCreateEvent},
		{Name: "GetTimelineEvent", Kind: Native, Handle: incidentsGetEvent},
		{Name: "ListTimelineEvents", Kind: Native, Handle: incidentsListEvents},
		{Name: "UpdateTimelineEvent", Kind: Native, Handle: incidentsUpdateEvent},
		{Name: "DeleteTimelineEvent", Kind: Native, Handle: incidentsDeleteEvent},
		{Name: "UpdateRelatedItems", Kind: Native, Handle: incidentsUpdateRelated},
		{Name: "ListRelatedItems", Kind: Native, Handle: incidentsListRelated},
	},
	Bounds: []string{
		"An incident starts with StartIncident, with a matched EventBridge rule whose target is the response plan, or with a CloudWatch alarm that names the plan in AlarmActions and goes into ALARM. It is built from the response plan's incident template, with title and impact overridable and the template's incidentTags applied. An open incident with the same dedupeString absorbs a new start; without a template string an alarm or a rule uses its own ARN within the response plan, so it has one open incident of each plan at a time, and a caller's incident gets its own ID. One PutEvents request, one step of a pipe and one evaluation of alarms make at most 50 starts, a limit of the simulator; the rest is refused with that reason. triggerDetails is taken from callers unless its source begins with aws., and only source and triggerArn are kept.",
		"The start engages the contacts and escalation plans of the response plan (ssm-contacts), in one transaction with the incident. A contact that cannot be engaged, because it was deleted or its Region holds too many engagements, does not stop the incident; the timeline says so in an event of the simulator's own type Simulator Engagement Start Failure. The caller of StartIncident also needs ssm-contacts:StartEngagement on each. The start and every UpdateIncidentRecord that changes a member are published to the SNS topics of the chat channel and the notification targets, if the topic policy lets ssm-incidents.amazonaws.com publish; the message body is a JSON format of the simulator, and an attempt that failed stays with its reason, the newest 100 per incident, at GET /_simulator/v1/incident-manager/sink/<region>/messages for the team operator. SNS keeps text messages and email in the simulator, and no operation says that a person was reached.",
		"The simulator has no Systems Manager Automation and no OpsCenter: a runbook in the actions of a plan is stored and not run, which the timeline of each incident says, an incident has no automationExecutions, and no OpsItem is created. PagerDuty integrations and PagerDuty related items are refused because they contact an external system.",
		"The replication set is the prerequisite of StartIncident, which answers ResourceNotFoundException without one: an account has one set of at most three simulator Regions, it is ACTIVE at once (CREATING, DELETING and FAILED are never observed), its KMS key IDs are recorded but encrypt nothing and are not checked against KMS, and the Regions are labels because every Region shares one local store. Deleting the set deletes all Incident Manager data, contacts included, unless deletion protection is on; deleting the final Region with UpdateReplicationSet is refused, and a Region cannot be deleted until 24 hours after it was added, on the engine clock.",
		"UpdateIncidentRecord changes title, summary, impact, chat channel SNS targets, notification targets and status; RESOLVED sets resolvedTime from the engine clock and reopening a resolved incident is refused. The timeline holds the events that callers write as Custom Event or Note and the events that the service records: the start, each update, a runbook that was not run and a contact that was not engaged. A service event cannot be updated or deleted, except the start, which has the type Custom Event as in the AWS CLI examples. An incident holds at most 1000 events and 50 related items; a full timeline records no further service event.",
		"Resource policies and incident findings need Resource Access Manager, CodeDeploy and CloudFormation and return UnknownOperationException with HTTP 501. The quota of 200 incidents per response plan and month is not enforced. Pages hold at most 100 items by default, client tokens replay only the create operations (a token is kept with the record it created, so a deduplicated start stores none), and deleting a response plan or an incident record that does not exist succeeds as the official operations document no not-found error. As the service authorization reference lists, tags on CreateResponsePlan or CreateReplicationSet and incidentTemplateTags on UpdateResponsePlan also need ssm-incidents:TagResource, and an Automation role in a response plan's actions needs iam:PassRole; the role is stored, never assumed.",
	},
}

// noIncidentIntegrations refuses third-party incident integrations, which
// would page responders through an external system.
func noIncidentIntegrations(input map[string]any) error {
	if _, ok := input["integrations"]; ok {
		return Failure("ValidationException", "PagerDuty integrations contact an external system and are not supported by the simulator.")
	}
	return nil
}

var telcoNetworkBuilder = &Service{
	Model: "tnb", Title: "AWS Telco Network Builder", IAMPrefix: "tnb", Issues: []int{212},
	Resources: []*Resource{
		{Kind: "functionPackage", Shape: "GetSolFunctionPackageOutput", Summary: "ListSolFunctionPackageInfo", ID: "hex:17:fp-",
			ARN: "arn:{partition}:tnb:{region}:{account}:function-package/{id}", ARNMember: "arn", IDMember: "id", Limit: tnbFunctionPackages,
			Generate: map[string]any{"onboardingState": "CREATED", "operationalState": "DISABLED", "usageState": "NOT_IN_USE",
				"metadata": map[string]any{"createdAt": "$now", "lastModified": "$now"}}},
		{Kind: "networkPackage", Shape: "GetSolNetworkPackageOutput", Summary: "ListSolNetworkPackageInfo", ID: "hex:17:np-",
			ARN: "arn:{partition}:tnb:{region}:{account}:network-package/{id}", ARNMember: "arn", IDMember: "id", Limit: tnbNetworkPackages,
			Generate: map[string]any{"nsdOnboardingState": "CREATED", "nsdOperationalState": "DISABLED", "nsdUsageState": "NOT_IN_USE",
				"metadata": map[string]any{"createdAt": "$now", "lastModified": "$now"}}},
		{Kind: "networkInstance", Shape: "GetSolNetworkInstanceOutput", Summary: "ListSolNetworkInstanceInfo", ID: "hex:17:ni-",
			ARN: "arn:{partition}:tnb:{region}:{account}:network-instance/{id}", ARNMember: "arn", IDMember: "id", Limit: tnbNetworkInstances},
		{Kind: tnbOperationKind, Shape: "GetSolNetworkOperationOutput", Summary: "ListSolNetworkOperationsInfo", ID: "hex:17:no-",
			ARN: "arn:{partition}:tnb:{region}:{account}:network-operation/{id}", ARNMember: "arn", IDMember: "id", Limit: tnbOperationLimit},
	},
	Ops: []Op{
		{Name: "CreateSolFunctionPackage", Kind: Create, Resource: "functionPackage", Check: tnbCheckTags},
		{Name: "GetSolFunctionPackage", Kind: Read, Resource: "functionPackage", Lookup: "vnfPkgId"},
		{Name: "ListSolFunctionPackages", Kind: List, Resource: "functionPackage"},
		{Name: "UpdateSolFunctionPackage", Kind: Update, Resource: "functionPackage", Lookup: "vnfPkgId", Fields: []string{"operationalState"}, Merged: tnbEnableOnboarded},
		{Name: "DeleteSolFunctionPackage", Kind: Native, Handle: tnbDeletePackage},
		{Name: "PutSolFunctionPackageContent", Kind: Native, Handle: tnbPut},
		{Name: "ValidateSolFunctionPackageContent", Kind: Native, Handle: tnbValidate},
		{Name: "GetSolFunctionPackageContent", Kind: Native, Handle: tnbContent},
		{Name: "GetSolFunctionPackageDescriptor", Kind: Native, Handle: tnbContent},
		{Name: "CreateSolNetworkPackage", Kind: Create, Resource: "networkPackage", Check: tnbCheckTags},
		{Name: "GetSolNetworkPackage", Kind: Read, Resource: "networkPackage", Lookup: "nsdInfoId"},
		{Name: "ListSolNetworkPackages", Kind: List, Resource: "networkPackage"},
		{Name: "UpdateSolNetworkPackage", Kind: Update, Resource: "networkPackage", Lookup: "nsdInfoId", Fields: []string{"nsdOperationalState"}, Merged: tnbEnableOnboarded},
		{Name: "DeleteSolNetworkPackage", Kind: Native, Handle: tnbDeletePackage},
		{Name: "PutSolNetworkPackageContent", Kind: Native, Handle: tnbPut},
		{Name: "ValidateSolNetworkPackageContent", Kind: Native, Handle: tnbValidate},
		{Name: "GetSolNetworkPackageContent", Kind: Native, Handle: tnbContent},
		{Name: "GetSolNetworkPackageDescriptor", Kind: Native, Handle: tnbContent},
		{Name: "CreateSolNetworkInstance", Kind: Native, Handle: tnbCreateInstance, Check: tnbCheckTags},
		{Name: "GetSolNetworkInstance", Kind: Read, Resource: "networkInstance", Lookup: "nsInstanceId"},
		{Name: "ListSolNetworkInstances", Kind: List, Resource: "networkInstance"},
		{Name: "DeleteSolNetworkInstance", Kind: Native, Handle: tnbDeleteInstance},
		{Name: "InstantiateSolNetworkInstance", Kind: Native, Handle: tnbOperate, Check: tnbCheckTags},
		{Name: "UpdateSolNetworkInstance", Kind: Native, Handle: tnbOperate, Check: tnbCheckUpdate},
		{Name: "TerminateSolNetworkInstance", Kind: Native, Handle: tnbOperate, Check: tnbCheckTags},
		{Name: "GetSolNetworkOperation", Kind: Read, Resource: tnbOperationKind, Lookup: "nsLcmOpOccId"},
		{Name: "ListSolNetworkOperations", Kind: List, Resource: tnbOperationKind, Filters: map[string]string{"nsInstanceId": "nsInstanceId"}},
		{Name: "CancelSolNetworkOperation", Kind: Native, Handle: tnbCancel},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn", Check: tnbCheckTags},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	},
	Bounds: []string{
		"Packages are onboarded, stored and served back, and network instances are records only: no network is instantiated, updated or terminated and no EKS cluster, VPC, Helm release or hook runs. A network instance is therefore always NOT_INSTANTIATED and can be deleted, following the ETSI SOL005 rule that only a non-instantiated instance is deleted. The function instance APIs return UnknownOperationException with HTTP 501.",
		"InstantiateSolNetworkInstance, UpdateSolNetworkInstance (UPDATE_NS) and TerminateSolNetworkInstance record a network operation that has already ended as FAILED, whose error says that the simulator deploys no infrastructure and whose task list is empty; the instance names its latest operation in lcmOpInfo and stays NOT_INSTANTIATED. MODIFY_VNF_INFORMATION answers ResourceNotFoundException, because no function instance can exist, and CancelSolNetworkOperation always answers ValidationException, because no operation is ever PROCESSING. additionalParamsForNs is recorded without being compared with the descriptors. The simulator keeps at most 1000 operation records per Region and deletes them with their network instance.",
		"PutSol*PackageContent and ValidateSol*PackageContent accept a .zip CSAR within the 256 KiB catalog request bound, of at most 1000 entries, with no absolute or parent paths. The descriptor is the Entry-Definitions file of TOSCA-Metadata/TOSCA.meta, or else the only .yaml file (a simulator rule), read up to 64 KiB of UTF-8 text. It must be one YAML mapping with tosca_definitions_version tnb_simple_yaml_1_0: a VNFD holds one tosca.nodes.AWS.VNF node with descriptor_id, descriptor_version, descriptor_name and provider plus AWS.Artifacts.Helm nodes whose implementation is a directory of the package; an NSD holds one tosca.nodes.AWS.NS node and only the node types the NSD template page lists, and every vnfds descriptor_id must be carried by an onboarded function package of the Region. Properties not named here are kept but not checked. A refused upload changes nothing (no ERROR state is recorded), and onboarded content cannot be replaced.",
		"Simulator rules where the documentation found is silent: vnfProductName is the VNFD descriptor_name, topology_template inputs become the package overrides, a VNFD descriptor_id is carried by one function package per Region, only an ONBOARDED package can be ENABLED, and a network instance needs an ONBOARDED and ENABLED network package. A package is IN_USE while a network package or instance refers to it, and DeleteSol*Package needs a DISABLED (documented) and NOT_IN_USE package.",
		"Quotas are the documented per-Region limits of 200 function packages, 40 network packages and 800 network instances; exceeding one answers ServiceQuotaExceededException with HTTP 402. Lists hold at most 100 items by default, Regions are labels on one local store, and tag keys are refused when they start with aws: or hold control characters. The sources read and every simulator decision are listed in docs/aws-tnb.md.",
	},
}

var userNotifications = &Service{
	Model: "notifications", Title: "AWS User Notifications", IAMPrefix: "notifications", Issues: []int{214}, Global: true,
	Resources: []*Resource{
		{Kind: "notificationConfiguration", Shape: "GetNotificationConfigurationResponse", Summary: "NotificationConfigurationStructure", ID: "alnum:27",
			ARN: "arn:{partition}:notifications::{account}:configuration/{id}", ARNMember: "arn", NameMember: "name", Limit: 50, TagOnCreate: "TagResource",
			Generate: map[string]any{"status": "INACTIVE", "subtype": "ACCOUNT", "creationTime": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateNotificationConfiguration", Kind: Create, Resource: "notificationConfiguration", Check: notifAggregation, AuthorizeResource: notifAnyResource, Handle: notifHandle(nil)},
		{Name: "GetNotificationConfiguration", Kind: Read, Resource: "notificationConfiguration", Lookup: "arn", Handle: notifHandle(notifGetConfiguration)},
		{Name: "ListNotificationConfigurations", Kind: Native, Handle: notifHandle(notifListConfigurations)},
		{Name: "UpdateNotificationConfiguration", Kind: Update, Resource: "notificationConfiguration", Lookup: "arn", Fields: []string{"name", "description", "aggregationDuration"}, Check: notifAggregation, Handle: notifHandle(nil)},
		{Name: "DeleteNotificationConfiguration", Kind: Delete, Resource: "notificationConfiguration", Lookup: "arn", Handle: notifHandle(nil)},
		{Name: "CreateEventRule", Kind: Native, Handle: notifHandle(notifCreateEventRule)},
		{Name: "GetEventRule", Kind: Native, Handle: notifHandle(notifGetEventRule)},
		{Name: "UpdateEventRule", Kind: Native, Handle: notifHandle(notifUpdateEventRule)},
		{Name: "DeleteEventRule", Kind: Native, Handle: notifHandle(notifDeleteEventRule)},
		{Name: "ListEventRules", Kind: Native, Handle: notifHandle(notifListEventRules)},
		{Name: "AssociateChannel", Kind: Native, Handle: notifHandle(notifAssociateChannel)},
		{Name: "DisassociateChannel", Kind: Native, Handle: notifHandle(notifDisassociateChannel)},
		{Name: "ListChannels", Kind: Native, Handle: notifHandle(notifListChannels)},
		{Name: "GetNotificationEvent", Kind: Native, Handle: notifHandle(notifGetEvent)},
		{Name: "ListNotificationEvents", Kind: Native, Handle: notifHandle(notifListEvents)},
		{Name: "TagResource", Kind: Tag, Lookup: "arn", Handle: notifHandle(nil)},
		{Name: "UntagResource", Kind: Untag, Lookup: "arn", Handle: notifHandle(nil)},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "arn", AuthorizeResource: notifAnyResource, Handle: notifHandle(nil)},
	},
	Bounds: []string{
		"Notification configurations, event rules and channel associations are stored per account; configurations are limited to the documented 50 per account, 10 event rules and 50 channels per configuration, 20 configurations per service and 10 per service and event type (ServiceQuotaExceededException, HTTP 402). Deleting a configuration also deletes its event rules, channel associations and notifications (a simulator choice).",
		"The only AWS service event the simulator produces is CodeCommit Repository State Change (source aws.codecommit) for a branch that CodeCommit PutFile creates or moves or CreateBranch creates. An event rule Region is ACTIVE only for that source and event type in a served Region of a configuration whose aggregationDuration is NONE; every other Region is INACTIVE with a reason, and the configuration status is ACTIVE, PARTIALLY_ACTIVE or INACTIVE from those Regions (INACTIVE without rules). CREATING, UPDATING and DELETING are never reported because changes apply at once; managedRules is always empty.",
		"Creating a configuration requires aggregationDuration NONE and an update may only set NONE (ValidationException): the simulator does not aggregate notifications and AWS documents no default. Configurations stored by earlier releases with SHORT, LONG or no preference keep loading and their rules stay INACTIVE until NONE is set.",
		"A matching change stores one notification per configuration in the Region of the change (the source event rule Region; notification hubs are not simulated), with en_US text only, notificationType INFORMATIONAL, eventStatus HEALTHY and aggregationEventType NONE. eventPattern is checked as an Amazon EventBridge pattern and filters the CodeCommit event. GetNotificationEvent and ListNotificationEvents read only the Region the request is sent to, refuse every locale except en_US, hide notifications older than the documented 90 days and keep at most 10,000 notifications per Region (simulator limit, oldest removed first); aggregate, child and organizational-unit filters match nothing because none are produced.",
		"Channels must be Amazon Q Developer in chat applications, Console Mobile Application or notifications-contacts ARNs of the simulator account; the association is recorded and listed, but the channel is not checked for existence and nothing is delivered to it. Associating an associated channel again changes nothing.",
		"Notification hubs, managed notifications, managed notification events, organization access, organizational units and member accounts return UnknownOperationException with HTTP 501. AWS requires at least one notification hub before any notification configuration exists; the simulator has no hubs and does not require one.",
		"Event rule Regions must be Regions of the User Notifications endpoints in the pinned botocore endpoints.json and must not repeat (ValidationException); AWS documents neither rule. Configuration names may repeat, as AWS documents no uniqueness rule. ResourceNotFoundException and ConflictException carry resourceId; ServiceQuotaExceededException carries resourceType, and resourceId except on CreateNotificationConfiguration. The notification headline is cut to the 256 characters ListNotificationEvents allows.",
	},
}

var wellArchitected = &Service{
	Model: "wellarchitected", Title: "AWS Well-Architected Tool", IAMPrefix: "wellarchitected", Issues: []int{216},
	Resources: []*Resource{
		{Kind: "workload", Shape: "Workload", Summary: "WorkloadSummary", ID: "hex:32", ARN: "arn:{partition}:wellarchitected:{region}:{account}:workload/{id}",
			ARNMember: "WorkloadArn", IDMember: "WorkloadId", NameMember: "WorkloadName", Unique: true, Limit: 100,
			Generate: map[string]any{"Owner": "$account", "UpdatedAt": "$now"}},
		{Kind: "customLens", Shape: "Lens", Summary: "LensSummary", ID: "hex:32", ARN: "arn:{partition}:wellarchitected:{region}:{account}:lens/{id}", ARNMember: "LensArn", NameMember: "Name",
			Unsearched: "kept in aws_wa_lenses"},
		{Kind: "globalSettings", Shape: "GetGlobalSettingsOutput", Singleton: true, ID: "name",
			ARN: "arn:{partition}:wellarchitected:{region}:{account}:global-settings", NameMember: "OrganizationSharingStatus",
			Generate: map[string]any{"OrganizationSharingStatus": "DISABLED", "DiscoveryIntegrationStatus": "DISABLED"}},
	},
	Ops: []Op{
		{Name: "ImportLens", Kind: Create, Resource: "customLens", Handle: (*request).waOperation},
		{Name: "CreateLensVersion", Kind: Update, Resource: "customLens", Lookup: "LensAlias", Handle: (*request).waOperation},
		{Name: "GetLens", Kind: Read, Resource: "customLens", Lookup: "LensAlias", Handle: (*request).waOperation},
		{Name: "ListLenses", Kind: List, Resource: "customLens", Handle: (*request).waOperation},
		{Name: "DeleteLens", Kind: Delete, Resource: "customLens", Lookup: "LensAlias", Handle: (*request).waOperation},
		{Name: "AssociateLenses", Kind: Update, Resource: "workload", Lookup: "WorkloadId", Handle: (*request).waOperation},
		{Name: "DisassociateLenses", Kind: Update, Resource: "workload", Lookup: "WorkloadId", Handle: (*request).waOperation},
		{Name: "GetLensReview", Kind: Read, Resource: "workload", Lookup: "WorkloadId", Handle: (*request).waOperation},
		{Name: "ListLensReviews", Kind: List, Resource: "workload", Lookup: "WorkloadId", Handle: (*request).waOperation},
		{Name: "GetAnswer", Kind: Read, Resource: "workload", Lookup: "WorkloadId", Handle: (*request).waOperation},
		{Name: "UpdateAnswer", Kind: Update, Resource: "workload", Lookup: "WorkloadId", Handle: (*request).waOperation},
		{Name: "ListAnswers", Kind: List, Resource: "workload", Lookup: "WorkloadId", Handle: (*request).waOperation},
		{Name: "CreateMilestone", Kind: Create, Resource: "workload", Lookup: "WorkloadId", Handle: (*request).waOperation},
		{Name: "GetMilestone", Kind: Read, Resource: "workload", Lookup: "WorkloadId", Handle: (*request).waOperation},
		{Name: "ListMilestones", Kind: List, Resource: "workload", Lookup: "WorkloadId", Handle: (*request).waOperation},
		{Name: "CreateWorkload", Kind: Create, Resource: "workload", Check: workloadIntegrations},
		{Name: "GetWorkload", Kind: Read, Resource: "workload", Lookup: "WorkloadId"},
		{Name: "ListWorkloads", Kind: List, Resource: "workload"},
		{Name: "UpdateWorkload", Kind: Update, Resource: "workload", Lookup: "WorkloadId", Check: workloadIntegrations, Touch: []string{"UpdatedAt"},
			Fields: []string{"WorkloadName", "Description", "Environment", "AccountIds", "AwsRegions", "NonAwsRegions", "PillarPriorities", "ArchitecturalDesign",
				"ReviewOwner", "IsReviewOwnerUpdateAcknowledged", "IndustryType", "Industry", "Notes", "ImprovementStatus", "Applications"}},
		{Name: "DeleteWorkload", Kind: Delete, Resource: "workload", Lookup: "WorkloadId", Accept: []string{"ClientRequestToken"}},
		{Name: "GetGlobalSettings", Kind: Read, Resource: "globalSettings"},
		{Name: "UpdateGlobalSettings", Kind: Update, Resource: "globalSettings", Fields: []string{"OrganizationSharingStatus", "DiscoveryIntegrationStatus"}, Check: standaloneSettings},
		{Name: "TagResource", Kind: Tag, Lookup: "WorkloadArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "WorkloadArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "WorkloadArn"},
	},
	Bounds: []string{
		"Import a custom lens using the 2021-11-01 format with plain-text improvement plans and ordered Boolean risk rules. Publish its first version before attaching the regional custom ARN to a workload. External resource content, shares, further lens versions, profiles and Jira integrations are unavailable.",
		"Reviews store the choices, notes and question applicability. Lens and pillar counts derive from those actual answers. Workload counts require all attached lenses to have local definitions. Milestones retain the workload, lens definition and answers after live updates or disassociation. Legacy official aliases remain workload metadata.",
		"Local limits are 32 KiB per imported lens, 64 KiB per answer set, 512 KiB per milestone, 100 milestones per workload and 16 MiB for lens, answer and milestone data per team. Global settings remain disabled, workload-name prefix listing and delete-workload token replay remain outside this profile.",
	},
}

// workloadIntegrations refuses workload integrations with Jira and Trusted
// Advisor, which would contact or read systems outside the simulator.
func workloadIntegrations(input map[string]any) error {
	if _, ok := input["JiraConfiguration"]; ok {
		return Failure("ValidationException", "Jira integration contacts an external system and is not supported by the simulator.")
	}
	if discovery, ok := input["DiscoveryConfig"].(map[string]any); ok && discovery["TrustedAdvisorIntegrationStatus"] == "ENABLED" {
		return Failure("ValidationException", "Trusted Advisor discovery is not performed by the simulator.")
	}
	return nil
}

// standaloneSettings keeps global settings that need an organization, Jira or
// Trusted Advisor disabled.
func standaloneSettings(input map[string]any) error {
	if _, ok := input["JiraConfiguration"]; ok {
		return Failure("ValidationException", "Jira integration contacts an external system and is not supported by the simulator.")
	}
	if input["OrganizationSharingStatus"] == "ENABLED" || input["DiscoveryIntegrationStatus"] == "ENABLED" {
		return Failure("ValidationException", "Organization sharing and discovery integration need AWS Organizations and Trusted Advisor, which the simulator does not provide.")
	}
	return nil
}

var budgets = &Service{
	Model: "budgets", Title: "AWS Budgets", IAMPrefix: "budgets", Issues: []int{283}, Global: true,
	AccountMembers: []string{"AccountId"},
	Resources: []*Resource{
		{Kind: "budget", Shape: "Budget", ID: "name", ARN: "arn:{partition}:budgets::{account}:budget/{name}",
			NameMember: "BudgetName", Unique: true, Limit: 100,
			Generate: map[string]any{"LastUpdatedTime": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateBudget", Action: "ModifyBudget", Kind: Create, Resource: "budget", From: "Budget", Check: budgetDefinition, Accept: []string{"NotificationsWithSubscribers"}},
		{Name: "DescribeBudget", Action: "ViewBudget", Kind: Read, Resource: "budget", Lookup: "BudgetName", Accept: []string{"ShowFilterExpression"}},
		{Name: "DescribeBudgets", Action: "ViewBudget", Kind: List, Resource: "budget", Accept: []string{"ShowFilterExpression"}},
		{Name: "UpdateBudget", Action: "ModifyBudget", Kind: Update, Resource: "budget", Edit: true, From: "NewBudget", Lookup: "NewBudget.BudgetName", Check: budgetDefinition, Merged: budgetMerged, Touch: []string{"LastUpdatedTime"},
			Fields: []string{"BudgetName", "BudgetLimit", "PlannedBudgetLimits", "CostFilters", "CostTypes", "TimeUnit", "TimePeriod", "BudgetType", "Metrics"}},
		{Name: "DeleteBudget", Action: "ModifyBudget", Kind: Delete, Resource: "budget", Lookup: "BudgetName"},
		{Name: "CreateNotification", Action: "ModifyBudget", Kind: Update, Resource: "budget", Lookup: "BudgetName", Handle: (*request).budgetOperation},
		{Name: "UpdateNotification", Action: "ModifyBudget", Kind: Update, Resource: "budget", Lookup: "BudgetName", Handle: (*request).budgetOperation},
		{Name: "DeleteNotification", Action: "ModifyBudget", Kind: Update, Resource: "budget", Lookup: "BudgetName", Handle: (*request).budgetOperation},
		{Name: "DescribeNotificationsForBudget", Action: "ViewBudget", Kind: Read, Resource: "budget", Lookup: "BudgetName", Handle: (*request).budgetOperation},
		{Name: "CreateSubscriber", Action: "ModifyBudget", Kind: Update, Resource: "budget", Lookup: "BudgetName", Handle: (*request).budgetOperation},
		{Name: "UpdateSubscriber", Action: "ModifyBudget", Kind: Update, Resource: "budget", Lookup: "BudgetName", Handle: (*request).budgetOperation},
		{Name: "DeleteSubscriber", Action: "ModifyBudget", Kind: Update, Resource: "budget", Lookup: "BudgetName", Handle: (*request).budgetOperation},
		{Name: "DescribeSubscribersForNotification", Action: "ViewBudget", Kind: Read, Resource: "budget", Lookup: "BudgetName", Handle: (*request).budgetOperation},
		{Name: "CreateBudgetAction", Action: "CreateBudgetAction", Kind: Update, Resource: "budget", Lookup: "BudgetName", Handle: (*request).budgetOperation},
		{Name: "UpdateBudgetAction", Action: "UpdateBudgetAction", Kind: Update, Resource: "budget", Lookup: "BudgetName", Handle: (*request).budgetOperation},
		{Name: "DeleteBudgetAction", Action: "DeleteBudgetAction", Kind: Update, Resource: "budget", Lookup: "BudgetName", Handle: (*request).budgetOperation},
		{Name: "DescribeBudgetAction", Action: "DescribeBudgetAction", Kind: Read, Resource: "budget", Lookup: "BudgetName", Handle: (*request).budgetOperation},
		{Name: "DescribeBudgetActionsForBudget", Action: "DescribeBudgetActionsForBudget", Kind: Read, Resource: "budget", Lookup: "BudgetName", Handle: (*request).budgetOperation},
		{Name: "DescribeBudgetActionHistories", Action: "DescribeBudgetActionHistories", Kind: Read, Resource: "budget", Lookup: "BudgetName", Handle: (*request).budgetOperation},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceARN"},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceARN"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceARN"},
	},
	Bounds: []string{
		"Monthly USAGE budgets in Bytes measure the current visible native S3 object bytes on successful budget creation and update. DescribeBudget returns the last saved ActualSpend. Other fixed or planned budget definitions store configuration only.",
		"Actual thresholds and local .test email subscribers record a local notification once per threshold per UTC month. Reads, unchanged reevaluations and later crossings in the same period do not repeat the notification.",
		"Manual APPLY_IAM_POLICY proposals for existing local resources track STANDBY and PENDING and their native history. The simulator sends no emails and performs no IAM, Organizations or instance actions.",
		"Cost, forecasts, byte-hour history, SNS delivery, automatic actions and AWS billing service defaults are outside the local measurement.",
	},
}

// budgetOwnedMembers are budget members computed by AWS from billing data or
// tied to billing views and filter expressions the simulator does not model.
var budgetOwnedMembers = []string{"CalculatedSpend", "HealthStatus", "AutoAdjustData", "FilterExpression", "BillingViewArn", "LastUpdatedTime"}

// budgetDefinition refuses AWS-computed budget members and applies the
// documented limit rules of cost and usage budgets.
func budgetDefinition(input map[string]any) error {
	budget, _ := input["Budget"].(map[string]any)
	if budget == nil {
		budget, _ = input["NewBudget"].(map[string]any)
	}
	for _, member := range budgetOwnedMembers {
		if _, ok := budget[member]; ok {
			return Failure("InvalidParameterException", member+" is computed from billing data or billing views and is not supported by the simulator.")
		}
	}
	_, limit := budget["BudgetLimit"]
	_, planned := budget["PlannedBudgetLimits"]
	if limit && planned {
		return Failure("InvalidParameterException", "Specify BudgetLimit or PlannedBudgetLimits, not both.")
	}
	if kind := budget["BudgetType"]; (kind == "COST" || kind == "USAGE") && !limit && !planned {
		return Failure("InvalidParameterException", "Cost and usage budgets need BudgetLimit or PlannedBudgetLimits.")
	}
	return nil
}

// budgetMerged keeps one limit representation: a supplied BudgetLimit or
// PlannedBudgetLimits replaces the other, and a cost or usage budget must
// keep one of them.
func budgetMerged(document, supplied map[string]any) error {
	if _, ok := supplied["PlannedBudgetLimits"]; ok {
		delete(document, "BudgetLimit")
	}
	if _, ok := supplied["BudgetLimit"]; ok {
		delete(document, "PlannedBudgetLimits")
	}
	_, limit := document["BudgetLimit"]
	_, planned := document["PlannedBudgetLimits"]
	if kind := document["BudgetType"]; (kind == "COST" || kind == "USAGE") && !limit && !planned {
		return Failure("InvalidParameterException", "Cost and usage budgets need BudgetLimit or PlannedBudgetLimits.")
	}
	return nil
}

var billingConductor = &Service{
	Model: "billingconductor", Title: "AWS Billing Conductor", IAMPrefix: "billingconductor", Issues: []int{281}, Global: true,
	Resources: []*Resource{
		{Kind: "customLineItem", Shape: "CustomLineItemListElement", ID: "alnum:10", ARN: "arn:{partition}:billingconductor::{account}:customlineitem/{id}", ARNMember: "Arn", NameMember: "Name", Unique: true, Limit: 256},
		{Kind: "billingGroup", Shape: "BillingGroupListElement", ID: "alnum:10", ARN: "arn:{partition}:billingconductor::{account}:billinggroup/{id}", ARNMember: "Arn", NameMember: "Name", Unique: true, Limit: 100},
		{Kind: "pricingPlan", Shape: "PricingPlanListElement", ID: "alnum:10", ARN: "arn:{partition}:billingconductor::{account}:pricingplan/{id}",
			ARNMember: "Arn", NameMember: "Name", Unique: true, Limit: 100, Generate: map[string]any{"Size": 0}},
		{Kind: "pricingRule", Shape: "PricingRuleListElement", ID: "alnum:10", ARN: "arn:{partition}:billingconductor::{account}:pricingrule/{id}",
			ARNMember: "Arn", NameMember: "Name", Unique: true, Limit: 100,
			Generate: map[string]any{"AssociatedPricingPlanCount": 0}},
	},
	Ops: []Op{
		{Name: "CreateCustomLineItem", Kind: Create, Resource: "customLineItem", Accept: []string{"BillingPeriodRange"}},
		{Name: "DeleteCustomLineItem", Kind: Delete, Resource: "customLineItem", Lookup: "Arn"},
		{Name: "ListCustomLineItems", Kind: List, Resource: "customLineItem", ListRequiresWildcard: true},
		{Name: "GetBillingGroupCostReport", Kind: Query, Handle: (*request).conductorCostReport},
		{Name: "ListBillingGroupCostReports", Kind: Query, Handle: (*request).conductorCostReport},
		{Name: "CreateBillingGroup", Kind: Create, Resource: "billingGroup", Accept: []string{"AccountGrouping"}, Check: checkConductorGroup},
		{Name: "DeleteBillingGroup", Kind: Delete, Resource: "billingGroup", Lookup: "Arn", CheckDelete: conductorGroupDeletable},
		{Name: "ListBillingGroups", Kind: List, Resource: "billingGroup", ListRequiresWildcard: true},
		{Name: "ListAccountAssociations", Kind: Query, Handle: (*request).listConductorAccounts},
		{Name: "CreatePricingPlan", Kind: Create, Resource: "pricingPlan", Accept: []string{"PricingRuleArns"}},
		{Name: "UpdatePricingPlan", Kind: Update, Resource: "pricingPlan", Lookup: "Arn", Fields: []string{"Name", "Description"}},
		{Name: "DeletePricingPlan", Kind: Delete, Resource: "pricingPlan", Lookup: "Arn", CheckDelete: conductorPlanDeletable},
		{Name: "ListPricingPlans", Kind: List, Resource: "pricingPlan", ListRequiresWildcard: true},
		{Name: "AssociatePricingRules", Kind: Update, Resource: "pricingPlan", Lookup: "Arn", Handle: (*request).conductorMembership},
		{Name: "DisassociatePricingRules", Kind: Update, Resource: "pricingPlan", Lookup: "Arn", Handle: (*request).conductorMembership},
		{Name: "ListPricingRulesAssociatedToPricingPlan", Kind: Read, Resource: "pricingPlan", Lookup: "PricingPlanArn", Handle: (*request).conductorMembership},
		{Name: "ListPricingPlansAssociatedWithPricingRule", Kind: Read, Resource: "pricingRule", Lookup: "PricingRuleArn", Handle: (*request).conductorMembership},
		{Name: "CreatePricingRule", Kind: Create, Resource: "pricingRule", Check: pricingRuleScope},
		{Name: "ListPricingRules", Kind: List, Resource: "pricingRule"},
		{Name: "UpdatePricingRule", Kind: Update, Resource: "pricingRule", Lookup: "Arn", Check: pricingRuleModifier, Merged: pricingRuleMerged,
			Fields: []string{"Name", "Description", "Type", "ModifierPercentage", "Tiering"}},
		{Name: "DeletePricingRule", Kind: Delete, Resource: "pricingRule", Lookup: "Arn", CheckDelete: conductorRuleDeletable},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceArn"},
	},
	Bounds: []string{
		"Customer pricing plans link to the actual stored rules in this simulator. Plan Size and AssociatedPricingPlanCount reflect current memberships; earlier standalone rules retain zero associations. Current UTC month only, up to 30 rules per plan; no AWS-managed plans. Standard billing groups use actual enrolled Organizations accounts and a customer pricing plan. Current-month flat fees and credits refer to explicitly enrolled accounts; a report combines eligible daily S3 observations from successful CUR publication, at most one GLOBAL markup or discount, and those account charges. Reports contain local synthetic USD amounts.",
		"ListPricingRules lists every stored rule and refuses BillingPeriod and Filters. ListTagsForResource is not implemented because its official HTTP 204 response cannot carry the Tags body, so tags are written by CreatePricingRule, TagResource and UntagResource only.",
	},
}

// pricingRuleScope applies the documented member rules of each pricing rule
// scope and type.
func pricingRuleScope(input map[string]any) error {
	scope, _ := input["Scope"].(string)
	_, service := input["Service"]
	_, entity := input["BillingEntity"]
	_, usage := input["UsageType"]
	_, operation := input["Operation"]
	required := map[string]bool{"SERVICE": service, "BILLING_ENTITY": entity, "SKU": service && usage && operation, "GLOBAL": true}
	if !required[scope] {
		return Failure("ValidationException", "SERVICE scope needs Service, BILLING_ENTITY scope needs BillingEntity and SKU scope needs Service, UsageType and Operation.")
	}
	if scope == "GLOBAL" && (service || entity || usage || operation) {
		return Failure("ValidationException", "GLOBAL pricing rules take no Service, BillingEntity, UsageType or Operation.")
	}
	_, modifier := input["ModifierPercentage"]
	_, tiering := input["Tiering"]
	if input["Type"] == "TIERING" && (!tiering || modifier) || input["Type"] != "TIERING" && (!modifier || tiering) {
		return Failure("ValidationException", "TIERING pricing rules need Tiering; MARKUP and DISCOUNT pricing rules need ModifierPercentage.")
	}
	return nil
}

// pricingRuleMerged keeps an updated rule consistent with its type: a type
// change drops the other type's configuration, and the resulting rule must
// carry its own (Tiering for TIERING, ModifierPercentage otherwise).
func pricingRuleMerged(document, _ map[string]any) error {
	if document["Type"] == "TIERING" {
		delete(document, "ModifierPercentage")
	} else {
		delete(document, "Tiering")
	}
	_, modifier := document["ModifierPercentage"]
	_, tiering := document["Tiering"]
	if document["Type"] == "TIERING" && !tiering || document["Type"] != "TIERING" && !modifier {
		return Failure("ValidationException", "A TIERING pricing rule needs Tiering; a MARKUP or DISCOUNT pricing rule needs ModifierPercentage.")
	}
	return nil
}

// pricingRuleModifier refuses an update that sets both a percentage modifier
// and a tiering configuration.
func pricingRuleModifier(input map[string]any) error {
	_, modifier := input["ModifierPercentage"]
	_, tiering := input["Tiering"]
	if modifier && tiering {
		return Failure("ValidationException", "A pricing rule has either ModifierPercentage or Tiering, not both.")
	}
	return nil
}

var costUsageReports = &Service{
	Model: "cur", Title: "AWS Cost and Usage Report Service", IAMPrefix: "cur", Issues: []int{284},
	Resources: []*Resource{
		{Kind: "reportDefinition", Shape: "ReportDefinition", ID: "name", ARN: "arn:{partition}:cur:{region}:{account}:definition/{name}",
			NameMember: "ReportName", Unique: true, Limit: 25},
	},
	Ops: []Op{
		{Name: "PutReportDefinition", Kind: Create, Resource: "reportDefinition", From: "ReportDefinition", Check: reportDefinition},
		{Name: "DescribeReportDefinitions", Kind: List, Resource: "reportDefinition"},
		{Name: "ModifyReportDefinition", Kind: Update, Resource: "reportDefinition", From: "ReportDefinition", Lookup: "ReportName", Check: reportModification,
			Fields: []string{"TimeUnit", "Format", "Compression", "AdditionalSchemaElements", "S3Bucket", "S3Prefix", "S3Region", "AdditionalArtifacts", "RefreshClosedReports", "ReportVersioning"}},
		{Name: "DeleteReportDefinition", Kind: Delete, Resource: "reportDefinition", Lookup: "ReportName"},
	},
	Bounds: []string{
		"The full simulator delivers deterministic local CSV usage snapshots to native S3 on Put and Modify in us-east-1. The manifest lists the compressed files. Usage is measured from current S3 bytes outside the destination, without monetary charges or a billing scheduler.",
		"ReportStatus is output-only. Legacy regional definitions can be read and deleted. S3 delivery supports GZIP/ZIP, both versioning modes and optional RESOURCES; billing views, external integration artifacts, Parquet and closed-period refresh are unsupported.",
		"Tags supplied at creation are stored, but TagResource, UntagResource and ListTagsForResource are not implemented because they identify the report by name rather than ARN.",
	},
}

// reportDefinition applies the documented format, compression and artifact
// combinations and refuses members reported by AWS.
func reportDefinition(input map[string]any) error {
	report, _ := input["ReportDefinition"].(map[string]any)
	for _, member := range []string{"ReportStatus", "BillingViewArn"} {
		if _, ok := report[member]; ok {
			return Failure("ValidationException", member+" is not supported by the simulator.")
		}
	}
	format, compression := report["Format"], report["Compression"]
	if (format == "Parquet") != (compression == "Parquet") {
		return Failure("ValidationException", "Parquet reports use Parquet compression; textORcsv reports use ZIP or GZIP compression.")
	}
	artifacts, _ := report["AdditionalArtifacts"].([]any)
	for _, artifact := range artifacts {
		if artifact == "ATHENA" && (len(artifacts) > 1 || format != "Parquet" || report["ReportVersioning"] != "OVERWRITE_REPORT") {
			return Failure("ValidationException", "Athena integration needs a Parquet report with OVERWRITE_REPORT versioning and no other artifact.")
		}
		if artifact != "ATHENA" && format != "textORcsv" {
			return Failure("ValidationException", "Amazon Redshift and Amazon QuickSight artifacts need a textORcsv report.")
		}
	}
	return nil
}

// reportModification also requires the modified definition to keep its name.
func reportModification(input map[string]any) error {
	if report, _ := input["ReportDefinition"].(map[string]any); report["ReportName"] != input["ReportName"] {
		return Failure("ValidationException", "A report definition cannot be renamed; ReportDefinition.ReportName must equal ReportName.")
	}
	return reportDefinition(input)
}

var xray = &Service{
	Model: "xray", Title: "AWS X-Ray", IAMPrefix: "xray", Issues: []int{141},
	Resources: []*Resource{
		{Kind: "group", Shape: "Group", Summary: "GroupSummary", ID: "alnum:32", ARN: "arn:{partition}:xray:{region}:{account}:group/{name}/{id}",
			ARNMember: "GroupARN", NameMember: "GroupName", Unique: true, Limit: 25},
	},
	Ops: []Op{
		{Name: "CreateGroup", Kind: Create, Resource: "group"},
		{Name: "GetGroup", Kind: Read, Resource: "group", Lookup: "GroupName", LookupAlt: []string{"GroupARN"}},
		{Name: "GetGroups", Kind: List, Resource: "group"},
		{Name: "UpdateGroup", Kind: Update, Resource: "group", Lookup: "GroupName", LookupAlt: []string{"GroupARN"}, Fields: []string{"FilterExpression", "InsightsConfiguration"}},
		{Name: "DeleteGroup", Kind: Delete, Resource: "group", Lookup: "GroupName", LookupAlt: []string{"GroupARN"}},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceARN", Check: xrayTagTarget},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceARN", Check: xrayTagTarget},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceARN", Check: xrayTagTarget},
		{Name: "PutTraceSegments", Kind: Native, Handle: putXRayTraceSegments},
		{Name: "BatchGetTraces", Kind: Native, Handle: batchGetXRayTraces},
		{Name: "GetTraceSummaries", Kind: Native, Handle: getXRayTraceSummaries},
		{Name: "CreateSamplingRule", Kind: Native, Handle: createXRaySamplingRule},
		{Name: "GetSamplingRules", Kind: Native, Handle: getXRaySamplingRules},
		{Name: "UpdateSamplingRule", Kind: Native, Handle: changeXRaySamplingRule},
		{Name: "DeleteSamplingRule", Kind: Native, Handle: changeXRaySamplingRule},
	},
	Bounds: []string{
		"PutTraceSegments stores complete and in-progress segment documents per Region and reports every refused document in UnprocessedTraceSegments with a simulator-defined ErrorCode. Independent subsegment documents and arrays of subsegments are refused. Sending the same trace_id and id again replaces the stored segment. Only the members that trace summaries read are type-checked; subsegments nested in a segment are stored and returned but never read.",
		"Trace limits are simulator limits, not AWS quotas: a segment document is at most 64 KiB, a trace holds at most 100 segments, a Region holds at most 10,000 traces and 16 MiB of segment documents, and a document beyond a limit is refused without evicting older data. A trace ID whose embedded time is more than 30 days old or more than 5 minutes ahead is refused, although AWS does not validate that time. Traces older than 30 days by trace ID time are never returned and are deleted by the next PutTraceSegments request in their Region that carries a valid document.",
		"BatchGetTraces accepts one to five trace IDs, returns the stored segment documents unmerged, always reports LimitExceeded false and refuses NextToken. GetTraceSummaries requires a window of at most six hours, pages 100 traces newest first, supports the TraceId time range (trace ID time) and the Event time range (time of the last stored segment) and refuses the Service time range, Sampling, SamplingStrategy and a non-empty FilterExpression. A summary carries only Id, StartTime, Duration, ResponseTime, HasFault, HasError, HasThrottle, IsPartial, Http, Users and Annotations computed from stored segments; service IDs, resource ARNs, root causes, revisions and every other member are omitted.",
		"Sampling rules are stored configuration that nothing consumes: GetSamplingTargets returns HTTP 501 and no segment is ever sampled out. Each Region always has the built-in Default rule, which cannot be deleted or tagged and accepts only FixedRate and ReservoirSize updates; its CreatedAt is the Unix epoch and its ModifiedAt is the Unix epoch until its first local update. CreateSamplingRule requires RuleName and Version 1, refuses RuleARN and allows 25 custom rules per Region. UpdateSamplingRule refuses an update that names no member to change; an update that repeats the current values succeeds and advances ModifiedAt. GetSamplingRules returns every rule in one page ordered by Priority and then RuleName and refuses NextToken.",
		"Groups are stored metadata: filter expressions are stored without parsing or evaluation, no trace is assigned to a group and no insight or insight notification is generated. The implicit Default group is not listed. ListTagsForResource refuses NextToken.",
		"GetSamplingTargets, sampling statistic summaries, service graphs, trace graphs, time series statistics, insights, trace retrieval, segment destinations, indexing rules, the encryption configuration, PutTelemetryRecords and resource policies return UnknownOperationException with HTTP 501.",
	},
}

var faultInjection = &Service{
	Model: "fis", Title: "AWS Fault Injection Service", IAMPrefix: "fis", Issues: []int{140},
	Resources: []*Resource{
		{Kind: "experimentTemplate", Shape: "ExperimentTemplate", Summary: "ExperimentTemplateSummary", ID: "alnum:14:EXT",
			ARN: "arn:{partition}:fis:{region}:{account}:experiment-template/{id}", ARNMember: "arn", IDMember: "id", Limit: 500, InitDocument: fisInitTemplate, TagOnCreate: "TagResource",
			Generate: map[string]any{"creationTime": "$now", "lastUpdateTime": "$now", "targetAccountConfigurationsCount": 0,
				"experimentOptions": map[string]any{"accountTargeting": "single-account", "emptyTargetResolutionMode": "fail"}}},
	},
	Ops: []Op{
		{Name: "CreateExperimentTemplate", Kind: Create, Resource: "experimentTemplate", Check: experimentTemplate},
		{Name: "GetExperimentTemplate", Kind: Read, Resource: "experimentTemplate", Lookup: "id", By: "id"},
		{Name: "ListExperimentTemplates", Kind: List, Resource: "experimentTemplate"},
		{Name: "UpdateExperimentTemplate", Kind: Update, Resource: "experimentTemplate", Lookup: "id", By: "id", Check: experimentTemplate, Touch: []string{"lastUpdateTime"}, Patch: fisPatchOptions,
			Fields: []string{"description", "stopConditions", "targets", "actions", "roleArn", "logConfiguration", "experimentOptions", "experimentReportConfiguration"}},
		{Name: "DeleteExperimentTemplate", Kind: Delete, Resource: "experimentTemplate", Lookup: "id", By: "id"},
		{Name: "StartExperiment", Kind: Native, Handle: fisStartExperiment},
		{Name: "StopExperiment", Kind: Native, Handle: fisStopExperiment},
		{Name: "GetExperiment", Kind: Native, Handle: fisGetExperiment},
		{Name: "ListExperiments", Kind: Native, Handle: fisListExperiments},
		{Name: "ListExperimentResolvedTargets", Kind: Native, Handle: fisListResolvedTargets},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	},
	Bounds: []string{
		"StartExperiment runs a stored template against the engine clock, with no background job: every read derives the experiment and action states from the schedule stored at start. An action starts when every action named in its startAfter has ended, otherwise with the experiment. Only running, completed, stopped and failed experiments and pending, running, completed, stopped, cancelled and skipped actions are reported; pending, initiating, stopping and cancelled experiments never occur because targets are resolved and StopExperiment takes effect inside the request. State reasons other than the documented \"Experiment is running.\", \"Experiment completed.\", \"Initial state\" and \"Action was completed.\" are the simulator's wording.",
		"Two actions run. aws:fis:wait waits for its duration. aws:kinesis:stream-provisioned-throughput-exception makes GetRecords, GetShardIterator, PutRecord and PutRecords on each resolved local Kinesis data stream answer ProvisionedThroughputExceededException from the start of the action until its end or until StopExperiment, whichever comes first; a stream deleted and created again under the same name is no longer affected. percentage must be 100 because requests are not sampled. duration is PT with whole hours, minutes and seconds, from one minute to 12 hours. StartExperiment answers ValidationException and stores nothing for a template with any other action, another parameter, a target that is not an aws:kinesis:stream identified by resourceArns with selection mode ALL, resourceTags, filters, target parameters, a CloudWatch alarm stop condition, a log configuration or a report configuration. Templates themselves are still stored without checking the action catalog, so these rules apply when an experiment starts.",
		"A target ARN that names no Kinesis data stream of the request's account and Region makes the experiment end immediately as failed with error code InvalidTarget, in both empty target resolution modes, as the experiment options page states for targets identified by ARN. The actions of a failed experiment stay pending. actionsMode skip-all resolves the targets, marks every action skipped and completes at once without injecting. ListExperimentResolvedTargets returns one entry per target name and stream with targetInformation {arn}; that key is taken from the aws:ec2:instance log record on the user guide's experiment logging page, and the keys AWS returns for a Kinesis stream were not verified.",
		"The experiment role is stored and never assumed: its existence, its trust policy and its kinesis:InjectApiError permission are not evaluated, but the dependent actions of the service authorization reference are checked: CreateExperimentTemplate and an UpdateExperimentTemplate that names roleArn need iam:PassRole on that role, and CreateExperimentTemplate and StartExperiment with tags need fis:TagResource on the new template or experiment. StartExperiment is authorized on the experiment template and on the experiment, CreateExperimentTemplate and UpdateExperimentTemplate also on the ARN of every action they name. No log, experiment report, EventBridge event, CloudWatch metric or AWS Health notification is written.",
		"Documented quotas are enforced: 500 experiment templates and 5 active experiments per Region, 20 actions and 5 stop conditions per template, 10 parallel actions and 12 hours per experiment, each answered with ServiceQuotaExceededException (AWS's error for the per-experiment quotas was not verified). An experiment is no longer returned 120 days after it ended and its row is deleted by the next StartExperiment in its Region. StopExperiment on an experiment that is not running answers ValidationException, which was not verified against AWS. A clientToken replays its experiment for 24 hours and answers ConflictException for different parameters or when that experiment has been removed. ListExperiments and ListExperimentResolvedTargets return 100 results per page by default and list in creation order, both simulator choices; ListExperiments reads one page through an index of the experiments, so its cost does not grow with the experiments outside the page. StartExperiment refuses U+0000 in clientToken and in tags with ValidationException; other control characters match the model's patterns and are stored. Tag keys starting with aws: are accepted, because the FIS model's TagKey pattern does not reserve the prefix.",
		"Multi-account targeting is refused, and the target account configuration, action, target resource type and safety lever operations return UnknownOperationException with HTTP 501, so the catalog of AWS FIS actions cannot be listed and no safety lever can cancel an experiment.",
	},
}

// experimentTemplate refuses multi-account experiments and applies the
// documented stop-condition sources.
func experimentTemplate(input map[string]any) error {
	if options, ok := input["experimentOptions"].(map[string]any); ok && options["accountTargeting"] == "multi-account" {
		return Failure("ValidationException", "Multi-account experiments need target account configurations, which the simulator does not support.")
	}
	if err := fisTemplateQuotas(input); err != nil {
		return err
	}
	conditions, _ := input["stopConditions"].([]any)
	for _, item := range conditions {
		condition, _ := item.(map[string]any)
		_, value := condition["value"]
		switch condition["source"] {
		case "none":
			if value {
				return Failure("ValidationException", "A stop condition with source none takes no value.")
			}
		case "aws:cloudwatch:alarm":
			if !value {
				return Failure("ValidationException", "A CloudWatch alarm stop condition needs the alarm ARN as its value.")
			}
		default:
			return Failure("ValidationException", fmt.Sprintf("Stop condition source %v must be none or aws:cloudwatch:alarm.", condition["source"]))
		}
	}
	return nil
}

var cloud9 = &Service{
	Model: "cloud9", Title: "AWS Cloud9", IAMPrefix: "cloud9", Issues: []int{133},
	Resources: []*Resource{
		{Kind: "environment", Shape: "Environment", ID: "hex:32", ARN: "arn:{partition}:cloud9:{region}:{account}:environment:{id}",
			ARNMember: "arn", IDMember: "id", NameMember: "name", Limit: 25,
			Generate: map[string]any{"environmentId": "$id", "type": "ec2", "connectionType": "CONNECT_SSH", "lifecycle": map[string]any{"status": "CREATED"}}},
	},
	Ops: []Op{
		{Name: "CreateEnvironmentEC2", Kind: Create, Resource: "environment", Check: cloud9Environment,
			Accept: []string{"instanceType", "imageId", "subnetId", "automaticStopTimeMinutes"}},
		{Name: "DescribeEnvironments", Kind: List, Resource: "environment", Names: "environmentIds"},
		{Name: "ListEnvironments", Kind: List, Resource: "environment", ListValue: "id"},
		{Name: "CreateEnvironmentMembership", Kind: Create, Resource: "environment", Handle: cloud9WriteMembership},
		{Name: "UpdateEnvironmentMembership", Kind: Update, Resource: "environment", Lookup: "environmentId", Handle: cloud9WriteMembership},
		{Name: "DeleteEnvironmentMembership", Kind: Delete, Resource: "environment", Lookup: "environmentId", Handle: cloud9WriteMembership},
		{Name: "DescribeEnvironmentMemberships", Kind: List, Resource: "environment", Handle: cloud9DescribeMemberships},
		{Name: "UpdateEnvironment", Kind: Update, Resource: "environment", Lookup: "environmentId", Fields: []string{"name", "description"}},
		{Name: "DeleteEnvironment", Kind: Delete, Resource: "environment", Lookup: "environmentId"},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceARN"},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceARN"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceARN"},
	},
	Bounds: []string{
		"EC2 environments are stored metadata: no EC2 instance, AMI, security group or IDE is launched, connected or stopped, so instanceType, imageId, subnetId and automaticStopTimeMinutes are validated and accepted but not used, as AWS never returns them.",
		"ownerArn is required because the simulator does not resolve the calling identity's ARN; clientRequestToken, dryRun and managed credentials actions are refused, and only the documented Amazon Linux 2, Amazon Linux 2023 and Ubuntu 22.04 images are accepted.",
		"Members are stored per environment (up to 100 shared members). To invite a member or record an assumed-role owner, specify a currently issued local STS session ARN of a live native IAM role. The member ID persists after credential expiration or restart. The environment owner cannot be changed. Legacy unverified owners support filtered collaborator listings; queries including an unverified owner are refused. DescribeEnvironmentMemberships requires environmentId. Browser IDE, shell, last-access times, condition keys and DescribeEnvironmentStatus are unavailable.",
	},
}

// cloud9Images are the documented AMI aliases and SSM paths still offered.
var cloud9Images = regexp.MustCompile(`^(resolve:ssm:/aws/service/cloud9/amis/)?(amazonlinux-2-x86_64|amazonlinux-2023-x86_64|ubuntu-22\.04-x86_64)$`)

// cloud9Environment requires an owner ARN and a documented Cloud9 image.
func cloud9Environment(input map[string]any) error {
	if _, ok := input["ownerArn"]; !ok {
		return Failure("BadRequestException", "Specify ownerArn; the simulator does not resolve the calling identity's ARN.")
	}
	if image, _ := input["imageId"].(string); !cloud9Images.MatchString(image) {
		return Failure("BadRequestException", "imageId must be a documented Amazon Linux 2, Amazon Linux 2023 or Ubuntu 22.04 alias or SSM path.")
	}
	return nil
}
