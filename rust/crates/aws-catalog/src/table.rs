//! Transactional implementation for services whose complete declarations
//! use the common resource lifecycle. Dedicated service hooks are registered
//! separately and must never fall through to a generic successful response.
use crate::{
    OperationKind, Route, Service, admit,
    attach::Hook,
    authorize::{Checks, Policy},
    dispatch::{Context, Executor, Fields},
    generate::{Entropy, Environment},
    list,
    lookup::Lookup,
    members::{self, text},
    prepare,
    project::Projection,
    raw::Fault,
    references::{self, Error, Result},
    remove,
    store::{
        self, Row,
        replay::{self, Intent, Replay},
        write,
    },
    tagging,
    value::{Canonical, Failure},
};
use http::Response;
use rusqlite::Connection;
use serde_json::Value;
use std::collections::{BTreeMap, BTreeSet};
use time::OffsetDateTime;
mod account;
mod amplify;
pub(crate) mod app_scaling;
mod appmesh;
pub(crate) mod appstream;
pub(crate) mod athena;
#[path = "checks/b2bi.rs"]
mod b2bi;
pub(crate) mod backup_defs;
mod change;
pub(crate) mod cloudmap;
pub(crate) mod detector_defs;
pub(crate) mod sitewise;
pub(crate) use change::{create, stored, unchanged};
#[path = "checks/events.rs"]
pub(crate) mod events;
#[path = "checks/events_pattern.rs"]
mod events_pattern;
pub(crate) mod inventory;
#[path = "checks/iotsitewise.rs"]
mod iotsitewise;
pub(crate) mod ivs;
pub(crate) mod ivschat;
#[path = "checks/lattice.rs"]
pub(crate) mod lattice;
#[path = "checks/mediaconnect.rs"]
pub(crate) mod mediaconnect;
#[path = "checks/mediaconvert.rs"]
pub(crate) mod mediaconvert;
#[path = "checks/medialive.rs"]
mod medialive;
#[path = "checks/mediatailor.rs"]
pub(crate) mod mediatailor;
pub(crate) mod mgn;
#[path = "checks/msk.rs"]
pub(crate) mod msk;
mod networkmanager;
pub(crate) mod odb;
mod profiler;
#[path = "checks/resiliencehub.rs"]
pub(crate) mod resiliencehub;
#[path = "checks/resource_groups.rs"]
mod resource_groups;
pub(crate) mod rtb;
pub(crate) mod schemas;
#[path = "checks/stepfunctions.rs"]
mod stepfunctions;
#[cfg(all(
    test,
    any(
        feature = "all-services",
        feature = "service-backup",
        feature = "service-frauddetector",
        feature = "service-textract",
        feature = "service-workspaces",
        feature = "service-compute-optimizer",
        feature = "service-lexv2-models",
        feature = "service-servicediscovery",
        feature = "service-application-autoscaling",
        feature = "service-iotsitewise",
        feature = "service-controltower",
        feature = "service-transfer",
        feature = "service-ds",
        feature = "service-managedblockchain",
        feature = "service-savingsplans",
        feature = "service-pcs",
        feature = "service-appstream",
        feature = "service-mgn",
        feature = "service-signer",
        feature = "service-nova-act",
        feature = "service-workspaces-web",
        feature = "service-connecthealth",
        feature = "service-sesv2",
        feature = "service-schemas",
        feature = "service-mediapackage-vod",
        feature = "service-mediatailor"
    )
))]
mod tests;
pub mod timestream;
pub(crate) use timestream::store_records as timestream_records;

type Input = BTreeMap<String, Canonical>;
type Audit<'a> = dyn FnMut(&Context<'_>, &Response<Vec<u8>>) + 'a;
pub struct Tables<'a> {
    pub rds: crate::rds::Runtime<'a>,
    pub quota: Option<&'a crate::quota::History>,
    pub objects: Option<&'a dyn crate::b2bi::Objects>,
    pub db: &'a Connection,
    pub account: &'a str,
    pub now: OffsetDateTime,
    pub entropy: &'a mut dyn Entropy,
    pub policy: &'a mut dyn Policy,
    pub audit: &'a mut Audit<'a>,
}

pub struct Hooks {
    pub check: &'static str,
    pub validate: fn(&Fields) -> std::result::Result<(), Failure>,
    pub record: &'static str,
    pub insert: fn(&http::Request<Vec<u8>>, &mut Row) -> bool,
}
impl Service {
    pub fn with_hooks(mut self, hooks: &'static Hooks) -> Self {
        self.hooks = Some(hooks);
        self
    }
}

pub(crate) type ResolveCheck = fn(&str, &Value) -> Option<Validator>;
type Validator = fn(&Fields) -> std::result::Result<(), Failure>;

