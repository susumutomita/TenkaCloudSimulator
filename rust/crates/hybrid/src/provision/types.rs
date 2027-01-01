//! The types of resources that the module knows, and those that it writes.

pub(super) const ROLE: &str = "AWS::IAM::Role";
pub(super) const FUNCTION: &str = "AWS::Lambda::Function";
pub(super) const POOL: &str = "AWS::Cognito::UserPool";
pub(super) const PROVIDER: &str = "AWS::Cognito::UserPoolIdentityProvider";
/// The emulator writes this resource itself after Tenka adapts its text.
pub(super) const BUCKET_POLICY: &str = "AWS::S3::BucketPolicy";
pub(super) const ORIGIN_IDENTITY: &str = "AWS::CloudFront::CloudFrontOriginAccessIdentity";
pub(super) const PERMISSION: &str = "AWS::Lambda::Permission";
pub(super) const URL: &str = "AWS::Lambda::Url";
pub(super) const STATE_MACHINE: &str = "AWS::StepFunctions::StateMachine";
pub(super) const WEB_ACL: &str = "AWS::WAFv2::WebACL";
pub(super) const LOGGING: &str = "AWS::WAFv2::LoggingConfiguration";
pub(super) const DISTRIBUTION: &str = "AWS::CloudFront::Distribution";
pub(super) const REST_API: &str = "AWS::ApiGateway::RestApi";
pub(super) const METHOD: &str = "AWS::ApiGateway::Method";
pub(super) const GATEWAY_DEPLOYMENT: &str = "AWS::ApiGateway::Deployment";
pub(super) const GATEWAY_STAGE: &str = "AWS::ApiGateway::Stage";
pub(super) const PIPELINE: &str = "AWS::CodePipeline::Pipeline";
pub(super) const RULE: &str = "AWS::CodeStarNotifications::NotificationRule";
pub(super) const PROJECT: &str = "AWS::CodeBuild::Project";
pub(super) const RECORD: &str = "AWS::Route53::RecordSet";
pub(super) const TABLE: &str = "AWS::DynamoDB::Table";
/// The resources that a web ACL can name. Their reference is `name|id|scope`.
pub(super) const WAF: [&str; 3] = [
    "AWS::WAFv2::IPSet",
    "AWS::WAFv2::RegexPatternSet",
    "AWS::WAFv2::RuleGroup",
];

/// A scalable target.
pub const TARGET_TYPE: &str = "AWS::ApplicationAutoScaling::ScalableTarget";
/// CDK's bucket deployment, which Tenka performs itself.
pub const DEPLOYMENT_TYPE: &str = "Custom::CDKBucketDeployment";
/// One part of a path of a REST API.
pub const PATH_TYPE: &str = "AWS::ApiGateway::Resource";

/// Applies a software token policy to a pool. The suffix ends its logical ID, after
/// the pool's own. The same holds for the other suffixes here.
pub const MFA_TYPE: &str = "Custom::TenkaUserPoolMfa";
pub const MFA_SUFFIX: &str = "TenkaMfa";
/// Applies the tags of a scalable target.
pub const TAGS_TYPE: &str = "Custom::TenkaScalableTargetTags";
pub const TAGS_SUFFIX: &str = "TenkaTags";
/// Knows the domain name of a distribution.
pub const DOMAIN_TYPE: &str = "Custom::TenkaDistributionDomain";
pub const DOMAIN_SUFFIX: &str = "TenkaDomain";
/// Knows the ID of a WAF resource. The emulator gives other resources of the stack
/// the whole reference in its place.
pub const WAF_ID_TYPE: &str = "Custom::TenkaWafId";
pub const WAF_ID_SUFFIX: &str = "TenkaId";
/// Changes the settings of a web ACL that the stack already has. The emulator refuses
/// every change of such a resource.
pub const WEB_ACL_SETTINGS_TYPE: &str = "Custom::TenkaWebAclSettings";
pub const WEB_ACL_SETTINGS_SUFFIX: &str = "TenkaSettings";
/// Changes the global secondary indexes of a table that the stack already has. The
/// emulator refuses every change of them.
pub const TABLE_INDEXES_TYPE: &str = "Custom::TenkaTableIndexes";
pub const TABLE_INDEXES_SUFFIX: &str = "TenkaIndexes";
/// Changes the responses of the methods that a REST API of the stack already has. The
/// emulator only adds them to a method that has none.
pub const METHOD_RESPONSES_TYPE: &str = "Custom::TenkaMethodResponses";
pub const METHOD_RESPONSES_SUFFIX: &str = "TenkaResponses";

/// Each of these takes the place of the resource of AWS. It has the same physical ID
/// and attributes.
pub const FUNCTION_URL_TYPE: &str = "Custom::TenkaFunctionUrl";
pub const WEB_ACL_LOGGING_TYPE: &str = "Custom::TenkaWebAclLogging";
pub const PIPELINE_TYPE: &str = "Custom::TenkaPipeline";
pub const NOTIFICATION_RULE_TYPE: &str = "Custom::TenkaNotificationRule";
pub const METHOD_TYPE: &str = "Custom::TenkaApiGatewayMethod";

/// The resource types that this module can prepare.
pub const TYPES: [&str; 21] = [
    ROLE,
    FUNCTION,
    POOL,
    PROVIDER,
    TARGET_TYPE,
    DEPLOYMENT_TYPE,
    BUCKET_POLICY,
    PERMISSION,
    STATE_MACHINE,
    URL,
    WEB_ACL,
    LOGGING,
    DISTRIBUTION,
    PATH_TYPE,
    METHOD,
    METHOD_RESPONSES_TYPE,
    PIPELINE,
    RULE,
    PROJECT,
    RECORD,
    TABLE,
];

/// The resources whose work an update without Tenka undoes, with the end of their
/// logical ID.
pub(super) const HELPERS: [(&str, &str); 4] = [
    (MFA_TYPE, MFA_SUFFIX),
    (WEB_ACL_SETTINGS_TYPE, WEB_ACL_SETTINGS_SUFFIX),
    (TABLE_INDEXES_TYPE, TABLE_INDEXES_SUFFIX),
    (METHOD_RESPONSES_TYPE, METHOD_RESPONSES_SUFFIX),
];

/// The types whose work an update can undo.
pub(super) const UNDOABLE: [&str; 5] = [
    MFA_TYPE,
    WEB_ACL_SETTINGS_TYPE,
    TABLE_INDEXES_TYPE,
    METHOD_RESPONSES_TYPE,
    DEPLOYMENT_TYPE,
];
