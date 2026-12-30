//! Transactional implementation for services whose complete declarations
//! use the common resource lifecycle. Dedicated service hooks are registered
//! separately and must never fall through to a generic successful response.
use crate::{
    OperationKind, Route, Service, admit,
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
mod change;
#[cfg(all(test, any(feature = "all-services", feature = "service-textract")))]
mod tests;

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

pub const SERVICES: &[&str] = &[
    "rds",
    "b2bi",
    "elasticache",
    "memorydb",
    "service-quotas",
    "ecr",
    "codeconnections",
    "textract",
    "proton",
    "chime-sdk-voice",
    "cleanroomsml",
    "emr-containers",
    "amplify",
    "appmesh",
    "stepfunctions",
    "emr-serverless",
    "chime-sdk-media-pipelines",
    "mediapackagev2",
    "translate",
];

const CONNECTION_RECORD: &str = "codeconnections.CreateConnection.record";

fn registered() -> &'static BTreeSet<String> {
    static SITES: std::sync::OnceLock<BTreeSet<String>> = std::sync::OnceLock::new();
    SITES.get_or_init(|| {
        let mut sites = crate::checks::sites().clone();
        sites.extend(crate::rds::input::SITES.iter().map(|s| s.to_string()));
        sites.extend(crate::memorydb::SITES.iter().map(|s| s.to_string()));
        sites.extend(crate::elasticache::SITES.iter().map(|s| s.to_string()));
        sites.insert(CONNECTION_RECORD.to_owned());
        sites.insert("b2bi.StartTransformerJob.handle".to_owned());
        sites.insert("b2bi.GetTransformerJob.handle".to_owned());
        sites
    })
}

pub fn supported(service: &Service, name: &str) -> bool {
    SERVICES.contains(&service.definition().model.as_str())
        && matches!(
            service.route(name),
            Route::Declared {
                kind: OperationKind::Table | OperationKind::Hooks | OperationKind::Handler,
                ..
            }
        )
        && service.missing(registered()).next().is_none()
}

fn failure(error: Error) -> Failure {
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
        if let Some(members) = call
            .service
            .definition()
            .attributes
            .get("AccountMembers")
            .and_then(Value::as_array)
        {
            for key in members.iter().filter_map(Value::as_str) {
                if let Some(Canonical::String(value)) = input.get(key)
                    && value != self.account
                {
                    return Some(Err(Fault::invalid(format!(
                        "{key} must be the simulator account {}.",
                        self.account
                    ))
                    .into()));
                }
            }
        }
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
        let mut auth = Checks::new(call, &fields, self.account, self.policy);
        let mut env = Environment {
            region: &call.region,
            account: self.account,
            principal: call.principal,
            now: if call.service.definition().model == "rds" {
                crate::rds::clock(self.now)
            } else {
                self.now
            },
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
        };
        *decision = auth.decision;
        Some(result.map_err(|e| crate::elasticache::fault(call, failure(e))))
    }
    fn audit(&mut self, call: &Context<'_>, reply: &Response<Vec<u8>>) {
        (self.audit)(call, reply);
    }
}

fn run(q: &mut Lookup<'_, '_, '_, '_>, input: &Input) -> Result<Fields> {
    let call = q.call;
    q.auth.pass_roles()?;
    let mut cache = crate::elasticache::CacheView::new(q.env.now, q.input);
    let mut rds = crate::rds::view::DatabaseView {
        db: q.db,
        now: q.env.now,
    };
    let mut out = Projection {
        call,
        hooks: if call.service.definition().model == "elasticache" {
            &mut cache
        } else if call.service.definition().model == "rds" {
            &mut rds
        } else {
            &mut ()
        },
    };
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
    let kind = text(call.spec, "Kind");
    if matches!(kind, "tag" | "untag" | "list-tags") {
        if call.spec["Check"].is_string() {
            return tagging::checked(q, &mut out);
        }
        return tagging::run(q, &mut out);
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
            members::reject_unconsumed(call.service, call.spec, q.input, &BTreeSet::new())
                .map_err(Failure::from)?;
            let (row, _) = q.lookup(res)?;
            Ok(out.output(&row)?)
        }
        "list" => list::run(q, res, input, &mut out),
        "put" => change::put(q, res, input, &mut out),
        "create" => change::create(q, res, input, &mut out),
        "update" => change::update(q, res, input, &mut out),
        "delete" if call.spec["Handle"] == "rds.DeleteDBCluster.handle" => {
            crate::rds::control::delete_cluster(q, res, &mut out)
        }
        "delete" => remove::run(q, res, &mut out),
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