// Admission and dispatch must resolve the same modeled callback. A validator
// alone cannot supply an insert hook or satisfy another operation's check.
fn validator(service: &Service, spec: &Value) -> Option<Validator> {
    let check = text(spec, "Check");
    let record = text(spec, "Record");
    let kind = text(spec, "Kind");
    if let Some(h) = service.hooks {
        return (kind == "create" && check == h.check && record == h.record).then_some(h.validate);
    }
    if account::handles(service, spec) {
        return Some(account::standalone);
    }
    if schemas::handles(service, spec) {
        return match text(spec, "Name") {
            "CreateRegistry" | "CreateSchema" => Some(schemas::names),
            "ListRegistries" => Some(schemas::scope),
            "TagResource" | "UntagResource" | "ListTagsForResource" => Some(schemas::taggable),
            _ => None,
        };
    }
    match (service.definition().model.as_str(), kind, check, record) {
        ("acm", "list", "acm.ListCertificates.check", "")
            if spec["Name"] == "ListCertificates" && spec["Resource"] == "certificate" =>
        {
            Some(list::certificates::check)
        }
        ("amplify", "create", _, "") if amplify::handles(service, text(spec, "Name"), spec) => {
            Some(amplify::validate)
        }
        ("bcm-data-exports", "create", "bcm-data-exports.CreateExport.check", "")
            if spec["Name"] == "CreateExport"
                && spec["Resource"] == "export"
                && spec["From"] == "Export"
                && spec["Merged"].is_null() =>
        {
            Some(crate::bcm_data_exports::create)
        }
        ("bcm-data-exports", "update", _, "")
            if crate::bcm_data_exports::handles_update(service, spec) =>
        {
            Some(crate::bcm_data_exports::update)
        }
        ("appmesh", _, _, "") => (service.input_check?)(text(spec, "Name"), spec),
        ("ivschat", _, _, "") if ivschat::handles(service, text(spec, "Name"), spec) => {
            Some(ivschat::validate)
        }
        ("networkmanager", _, _, "")
            if networkmanager::device_check(service, text(spec, "Name"), spec) =>
        {
            Some(networkmanager::validate)
        }
        ("vpc-lattice", "create", "vpc-lattice.CreateServiceNetwork.check", "")
            if spec["Name"] == "CreateServiceNetwork" && spec["Resource"] == "serviceNetwork" =>
        {
            Some(lattice::service_network)
        }
        ("mediaconnect", "create", "mediaconnect.CreateGateway.check", "")
            if spec["Name"] == "CreateGateway" && spec["Resource"] == "gateway" =>
        {
            Some(mediaconnect::gateway)
        }
        ("medialive", "tag", "medialive.CreateTags.check", "")
            if spec["Name"] == "CreateTags"
                && spec["Lookup"] == "ResourceArn"
                && spec.as_object().is_some_and(|m| m.len() == 4) =>
        {
            Some(medialive::tags)
        }
        ("medialive", "create", "medialive.CreateNetwork.check", "")
            if spec["Name"] == "CreateNetwork" && spec["Resource"] == "network" =>
        {
            Some(medialive::network)
        }
        ("iotsitewise", "create", "iotsitewise.CreateGateway.check", "")
            if spec["Name"] == "CreateGateway" && spec["Resource"] == "gateway" =>
        {
            Some(iotsitewise::gateway_platform)
        }
        ("mediatailor", "create", "mediatailor.CreateSourceLocation.check", "") => {
            Some(mediatailor::create)
        }
        ("mediatailor", "update", "mediatailor.UpdateSourceLocation.check", "") => {
            Some(mediatailor::source_location)
        }
        ("kinesisvideo", "create", "kinesisvideo.CreateStream.check", "")
            if spec["Name"] == "CreateStream" && spec["Resource"] == "stream" =>
        {
            Some(crate::kinesisvideo::stream)
        }
        ("kinesisvideo", "read", "kinesisvideo.DescribeStream.check", "")
            if spec["Name"] == "DescribeStream" && spec["Resource"] == "stream" =>
        {
            Some(crate::kinesisvideo::selector)
        }
        ("kinesisvideo", "update", "kinesisvideo.UpdateStream.check", "")
            if spec["Name"] == "UpdateStream"
                && spec["Resource"] == "stream"
                && spec["Token"] == "CurrentVersion" =>
        {
            Some(crate::kinesisvideo::selector)
        }
        ("kinesisvideo", "update", _, "")
            if crate::kinesisvideo::retention_spec("kinesisvideo", spec) =>
        {
            Some(crate::kinesisvideo::selector)
        }
        ("kinesisvideo", "create", "kinesisvideo.CreateSignalingChannel.check", "")
            if text(spec, "Name") == "CreateSignalingChannel"
                && text(spec, "Resource") == "channel" =>
        {
            Some(signaling_channel)
        }
        ("kafka", _, _, "") => msk::validator(spec),
        ("rtbfabric", _, _, "rtbfabric.CreateLink.record" | "rtbfabric.AcceptLink.record")
            if rtb::handles(service, spec)
                && matches!(text(spec, "Name"), "CreateLink" | "AcceptLink") =>
        {
            Some(rtb::no_masking)
        }
        ("timestream-write", "list", "timestream-write.ListTables.check", "")
            if spec["Name"] == "ListTables"
                && spec["Resource"] == "table"
                && spec["Parent"] == "DatabaseName" =>
        {
            Some(timestream::list_tables)
        }
        ("athena", "create", "athena.CreateWorkGroup.check", "")
            if spec["Name"] == "CreateWorkGroup" && spec["Resource"] == "workGroup" =>
        {
            Some(athena::workgroup)
        }
        ("athena", "create", "athena.CreateDataCatalog.check", "")
            if spec["Name"] == "CreateDataCatalog" && spec["Resource"] == "dataCatalog" =>
        {
            Some(athena::catalog)
        }
        ("athena", "update", "athena.UpdateDataCatalog.check", "")
            if spec["Name"] == "UpdateDataCatalog" && spec["Resource"] == "dataCatalog" =>
        {
            Some(athena::catalog)
        }
        ("odb", "create", "odb.CreateOdbNetwork.check", "")
            if spec["Name"] == "CreateOdbNetwork" && spec["Resource"] == "odbNetwork" =>
        {
            Some(odb::network)
        }
        ("odb", "update", "odb.UpdateOdbNetwork.check", "")
            if spec["Name"] == "UpdateOdbNetwork" && spec["Resource"] == "odbNetwork" =>
        {
            Some(odb::display_name)
        }
        ("odb", "create", "odb.CreateCloudExadataInfrastructure.check", "")
            if spec["Name"] == "CreateCloudExadataInfrastructure"
                && spec["Resource"] == "cloudExadataInfrastructure" =>
        {
            Some(odb::infrastructure)
        }
        ("resource-groups", _, _, "") => resource_groups::validator(service, spec),
        ("b2bi", "create", "b2bi.CreatePartnership.check", "")
            if spec["Name"] == "CreatePartnership" && spec["Resource"] == "partnership" =>
        {
            Some(b2bi::partnership_capabilities)
        }
        ("b2bi", "update", "b2bi.UpdatePartnership.check", "")
            if spec["Name"] == "UpdatePartnership"
                && spec["Resource"] == "partnership"
                && spec["Lookup"] == "partnershipId" =>
        {
            Some(b2bi::partnership_capabilities)
        }
        ("events", _, _, "") => events::validator(spec),
        ("resiliencehub", _, _, "") => resiliencehub::validator(spec),
        ("mediaconvert", "create" | "update", _, "")
            if mediaconvert::metadata(service, text(spec, "Name"), spec)
                && matches!(
                    text(spec, "Name"),
                    "CreatePreset" | "CreateJobTemplate" | "CreateQueue" | "UpdateQueue"
                ) =>
        {
            Some(mediaconvert::check)
        }
        ("ivs", _, _, "") => ivs::validator("ivs", spec),
        ("stepfunctions", "create", "stepfunctions.CreateStateMachine.check", "")
        | ("stepfunctions", "update", "stepfunctions.UpdateStateMachine.check", "") => {
            Some(stepfunctions::state_machine_definition)
        }
        ("appstream", "create", "appstream.CreateStack.check", "")
            if spec["Name"] == "CreateStack" && spec["Resource"] == "stack" =>
        {
            Some(appstream::tags)
        }
        (model, "tag", _, "") if appstream::tag_spec(model, spec) => Some(appstream::tags),
        ("rekognition", "create", "rekognition.CreateProject.check", "")
            if spec["Name"] == "CreateProject" && spec["Resource"] == "project" =>
        {
            Some(project_updates)
        }
        ("codecommit", "create", "codecommit.CreateRepository.check", "")
            if spec["Name"] == "CreateRepository" && spec["Resource"] == "repository" =>
        {
            Some(repository_name)
        }
        ("tnb", "create", "tnb.CreateSolFunctionPackage.check", "")
            if spec["Name"] == "CreateSolFunctionPackage"
                && spec["Resource"] == "functionPackage" =>
        {
            Some(package_tags)
        }
        ("tnb", "create", "tnb.CreateSolNetworkPackage.check", "")
            if spec["Name"] == "CreateSolNetworkPackage"
                && spec["Resource"] == "networkPackage" =>
        {
            Some(package_tags)
        }
        ("workspaces-web", "create", "workspaces-web.CreatePortal.check", "")
            if spec["Name"] == "CreatePortal" && spec["Resource"] == "portal" =>
        {
            Some(portal_create)
        }
        ("workspaces-web", "read", "workspaces-web.GetPortal.check", "")
            if spec["Name"] == "GetPortal"
                && spec["Resource"] == "portal"
                && spec["Lookup"] == "portalArn" =>
        {
            Some(portal_lookup)
        }
        ("workspaces-web", "update", "workspaces-web.UpdatePortal.check", "")
            if spec["Name"] == "UpdatePortal"
                && spec["Resource"] == "portal"
                && spec["Lookup"] == "portalArn" =>
        {
            Some(portal_lookup)
        }
        ("deadline", _, _, "") => crate::deadline::check(spec),
        ("mediapackage-vod", "create", "mediapackage-vod.CreatePackagingGroup.check", "")
            if spec["Name"] == "CreatePackagingGroup" && spec["Resource"] == "packagingGroup" =>
        {
            Some(crate::mediapackage_vod::group)
        }
        // Both MediaPackage APIs use mpTagCheck in the Go catalog.
        ("mediapackage", "tag", "mediapackage.TagResource.check", "")
            if spec["Name"] == "TagResource"
                && spec["Lookup"] == "ResourceArn"
                && spec.as_object().is_some_and(|m| m.len() == 4) =>
        {
            Some(crate::mediapackage_vod::tags)
        }
        (model, "tag", _, "") if crate::mediapackage_vod::tag_check(model, spec) => {
            Some(crate::mediapackage_vod::tags)
        }
        (m, "native", _, "") if crate::frauddetector::event::handles(m, spec) => {
            Some(crate::frauddetector::event::validate)
        }
        (m, "put", _, "") if crate::frauddetector::put_spec(m, spec) => {
            Some(crate::frauddetector::check_tags)
        }
        (m, "tag", _, "") if crate::frauddetector::tag_spec(m, spec) => {
            Some(crate::frauddetector::check_tags)
        }
        (m, "create" | "update", _, "") if crate::frauddetector::list_spec(m, spec) => {
            Some(crate::frauddetector::list)
        }
        ("frauddetector", "create", "frauddetector.CreateVariable.check", "")
            if spec["Resource"] == "variable" && spec["Name"] == "CreateVariable" =>
        {
            Some(crate::frauddetector::variable)
        }
        (m, "update", _, "") if crate::frauddetector::variable_update(m, spec) => {
            Some(crate::frauddetector::variable)
        }
        _ => None,
    }
}

