//! The registered operations of AWS Config. Every read captures the recorded
//! resources and evaluates the rules first, as the reference does.
use super::{Context, Fault, management, queries, rules};
use tenka_sim_aws_catalog::{
    attach::{self, Attachment, Checked, Hook, Input, fault, plain, refuse},
    authorize::internal,
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    references::Result,
    value::Failure,
};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

pub(crate) const HOOKS: &[Attachment] = &[
    ("config.PutStoredQuery.check", Hook::Check(stored_query)),
    (
        "config.DeleteRetentionConfiguration.check",
        Hook::Check(retention),
    ),
    (
        "config.PutConfigurationRecorder.handle",
        Hook::Handle(serve),
    ),
    (
        "config.DescribeConfigurationRecorders.handle",
        Hook::Handle(serve),
    ),
    (
        "config.DescribeConfigurationRecorderStatus.handle",
        Hook::Handle(serve),
    ),
    (
        "config.StartConfigurationRecorder.handle",
        Hook::Handle(serve),
    ),
    (
        "config.StopConfigurationRecorder.handle",
        Hook::Handle(serve),
    ),
    (
        "config.DeleteConfigurationRecorder.handle",
        Hook::Handle(serve),
    ),
    ("config.PutDeliveryChannel.handle", Hook::Handle(serve)),
    (
        "config.DescribeDeliveryChannels.handle",
        Hook::Handle(serve),
    ),
    ("config.DeleteDeliveryChannel.handle", Hook::Handle(serve)),
    (
        "config.GetResourceConfigHistory.handle",
        Hook::Handle(serve),
    ),
    ("config.ListDiscoveredResources.handle", Hook::Handle(serve)),
    ("config.BatchGetResourceConfig.handle", Hook::Handle(serve)),
    ("config.PutConfigRule.handle", Hook::Handle(serve)),
    ("config.DescribeConfigRules.handle", Hook::Handle(serve)),
    ("config.DeleteConfigRule.handle", Hook::Handle(serve)),
    (
        "config.StartConfigRulesEvaluation.handle",
        Hook::Handle(serve),
    ),
    (
        "config.DescribeConfigRuleEvaluationStatus.handle",
        Hook::Handle(serve),
    ),
    (
        "config.DescribeComplianceByConfigRule.handle",
        Hook::Handle(serve),
    ),
    (
        "config.GetComplianceDetailsByConfigRule.handle",
        Hook::Handle(serve),
    ),
    (
        "config.GetComplianceDetailsByResource.handle",
        Hook::Handle(serve),
    ),
];

fn serve(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let id = attach::issue(q, "alnum:16")?;
    let operation = q.call.name;
    attach::plainly(
        q,
        input,
        |call| {
            let now = OffsetDateTime::parse(call.now, &Rfc3339).map_err(|_| Fault::Storage)?;
            let ctx = Context {
                region: call.region,
                account: call.account,
                now_ms: (now.unix_timestamp_nanos() / 1_000_000) as i64,
            };
            let (tx, op, input, allow) = (call.tx, call.operation, call.input, call.allow);
            match op {
                "PutConfigRule" | "DescribeConfigRules" | "DeleteConfigRule" => {
                    rules::definitions::execute(tx, &ctx, "aws", op, input, allow)
                }
                "GetResourceConfigHistory" => {
                    let mut input = input.clone();
                    for bound in ["earlierTime", "laterTime"] {
                        if let Some(time) = input.get_mut(bound)
                            && let Some(millis) = attach::millis(time)
                        {
                            *time = millis.into();
                        }
                    }
                    queries::execute(tx, &ctx, op, &input, allow, rules::evaluate)
                }
                "ListDiscoveredResources" | "BatchGetResourceConfig" => {
                    queries::execute(tx, &ctx, op, input, allow, rules::evaluate)
                }
                _ if op.contains("Recorder") || op.contains("DeliveryChannel") => {
                    management::execute(tx, &ctx, "aws", op, input, allow, || id)
                }
                _ => rules::execute(tx, &ctx, "aws", op, input, allow),
            }
        },
        |error| refusal(operation, &error),
    )
}

fn stored_query(input: &mut Fields) -> Checked {
    let given = plain(input).map_err(|_| internal())?;
    management::check_stored_query(&given).map_err(|_| {
        refuse(
            "ValidationException",
            "A new stored query needs QueryName and Expression.",
        )
    })
}

