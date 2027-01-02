//! Functions of one service, attached to the sites that its generated
//! declaration names. An operation is served only when every site that it
//! uses has its function, so a missing one is a refusal and never a success
//! without the check.
use crate::{
    Service,
    authorize::Checks,
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    raw::{Fault, Raw},
    references::{Error, Result},
    store::Row,
    value::{Canonical, Failure},
};
use anyhow::{Context as _, ensure};
use rusqlite::{Connection, Transaction};
use serde_json::Value;
use std::collections::BTreeMap;
use time::OffsetDateTime;

pub use crate::authorize::internal;
pub use tenka_sim_rules::aws::cloudwatch::AlarmObservation;

pub type Input = BTreeMap<String, Canonical>;
pub type Checked = std::result::Result<(), Failure>;

#[derive(Clone, Copy)]
pub enum Hook {
    /// The whole operation after its check and the roles it passes.
    Handle(fn(&mut Lookup<'_, '_, '_, '_>, &Input, &mut Projection<'_, '_>) -> Result<Fields>),
    /// The request before any read. It may complete or drop members.
    Check(fn(&mut Fields) -> Checked),
    /// The same, with the code that the service gives its refusals.
    Listed(
        fn(&mut Fields) -> std::result::Result<(), Fault>,
        Option<&'static str>,
    ),
    /// The same, for a check that needs the clock of the request.
    Timed(fn(&mut Fields, OffsetDateTime) -> Checked),
    /// The request before the roles it passes, with the database at hand.
    Preflight(fn(&mut Lookup<'_, '_, '_, '_>) -> Result<()>),
    /// The found row and its parent, after authorization.
    Guard(fn(&mut Lookup<'_, '_, '_, '_>, &Row, Option<&Row>) -> Result<()>),
    /// The document before the request and the one with its members.
    Patch(fn(&Fields, &mut Fields) -> Checked),
    /// The changed document and the members of the request.
    Merged(fn(&mut Fields, &Fields) -> Checked),
    /// The stored document and the one that replaces it.
    Replacement(fn(&Fields, &Fields) -> Checked),
    /// The stored row and the one that replaces it, in the transaction.
    Update(fn(&mut Lookup<'_, '_, '_, '_>, &Transaction<'_>, &Row, &Row) -> Result<()>),
    /// The same, for a check that also completes the new row.
    Amend(fn(&mut Lookup<'_, '_, '_, '_>, &Transaction<'_>, &Row, &mut Row) -> Result<()>),
    /// The row in the transaction that inserts, changes or removes it.
    Stored(fn(&mut Lookup<'_, '_, '_, '_>, &Transaction<'_>, &mut Row) -> Result<()>),
    /// The row that refers and the one it refers to.
    Reference(fn(&Row, &Row) -> Checked),
    /// Whether a list keeps this document.
    Keep(fn(&Input, &Fields) -> bool),
    /// The ARN to ask IAM about in place of the row's own.
    Target(fn(&Checks<'_>, &str) -> String),
    /// Every ARN to ask IAM about.
    Targets(fn(&Checks<'_>) -> Vec<String>),
    /// The document as it is at this time.
    At(fn(&mut Fields, OffsetDateTime)),
    /// The document of a new row, or of a reply.
    Document(fn(&mut Fields)),
    /// Whether a row that is still stored is over for its callers.
    Gone(fn(&mut Lookup<'_, '_, '_, '_>, &Row) -> Result<bool>),
    /// What an answer shows of a row besides its document. Its site is the
    /// kind itself, such as `apprunner.Resources.autoScalingConfiguration`.
    View(fn(&Viewed<'_>, &mut Fields) -> Checked),
    /// The records of a kind that no operation creates, in place of its rows.
    /// A record of a single Region names it in the member `$region`.
    Supplied(fn(&Operator) -> std::result::Result<Vec<Fields>, Failure>),
}

/// A generated site such as `polly.PutLexicon.handle`. A bare
/// `bedrock.GetFoundationModel` names an operation that the reference serves
/// by a function of its own without declaring one. With `Stored` it names a
/// creation that the reference completes outside its declaration.
pub type Attachment = (&'static str, Hook);

/// A row that an answer shows.
pub struct Viewed<'a> {
    pub db: &'a Connection,
    pub row: &'a Row,
    pub now: OffsetDateTime,
    /// `read`, `list` or the kind of change that answers with the row.
    pub answer: &'a str,
}

pub(crate) struct Views<'a>(pub &'a Connection, pub OffsetDateTime);
impl crate::project::Hooks for Views<'_> {
    fn decorate(
        &mut self,
        _: crate::project::View,
        call: &crate::dispatch::Context<'_>,
        res: &Value,
        row: &Row,
        _: &str,
        document: &mut Fields,
    ) -> Checked {
        let Some(view) = call.service.view(crate::members::text(res, "Kind")) else {
            return Err(crate::authorize::internal());
        };
        let viewed = Viewed {
            db: self.0,
            row,
            now: self.1,
            answer: crate::members::text(call.spec, "Kind"),
        };
        view(&viewed, document)
    }
}

fn fits(hook: Hook, key: &str) -> bool {
    match hook {
        Hook::Handle(_) => key == "handle",
        Hook::Check(_) | Hook::Listed(..) | Hook::Timed(_) => key == "check",
        Hook::Preflight(_) => key == "preflight",
        Hook::Guard(_) => key == "guard",
        Hook::Patch(_) => key == "patch",
        Hook::Merged(_) => key == "merged",
        Hook::Replacement(_) => key == "checkReplacement",
        Hook::Update(_) | Hook::Amend(_) => key == "checkUpdate",
        Hook::Stored(_) => matches!(key, "checkCreate" | "checkDelete" | "checkInUse" | "record"),
        Hook::Reference(_) => key == "checkRef",
        Hook::Keep(_) => key == "keep",
        Hook::Target(_) => key == "authorizeResource",
        Hook::Targets(_) => key == "authorizeEach",
        Hook::At(_) => key == "at",
        Hook::Document(_) => matches!(key, "initDocument" | "projectResponse"),
        Hook::Gone(_) => key == "gone",
        Hook::View(_) => false,
        Hook::Supplied(_) => key == "supplied",
    }
}

impl Service {
    /// Refuse a name that the declaration does not have, so a renamed or
    /// mistyped site stops the program at its start.
    pub fn attach(mut self, hooks: &[Attachment]) -> anyhow::Result<Self> {
        let model = self.definition().model.clone();
        for &(site, hook) in hooks {
            let (owner, key) = site
                .rsplit_once('.')
                .context("a site without its service")?;
            let own = owner == model
                && self.declares(key)
                && matches!(hook, Hook::Handle(_) | Hook::Stored(_));
            let own = own
                || (matches!(hook, Hook::View(_))
                    && owner.strip_suffix(".Resources") == Some(model.as_str())
                    && self
                        .definition()
                        .resources
                        .iter()
                        .any(|res| res["Kind"] == key));
            ensure!(
                own || (self.is_site(site) && fits(hook, key)),
                "{model} has no function site {site} of this kind"
            );
            ensure!(
                self.attached.insert(site, hook).is_none(),
                "two functions for {site}"
            );
        }
        self.settle();
        Ok(self)
    }

    pub(crate) fn attached(&self, spec: &Value, key: &str) -> Option<Hook> {
        self.attached.get(spec[key].as_str()?).copied()
    }

    /// Run the attached check of the operation. False when it has none.
    pub(crate) fn checked(
        &self,
        spec: &Value,
        fields: &mut Fields,
        now: OffsetDateTime,
    ) -> std::result::Result<bool, Failure> {
        match self.attached(spec, "Check") {
            Some(Hook::Check(check)) => check(fields)?,
            Some(Hook::Timed(check)) => check(fields, now)?,
            Some(Hook::Listed(check, code)) => check(fields).map_err(|fault| Failure {
                fault,
                code: code.map(String::from),
                fields: Fields::new(),
            })?,
            _ => return Ok(false),
        }
        Ok(true)
    }

    /// The function that serves the whole operation, if it has one.
    pub(crate) fn handler(&self, name: &str, spec: &Value) -> Option<Hook> {
        self.whole(name).or_else(|| self.attached(spec, "Handle"))
    }

    /// The function that serves the operation in place of everything that its
    /// declaration names.
    pub(crate) fn whole(&self, name: &str) -> Option<Hook> {
        if self.attached.is_empty() {
            return None;
        }
        self.bare(name)
            .filter(|hook| matches!(hook, Hook::Handle(_)))
    }

    /// The function that completes a new row in the transaction that inserts it.
    pub(crate) fn completion(&self, name: &str) -> Option<Hook> {
        self.bare(name)
            .filter(|hook| matches!(hook, Hook::Stored(_)))
    }

    /// What the answers show of a row of this kind besides its document.
    pub(crate) fn view(&self, kind: &str) -> Option<fn(&Viewed<'_>, &mut Fields) -> Checked> {
        let own = format!("{}.Resources.{kind}", self.definition().model);
        match self.attached.get(own.as_str()) {
            Some(Hook::View(view)) => Some(*view),
            _ => None,
        }
    }

    fn bare(&self, name: &str) -> Option<Hook> {
        let own = format!("{}.{name}", self.definition().model);
        self.attached.get(own.as_str()).copied()
    }
}

const DIRECTORY: &[Attachment] = &[
    ("ds.AddTagsToResource", Hook::Handle(generic)),
    ("ds.RemoveTagsFromResource", Hook::Handle(generic)),
    (
        "ds.ListTagsForResource",
        Hook::Handle(|q, input, out| {
            // directoryPreflight treats Limit=0 as omitted on both directory lists.
            if input.get("Limit") == Some(&Canonical::Integer(0)) {
                let mut fields = q.input.clone();
                fields.remove("Limit");
                return Ok(out.list_tags(&crate::tagging::tagged(q)?, &fields)?);
            }
            generic(q, input, out)
        }),
    ),
    // For a directory tag the resolved row already names the directory itself.
    (
        "ds.AddTagsToResource.authorizeResource",
        Hook::Target(|_, arn| arn.to_owned()),
    ),
    (
        "ds.RemoveTagsFromResource.authorizeResource",
        Hook::Target(|_, arn| arn.to_owned()),
    ),
    (
        "ds.ListTagsForResource.authorizeResource",
        Hook::Target(|_, arn| arn.to_owned()),
    ),
    (
        "ds.DescribeDirectories",
        Hook::Handle(|q, input, out| {
            if matches!(q.input.get("DirectoryIds"), Some(Raw::Array(ids)) if ids.is_empty()) {
                return Err(Failure::from(Fault::invalid(
                    "DirectoryIds must not be an empty list.",
                ))
                .into());
            }
            // Directory Service treats zero as an omitted page size.
            if input.get("Limit") == Some(&Canonical::Integer(0)) {
                let mut normalized = input.clone();
                normalized.remove("Limit");
                return generic(q, &normalized, out);
            }
            generic(q, input, out)
        }),
    ),
];

/// The functions of the services that live in this crate.
pub(crate) fn own(model: &str) -> Vec<Attachment> {
    let mut hooks = crate::checks::attached(model);
    match model {
        "application-autoscaling" => hooks.extend_from_slice(crate::table::app_scaling::HOOKS),
        "iotsitewise" => hooks.extend_from_slice(crate::table::sitewise::HOOKS),
        "backup" => hooks.extend_from_slice(crate::table::backup_defs::HOOKS),
        "frauddetector" => hooks.extend_from_slice(crate::table::detector_defs::HOOKS),
        "acm" => hooks.extend([
            (
                "acm.DescribeCertificate",
                Hook::Handle(crate::list::certificates::describe),
            ),
            (
                "acm.RemoveTagsFromCertificate.handle",
                Hook::Handle(crate::tagging::remove_certificate_tags),
            ),
        ]),
        "acm-pca" => hooks.extend([
            (
                "acm-pca.DescribeCertificateAuthority",
                Hook::Handle(crate::list::certificates::describe),
            ),
            (
                "acm-pca.UntagCertificateAuthority.handle",
                Hook::Handle(crate::tagging::remove_certificate_tags),
            ),
        ]),
        "location" => {
            hooks.extend_from_slice(crate::table::inventory::LOCATION);
            hooks.extend_from_slice(crate::inventory::geofence::HOOKS);
        }
        "appconfig" => hooks.extend_from_slice(crate::inventory::environments::HOOKS),
        "gamelift" => hooks.extend_from_slice(crate::inventory::games::SERVERS),
        "gameliftstreams" => hooks.extend_from_slice(crate::inventory::games::STREAMS),
        "devicefarm" => hooks.extend_from_slice(crate::inventory::pools::HOOKS),
        "chime-sdk-meetings" => hooks.extend_from_slice(crate::inventory::meetings::HOOKS),
        "license-manager" => hooks.extend_from_slice(crate::inventory::license::HOOKS),
        "datazone" => {
            hooks.extend_from_slice(crate::inventory::assets::HOOKS);
            hooks.push((
                "datazone.DeleteProject.checkInUse",
                Hook::Stored(crate::checks::project_unused),
            ));
            hooks.push((
                "datazone.UpdateDomain.check",
                Hook::Check(|fields| {
                    if fields.keys().any(|key| {
                        !matches!(
                            key.as_str(),
                            "identifier" | "name" | "description" | "clientToken"
                        )
                    }) {
                        return Err(fault(
                            "unimplemented",
                            "",
                            "Only the domain name and description can be updated locally.",
                        ));
                    }
                    Ok(())
                }),
            ));
        }
        "codecommit" => hooks.extend_from_slice(crate::inventory::branches::HOOKS),
        "codedeploy" => hooks.extend_from_slice(crate::inventory::deployment_configs::HOOKS),
        "codeguru-reviewer" => {
            hooks.push((
                "codeguru-reviewer.ListRepositoryAssociations.keep",
                Hook::Keep(crate::checks::association_matches),
            ));
            hooks.push(("codeguru-reviewer.TagResource", Hook::Handle(generic)));
            hooks.push(("codeguru-reviewer.UntagResource", Hook::Handle(generic)));
            hooks.push(("codeguru-reviewer.ListTagsForResource", Hook::Handle(generic)));
        }
        "appstream" => hooks.extend_from_slice(crate::table::appstream::HOOKS),
        "tnb" => hooks.extend_from_slice(crate::table::TNB_HOOKS),
        "bedrock" => hooks.extend_from_slice(crate::bedrock::HOOKS),
        "codeartifact" => {
            hooks.extend_from_slice(crate::codeartifact::HOOKS);
            hooks.extend_from_slice(crate::inventory::packages::HOOKS);
        }
        "arc-zonal-shift" => hooks.push((
            "arc-zonal-shift.ListZonalShifts.handle",
            Hook::Handle(crate::table::inventory::recovery::shifts),
        )),
        "route53-recovery-cluster" => {
            hooks.extend_from_slice(crate::table::inventory::recovery::HOOKS)
        }
        "workspaces" => hooks.extend_from_slice(crate::table::inventory::bundles::HOOKS),
        "compute-optimizer" => hooks.extend([
            ("compute-optimizer.GetEnrollmentStatus.handle", Hook::Handle(crate::table::inventory::enrollment)),
            ("compute-optimizer.UpdateEnrollmentStatus.check", Hook::Check(crate::table::inventory::check_enrollment)),
            ("compute-optimizer.UpdateEnrollmentStatus.handle", Hook::Handle(crate::table::inventory::update_enrollment)),
        ]),
        "workspaces-instances" => {
            hooks.extend_from_slice(crate::table::inventory::workspaces::HOOKS)
        }
        "xray" => hooks.extend_from_slice(crate::inventory::sampling::HOOKS),
        "grafana" => hooks.extend_from_slice(crate::inventory::dashboard::HOOKS),
        "elasticbeanstalk" => hooks.extend_from_slice(crate::inventory::applications::HOOKS),
        "clouddirectory" => hooks.extend_from_slice(crate::inventory::facets::HOOKS),
        "cleanrooms" => hooks.extend_from_slice(crate::inventory::configured_tables::HOOKS),
        "appsync" => hooks.extend_from_slice(crate::inventory::appsync::HOOKS),
        "opensearch" => hooks.extend_from_slice(crate::inventory::opensearch::HOOKS),
        "connect" => hooks.extend_from_slice(crate::connect::HOOKS),
        "servicediscovery" => hooks.extend_from_slice(crate::table::cloudmap::HOOKS),
        "controltower" => hooks.extend_from_slice(crate::controltower::HOOKS),
        "ds" => hooks.extend_from_slice(DIRECTORY),
        "pcs" => hooks.extend_from_slice(crate::pcs::HOOKS),
        "signer" => hooks.extend([
            ("signer.GetSigningProfile", Hook::Handle(generic)),
            ("signer.ListSigningProfiles", Hook::Handle(generic)),
            ("signer.ListTagsForResource", Hook::Handle(generic)),
        ]),
        "workspaces-web" => hooks.extend([
            ("workspaces-web.TagResource.check", Hook::Check(crate::table::portal_tags)),
            ("workspaces-web.DeletePortal", Hook::Handle(|q, input, out| {
                crate::table::portal_lookup(q.input)?;
                generic(q, input, out)
            })),
        ]),
        "lexv2-models" => hooks.extend_from_slice(crate::table::inventory::lex_versions::HOOKS),
        "nova-act" => hooks.extend([
            ("nova-act.CreateWorkflowDefinition", Hook::Handle(|q, input, out| {
                if q.input.contains_key("exportConfig") {
                    return Err(fault("validation", "ValidationException", "exportConfig: no workflow data exists that the simulator could export to Amazon S3.").into());
                }
                generic(q, input, out).map_err(|error| {
                    let mut failure = refusal(error);
                    if failure.fault.kind == "conflict" && failure.fields.is_empty() {
                        failure.fields.insert("resourceType".into(), Raw::String("workflowDefinition".into()));
                        failure.fields.insert("resourceId".into(), Raw::String(text(q.input, "name").into()));
                    }
                    failure.into()
                })
            })),
            ("nova-act.DeleteWorkflowDefinition", Hook::Handle(generic)),
            ("nova-act.GetWorkflowDefinition", Hook::Handle(generic)),
            ("nova-act.ListWorkflowDefinitions", Hook::Handle(generic)),
        ]),
        "connecthealth" => hooks.extend_from_slice(crate::inventory::settings::HEALTH),
        "appfabric" => hooks.extend_from_slice(crate::inventory::settings::BUNDLES),
        "groundstation" => hooks.extend_from_slice(crate::inventory::settings::STATION),
        "savingsplans" => hooks.extend_from_slice(crate::catalog_labels::PLANS),
        "managedblockchain" => hooks.extend_from_slice(crate::managedblockchain::HOOKS),
        // Only stored metadata. No reads of servers, live ports or workflow steps.
        "transfer" => hooks.extend([
            (
                "transfer.CreateProfile",
                Hook::Handle(|q, input, out| {
                    if text(q.input, "As2Id").contains([' ', '\t', '\n', '\r']) {
                        return Err(Failure::from(Fault::invalid(
                            "The As2Id cannot include spaces.",
                        ))
                        .into());
                    }
                    generic(q, input, out)
                }),
            ),
            ("transfer.UpdateProfile", Hook::Handle(generic)),
            ("transfer.DeleteProfile", Hook::Handle(generic)),
            ("transfer.ListProfiles", Hook::Handle(generic)),
            ("transfer.DescribeProfile", Hook::Handle(generic)),
            ("transfer.ListWorkflows", Hook::Handle(generic)),
            (
                "transfer.ListTagsForResource",
                Hook::Handle(|q, input, out| {
                    if text(q.input, "Arn")
                        .split(':')
                        .nth(5)
                        .is_some_and(|s| s.starts_with("access/"))
                    {
                        return Err(Failure::from(Fault::invalid(
                            "Accesses have no ARN and cannot be tagged.",
                        ))
                        .into());
                    }
                    generic(q, input, out)
                }),
            ),
        ]),
        "comprehendmedical" => hooks.extend_from_slice(crate::table::inventory::jobs::HOOKS),
        "efs" => hooks.extend_from_slice(crate::checks::storage::EFS_TAGS),
        "notifications" => hooks.extend_from_slice(crate::table::inventory::notifications::HOOKS),
        "datasync" => hooks.extend_from_slice(crate::table::inventory::datasync::HOOKS),
        "fsx" => hooks.extend_from_slice(crate::table::inventory::fsx::HOOKS),
        "elementalinference" => {
            hooks.extend_from_slice(crate::table::inventory::ELEMENTAL);
            hooks.extend_from_slice(crate::table::inventory::questions::HOOKS);
        }
        "eks" => {
            for key in [
                "eks.ListClusters.handle",
                "eks.ListFargateProfiles.handle",
                "eks.ListNodegroups.handle",
            ] {
                hooks.push((key, Hook::Handle(crate::table::inventory::clusters)));
            }
        }
        "forecast" => hooks.extend_from_slice(crate::forecast::HOOKS),
        "scheduler" => hooks.extend_from_slice(crate::inventory::GROUPS),
        "mgh" => hooks.extend_from_slice(crate::inventory::MIGRATION),
        "discovery" => hooks.extend_from_slice(crate::inventory::DISCOVERY),
        "mgn" => hooks.extend_from_slice(crate::table::mgn::HOOKS),
        "network-firewall" => hooks.extend([
            ("network-firewall.ListFirewalls.handle",Hook::Handle(crate::inventory::firewalls)),
            ("network-firewall.ListFirewallPolicies",Hook::Handle(generic)),
            ("network-firewall.ListTLSInspectionConfigurations",Hook::Handle(generic)),
            ("network-firewall.ListRuleGroups",Hook::Handle(|q,input,out|{q.call.service.checked(q.call.spec,&mut q.input.clone(),q.env.now)?;generic(q,input,out)})),
            ("network-firewall.ListRuleGroups.check",Hook::Check(|input|{
                if text(input,"Scope")=="MANAGED"{
                    return Err(fault("validation","InvalidRequestException","AWS managed rule groups are not supported by the simulator."))
                }
                Ok(())
            })),
            ("network-firewall.TagResource",Hook::Handle(|q,input,out|{q.call.service.checked(q.call.spec,&mut q.input.clone(),q.env.now)?;generic(q,input,out)})),
            ("network-firewall.TagResource.check",Hook::Check(|input|{
                if let Some(Raw::Array(tags))=input.get("Tags")
                    && tags.iter().any(|v|matches!(v,Raw::Object(tag) if text(tag,"Key").to_ascii_lowercase().starts_with("aws:"))){
                    return Err(fault("validation","InvalidRequestException","Tag keys must not start with aws:, which is reserved for AWS use."))
                }
                Ok(())
            })),
            ("network-firewall.UntagResource",Hook::Handle(generic)),
            ("network-firewall.ListTagsForResource",Hook::Handle(generic)),
        ]),
        "neptune-graph" => hooks.extend_from_slice(crate::inventory::GRAPHS),
        "launch-wizard" => hooks.extend_from_slice(crate::inventory::DEPLOYMENTS),
        "datapipeline" => hooks.extend_from_slice(crate::inventory::PIPELINES),
        "devops-guru" => hooks.extend_from_slice(crate::inventory::COLLECTIONS),
        "cloudsearch" => hooks.extend_from_slice(crate::inventory::INDEX_FIELDS),
        "kinesisanalyticsv2" => hooks.extend_from_slice(crate::kinesisanalyticsv2::HOOKS),
        "mediaconnect" => hooks.extend_from_slice(crate::table::mediaconnect::HOOKS),
        "mediatailor" => hooks.extend_from_slice(crate::table::mediatailor::HOOKS),
        "personalize" => hooks.extend_from_slice(crate::personalize::HOOKS),
        "resiliencehub" => {
            hooks.extend_from_slice(crate::table::resiliencehub::HOOKS);
            hooks.extend_from_slice(crate::inventory::versions::HOOKS);
        }
        "vpc-lattice" => hooks.push((
            "vpc-lattice.TagResource.check",
            Hook::Check(|fields| crate::table::lattice::validate_text(fields)),
        )),
        "resource-explorer-2" => hooks.extend_from_slice(crate::resource_explorer::HOOKS),
        "storagegateway" => {
            hooks.extend_from_slice(crate::checks::storage::READS);
            hooks.extend_from_slice(crate::checks::storage::CACHE);
            hooks.push((
                "storagegateway.DeleteTapePool.checkDelete",
                Hook::Stored(crate::checks::storage::unused_pool),
            ));
            hooks.push((
                "storagegateway.AddTagsToResource.check",
                Hook::Check(crate::checks::storage::add_tags),
            ));
        }
        "security-ir" => hooks.extend_from_slice(crate::security_ir::HOOKS),
        "opensearchserverless" => hooks.extend_from_slice(crate::tagging::COLLECTION_CHECKS),
        "redshift" => hooks.extend(
            crate::redshift::CHECKS
                .iter()
                .map(|&(site, check)| (site, Hook::Check(check))),
        ),
        "sagemaker-a2i-runtime" => hooks.extend_from_slice(crate::inventory::LOOPS),
        "sagemaker" => hooks.extend_from_slice(crate::checks::sagemaker_config::HOOKS),
        "redshift-serverless" => hooks.extend_from_slice(crate::redshift::serverless::HOOKS),
        _ => {}
    }
    hooks
}

/// Whether a policy allows an action on a resource.
pub type Allows = Box<dyn Fn(&str, &str) -> bool>;

/// Whether to read an object, by its key and size.
pub type Select<'a> = dyn Fn(&str, usize) -> bool + 'a;

/// What a service reads from a local bucket with the access of a role, which
/// has to trust that service. Without `exact` the key is a prefix, and the
/// role has to list the bucket. Empty markers of folders are left out.
#[derive(Clone, Copy, Default)]
pub struct RoleRead<'a> {
    /// The principal that the role trusts, such as `qbusiness.amazonaws.com`.
    pub service: &'a str,
    /// What the refusals call the role.
    pub noun: &'a str,
    pub role: &'a str,
    pub region: &'a str,
    pub bucket: &'a str,
    pub key: &'a str,
    pub exact: bool,
    /// Which objects to read. With it, none is no refusal.
    pub select: Option<&'a Select<'a>>,
    /// Actions and resources that the role has to allow besides.
    pub needs: &'a [(&'a str, &'a str)],
    /// The most objects and bytes that one read returns.
    pub objects: usize,
    pub bytes: usize,
}

/// What the other services of the same process answer to a catalog service.
/// Each default is the answer of a process that does not have that service.
pub trait Platform {
    /// The execution role, target role and policy of a budget proposal, as
    /// the identifiers of their current generations.
    fn budget_targets(
        &self,
        _: &Transaction<'_>,
        _execution: &str,
        _role: &str,
        _policy: &str,
    ) -> std::result::Result<[String; 3], Failure> {
        Err(refuse(
            "InvalidParameterException",
            "The local IAM proposal target resolver is unavailable.",
        ))
    }

    /// What the identity policy of a local IAM role allows, as an action and
    /// a resource. None when the role does not exist or does not trust the
    /// service.
    fn service_role(
        &self,
        _: &Transaction<'_>,
        _role: &str,
        _service: &str,
    ) -> std::result::Result<Option<Allows>, Failure> {
        Ok(None)
    }

    /// What the role that a job names may do for a service with a local bucket
    /// of the Region. A refusal that is not internal is a sentence for the
    /// owner of the job.
    fn job_role(
        &self,
        _: &Transaction<'_>,
        _service: &str,
        _role: &str,
        _region: &str,
        _bucket: &str,
    ) -> std::result::Result<Allows, Failure> {
        Err(Fault::invalid("This simulator process has no local S3 store to read.").into())
    }

    /// The objects that a role lets a service read, in the order of their
    /// keys. A refusal that is not internal says what the role, the bucket or
    /// the limits do not allow.
    fn role_objects(
        &self,
        _: &Transaction<'_>,
        _: &RoleRead<'_>,
    ) -> std::result::Result<Vec<(String, Vec<u8>)>, Failure> {
        let reason = "This simulator process serves no local S3 store to read.";
        Err(Fault::invalid(reason).into())
    }

    /// An object of a local bucket of the Region, or none when it does not
    /// exist or is larger than the limit.
    fn object(
        &self,
        _: &Transaction<'_>,
        _region: &str,
        _bucket: &str,
        _key: &str,
        _limit: i64,
    ) -> std::result::Result<Option<Vec<u8>>, Failure> {
        Ok(None)
    }

    /// A version of an object of a local bucket of the Region, the current one
    /// without a version ID.
    fn object_version(
        &self,
        _: &Transaction<'_>,
        _region: &str,
        (_bucket, _key, _version): (&str, &str, &str),
        _limit: i64,
    ) -> std::result::Result<crate::guest::Stored, Failure> {
        Ok(crate::guest::Stored::Missing)
    }

    /// What runs Python code of a service, if this process can.
    fn interpreter(&self) -> Option<&dyn crate::guest::Interpreter> {
        None
    }

    /// Whether the Region has a local bucket of this name.
    fn bucket(
        &self,
        _: &Transaction<'_>,
        _region: &str,
        _bucket: &str,
    ) -> std::result::Result<bool, Failure> {
        Ok(false)
    }

    /// The objects of a local bucket whose keys start with the prefix, by
    /// key. At most one more than the limit, so that the caller sees the rest.
    fn objects(
        &self,
        _: &Transaction<'_>,
        _bucket: &str,
        _prefix: &str,
        _limit: usize,
    ) -> std::result::Result<Vec<(String, Vec<u8>)>, Failure> {
        Ok(Vec::new())
    }

    /// Store an object in a local bucket of the Region. A refusal that is not
    /// internal says what its owner can correct.
    fn store(
        &self,
        _: &Transaction<'_>,
        _region: &str,
        _bucket: &str,
        _key: &str,
        _content_type: &str,
        _data: &[u8],
    ) -> std::result::Result<(), Failure> {
        Err(Fault::invalid("This provider has no local object store.").into())
    }

    /// The ARN of a customer managed key of the Region, and whether it is
    /// enabled. The key is named by its ID or its ARN.
    fn kms_key(
        &self,
        _: &Transaction<'_>,
        _region: &str,
        _key: &str,
    ) -> std::result::Result<Option<(String, bool)>, Failure> {
        Ok(None)
    }

    /// A new password of the image registry of the Region for the caller that
    /// signed the request, and the second at which it expires.
    fn registry_password(
        &self,
        _: &http::Request<Vec<u8>>,
        _region: &str,
    ) -> std::result::Result<(String, i64), Failure> {
        Err(fault(
            "unsupported",
            "",
            "This simulator has no sign-in for the registry.",
        ))
    }

    /// Why the local CloudFormation engine refuses a template.
    fn template(&self, _body: &str) -> std::result::Result<(), String> {
        Err("This provider has no local CloudFormation engine to validate templates.".into())
    }

    /// Publish a message of a service on a topic whose policy lets that
    /// service publish, and return its ID. A refusal that is not internal says
    /// why it was not published.
    fn announce(
        &self,
        _: &Transaction<'_>,
        _service: &str,
        _topic: &str,
        _message: &str,
    ) -> std::result::Result<String, Failure> {
        let reason = "Amazon SNS is not served by this simulator process.";
        Err(fault("unsupported", "", reason))
    }

    /// Evaluate the alarms that start incidents.
    fn evaluate_alarms(&self, _: &Transaction<'_>) -> std::result::Result<(), Failure> {
        Ok(())
    }

    /// What the last complete minute of samples says about a local alarm of the
    /// Region. None when it does not exist.
    fn alarm(
        &self,
        _: &Transaction<'_>,
        _region: &str,
        _name: &str,
        _now: OffsetDateTime,
    ) -> std::result::Result<Option<AlarmObservation>, Failure> {
        Ok(None)
    }

    /// The services that take a message from another one.
    fn deliveries(&self) -> &dyn crate::deliver::Deliveries {
        &Alone
    }

    /// The current text of the secret with this full ARN in the Region. The
    /// caller has authorized the read. None when it does not exist.
    fn secret(
        &self,
        _: &Transaction<'_>,
        _region: &str,
        _arn: &str,
    ) -> std::result::Result<Option<String>, Failure> {
        Err(refuse(
            "SecretsErrorException",
            "The simulator has no Secrets Manager to read the secret from.",
        ))
    }

    /// The roles and the objects of pipeline actions.
    fn pipelines(&self) -> Option<&dyn PipelineStore> {
        None
    }
}

/// The IAM and S3 stores behind the actions of AWS CodePipeline. Every function
/// runs in the transaction of the execution, so a local object and the state
/// that records it are stored together.
pub trait PipelineStore {
    /// What the identity policy of the role of this pipeline allows. None when
    /// the role does not exist or does not trust codepipeline.amazonaws.com.
    fn role(
        &self,
        tx: &Transaction<'_>,
        pipeline: &str,
        role: &str,
    ) -> std::result::Result<Option<Allows>, Failure>;
    /// Whether the bucket of this Region keeps the versions of its objects.
    fn versioned(
        &self,
        tx: &Transaction<'_>,
        region: &str,
        bucket: &str,
    ) -> std::result::Result<bool, ObjectFault>;
    /// The current version of an object.
    fn read(
        &self,
        tx: &Transaction<'_>,
        region: &str,
        bucket: &str,
        key: &str,
    ) -> std::result::Result<PipelineObject, ObjectFault>;
    fn write(
        &self,
        tx: &Transaction<'_>,
        region: &str,
        bucket: &str,
        key: &str,
        data: &[u8],
    ) -> std::result::Result<(), ObjectFault>;
}

/// One version of an object that a pipeline action read.
pub struct PipelineObject {
    pub data: Vec<u8>,
    pub version: String,
    pub etag: String,
    pub modified: OffsetDateTime,
}

/// Why an object of a pipeline action cannot be read or written.
pub enum ObjectFault {
    /// The bucket does not exist in this Region.
    NoBucket,
    NoObject,
    /// The key is not printable UTF-8 of at most 1024 bytes.
    Key,
    /// The store refuses more data.
    Full,
    Failed(Failure),
}
/// A process with the catalog alone.
pub struct Alone;
impl Platform for Alone {}

/// What a function on plain JSON works with. Times are RFC 3339 text.
pub struct Plain<'a, 'd> {
    pub tx: &'a Transaction<'d>,
    pub operation: &'a str,
    pub input: &'a Value,
    pub region: &'a str,
    pub account: &'a str,
    pub principal: &'a str,
    pub now: &'a str,
    pub allow: &'a dyn Fn(&str, &str) -> bool,
    /// Random bytes for identifiers. False when the host has none.
    pub random: &'a dyn Fn(&mut [u8]) -> bool,
    pub platform: &'a dyn Platform,
    pub operator: &'a Operator,
}

/// Run a function on plain JSON in the transaction of its request. `failure`
/// gives the service's own refusal, or nothing when IAM denied the request.
pub fn plainly<E>(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    run: impl FnOnce(&Plain<'_, '_>) -> std::result::Result<Value, E>,
    failure: impl FnOnce(E) -> Option<Failure>,
) -> Result<Fields> {
    let stored = Canonical::Object(input.clone())
        .stored()
        .map_err(Failure::from)?;
    let Raw::Object(stored) = stored else {
        return Err(crate::authorize::internal().into());
    };
    let value = plain(&stored)?;
    let now = crate::value::stamp::format(q.env.now);
    let tx = crate::mutation::begin(q.call.request, q.db)?;
    let denied = std::cell::RefCell::new(None);
    let platform = q.rds.platform.unwrap_or(&Alone);
    let operator = q.rds.operator.unwrap_or_else(|| Operator::none());
    let result = {
        let auth = std::cell::RefCell::new(&mut *q.auth);
        let entropy = std::cell::RefCell::new(&mut *q.env.entropy);
        run(&Plain {
            tx: &tx,
            operation: q.call.name,
            input: &value,
            region: &q.call.region,
            account: q.env.account,
            principal: q.call.principal,
            now: &now,
            allow: &|action, resource| match auth.borrow_mut().action(action, resource) {
                Ok(()) => true,
                Err(refusal) => {
                    denied.replace(Some(refusal));
                    false
                }
            },
            random: &|bytes| entropy.borrow_mut().fill(bytes).is_ok(),
            platform,
            operator,
        })
    };
    match result {
        Ok(value) => {
            crate::mutation::commit(q.call.request, tx)?;
            reply(q, &value)
        }
        Err(error) => Err(failure(error)
            .or_else(|| denied.into_inner())
            .unwrap_or_else(crate::authorize::internal)
            .into()),
    }
}

/// Run a function in a transaction of its own, before the request is served.
pub fn within<E>(
    q: &mut Lookup<'_, '_, '_, '_>,
    run: impl FnOnce(&Transaction<'_>, &str, OffsetDateTime) -> std::result::Result<(), E>,
    failure: impl FnOnce(E) -> Option<Failure>,
) -> Result<()> {
    let tx = crate::mutation::begin(q.call.request, q.db)?;
    run(&tx, &q.call.region, q.env.now)
        .map_err(|error| failure(error).unwrap_or_else(crate::authorize::internal))?;
    crate::mutation::commit(q.call.request, tx)?;
    Ok(())
}

/// The other services of this process.
pub fn platform<'a>(q: &Lookup<'a, '_, '_, '_>) -> &'a dyn Platform {
    q.rds.platform.unwrap_or(&Alone)
}

/// What the operator of this process gave.
pub fn operator<'a>(q: &Lookup<'a, '_, '_, '_>) -> &'a Operator {
    q.rds.operator.unwrap_or_else(|| Operator::none())
}

/// A new identifier of a declared format such as `hex:32`.
pub fn issue(q: &mut Lookup<'_, '_, '_, '_>, format: &str) -> Result<String> {
    crate::generate::Generator::parse(format)
        .and_then(|generator| generator.issue("", q.env.entropy))
        .map_err(|_| crate::store::Error::Invalid("identifier format").into())
}

/// What the operator of this process gives to the services.
#[derive(Clone, Default)]
pub struct Operator {
    /// The model IDs that the operator maps to a local model.
    pub bedrock_models: Vec<String>,
    /// The local model that answers for Amazon Q Business, if the operator
    /// mapped one.
    pub chat: Option<std::sync::Arc<dyn crate::inference::Model>>,
    /// The checked contents of operator files, by the option that names them.
    pub files: BTreeMap<&'static str, Vec<u8>>,
    /// Signs the page tokens of this process.
    pub key: [u8; 32],
    /// What Cost Explorer charges for a local S3 byte and day, in millionths
    /// of a US dollar. Zero when this process records no costs.
    pub byte_day_price: i64,
}
impl Operator {
    /// A process without any option.
    pub(crate) fn none() -> &'static Self {
        static NONE: std::sync::LazyLock<Operator> = std::sync::LazyLock::new(Operator::default);
        &NONE
    }
}

/// The declaration of one kind of the service.
pub fn resource<'a>(q: &Lookup<'a, '_, '_, '_>, kind: &str) -> Result<&'a Value> {
    q.call
        .service
        .definition()
        .resources
        .iter()
        .find(|resource| resource["Kind"] == kind)
        .ok_or_else(|| crate::store::Error::Invalid("unbound resource").into())
}

/// Create the resource of the declaration, as an operation without a function
/// of its own does. Members of `input` can differ from those of the request.
pub fn create(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Fields,
    request: &Input,
    out: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let kind = q.call.spec["Resource"].as_str().unwrap_or_default();
    let resource = resource(q, kind)?;
    let mut q = Lookup {
        rds: q.rds,
        db: q.db,
        call: q.call,
        input,
        env: &mut *q.env,
        auth: &mut *q.auth,
        owner: None,
        ancestor: None,
    };
    crate::table::create(&mut q, resource, request, out)
}

/// The ARN that a resource of this kind and name has, or would have.
pub fn arn(q: &Lookup<'_, '_, '_, '_>, kind: &str, name: &str) -> Result<String> {
    let pattern = resource(q, kind)?["ARN"].as_str().unwrap_or_default();
    let row = Row {
        id: name.into(),
        name: name.into(),
        ..Row::default()
    };
    Ok(q.env.arn(pattern, &row, None, q.input))
}

/// The tags of a request, from the member that holds them.
pub fn requested_tags(q: &Lookup<'_, '_, '_, '_>, member: &str) -> BTreeMap<String, String> {
    let model = q.call.service.model();
    let shape = model
        .operations
        .get(q.call.name)
        .and_then(|op| op.input.as_ref())
        .and_then(|shape| model.shapes.get(shape))
        .and_then(|shape| shape.members.get(member));
    match (q.input.get(member), shape) {
        (Some(raw), Some(shape)) => crate::tags::tags_from(model, &shape.shape, raw),
        _ => BTreeMap::new(),
    }
}

/// The milliseconds of a time in the input of a function on plain JSON.
pub fn millis(time: &Value) -> Option<i64> {
    let text = time.as_str()?;
    let time = OffsetDateTime::parse(text, &time::format_description::well_known::Rfc3339).ok()?;
    i64::try_from(time.unix_timestamp_nanos().div_euclid(1_000_000)).ok()
}

/// Seconds at the places that the official shape calls times, as text. The
/// projection reads times as the store keeps them.
fn times(model: &crate::model::Model, shape: &str, value: &mut Raw) {
    let Some(shape) = model.shapes.get(shape) else {
        return;
    };
    match value {
        Raw::Object(fields) => {
            for (name, item) in fields {
                let member = shape.members.get(name).or(shape.value.as_ref());
                if let Some(member) = member {
                    times(model, &member.shape, item);
                }
            }
        }
        Raw::Array(items) => {
            if let Some(member) = &shape.member {
                for item in items {
                    times(model, &member.shape, item);
                }
            }
        }
        Raw::Number(seconds) if shape.kind == "timestamp" => {
            let time = seconds.parse::<f64>().ok().and_then(|seconds| {
                let millis = (seconds * 1000.).round() as i128;
                OffsetDateTime::from_unix_timestamp_nanos(millis * 1_000_000).ok()
            });
            if let Some(time) = time {
                *value = Raw::String(crate::value::stamp::format(time));
            }
        }
        _ => {}
    }
}

/// The reply of a function that builds plain JSON, in the official shape.
/// Null stands for a reply without members. Times are RFC 3339 text or seconds.
pub fn reply(q: &Lookup<'_, '_, '_, '_>, value: &Value) -> Result<Fields> {
    let internal = crate::authorize::internal;
    let model = q.call.service.model();
    let mut reply = Raw::Object(if value.is_null() {
        Fields::new()
    } else {
        let data = serde_json::to_vec(value).map_err(|_| internal())?;
        crate::raw::json_object(&data).map_err(|_| internal())?
    });
    let Some(shape) = model
        .operations
        .get(q.call.name)
        .and_then(|op| op.output.as_deref())
        .filter(|shape| !shape.is_empty())
    else {
        return Ok(Fields::new());
    };
    times(model, shape, &mut reply);
    match crate::value::project(model, shape, &reply, 0) {
        Some(Raw::Object(fields)) => Ok(fields),
        _ => Err(internal().into()),
    }
}

/// Stored members in the official shape of the reply.
pub fn output(q: &Lookup<'_, '_, '_, '_>, stored: Fields) -> Result<Fields> {
    let model = q.call.service.model();
    let shape = model
        .operations
        .get(q.call.name)
        .and_then(|op| op.output.as_deref())
        .unwrap_or_default();
    match crate::value::project(model, shape, &Raw::Object(stored), 0) {
        Some(Raw::Object(fields)) => Ok(fields),
        _ => Err(internal().into()),
    }
}

/// The clock of stored times, which have milliseconds.
pub fn clock(q: &Lookup<'_, '_, '_, '_>) -> OffsetDateTime {
    crate::rds::clock(q.env.now)
}

/// Write records to the memory store of a local Timestream table. It returns
/// how many it stored, and the position and the reason of each of the others.
pub fn timestream_records(
    tx: &Transaction<'_>,
    table: &Row,
    now: OffsetDateTime,
    common: &Fields,
    records: &[Raw],
) -> Result<(usize, Vec<(usize, &'static str)>)> {
    let (stored, rejected) = crate::table::timestream_records(tx, table, now, common, records)?;
    let rejected = rejected.into_iter().map(|(at, why, _)| (at, why));
    Ok((stored, rejected.collect()))
}

/// Give a JSON reply a header that the official shape does not have.
pub fn header(reply: &mut Fields, name: &str, value: impl Into<String>) {
    let member = format!("{}{name}", crate::response::HEADER);
    reply.insert(member, Raw::String(value.into()));
}

/// The declared work of the operation, for a function that only adds to it.
pub fn generic(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    out: &mut Projection<'_, '_>,
) -> Result<Fields> {
    crate::table::generic(q, input, out)
}

/// The refusal that the caller sees for an error.
pub fn refusal(error: Error) -> Failure {
    crate::table::failure(error)
}

/// Refuse the members that neither the declaration nor the function reads.
pub fn only(q: &Lookup<'_, '_, '_, '_>, read: &[&str]) -> Result<()> {
    let read = read.iter().map(|&member| member.into()).collect();
    crate::members::reject_unconsumed(q.call.service, q.call.spec, q.input, &read)
        .map_err(Failure::from)?;
    Ok(())
}

/// Cut a complete list to the page that the request asks for. The items keep
/// their order, and the next token is that of the official output.
pub fn page(
    q: &Lookup<'_, '_, '_, '_>,
    input: &Input,
    member: &str,
    mut complete: Fields,
) -> Result<Fields> {
    let model = q.call.service.model();
    let operation = &model.operations[q.call.name];
    let keys = crate::store::page::Keys::bind(model, operation);
    let limit = keys
        .limit(model, operation, input, 0)
        .map_err(Failure::from)?;
    let Some(Raw::Array(items)) = complete.remove(member) else {
        return Err(crate::authorize::internal().into());
    };
    let places = (1..)
        .take(items.len())
        .map(|seq| Row {
            seq,
            ..Row::default()
        })
        .collect::<Vec<_>>();
    let page = keys
        .select(q.call.name, &q.call.region, input, places, limit, false)
        .map_err(Failure::from)?;
    let first = page.rows.first().map_or(0, |row| row.seq as usize - 1);
    let items = items.into_iter().skip(first).take(page.rows.len());
    complete.insert(member.into(), Raw::Array(items.collect()));
    if !page.next.is_empty() {
        complete.insert(keys.output_token, Raw::String(page.next));
    }
    Ok(complete)
}

/// Plain JSON as the document of a row.
pub fn document(value: &Value) -> std::result::Result<Fields, Failure> {
    let data = serde_json::to_vec(value).map_err(|_| internal())?;
    crate::raw::json_object(&data).map_err(|_| internal())
}

/// The stored members of a request as plain JSON.
pub fn plain(fields: &Fields) -> Result<Value> {
    let data = crate::raw::encode(&Raw::Object(fields.clone())).map_err(Failure::from)?;
    serde_json::from_slice(&data).map_err(|_| Error::from(crate::authorize::internal()))
}

pub fn text<'a>(fields: &'a Fields, key: &str) -> &'a str {
    match fields.get(key) {
        Some(Raw::String(text)) => text,
        _ => "",
    }
}

pub fn refuse(code: &str, message: impl Into<String>) -> Failure {
    fault("invalid", code, message)
}

/// A refusal of a kind that the protocols map to a status: `validation`, `notfound`,
/// `conflict`, `limit`, `unsupported`, `token`. An empty code stands for the
/// one that the service gives this kind.
pub fn fault(kind: &str, code: &str, message: impl Into<String>) -> Failure {
    Failure {
        fault: Fault {
            kind: kind.into(),
            message: message.into(),
        },
        code: (!code.is_empty()).then(|| code.into()),
        fields: Fields::new(),
    }
}

pub fn missing(message: impl Into<String>) -> Failure {
    Fault {
        kind: "notfound".into(),
        message: message.into(),
    }
    .into()
}