// The common resource lifecycle validates the modeled pattern. Go also
// reserves the literal suffix used in clone URLs.
fn repository_name(fields: &Fields) -> std::result::Result<(), Failure> {
    if matches!(fields.get("repositoryName"),Some(crate::raw::Raw::String(name)) if name.ends_with(".git"))
    {
        return Err(Failure {
            fields: Fields::new(),
            fault: Fault::invalid("Repository names cannot end in .git."),
            code: Some("InvalidRepositoryNameException".into()),
        });
    }
    Ok(())
}

fn project_updates(fields: &Fields) -> std::result::Result<(), Failure> {
    if fields.contains_key("AutoUpdate")
        && !matches!(fields.get("Feature"), Some(crate::raw::Raw::String(feature)) if feature == "CONTENT_MODERATION")
    {
        return Err(Failure {
            fields: Fields::new(),
            fault: Fault::invalid("AutoUpdate applies only to CONTENT_MODERATION projects."),
            code: Some("InvalidParameterException".into()),
        });
    }
    Ok(())
}

// Empty package records only. Content and instance workflows have separate handlers.
pub(crate) const TNB_HOOKS: &[crate::attach::Attachment] = &[
    (
        "tnb.TagResource.check",
        Hook::Check(|fields| package_tags(fields)),
    ),
    (
        "tnb.UpdateSolFunctionPackage.merged",
        Hook::Merged(package_state),
    ),
    (
        "tnb.UpdateSolNetworkPackage.merged",
        Hook::Merged(package_state),
    ),
];

