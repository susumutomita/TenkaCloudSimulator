//! Sets, changes and ends the logging of a web ACL through the WAF API of the emulator.
//! A web ACL has one logging configuration at most, and its ARN is the physical ID.
use super::{
    Channel, MadeLogging,
    asks::{StackAction, about},
    read::given,
    request::{Attributes, CustomRequest},
    web_acl::{Acl, INCOMPLETE},
};
use crate::{
    clock::Ctx,
    failure::EmulatorFailure,
    provision::{Fault, new_fault},
};
use anyhow::{Result, bail};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use std::time::Duration;

const READS: &str = "GetLoggingConfiguration";
const PUTS: &str = "PutLoggingConfiguration";
const ENDS: &str = "DeleteLoggingConfiguration";
const ACL: &str = "ResourceArn";
const PHYSICAL: &str = "PhysicalResourceId";
const NO_ACL: &str = "it is not the ARN of a web ACL in this Region";

/// The body of the WAF API without the fields that WAF sets.
#[derive(Clone, Debug, Default, PartialEq, Deserialize, Serialize)]
#[serde(default, rename_all = "PascalCase")]
struct Logging {
    resource_arn: String,
    #[serde(deserialize_with = "given")]
    log_destination_configs: Vec<String>,
    #[serde(deserialize_with = "given", skip_serializing_if = "Vec::is_empty")]
    redacted_fields: Vec<Value>,
    #[serde(skip_serializing_if = "Value::is_null")]
    logging_filter: Value,
}

impl Logging {
    fn stated(region: &str, request: &CustomRequest) -> Result<Self, Fault> {
        let wanted: Self = serde_json::from_str(&request.properties).map_err(|_| {
            let kind = "invalid properties of a logging configuration";
            new_fault(PUTS, "ResourceProperties", kind)
        })?;
        match Acl::parse(region, &wanted.resource_arn) {
            Some(_) => Ok(wanted),
            None => Err(new_fault(PUTS, ACL, NO_ACL)),
        }
    }

    /// What AWS asks the caller for, besides the WAF action, because the delivery of the
    /// logs changes the destination. The AWS Emulator does not ask for it.
    fn deliveries(&self) -> Result<Vec<StackAction>, Fault> {
        let mut actions = Vec::new();
        for destination in &self.log_destination_configs {
            let parts = destination.splitn(6, ':').collect::<Vec<_>>();
            let service = match parts.as_slice() {
                ["arn", _, service, _, _, _] => *service,
                _ => "",
            };
            let any = |name| StackAction::new(name, "*");
            match service {
                "logs" => actions.extend([
                    any("logs:CreateLogDelivery"),
                    any("logs:PutResourcePolicy"),
                    any("logs:DescribeResourcePolicies"),
                    any("logs:DescribeLogGroups"),
                ]),
                "s3" => {
                    let bucket = destination.split('/').next().unwrap_or_default();
                    actions.extend([
                        any("logs:CreateLogDelivery"),
                        StackAction::new("s3:PutBucketPolicy", bucket),
                        StackAction::new("s3:GetBucketPolicy", bucket),
                    ]);
                }
                "firehose" => {
                    let account = self.resource_arn.split(':').nth(4).unwrap_or_default();
                    let role = format!(
                        "arn:aws:iam::{account}:role/aws-service-role/wafv2.amazonaws.com/AWSServiceRoleForWAFV2Logging"
                    );
                    let links = StackAction::new("iam:CreateServiceLinkedRole", role);
                    actions.extend([
                        any("firehose:ListDeliveryStreams"),
                        links.stating("iam:awsservicename", "wafv2.amazonaws.com"),
                    ]);
                }
                _ => {
                    let kind = "a destination must be a log group, a bucket or a delivery stream";
                    return Err(new_fault(PUTS, "LogDestinationConfigs", kind));
                }
            }
        }
        Ok(actions)
    }
}

/// The error of WAF for a web ACL that does not exist or has no logging configuration.
fn unlogged(error: &anyhow::Error) -> bool {
    EmulatorFailure::of(error).is_some_and(|one| one.code == "WAFNonexistentItemException")
}

fn owner(request: &CustomRequest) -> String {
    format!("{}\n{}", request.stack, request.logical)
}

