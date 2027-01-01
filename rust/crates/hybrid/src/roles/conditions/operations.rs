//! What is known about single operations. The sources are the permissions of the
//! handlers in the schemas of AWS CloudFormation (CloudformationSchema.zip for
//! us-east-1, of 2026-12-23) and the condition keys and resource types in the Service
//! Authorization Reference (as in policy_sentry 0.17.0). Nothing notices when AWS
//! changes them.
//!
//! An operation that is missing here fails closed: Tenka does not give it for a
//! condition on tags. An operation that is here by mistake fails open. That is one
//! whose request is about another resource than those that the views of its type hold,
//! or has other tags in its request, and in `UNTAGGED` one that shows a policy some
//! tags.

type Table = &'static [(&'static str, &'static [&'static str])];

/// The operations that CloudFormation uses for a resource of a type and whose requests
/// show a policy what the views of the type hold. Another operation with the same verb
/// can look different: kms:CreateGrant has no tags in its request although
/// kms:CreateKey has some.
pub const DESCRIBED: Table = &[
    (
        "AWS::CloudWatch::Alarm",
        &[
            "DeleteAlarms",
            "DescribeAlarms",
            "ListTagsForResource",
            "PutMetricAlarm",
            "TagResource",
            "UntagResource",
        ],
    ),
    (
        "AWS::CloudWatch::CompositeAlarm",
        &[
            "DeleteAlarms",
            "DescribeAlarms",
            "ListTagsForResource",
            "PutCompositeAlarm",
            "TagResource",
            "UntagResource",
        ],
    ),
    (
        "AWS::Cognito::IdentityPool",
        &[
            "CreateIdentityPool",
            "DeleteIdentityPool",
            "DescribeIdentityPool",
            "ListTagsForResource",
            "TagResource",
            "UntagResource",
            "UpdateIdentityPool",
        ],
    ),
    (
        "AWS::Cognito::UserPool",
        &[
            "AddCustomAttributes",
            "CreateUserPool",
            "DeleteUserPool",
            "DescribeUserPool",
            "GetUserPoolMfaConfig",
            "ListTagsForResource",
            "SetUserPoolMfaConfig",
            "TagResource",
            "UntagResource",
            "UpdateUserPool",
        ],
    ),
    (
        "AWS::Cognito::UserPoolClient",
        &[
            "CreateUserPoolClient",
            "DeleteUserPoolClient",
            "DescribeUserPoolClient",
            "ListUserPoolClientSecrets",
            "UpdateUserPoolClient",
        ],
    ),
    (
        "AWS::Cognito::UserPoolDomain",
        &[
            "CreateUserPoolDomain",
            "DeleteUserPoolDomain",
            "UpdateUserPoolDomain",
        ],
    ),
    (
        "AWS::Cognito::UserPoolGroup",
        &["CreateGroup", "DeleteGroup", "GetGroup", "UpdateGroup"],
    ),
    (
        "AWS::Cognito::UserPoolIdentityProvider",
        &[
            "CreateIdentityProvider",
            "DeleteIdentityProvider",
            "DescribeIdentityProvider",
            "UpdateIdentityProvider",
        ],
    ),
    (
        "AWS::Cognito::UserPoolResourceServer",
        &[
            "CreateResourceServer",
            "DeleteResourceServer",
            "DescribeResourceServer",
            "UpdateResourceServer",
        ],
    ),
    (
        "AWS::Cognito::UserPoolUser",
        &["AdminCreateUser", "AdminDeleteUser", "AdminGetUser"],
    ),
    (
        "AWS::Cognito::UserPoolUserToGroupAttachment",
        &[
            "AdminAddUserToGroup",
            "AdminListGroupsForUser",
            "AdminRemoveUserFromGroup",
        ],
    ),
    (
        "AWS::DynamoDB::Table",
        &[
            "CreateTable",
            "DeleteResourcePolicy",
            "DeleteTable",
            "DescribeContinuousBackups",
            "DescribeContributorInsights",
            "DescribeKinesisStreamingDestination",
            "DescribeTable",
            "DescribeTimeToLive",
            "DisableKinesisStreamingDestination",
            "EnableKinesisStreamingDestination",
            "GetResourcePolicy",
            "ListTagsOfResource",
            "PutResourcePolicy",
            "TagResource",
            "UntagResource",
            "UpdateContinuousBackups",
            "UpdateContributorInsights",
            "UpdateKinesisStreamingDestination",
            "UpdateTable",
            "UpdateTimeToLive",
        ],
    ),
    (
        "AWS::ECR::Repository",
        &[
            "CreateRepository",
            "DeleteLifecyclePolicy",
            "DeleteRepository",
            "DeleteRepositoryPolicy",
            "DescribeRepositories",
            "GetLifecyclePolicy",
            "GetRepositoryPolicy",
            "ListTagsForResource",
            "PutImageScanningConfiguration",
            "PutImageTagMutability",
            "PutLifecyclePolicy",
            "SetRepositoryPolicy",
            "TagResource",
            "UntagResource",
        ],
    ),
    (
        "AWS::Events::EventBus",
        &[
            "CreateEventBus",
            "DeleteEventBus",
            "DescribeEventBus",
            "ListTagsForResource",
            "TagResource",
            "UntagResource",
            "UpdateEventBus",
        ],
    ),
    (
        "AWS::KMS::Key",
        &[
            "CreateKey",
            "DescribeKey",
            "DisableKey",
            "DisableKeyRotation",
            "EnableKey",
            "EnableKeyRotation",
            "GetKeyPolicy",
            "GetKeyRotationStatus",
            "ListResourceTags",
            "PutKeyPolicy",
            "TagResource",
            "UntagResource",
            "UpdateKeyDescription",
        ],
    ),
    (
        "AWS::Logs::LogGroup",
        &[
            "AssociateKmsKey",
            "CreateLogGroup",
            "DeleteDataProtectionPolicy",
            "DeleteLogGroup",
            "DeleteRetentionPolicy",
            "DisassociateKmsKey",
            "GetDataProtectionPolicy",
            "ListTagsForResource",
            "ListTagsLogGroup",
            "PutBearerTokenAuthentication",
            "PutDataProtectionPolicy",
            "PutLogGroupDeletionProtection",
            "PutRetentionPolicy",
            "TagLogGroup",
            "TagResource",
            "UntagLogGroup",
            "UntagResource",
        ],
    ),
    (
        "AWS::Logs::LogStream",
        &["CreateLogStream", "DeleteLogStream", "DescribeLogStreams"],
    ),
    (
        "AWS::Logs::MetricFilter",
        &[
            "DeleteMetricFilter",
            "DescribeMetricFilters",
            "PutMetricFilter",
        ],
    ),
    (
        "AWS::Logs::SubscriptionFilter",
        &[
            "DeleteSubscriptionFilter",
            "DescribeSubscriptionFilters",
            "PutSubscriptionFilter",
        ],
    ),
    (
        "AWS::S3Files::AccessPoint",
        &[
            "DeleteAccessPoint",
            "GetAccessPoint",
            "ListTagsForResource",
            "TagResource",
            "UntagResource",
        ],
    ),
    (
        "AWS::S3Files::FileSystem",
        &[
            "CreateFileSystem",
            "DeleteFileSystem",
            "GetFileSystem",
            "GetSynchronizationConfiguration",
            "ListTagsForResource",
            "PutSynchronizationConfiguration",
            "TagResource",
            "UntagResource",
        ],
    ),
    (
        "AWS::SNS::Subscription",
        &[
            "GetSubscriptionAttributes",
            "SetSubscriptionAttributes",
            "Subscribe",
            "Unsubscribe",
        ],
    ),
    (
        "AWS::SNS::Topic",
        &[
            "CreateTopic",
            "DeleteTopic",
            "GetDataProtectionPolicy",
            "GetTopicAttributes",
            "ListSubscriptionsByTopic",
            "ListTagsForResource",
            "PutDataProtectionPolicy",
            "SetTopicAttributes",
            "Subscribe",
            "TagResource",
            "Unsubscribe",
            "UntagResource",
        ],
    ),
    (
        "AWS::SNS::TopicInlinePolicy",
        &["GetTopicAttributes", "SetTopicAttributes"],
    ),
    ("AWS::SNS::TopicPolicy", &["SetTopicAttributes"]),
    (
        "AWS::SQS::Queue",
        &[
            "CreateQueue",
            "DeleteQueue",
            "GetQueueAttributes",
            "GetQueueUrl",
            "ListQueueTags",
            "SetQueueAttributes",
            "TagQueue",
            "UntagQueue",
        ],
    ),
    (
        "AWS::SQS::QueueInlinePolicy",
        &["GetQueueAttributes", "GetQueueUrl", "SetQueueAttributes"],
    ),
    ("AWS::SQS::QueuePolicy", &["SetQueueAttributes"]),
    (
        "AWS::SSM::Parameter",
        &[
            "AddTagsToResource",
            "DeleteParameter",
            "GetParameter",
            "GetParameters",
            "ListTagsForResource",
            "PutParameter",
            "RemoveTagsFromResource",
        ],
    ),
    (
        "AWS::SecretsManager::ResourcePolicy",
        &[
            "DeleteResourcePolicy",
            "GetResourcePolicy",
            "PutResourcePolicy",
        ],
    ),
    (
        "AWS::SecretsManager::Secret",
        &[
            "CreateSecret",
            "DeleteSecret",
            "DescribeSecret",
            "GetSecretValue",
            "RemoveRegionsFromReplication",
            "TagResource",
            "UntagResource",
            "UpdateSecret",
        ],
    ),
    (
        "AWS::Shield::Protection",
        &[
            "AssociateHealthCheck",
            "CreateProtection",
            "DeleteProtection",
            "DescribeProtection",
            "DisassociateHealthCheck",
            "ListTagsForResource",
            "TagResource",
            "UntagResource",
        ],
    ),
    (
        "AWS::StepFunctions::Activity",
        &[
            "CreateActivity",
            "DeleteActivity",
            "DescribeActivity",
            "ListTagsForResource",
            "TagResource",
            "UntagResource",
        ],
    ),
    (
        "AWS::StepFunctions::StateMachine",
        &[
            "CreateStateMachine",
            "DeleteStateMachine",
            "DescribeStateMachine",
            "ListTagsForResource",
            "TagResource",
            "UntagResource",
            "UpdateStateMachine",
        ],
    ),
];