fn package_state(document: &mut Fields, supplied: &Fields) -> crate::attach::Checked {
    for (state, onboarding) in [
        ("operationalState", "onboardingState"),
        ("nsdOperationalState", "nsdOnboardingState"),
    ] {
        if crate::attach::text(supplied, state) == "ENABLED"
            && crate::attach::text(document, onboarding) != "ONBOARDED"
        {
            return Err(crate::attach::fault(
                "validation",
                "ValidationException",
                "Only a package with onboarded content can be enabled.",
            ));
        }
    }
    Ok(())
}

fn package_tags(fields: &Fields) -> std::result::Result<(), Failure> {
    use crate::raw::Raw;
    let invalid = |msg: &str| Failure {
        fields: Fields::new(),
        fault: Fault::invalid(msg),
        code: Some("ValidationException".into()),
    };
    if let Some(Raw::Object(tags)) = fields.get("tags") {
        for (key, value) in tags {
            if key.starts_with("aws:") || !(1..=128).contains(&key.chars().count()) {
                return Err(invalid(
                    "Tag keys have 1 to 128 characters and can't start with aws:.",
                ));
            }
            if key.chars().any(char::is_control)
                || matches!(value, Raw::String(text) if text.chars().any(char::is_control))
            {
                return Err(invalid("Tags can't contain control characters."));
            }
        }
    }
    Ok(())
}

fn portal_reserved_tags(fields: &Fields) -> std::result::Result<(), Failure> {
    use crate::raw::Raw;
    if let Some(Raw::Array(tags)) = fields.get("tags") {
        for tag in tags {
            if let Raw::Object(item) = tag
                && let Some(Raw::String(key)) = item.get("Key")
                && key.to_ascii_lowercase().starts_with("aws:")
            {
                return Err(Fault::invalid(format!(
                    "The tag key {key} uses the reserved prefix aws:."
                ))
                .into());
            }
        }
    }
    Ok(())
}

pub(crate) fn portal_tags(fields: &mut Fields) -> std::result::Result<(), Failure> {
    if !matches!(fields.get("resourceArn"), Some(crate::raw::Raw::String(arn)) if portal_arn(arn)) {
        return Err(crate::attach::fault(
            "unimplemented",
            "",
            "Only portal labels are supported.",
        ));
    }
    portal_reserved_tags(fields)?;
    fields.remove("clientToken");
    Ok(())
}

fn portal_create(fields: &Fields) -> std::result::Result<(), Failure> {
    portal_reserved_tags(fields)?;
    for member in ["customerManagedKey", "additionalEncryptionContext"] {
        if fields.contains_key(member) {
            return Err(Fault::invalid(format!("{member} is not supported: the simulator does not encrypt WorkSpaces Secure Browser data with customer managed keys.")).into());
        }
    }
    portal_metadata(fields)
}
fn portal_metadata(fields: &Fields) -> std::result::Result<(), Failure> {
    if fields.contains_key("authenticationType") {
        return Err(Fault {
            kind: "unimplemented".into(),
            message: "Portal authentication configuration is not supported.".into(),
        }
        .into());
    }
    Ok(())
}
fn portal_arn(arn: &str) -> bool {
    static ARN: std::sync::LazyLock<regex::Regex> = std::sync::LazyLock::new(|| {
        regex::Regex::new(r"\Aarn:aws:workspaces-web:[a-z0-9-]+:[0-9]{12}:portal/[0-9a-fA-F-]+\z")
            .unwrap()
    });
    ARN.is_match(arn)
}

pub(crate) fn portal_lookup(fields: &Fields) -> std::result::Result<(), Failure> {
    if !matches!(fields.get("portalArn"),Some(crate::raw::Raw::String(arn)) if portal_arn(arn)) {
        return Err(Failure {
            fields: Fields::new(),
            fault: Fault::invalid("portalArn must be a whole portal ARN."),
            code: Some("ValidationException".into()),
        });
    }
    portal_metadata(fields)
}

// The catalog supplies SINGLE_MASTER when ChannelType is omitted.
fn signaling_channel(fields: &Fields) -> std::result::Result<(), Failure> {
    if let Some(crate::raw::Raw::String(kind)) = fields.get("ChannelType")
        && kind != "SINGLE_MASTER"
    {
        return Err(Failure {
            fields: Fields::new(),
            fault: Fault::invalid("SINGLE_MASTER is the only supported channel type."),
            code: Some("InvalidArgumentException".into()),
        });
    }
    Ok(())
}

/// Services whose every operation is bound here, including the callbacks
/// that the generated declarations name. They need no per-operation test.
pub const COMPLETE: &[&str] = &[
    "rds",
    "b2bi",
    "elasticache",
    "memorydb",
    "service-quotas",
    "ecr",
    "emr-serverless",
    "chime-sdk-media-pipelines",
    "translate",
];

fn registered() -> &'static BTreeSet<String> {
    static SITES: std::sync::OnceLock<BTreeSet<String>> = std::sync::OnceLock::new();
    SITES.get_or_init(|| {
        let mut sites = crate::checks::sites().clone();
        sites.extend(crate::rds::input::SITES.iter().map(|s| s.to_string()));
        sites.extend(crate::memorydb::SITES.iter().map(|s| s.to_string()));
        sites.extend(crate::elasticache::SITES.iter().map(|s| s.to_string()));
        sites.insert("b2bi.StartTransformerJob.handle".to_owned());
        sites.insert("b2bi.GetTransformerJob.handle".to_owned());
        sites
    })
}

pub(crate) fn complete(service: &Service) -> bool {
    COMPLETE.contains(&service.definition().model.as_str())
        && service.missing(registered()).next().is_none()
}