impl Channel {
    pub(super) fn web_acl_logging(
        &self,
        ctx: &Ctx,
        region: &str,
        request: &CustomRequest,
        physical: &mut String,
    ) -> Result<Attributes> {
        if request.deletes() {
            self.end_logging(ctx, region, request)?;
            return Ok(Attributes::new());
        }
        let (status, _) = self
            .asks(ctx, region, request)
            .map_err(|error| about(PUTS, "StackId", error))?;
        let wanted = Logging::stated(region, request)?;
        let arn = &wanted.resource_arn;
        self.unused_logging(ctx, region, request, arn)?;
        let present = self.present_logging(ctx, region, arn)?;
        // CloudFormation goes back to the web ACL that the resource had before the
        // update. Its logging ends only with a completed update.
        let owned = request.updates()
            && (request.physical == *arn
                || present.is_some() && status == "UPDATE_ROLLBACK_IN_PROGRESS");
        if present.is_some() && !owned {
            let kind = "the web ACL already has a logging configuration";
            bail!(new_fault(PUTS, ACL, kind));
        }
        // The rollback of a refused change finds the wanted one and needs no permission.
        if present.as_ref() != Some(&wanted) {
            let puts = StackAction::new("wafv2:PutLoggingConfiguration", arn);
            let actions = [vec![puts], wanted.deliveries()?].concat();
            self.allow_all(ctx, region, request, ACL, &actions)?;
            self.waf(ctx, region, PUTS, &json!({"LoggingConfiguration": wanted}))?;
            if !owned {
                let made = MadeLogging {
                    acl: arn.clone(),
                    sent: request.sent,
                };
                self.state().logged.insert(owner(request), made);
            }
        }
        physical.clone_from(arn);
        Ok(Attributes::from_iter([(
            "ManagedByFirewallManager".into(),
            "false".into(),
        )]))
    }

    fn unused_logging(
        &self,
        ctx: &Ctx,
        region: &str,
        request: &CustomRequest,
        arn: &str,
    ) -> Result<()> {
        let taken = "the logging configuration belongs to another resource of the stack";
        self.unused(ctx, region, request, arn, new_fault(PUTS, ACL, taken))
    }

    /// None if the web ACL has no logging configuration or does not exist.
    fn present_logging(&self, ctx: &Ctx, region: &str, arn: &str) -> Result<Option<Logging>> {
        let answer = match self.waf(ctx, region, READS, &json!({ACL: arn})) {
            Err(error) if unlogged(&error) => return Ok(None),
            answer => answer?,
        };
        let found = serde_json::from_value::<Logging>(answer["LoggingConfiguration"].clone());
        match found.ok().filter(|found| found.resource_arn == arn) {
            Some(found) => Ok(Some(found)),
            None => bail!(new_fault(READS, ACL, INCOMPLETE)),
        }
    }

    fn end_logging(&self, ctx: &Ctx, region: &str, request: &CustomRequest) -> Result<()> {
        let mut arn = request.physical.clone();
        if !arn.starts_with("arn:") {
            // The creation failed, or an update is undone: then the emulator sends a
            // name of its own.
            let created = self
                .created_logging(ctx, region, request)
                .map_err(|error| about(ENDS, PHYSICAL, error))?;
            match created {
                Some(created) => arn = created,
                None => return Ok(()),
            }
        }
        if Acl::parse(region, &arn).is_none() {
            bail!(new_fault(ENDS, PHYSICAL, NO_ACL));
        }
        self.asks(ctx, region, request)
            .map_err(|error| about(ENDS, "StackId", error))?;
        self.unused_logging(ctx, region, request, &arn)?;
        let Some(present) = self.present_logging(ctx, region, &arn)? else {
            return Ok(());
        };
        let mut actions = vec![StackAction::new("wafv2:DeleteLoggingConfiguration", &arn)];
        let mut destinations = present.log_destination_configs.iter();
        if destinations.any(|one| !one.starts_with("arn:aws:firehose:")) {
            actions.push(StackAction::new("logs:DeleteLogDelivery", "*"));
        }
        self.allow_all(ctx, region, request, PHYSICAL, &actions)?;
        match self.waf(ctx, region, ENDS, &json!({ACL: arn})) {
            Err(error) if !unlogged(&error) => Err(error),
            _ => Ok(()),
        }
    }

    /// The web ACL whose logging a stack configured for a resource since its caller's
    /// last change began. If the emulator has dropped events of the change, only this
    /// process can know. Equal settings prove nothing.
    fn created_logging(
        &self,
        ctx: &Ctx,
        region: &str,
        request: &CustomRequest,
    ) -> Result<Option<String>> {
        let (arn, complete) = self.created_arn(ctx, region, request)?;
        if complete || !arn.is_empty() {
            return Ok(Some(arn).filter(|arn| !arn.is_empty()));
        }
        let Ok(wanted) = Logging::stated(region, request) else {
            return Ok(None); // The creation was refused.
        };
        let made = self.state().logged.get(&owner(request)).cloned();
        if let Some(made) = made {
            let last = self.last_change(ctx, region, &request.stack)?;
            // An earlier change can have made it, and the resource keeps it.
            let new = last.start() < made.sent + Duration::from_millis(1);
            return Ok((new && made.acl == wanted.resource_arn).then_some(made.acl));
        }
        if self
            .present_logging(ctx, region, &wanted.resource_arn)?
            .as_ref()
            == Some(&wanted)
        {
            let kind = "it is unknown whether the stack made this logging configuration. Delete it if it did, or retain the resource";
            bail!(new_fault(ENDS, ACL, kind));
        }
        Ok(None)
    }
}
