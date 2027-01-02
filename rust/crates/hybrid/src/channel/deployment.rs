//! One bucket deployment with the operator's access to the emulator. Every step first
//! asks whether the role of the function that the template named may do it.
mod bucket;
mod files;
mod invalidation;

use super::{
    Channel,
    asks::{FOREIGN, about},
    request::{Attributes, CustomRequest},
};
use crate::{
    clock::Ctx,
    emulator::{Emulator, dot_segment},
    failure::publicly,
    gate::Gate,
    ports::{Policies, Principal},
    provision::{
        self,
        deployment::{BucketDeployment, parse_bucket_deployment, parse_old_destination},
        new_fault,
    },
};
use anyhow::{Error, Result, anyhow, bail};
use regex::Regex;
use serde_json::Value;
use sha2::{Digest, Sha256};
use std::sync::LazyLock;
use tenka_sim_rules::aws::s3::valid_name as valid_bucket;
use time::OffsetDateTime;

const DEPLOYS: &str = "BucketDeployment";
const UNSUPPORTED_KEY: &str = "a key with a dot segment is not supported";
/// CloudFront gets every request here.
const CLOUDFRONT_REGION: &str = "us-east-1";

static FUNCTION: LazyLock<Regex> =
    LazyLock::new(|| Regex::new("^[a-zA-Z0-9_-]{1,64}$").expect("the pattern is valid"));

/// Begins the physical ID of a deployment whose creation succeeded. If the creation
/// stored a file, the ID ends with a digest of the place. After a creation that failed,
/// the deployment has its logical ID and nothing to do when it ends. CloudFormation
/// keeps the ID when this process ends, and the properties of a request can name a
/// place that a failed change never reached. So only the ID says where a deployment may
/// remove files.
///
/// An update and its rollback return the ID that they got. With another ID, the AWS
/// Emulator could not roll the stack back when a later resource fails. So the place of
/// the creation stays the only one.
const WRITTEN: &str = "aws.cdk.s3deployment.";

struct Deployment<'a> {
    wanted: BucketDeployment,
    emulator: &'a Emulator,
    policies: &'a dyn Policies,
    region: &'a str,
    /// The role that the function had when the work began.
    role: Principal,
    /// Of everybody who stores or removes files.
    copying: &'a Gate,
    /// The stack is not in a rollback.
    forward: bool,
    /// A file from this time on, at a place that the deployment leaves, is not its own.
    since: OffsetDateTime,
}

/// A place whose files a request should remove. If they stay, `stay` says why.
struct Left {
    place: BucketDeployment,
    stay: Option<&'static str>,
}

fn parse(properties: &[u8]) -> Result<BucketDeployment> {
    let wanted = parse_bucket_deployment(properties).map_err(told)?;
    let fault =
        |field: &'static str, kind: &'static str| Err(new_fault(DEPLOYS, field, kind).into());
    if !valid_bucket(&wanted.destination_bucket_name) {
        return fault("DestinationBucketName", "invalid bucket name");
    }
    if !wanted
        .source_bucket_names
        .iter()
        .all(|name| valid_bucket(name))
    {
        return fault("SourceBucketNames", "invalid bucket name");
    }
    let known = |b: u8| b.is_ascii_alphanumeric() || matches!(b, b'_' | b'-');
    if !wanted.distribution_id.bytes().all(known) {
        return fault("DistributionId", "invalid distribution ID");
    }
    Ok(wanted)
}

/// Only a fault is public.
fn told(error: provision::Error) -> Error {
    match error {
        provision::Error::Fault(fault) => fault.into(),
        provision::Error::Within(_, inner) => told(*inner),
        other => anyhow!("{other}"),
    }
}

/// Lets the passes over many files end with the work.
fn alive(ctx: &Ctx) -> impl Fn() -> provision::Result<()> + '_ {
    || {
        ctx.check()
            .map_err(|ended| provision::Error::Text(ended.to_string()))
    }
}