/// Resolve the callbacks actually used by this operation. A callback attached
/// to an unrelated operation must not suppress this one.
pub fn supported(service: &Service, name: &str) -> bool {
    let Route::Declared { kind, spec } = service.route(name) else {
        return false;
    };
    let d = service.definition();
    if complete(service)
        || service.whole(name).is_some()
        || (kind == OperationKind::Table && service.handler(name, spec).is_some())
    {
        return true;
    }
    let schema_hook = schemas::handles(service, spec);
    let rtb_operation = rtb::handles(service, spec);
    let media = mediaconvert::metadata(service, name, spec);
    // Only the NFS file share workflow uses Storage Gateway ports.
    let gateway_metadata = d.model == "storagegateway"
        && matches!(
            (name, text(spec, "Kind")),
            ("CreateTapePool", "create")
                | ("DeleteTapePool", "delete")
                | ("ListTapePools", "list")
                | ("AddTagsToResource", "tag")
                | ("RemoveTagsFromResource", "untag")
                | ("ListTagsForResource", "list-tags")
        );
    let inventory = inventory::metadata(service, spec);
    if (!d.questions.is_empty() && !(inventory && d.model == "globalaccelerator"))
        || (d.resources.iter().any(|res| res.get("BuiltIn").is_some()) && !media)
        || (d.attributes.get("Preflight").is_some_and(|site| service.is_callback(site))
            && !media && !inventory)
        // The records of a keyspace do not depend on its CQL port.
        || (d.attributes.contains_key("Ports") && d.model != "keyspaces" && !gateway_metadata && !(inventory && d.model == "fsx"))
    {
        return false;
    }
    if d.model == "account" && spec["Resource"] == "account" {
        return account::handles(service, spec);
    }
    let odb_hook = odb::handles(service, spec);
    if kind == OperationKind::Handler && !rtb_operation && !schema_hook {
        return crate::deadline::jobs::handles(&d.model, name, spec)
            || crate::mediapackage_vod::handles(&d.model, name, spec)
            || ivs::channel_read(&d.model, name, spec)
            || (name == "PutEventType" && crate::frauddetector::event::handles(&d.model, spec))
            || timestream::writer(&d.model, spec)
            || (odb_hook && !spec["Handle"].is_null());
    }
    // A dedicated model without its operator configuration is not a
    // substitute for the registered implementation, even for reads.
    if d.model == "codeconnections" && service.hooks.is_none() {
        return false;
    }
    let history_check = athena::delete_hook(&d.model, spec);
    if kind == OperationKind::Hooks
        && !crate::mediapackagev2::handles(service, name, spec)
        && crate::frauddetector::dependency(&d.model, spec).is_none()
        && !(media && matches!(name, "DeleteQueue" | "UpdateQueue"))
        && !profiler::list(service, spec)
        && ivs::dependency(&d.model, spec).is_none()
        && !crate::ivs_realtime::handles(service, name, spec)
        && !crate::mediapackage_vod::group_delete(&d.model, spec)
        && !schema_hook
        && !odb_hook
        && !rtb_operation
        && ((!history_check && validator(service, spec).is_none())
            || spec.as_object().is_none_or(|fields| {
                fields.iter().any(|(key, v)| {
                    let handled = if history_check {
                        key == "CheckInUse"
                    } else {
                        matches!(key.as_str(), "Check" | "Record")
                    };
                    !handled
                        && !(key == "Merged" && crate::kinesisvideo::retention_spec(&d.model, spec))
                        && !(key == "Merged" && crate::deadline::merged(&d.model, spec))
                        && !(key == "Merged"
                            && crate::frauddetector::variable_update(&d.model, spec))
                        && service.is_callback(v)
                        && !(d.model == "events"
                            && key == "CheckDelete"
                            && events::delete_rule(spec))
                        && !(key == "CheckReplacement"
                            && resource_groups::replacement(service, spec))
                        && !(key == "Merged"
                            && crate::bcm_data_exports::handles_update(service, spec))
                })
            }))
    {
        return false;
    }
    let action = text(spec, "Kind");
    let model = d.model.as_str();
    let resource = text(spec, "Resource");
    if model == "kinesisvideo"
        && matches!(
            name,
            "CreateStream" | "DescribeStream" | "UpdateStream" | "UpdateDataRetention"
        )
        && validator(service, spec).is_none()
    {
        return false;
    }
    // Only these Migration Hub reads use ordinary catalog rows without
    // DryRun or the separate history and discovery tables.
    if model == "mgh"
        && !matches!(
            (name, action, resource),
            ("ListProgressUpdateStreams", "list", "progressUpdateStream")
                | ("DescribeMigrationTask", "read", "migrationTask")
        )
    {
        return false;
    }
    let labels = kind == OperationKind::Table && tagging::stored_labels(service, name, spec);
    // Lex checks dependent actions for bot descriptions and mutations. These
    // summaries depend only on the list target (the parent bot for aliases).
    let lex_list = model == "lexv2-models"
        && kind == OperationKind::Table
        && action == "list"
        && match (name, resource) {
            ("ListBots", "bot") => spec.as_object().is_some_and(|m| m.len() == 3),
            ("ListBotAliases", "botAlias") => {
                spec["Parent"] == "botId"
                    && spec["AuthorizeParent"] == true
                    && spec.as_object().is_some_and(|m| m.len() == 5)
            }
            _ => false,
        };
    // Go executeKind and the enclosing service workflows also contain
    // overrides that are not represented as generated callback fields.
    if matches!(model, "service-quotas" | "rds" | "dsql" | "auditmanager")
        || (model == "lexv2-models" && !lex_list && !labels)
        || matches!(
            (model, resource),
            ("bedrock", "foundationModel")
                | ("sesv2", "domainIdentity")
                | ("batch", "jobDefinition")
        )
        || matches!(
            (model, name),
            ("resource-groups", "ListGroupResources")
            // Discovery needs a working media transport, not a projected stream row.
            | ("kinesisvideo", "GetDataEndpoint")
            | ("sesv2", "TestRenderEmailTemplate")
            | (
                "firehose",
                "DescribeDeliveryStream" | "StartDeliveryStreamEncryption"
            )
            | (
                "billingconductor",
                "ListPricingPlans" | "ListBillingGroups" | "ListCustomLineItems"
            )
            | (
                "serverlessrepo",
                "CreateApplication" | "GetApplication" | "UpdateApplication"
            )
        )
    {
        return false;
    }
    if matches!(action, "tag" | "untag" | "list-tags") {
        // Tags can identify a row of any resource kind by ARN. Every
        // candidate must have complete visibility and ownership checks.
        return !d.resources.is_empty()
            && !matches!(
                model,
                "pcs" | "billingconductor" | "guardduty" | "fis" | "backup"
            )
            && (labels
                || d.resources.iter().all(|res| {
                    complete_but(service, res, "CheckCreate") || ivs::tag_target(service, res)
                }));
    }
    if !(matches!(action, "read" | "create" | "list" | "update" | "delete")
        // The reference declares a message as a put of its sender's identity.
        || (action == "put" && (model, name) != ("sesv2", "SendEmail")))
        || matches!(model, "pcs" | "servicediscovery")
        || (model == "acm"
            && match (name, action, resource) {
                ("ListCertificates", "list", "certificate") => validator(service, spec).is_none(),
                // Regional expiry preferences use ordinary singleton reads and puts.
                ("GetAccountConfiguration", "read", "accountConfiguration")
                | ("PutAccountConfiguration", "put", "accountConfiguration") => {
                    kind != OperationKind::Table
                }
                _ => true,
            })
        || (change::requires_workflow(model, action, resource, name)
            && !timestream::table_update(model, spec)
            && service.completion(name).is_none())
        || (action == "list" && (list::needs_override(model, resource) || model == "ec2"))
        || crate::lookup::needs_revision(model, resource)
        || (crate::project::hooks::view(model, resource, "", false).is_some()
            && !(media && resource == "queue")
            && !profiler::group(service, spec)
            && model != "redshift"
            && !(model == "acm-pca" && name == "ListCertificateAuthorities" && action == "list")
            && service.view(resource).is_none())
    {
        return false;
    }
    let mut pending = vec![resource];
    let mut seen = BTreeSet::new();
    while let Some(kind) = pending.pop() {
        if !seen.insert(kind) {
            continue;
        }
        let Some(res) = d.resources.iter().find(|res| text(res, "Kind") == kind) else {
            return false;
        };
        // These SageMaker and MediaLive reads project the persisted status. The missing
        // creation check belongs only to the target, never its references.
        let saved_status = kind == resource
            && matches!(
                (model, name, action, resource),
                ("medialive", "DescribeChannel", "read", "channel")
                    | ("medialive", "ListChannels", "list", "channel")
                    | ("sagemaker", "DescribeTrainingJob", "read", "trainingJob")
                    | ("sagemaker", "ListTrainingJobs", "list", "trainingJob")
                    | ("sagemaker", "DescribeEndpoint", "read", "endpoint")
                    | ("sagemaker", "ListEndpoints", "list", "endpoint")
            )
            && complete_but(service, res, "CheckCreate");
        // Deleting a stored model or configuration follows reverse references
        // to endpoints. It never constructs an endpoint or runs its create check.
        let endpoint_reference = model == "sagemaker"
            && action == "delete"
            && matches!(
                (name, resource),
                ("DeleteModel", "model") | ("DeleteEndpointConfig", "endpointConfig")
            )
            && kind == "endpoint"
            && res["CheckCreate"] == "sagemaker.Resources.endpoint.checkCreate"
            && complete_but(service, res, "CheckCreate");
        // These callbacks only construct new rows. The list still checks
        // every parent, reference and all remaining resource callbacks.
        let summary = action == "list"
            && kind == resource
            && match (model, name, kind) {
                ("entityresolution", "ListMatchingWorkflows", "matchingWorkflow") => {
                    spec.as_object().is_some_and(|m| m.len() == 3)
                }
                ("opensearchserverless", "ListCollections", "collection") => {
                    spec["ListRequiresWildcard"] == true
                        && matches!(service.attached(spec, "Keep"), Some(Hook::Keep(_)))
                }
                _ => false,
            }
            && matches!(
                service.attached(res, "ProjectResponse"),
                Some(Hook::Document(_))
            )
            && res["CheckCreate"] == format!("{model}.Resources.{kind}.checkCreate")
            && complete_but(service, res, "CheckCreate");
        let stored_list = summary
            || (lex_list
                && kind == "botAlias"
                && res["CheckCreate"] == "lexv2-models.Resources.botAlias.checkCreate"
                && complete_but(service, res, "CheckCreate"))
            || (model == "mwaa"
                && name == "ListEnvironments"
                && action == "list"
                && kind == "environment"
                && spec["ListValue"] == "Name"
                && spec.as_object().is_some_and(|m| m.len() == 4)
                && res["InitDocument"] == "mwaa.Resources.environment.initDocument"
                && complete_but(service, res, "InitDocument"));
        if !(ready(service, res)
            || saved_status
            || endpoint_reference
            || stored_list
            || (media && mediaconvert::queue_resource(service, res))
            // A summary of existing connections never generates an identifier.
            || (model == "interconnect" && name == "ListConnections" && action == "list"
                && kind == "connection" && res["Summary"] == "ConnectionSummary"
                && res["IDPrefix"] == "interconnect.Resources.connection.idPrefix"
                && complete_but(service,res,"IDPrefix"))
            || (inventory
                && model == "elementalinference"
                && complete_but(service, res, "InitDocument")))
            || (d.model == "serverlessrepo" && kind == "policy")
        {
            return false;
        }
        for key in ["Parent", "AlsoParent"] {
            if let Some(parent) = res[key].as_str().filter(|p| !p.is_empty()) {
                pending.push(parent);
            }
        }
        pending.extend(references::references(res).into_iter().map(|r| r.kind));
        if action == "delete" {
            for other in &d.resources {
                if other["Parent"] == kind
                    || other["AlsoParent"] == kind
                    || references::references(other).iter().any(|r| r.kind == kind)
                {
                    pending.push(text(other, "Kind"));
                }
            }
        }
    }
    true
}