/// The operations of a service that show a policy no tags, neither of the request nor
/// of a resource.
pub const UNTAGGED: Table = &[
    ("cognito-identity", &["ListIdentityPools"]),
    ("cognito-idp", &["DescribeUserPoolDomain", "ListUserPools"]),
    ("dynamodb", &["DescribeImport", "ListTables"]),
    ("ecr", &["GetAuthorizationToken"]),
    (
        "events",
        &["ListEventBuses", "PutPermission", "RemovePermission"],
    ),
    ("kms", &["ListAliases", "ListKeys"]),
    (
        "logs",
        &[
            "DeleteIndexPolicy",
            "DeleteResourcePolicy",
            "DescribeIndexPolicies",
            "DescribeLogGroups",
            "DescribeResourcePolicies",
            "PutIndexPolicy",
            "PutResourcePolicy",
        ],
    ),
    (
        "route53",
        &[
            "AssociateVPCWithHostedZone",
            "CreateHostedZone",
            "CreateQueryLoggingConfig",
            "DeleteHostedZone",
            "DeleteQueryLoggingConfig",
            "DisassociateVPCFromHostedZone",
            "GetChange",
            "GetHostedZone",
            "ListHostedZones",
            "ListQueryLoggingConfigs",
            "UpdateHostedZoneComment",
        ],
    ),
    ("secretsmanager", &["GetRandomPassword", "ListSecrets"]),
    ("shield", &["ListProtections"]),
    ("sns", &["ListSubscriptions", "ListTopics"]),
    ("sqs", &["ListQueues"]),
    ("ssm", &["DescribeParameters"]),
    ("states", &["ListActivities", "ListStateMachines"]),
];

/// The operations with this verb that create a resource with tags. Any other one needs
/// a resource that exists and has no tags in its request.
pub const TAGGING_PUTS: [&str; 3] = ["PutCompositeAlarm", "PutMetricAlarm", "PutParameter"];

pub fn of(table: Table, name: &str) -> &'static [&'static str] {
    let found = table.iter().find(|(key, _)| *key == name);
    found.map_or(&[], |(_, operations)| operations)
}