fn place_suffix(place: &BucketDeployment) -> String {
    let digest = Sha256::digest(place.place().as_bytes());
    let text: String = digest[..16].iter().map(|b| format!("{b:02x}")).collect();
    format!(".{text}")
}

/// Where the files were before an update.
fn former_place(request: &CustomRequest) -> Result<BucketDeployment> {
    let old = parse_old_destination(request.old.as_bytes()).map_err(told)?;
    if !valid_bucket(&old.destination_bucket_name) {
        bail!(new_fault(
            DEPLOYS,
            "OldResourceProperties",
            "invalid bucket name"
        ));
    }
    Ok(old)
}

/// Says why the files of a deployment stay. It names no property: the value can come
/// from a parameter that nobody may see.
#[expect(
    clippy::disallowed_macros,
    reason = "the operator reads it in the output of the program"
)]
fn keeps_files(request: &CustomRequest, reason: &str) {
    let (logical, stack) = (&request.logical, &request.stack);
    eprintln!(
        "The bucket deployment {logical:?} of the stack {stack:?} removes no file from the place that it leaves, because {reason}."
    );
}

impl Channel {
    pub(super) fn bucket_deployment(
        &self,
        ctx: &Ctx,
        region: &str,
        request: &CustomRequest,
        physical: &mut String,
    ) -> Result<Attributes> {
        if request.deletes() && !request.physical.starts_with(WRITTEN) {
            // Its properties can be invalid.
            keeps_files(request, "its creation failed");
            return Ok(Attributes::new());
        }
        let wanted = parse(request.properties.as_bytes())?;
        let name = wanted.tenka_function.name.clone();
        if !FUNCTION.is_match(&name) {
            return Err(about(DEPLOYS, "TenkaFunction", FOREIGN));
        }
        let (status, since) = self
            .asks(ctx, region, request)
            .map_err(|error| about(DEPLOYS, "StackId", error))?;
        let fault = |operation: &'static str, kind: &'static str| {
            new_fault(operation, "TenkaFunction", kind)
        };
        let function = self
            .stack_function(ctx, region, &request.stack, &name)
            .map_err(|error| {
                let kind = "the function cannot be read or does not belong to the stack";
                publicly(fault("GetFunction", kind), error)
            })?
            .unwrap_or_default();
        if function.role.is_empty() {
            let kind = "the function has no role or does not exist";
            bail!(fault("GetFunction", kind));
        }
        let role = self
            .policies
            .principal(ctx, region, &function.role, &name)
            .map_err(|error| {
                let kind = "the permissions of the role of the function cannot be read";
                publicly(fault("GetRole", kind), error)
            })?;
        let work = Deployment {
            emulator: &self.emulator,
            policies: self.policies.as_ref(),
            region,
            role,
            copying: &self.copying,
            forward: !status.contains("ROLLBACK"),
            // A list of Amazon S3 counts whole seconds.
            since: since.replace_nanosecond(0)?,
            wanted,
        };
        if !request.deletes() {
            // Only the text of the versions is still unknown.
            let written = work.written_id(request, true);
            let id = match request.physical.as_str() {
                "" => &written,
                physical => physical,
            };
            let versions = vec![String::new(); work.wanted.source_object_keys.len()];
            request.success(id, work.data(&versions)).fit()?;
        }
        work.run(ctx, request, physical).map_err(|error| {
            if ctx.ended() {
                new_fault(DEPLOYS, "", "the work did not finish in time").into()
            } else {
                error
            }
        })
    }
}