fn ready(service: &Service, res: &Value) -> bool {
    complete_but(service, res, "")
}

/// Tags never create their target, so the check of a new row of a kind that
/// cannot be created yet does not stop the tags of the other kinds.
fn complete_but(service: &Service, res: &Value, unused: &str) -> bool {
    res.get("ParentService").is_none()
        && res.as_object().is_some_and(|fields| {
            fields.iter().all(|(key, v)| {
                key == unused
                    || !service.is_callback(v)
                    || (service.definition().model == "kafka" && msk::resource_hook(res, key))
                    || (key == "At" && rtb::link_clock(&service.definition().model, res))
                    || (key == "ProjectResponse"
                        && (schemas::projection(service, res) || odb::project(service, res)))
            })
        })
}

pub(crate) fn failure(error: Error) -> Failure {
    match error {
        Error::Modeled(f) => f,
        Error::Store(store::Error::Fault(f)) => f.into(),
        Error::Store(store::Error::Modeled(fault, code)) => Failure {
            fault,
            code: Some(code.into()),
            fields: Fields::new(),
        },
        Error::Store(store::Error::Stale) => Fault {
            kind: "conflict".into(),
            message: "The resource changed concurrently; read it again before retrying.".into(),
        }
        .into(),
        Error::Store(_) => Fault {
            kind: "internal".into(),
            message: "Simulator catalog state operation failed.".into(),
        }
        .into(),
    }
}
impl Executor for Tables<'_> {
    fn available(&self, service: &Service, name: &str) -> bool {
        supported(service, name)
    }

    fn execute(
        &mut self,
        call: &Context<'_>,
        mut input: Input,
        decision: &mut Option<String>,
    ) -> Option<std::result::Result<Fields, Failure>> {
        if !supported(call.service, call.name) {
            return None;
        }
        let mut fields = match input
            .iter()
            .map(|(k, v)| Ok((k.clone(), v.stored()?)))
            .collect::<std::result::Result<Fields, Fault>>()
        {
            Ok(v) => v,
            Err(e) => return Some(Err(e.into())),
        };
        if let Err(e) = members::check_account(call.service, &fields, self.account) {
            return Some(Err(e.into()));
        }
        // MSK tag operations validate the ARN at the tagging entry point.
        let tag_check = call.service.definition().model == "kafka"
            && matches!(text(call.spec, "Kind"), "tag" | "untag" | "list-tags");
        if call.service.definition().model == "deadline" {
            crate::deadline::defaults(call.name, &mut fields);
        }
        if complete(call.service) {
            if let Some(site) = call.spec["Check"].as_str()
                && let Err(err) = crate::checks::apply(site, &mut fields)
            {
                return Some(Err(err));
            }
            if matches!(
                call.service.definition().model.as_str(),
                "elasticache" | "rds"
            ) && call.spec["Kind"] == "list"
            {
                crate::elasticache::checks::list_input(&mut input, &fields);
            }
        } else if call.service.whole(call.name).is_some() {
            // The function of the operation checks the request itself.
        } else if call.service.attached(call.spec, "Check").is_some() {
            if let Err(err) = call.service.checked(call.spec, &mut fields, self.now) {
                return Some(Err(err));
            }
            // Bind the cursor to the normalized filter, as for omitted ScheduleType.
            if call.spec["Check"] == "mediatailor.ListPrefetchSchedules.check"
                && !fields.contains_key("ScheduleType")
            {
                input.remove("ScheduleType");
            }
        } else if crate::ivs_realtime::handles(call.service, call.name, call.spec) {
            // The tagging entry point runs the check for TagResource.
            if call.spec["Kind"] == "create"
                && let Err(e) = crate::ivs_realtime::create(call.name, &fields)
            {
                return Some(Err(e.into()));
            }
        } else if profiler::list(call.service, call.spec) {
            // Like Go profilingList, always return names and descriptions together.
            fields.remove("includeDescription");
            // The list cursor is bound to the same normalized input as in Go.
            input.remove("includeDescription");
        } else if !tag_check
            && !text(call.spec, "Check").is_empty()
            && !(call.name == "TagResource" && ivschat::handles(call.service, call.name, call.spec))
        {
            let validate = if crate::mediapackagev2::handles(call.service, call.name, call.spec) {
                crate::mediapackagev2::validate
            } else {
                validator(call.service, call.spec)?
            };
            if let Err(e) = validate(&fields) {
                return Some(Err(e));
            }
        }
        if crate::frauddetector::list_spec(&call.service.definition().model, call.spec) {
            fields.remove("elements");
            fields.remove("updateMode");
        }
        if call.spec["Kind"] == "create"
            && mediaconvert::metadata(call.service, call.name, call.spec)
        {
            fields.remove("Tags");
        }
        let mut auth = Checks::new(call, &fields, self.account, self.policy);
        let mut env = Environment {
            region: &call.region,
            account: self.account,
            principal: call.principal,
            // The reference truncates the clock of every request.
            now: crate::rds::clock(self.now),
            entropy: self.entropy,
        };
        let mut q = Lookup {
            rds: self.rds,
            db: self.db,
            call,
            input: &fields,
            env: &mut env,
            auth: &mut auth,
            owner: None,
            ancestor: None,
        };
        let result = match (call.service.definition().model.as_str(), call.name) {
            ("service-quotas", _) => self
                .quota
                .ok_or(Error::Store(store::Error::Invalid("missing quota history")))
                .and_then(|history| history.serve(&mut q)),
            ("b2bi", "StartTransformerJob" | "GetTransformerJob") => {
                crate::b2bi::run(&mut q, self.objects)
            }
            _ => run(&mut q, &input),
        }
        .map_err(|e| {
            let mut err = crate::elasticache::fault(call, failure(e));
            if call.service.definition().model == "vpc-lattice"
                && call.name == "CreateServiceNetwork"
            {
                lattice::create_details(&fields, &mut err);
            } else if call.service.definition().model == "vpc-lattice"
                && call.name == "TagResource"
                && err.fault.kind == "notfound"
                && err.fields.is_empty()
                && let Some(crate::raw::Raw::String(arn)) = fields.get("resourceArn")
            {
                lattice::missing_tag_details(arn, self.account, &mut err);
            }
            if call.service.definition().model == "odb" {
                odb::details(&q, err)
            } else {
                err
            }
        });
        *decision = auth.decision;
        Some(result)
    }
    fn audit(&mut self, call: &Context<'_>, reply: &Response<Vec<u8>>) {
        (self.audit)(call, reply);
    }
}