fn retention(input: &mut Fields) -> Checked {
    let given = plain(input).map_err(|_| internal())?;
    management::check_retention_name(&given).map_err(|_| {
        refuse(
            "NoSuchRetentionConfigurationException",
            "The only retention configuration is named default.",
        )
    })
}

fn refusal(operation: &str, error: &Fault) -> Option<Failure> {
    let missing = |code, message| fault("notfound", code, message);
    let limit = |code, message| fault("limit", code, message);
    Some(match error {
        Fault::Denied | Fault::Storage => return None,
        Fault::Invalid => refuse(
            "InvalidParameterValueException",
            "One or more parameters have a value that AWS Config does not accept together.",
        ),
        Fault::InvalidToken => fault(
            "token",
            "",
            "The specified next token is not valid for this operation, Region and filter.",
        ),
        Fault::InvalidTimeRange => refuse(
            "InvalidTimeRangeException",
            "The earlier time is not chronologically before the later time.",
        ),
        Fault::NotDiscovered => missing(
            "ResourceNotDiscoveredException",
            "The resource is unknown or has not been discovered.",
        ),
        Fault::NoSuchRule => missing(
            "NoSuchConfigRuleException",
            "The ConfigRule provided in the request is invalid. Please check the configRule name.",
        ),
        Fault::NoRecorder => missing(
            "NoAvailableConfigurationRecorderException",
            if operation == "PutConfigRule" {
                "Configuration recorder is not available to put a config rule."
            } else {
                "Configuration recorder is not available to put delivery channel."
            },
        ),
        Fault::NoSuchRetentionConfiguration => refuse(
            "NoSuchRetentionConfigurationException",
            "The only retention configuration is named default.",
        ),
        Fault::NoSuchRecorder => missing(
            "NoSuchConfigurationRecorderException",
            "Cannot find configuration recorder with the specified name.",
        ),
        Fault::InvalidRecorderName => refuse(
            "InvalidConfigurationRecorderNameException",
            "The prefix AWSConfigurationRecorderFor is reserved for service-linked configuration recorders.",
        ),
        Fault::InvalidRole => refuse(
            "InvalidRoleException",
            "The roleARN of the configuration recorder is null or empty.",
        ),
        Fault::InvalidRecordingGroup => refuse(
            "InvalidRecordingGroupException",
            "The recording group names a resource type twice or combines members that exclude each other.",
        ),
        Fault::UnmodifiableEntity => refuse(
            "UnmodifiableEntityException",
            "PutConfigurationRecorder cannot create a service-linked configuration recorder.",
        ),
        Fault::RecorderQuota => limit(
            "MaxNumberOfConfigurationRecordersExceededException",
            "This Region already has the one customer managed configuration recorder an account can create.",
        ),
        Fault::NoSuchBucket => refuse(
            "NoSuchBucketException",
            "Cannot find a S3 bucket with an empty bucket name.",
        ),
        Fault::NoChannel => missing(
            "NoAvailableDeliveryChannelException",
            "Delivery channel is not available to start configuration recorder.",
        ),
        Fault::NoSuchChannel => missing(
            "NoSuchDeliveryChannelException",
            "Cannot find delivery channel with specified name.",
        ),
        Fault::ChannelQuota => limit(
            "MaxNumberOfDeliveryChannelsExceededException",
            "This Region already has the one delivery channel an account can create.",
        ),
        Fault::ChannelInUse => fault(
            "dependents",
            "LastDeliveryChannelDeleteFailedException",
            "The delivery channel cannot be deleted while the configuration recorder is running.",
        ),
        Fault::RuleQuota => limit(
            "MaxNumberOfConfigRulesExceededException",
            "Failed to add the AWS Config rule because the account already contains the maximum number of 1000 rules.",
        ),
        Fault::MetadataLimit => limit("", "The local catalog metadata budget is exhausted."),
        Fault::LimitExceeded => limit(
            "LimitExceededException",
            "StartConfigRulesEvaluation can be called once per minute in a Region.",
        ),
        Fault::Unsupported => fault(
            "unsupported",
            "",
            "The simulator records continuously and evaluates recorded resources only; this member asks for something else.",
        ),
    })
}