impl Deployment<'_> {
    fn written_id(&self, request: &CustomRequest, stored: bool) -> String {
        let mut id = format!("{WRITTEN}{}", request.id);
        if stored {
            id += &place_suffix(&self.wanted);
        }
        id
    }

    /// Names a new physical ID only for a creation that succeeded.
    fn run(
        mut self,
        ctx: &Ctx,
        request: &CustomRequest,
        physical: &mut String,
    ) -> Result<Attributes> {
        let left = self.leaves(request)?;
        if request.deletes() {
            self.vacate(ctx, request, left)?;
            self.invalidate(ctx, request)?;
            return Ok(Attributes::new());
        }
        if self.returns(request) {
            self.wanted.prune = false;
        }
        let uploaded = self.replace(ctx)?;
        let mut versions = Vec::new();
        if self.wanted.output_object_version_ids {
            versions = self.versions(ctx, &uploaded)?;
        }
        let complete = if request.creates() {
            self.written_id(request, !uploaded.is_empty())
        } else {
            request.physical.clone()
        };
        // The files at the old place go last. If anything fails before, the stack goes
        // back to them.
        let data = self.data(&versions);
        request.success(&complete, data.clone()).fit()?;
        self.invalidate(ctx, request)?;
        self.vacate(ctx, request, left)?;
        *physical = complete;
        Ok(data)
    }

    /// What Fn::GetAtt can read.
    fn data(&self, versions: &[String]) -> Attributes {
        let wanted = &self.wanted;
        let mut data = Attributes::new();
        if let Some(arn) = wanted.bucket_arn() {
            let arn = serde_json::from_str(&arn).unwrap_or(Value::Null);
            data.insert("DestinationBucketArn".into(), arn);
        }
        // A list makes Fn::GetAtt work even when the template asked for no keys.
        let keys = if wanted.output_object_keys {
            Value::from(wanted.source_object_keys.clone())
        } else {
            Value::Array(Vec::new())
        };
        data.insert("SourceObjectKeys".into(), keys);
        if wanted.output_object_version_ids {
            data.insert("SourceObjectVersionIds".into(), versions.to_vec().into());
        }
        data
    }

    /// The place whose files this request should remove, or none.
    fn leaves(&self, request: &CustomRequest) -> Result<Option<Left>> {
        if self.wanted.retain_on_delete || request.creates() {
            return Ok(None);
        }
        let here = self.wanted.place();
        let left = if request.updates() {
            former_place(request)
        } else {
            Ok(self.wanted.clone())
        };
        let there = left.as_ref().map(BucketDeployment::place).ok();
        if request.updates() && there.as_ref() == Some(&here) {
            return Ok(None);
        }
        if !self.forward {
            // The old properties are the ones that failed. They can name no place.
            let stay = Some("the stack rolls back");
            return Ok(left.ok().map(|place| Left { place, stay }));
        }
        let place = left?;
        let there = place.place();
        let id = request.physical.as_str();
        let stay = if request.updates() && (there.starts_with(&here) || here.starts_with(&there)) {
            Some("the new place overlaps it")
        } else if !id.starts_with(WRITTEN) || !id.ends_with(&place_suffix(&place)) {
            Some("the creation of the deployment stored no file there")
        } else {
            None
        };
        Ok(Some(Left { place, stay }))
    }

    /// Whether a rollback goes to a place that the failed update left. The deployment
    /// stores all of its files there again. Any other file can come from a deployment
    /// that used the place since.
    fn returns(&self, request: &CustomRequest) -> bool {
        request.updates()
            && !self.forward
            && former_place(request).map_or(true, |failed| failed.place() != self.wanted.place())
    }

    /// Asks the emulator's IAM whether the function's role may perform `action` on every
    /// resource. The session of a function has the function's name. `field` names the
    /// property that the resources come from.
    fn allowed(
        &self,
        ctx: &Ctx,
        action: &'static str,
        field: &'static str,
        resources: &[String],
    ) -> Result<()> {
        if resources.iter().any(|resource| dot_segment(resource)) {
            bail!(new_fault(action, field, UNSUPPORTED_KEY));
        }
        let region = if action.starts_with("cloudfront:") {
            CLOUDFRONT_REGION
        } else {
            self.region
        };
        let role = "the role of the function";
        self.policies
            .permit(ctx, region, &self.role, role, action, field, resources)
    }
}