fn run(q: &mut Lookup<'_, '_, '_, '_>, input: &Input) -> Result<Fields> {
    let call = q.call;
    let media = mediaconvert::metadata(call.service, call.name, call.spec);
    if media {
        mediaconvert::provide_default(q)?;
    }
    if let Some(Hook::Preflight(run)) = call
        .service
        .definition()
        .attributes
        .get("Preflight")
        .and_then(|site| call.service.attached.get(site.as_str()?).copied())
    {
        run(q)?;
    }
    if call.service.definition().model == "appsync" && call.spec["Resource"] == "dataSource" {
        crate::inventory::appsync::preflight(q)?;
    }
    if call.service.definition().model == "appsync" && call.name == "TagResource" {
        inventory::appsync_tags(q.input)?;
    }
    q.auth.pass_roles()?;
    if call.spec["Resource"] == "account" && account::handles(call.service, call.spec) {
        return account::profile(q);
    }
    if crate::deadline::jobs::handles(&call.service.definition().model, call.name, call.spec) {
        return crate::deadline::jobs::run(q, input);
    }
    if crate::mediapackage_vod::handles(&call.service.definition().model, call.name, call.spec) {
        return crate::mediapackage_vod::run(q);
    }
    if timestream::writer(&call.service.definition().model, call.spec) {
        return timestream::write(q);
    }
    if odb::handles(call.service, call.spec) && !call.spec["Handle"].is_null() {
        return odb::run(q, input);
    }
    if crate::frauddetector::event::handles(&call.service.definition().model, call.spec) {
        return crate::frauddetector::event::put(q);
    }
    let mut counts = mediaconvert::Counts(q.db);
    let mut status = profiler::Status(q.db);
    let mut empty = ();
    if ivs::channel_read(&call.service.definition().model, call.name, call.spec) {
        return ivs::run(q, input);
    }
    let mut cache = crate::elasticache::CacheView::new(q.env.now, q.input);
    let mut rds = crate::rds::view::DatabaseView {
        db: q.db,
        now: q.env.now,
    };
    let mut cluster = crate::redshift::ClusterView(q.env.now);
    let mut views = crate::attach::Views(q.db, q.env.now);
    let mut out = Projection {
        call,
        hooks: if media {
            &mut counts
        } else if profiler::group(call.service, call.spec) {
            &mut status
        } else if call.service.definition().model == "elasticache" {
            &mut cache
        } else if call.service.definition().model == "rds" {
            &mut rds
        } else if call.service.definition().model == "redshift" {
            &mut cluster
        } else if call.service.view(text(call.spec, "Resource")).is_some() {
            &mut views
        } else {
            &mut empty
        },
    };
    if let Some(Hook::Handle(run)) = call.service.handler(call.name, call.spec) {
        return run(q, input, &mut out);
    }
    if call.service.definition().model == "memorydb" && call.spec["Handle"].is_string() {
        return crate::memorydb::handle(q, &mut out);
    }
    match call.spec["Handle"].as_str() {
        Some("rds.DescribeEvents.handle") => return crate::rds::events::run(q),
        Some(
            "rds.DescribeDBParameters.handle"
            | "rds.ModifyDBParameterGroup.handle"
            | "rds.ResetDBParameterGroup.handle",
        ) => return crate::rds::parameters::run(q),
        Some("rds.StopDBCluster.handle" | "rds.StartDBCluster.handle") => {
            return crate::rds::control::start_stop(q, &mut out);
        }
        Some("elasticache.CreateSnapshot.handle") => {
            return crate::elasticache::snapshots::create(q, &mut out);
        }
        Some(
            "elasticache.DeleteCacheCluster.handle" | "elasticache.DeleteReplicationGroup.handle",
        ) => return crate::elasticache::snapshots::delete(q, &mut out),
        _ => {}
    }
    generic(q, input, &mut out)
}

