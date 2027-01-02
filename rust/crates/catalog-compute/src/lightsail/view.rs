//! What the answers show of a stored row and of a change.
use super::rows::{Kind, Row};
use tenka_sim_aws_catalog::{attach::text, dispatch::Fields, raw::Raw};

/// The operation of a launch is reported as Started and never as terminal,
/// and the instance as pending.
const NOT_RUNNING: &str =
    "The simulator runs no virtual machine: the instance stays pending and never becomes running.";

/// The Region and account of the request, as the start of an ARN.
pub(super) struct Scope<'a> {
    pub region: &'a str,
    pub account: &'a str,
}
impl Scope<'_> {
    pub fn arn(&self, kind: Kind, id: &str) -> String {
        let (region, account, kind) = (self.region, self.account, kind.name());
        format!("arn:aws:lightsail:{region}:{account}:{kind}/{id}")
    }
}

pub(super) fn string(text: impl Into<String>) -> Raw {
    Raw::String(text.into())
}

pub(super) fn location(region: &str, zone: &str) -> Raw {
    let mut location = Fields::from([("regionName".into(), string(region))]);
    if !zone.is_empty() {
        location.insert("availabilityZone".into(), string(zone));
    }
    Raw::Object(location)
}

/// What a row says by itself.
pub(super) fn row(scope: &Scope<'_>, row: &Row) -> Fields {
    let mut out = row.document.clone();
    let mut set = |member: &str, value: Raw| out.insert(member.into(), value);
    set("name", string(&row.name));
    set("arn", string(scope.arn(row.kind, &row.id)));
    set("resourceType", string(row.kind.name()));
    set("tags", Raw::Array(row.tags.clone()));
    let attached = !row.host.is_empty();
    if row.kind != Kind::Instance {
        set("isAttached", Raw::Bool(attached));
    }
    if attached {
        set("attachedTo", string(&row.host));
    }
    if row.kind == Kind::Disk {
        set(
            "state",
            string(if attached { "in-use" } else { "available" }),
        );
        if attached {
            set("path", string(&row.path));
        }
    }
    out
}

pub(super) fn state(state: &str) -> Raw {
    let code = if state == "stopped" { "80" } else { "0" };
    Raw::Object(Fields::from([
        ("code".into(), Raw::Number(code.into())),
        ("name".into(), string(state)),
    ]))
}

/// An instance with its state and what is attached to it. It has a public
/// address only when a static IP is attached.
pub(super) fn instance(scope: &Scope<'_>, instance: &Row, attached: &[Row]) -> Fields {
    let mut out = row(scope, instance);
    let (addresses, disks): (Vec<_>, Vec<_>) = attached
        .iter()
        .partition(|other| other.kind == Kind::StaticIp);
    out.insert("isStaticIp".into(), Raw::Bool(!addresses.is_empty()));
    if let Some(address) = addresses.last() {
        let address = text(&address.document, "ipAddress");
        out.insert("publicIpAddress".into(), string(address));
    }
    let disks = disks.iter().map(|disk| Raw::Object(row(scope, disk)));
    let mut hardware = Fields::from([("disks".into(), Raw::Array(disks.collect()))]);
    if let Some(Raw::Object(size)) = instance.document.get("hardware") {
        hardware.extend(size.clone());
    }
    out.insert("hardware".into(), Raw::Object(hardware));
    out.insert("state".into(), state(&instance.state));
    out
}

/// A change of a row that has already completed. The details name the other
/// resource of an attachment, as the AWS CLI examples do.
pub(super) fn operation(
    region: &str,
    [id, now]: [Raw; 2],
    row: &Row,
    operation: &str,
    details: &str,
) -> Fields {
    let mut out = Fields::from([
        ("id".into(), id),
        ("resourceName".into(), string(&row.name)),
        ("resourceType".into(), string(row.kind.name())),
        ("createdAt".into(), now.clone()),
        ("statusChangedAt".into(), now),
        ("location".into(), location(region, row.zone())),
        ("isTerminal".into(), Raw::Bool(true)),
        ("operationType".into(), string(operation)),
        ("status".into(), string("Succeeded")),
    ]);
    if !details.is_empty() {
        out.insert("operationDetails".into(), string(details));
    }
    out
}

/// The record of a launch that has started and never ends.
pub(super) fn launch(mut operation: Fields) -> Fields {
    operation.insert("status".into(), string("Started"));
    operation.insert("isTerminal".into(), Raw::Bool(false));
    operation.insert("operationDetails".into(), string(NOT_RUNNING));
    operation
}