/// What the declaration alone says, also for a function that only adds to it.
pub(crate) fn generic(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    out: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let call = q.call;
    let kind = text(call.spec, "Kind");
    if matches!(kind, "tag" | "untag" | "list-tags") {
        if call.spec["Check"].is_string() {
            return tagging::checked(q, out);
        }
        return tagging::run(q, out);
    }
    let res = call
        .service
        .definition()
        .resources
        .iter()
        .find(|r| r["Kind"] == call.spec["Resource"])
        .ok_or(store::Error::Invalid("unbound resource"))?;
    match kind {
        "read" => {
            let versioned =
                schemas::handles(call.service, call.spec) && call.name == "DescribeSchema";
            let mut consumed = BTreeSet::new();
            if versioned {
                consumed.insert("SchemaVersion".to_owned());
            }
            members::reject_unconsumed(call.service, call.spec, q.input, &consumed)
                .map_err(Failure::from)?;
            let (mut row, _) = q.lookup(res)?;
            if versioned {
                schemas::describe(q, &mut row)?;
            }
            if call.service.definition().model == "resource-groups" && call.name == "GetGroupQuery"
            {
                resource_groups::require_query(&row.document)?;
            }
            let mut output = out.output(&row)?;
            if rtb::handles(call.service, call.spec) {
                rtb::counts(q.db, &row, &mut output)?;
            }
            Ok(output)
        }
        "list" => list::run(q, res, input, out),
        "put" if account::handles(call.service, call.spec) => account::put_alternate(q, res),
        "put" if crate::frauddetector::put_spec(&call.service.definition().model, call.spec) => {
            crate::frauddetector::put(q, res)
        }
        "put" => change::put(q, res, input, out),
        "create" => change::create(q, res, input, out),
        "update" => change::update(q, res, input, out),
        "delete" if call.spec["Handle"] == "rds.DeleteDBCluster.handle" => {
            crate::rds::control::delete_cluster(q, res, out)
        }
        "delete" => remove::run(q, res, out),
        _ => Err(Failure::from(Fault {
            kind: "unimplemented".into(),
            message: format!(
                "The simulator does not implement {} {}.",
                call.service.definition().title,
                call.name
            ),
        })
        .into()),
    }
}
