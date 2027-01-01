//! Brokers. The stored document has the phase that the last change started
//! and its time, and every read derives the state from them.
use super::{
    Call, Page, arn, by_id, change, config, conflict, done, insert, invalid, limit, millis,
    missing, replay, rules, stored_time, unsupported, user,
};
use rusqlite::Connection;
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use tenka_sim_aws_catalog::{
    attach::{Input, document, internal, issue, plain, reply, text},
    dispatch::Fields,
    project::Projection,
    raw::Raw,
    references::Result,
    store::{Error, Row, read, write},
};

/// How long a broker is created, rebooted or deleted. The simulator's choice.
const TRANSITION: i64 = 3000;

#[derive(Clone, Debug, Deserialize, PartialEq, Serialize)]
#[serde(rename_all = "PascalCase")]
pub(super) struct Revision {
    pub id: String,
    pub revision: i64,
}

fn no<T: Default + PartialEq>(value: &T) -> bool {
    *value == T::default()
}

/// The stored document of a broker.
#[derive(Clone, Debug, Default, Deserialize, Serialize)]
#[serde(default, rename_all = "PascalCase")]
pub(super) struct Broker {
    pub engine_type: String,
    #[serde(skip_serializing_if = "no")]
    pub engine_version: String,
    pub host_instance_type: String,
    pub deployment_mode: String,
    pub publicly_accessible: bool,
    pub auto_minor_version_upgrade: bool,
    #[serde(skip_serializing_if = "no")]
    pub storage_type: String,
    #[serde(skip_serializing_if = "no")]
    encryption_kms: String,
    #[serde(skip_serializing_if = "no")]
    pub encryption_owned: Option<bool>,
    #[serde(skip_serializing_if = "no")]
    pub subnet_ids: Vec<String>,
    #[serde(skip_serializing_if = "no")]
    pub security_groups: Vec<String>,
    #[serde(skip_serializing_if = "no")]
    pub maintenance: Option<Value>,
    #[serde(skip_serializing_if = "no")]
    pub current: Option<Revision>,
    #[serde(skip_serializing_if = "no")]
    pub history: Vec<Revision>,
    #[serde(skip_serializing_if = "no")]
    pub pending_config: Option<Revision>,
    #[serde(skip_serializing_if = "no")]
    pub pending_engine_version: String,
    #[serde(skip_serializing_if = "no")]
    pub pending_host_instance_type: String,
    #[serde(skip_serializing_if = "no")]
    pub pending_security_groups: Vec<String>,
    #[serde(skip_serializing_if = "no")]
    pub creator_request_id: String,
    #[serde(skip_serializing_if = "no")]
    pub fingerprint: String,
    #[serde(rename = "CreatedMS")]
    pub created_ms: i64,
    pub phase: String,
    pub since: i64,
}

impl Broker {
    pub fn of(row: &Row) -> Result<Self> {
        serde_json::from_value::<Self>(plain(&row.document)?)
            .ok()
            .filter(|broker| !broker.phase.is_empty())
            .ok_or_else(|| Error::Invalid("stored Amazon MQ broker is invalid").into())
    }

    fn document(&self) -> Result<Fields> {
        let value = serde_json::to_value(self).map_err(|_| internal())?;
        Ok(document(&value)?)
    }

    /// The state at a time, or nothing when the broker is gone.
    pub fn state(&self, now: i64) -> Option<&'static str> {
        let done = now.saturating_sub(self.since) >= TRANSITION;
        match (self.phase.as_str(), done) {
            ("creating", false) => Some("CREATION_IN_PROGRESS"),
            ("rebooting", false) => Some("REBOOT_IN_PROGRESS"),
            ("deleting", false) => Some("DELETION_IN_PROGRESS"),
            ("deleting", true) => None,
            _ => Some("RUNNING"),
        }
    }

    pub fn writable(&self, q: &Call<'_, '_, '_, '_>) -> Result<()> {
        match self.state(millis(q)).unwrap_or_default() {
            "RUNNING" => Ok(()),
            state => Err(conflict(format!(
                "The broker is {state}; this change requires RUNNING."
            ))
            .into()),
        }
    }

    /// Whether the broker uses the configuration, now or after a reboot.
    pub fn uses(&self, configuration: &str) -> bool {
        [&self.current, &self.pending_config]
            .into_iter()
            .flatten()
            .any(|revision| revision.id == configuration)
    }

    /// Put in use what waits for a reboot.
    fn apply(&mut self) -> std::result::Result<(), tenka_sim_aws_catalog::value::Failure> {
        if !self.pending_engine_version.is_empty() {
            rules::upgrade(self)?;
            self.engine_version = std::mem::take(&mut self.pending_engine_version);
        }
        if !self.pending_host_instance_type.is_empty() {
            self.host_instance_type = std::mem::take(&mut self.pending_host_instance_type);
        }
        if !self.pending_security_groups.is_empty() {
            self.security_groups = std::mem::take(&mut self.pending_security_groups);
        }
        if let Some(pending) = self.pending_config.take() {
            self.history.extend(self.current.replace(pending));
        }
        Ok(())
    }
}

pub(super) fn gone(q: &mut Call<'_, '_, '_, '_>, row: &Row) -> Result<bool> {
    Ok(Broker::of(row)?.state(millis(q)).is_none())
}

/// The broker of a request. A caller who is denied learns nothing about
/// existence: an unknown ID is authorized as a broker of any name.
pub(super) fn target(q: &mut Call<'_, '_, '_, '_>) -> Result<(Row, Broker)> {
    let id = text(q.input, "BrokerId");
    let found = match by_id(q.db, &q.call.region, "broker", id)? {
        Some(row) => {
            let broker = Broker::of(&row)?;
            Some((row, broker))
        }
        None => None,
    };
    let arn = match &found {
        Some((row, _)) => row.arn.clone(),
        None => arn(q, &format!("broker:*:{id}")),
    };
    q.auth.authorize(&arn)?;
    let now = millis(q);
    found
        .filter(|(_, broker)| broker.state(now).is_some())
        .ok_or_else(|| missing(&format!("Broker {id}")).into())
}

/// The configuration revision that a request names: the latest one when it
/// gives no number.
fn revision(
    db: &Connection,
    region: &str,
    value: Option<&Raw>,
    engine: &str,
) -> Result<Option<Revision>> {
    let Some(Raw::Object(value)) = value else {
        return Ok(None);
    };
    let id = text(value, "Id");
    let row = by_id(db, region, "configuration", id)?
        .ok_or_else(|| invalid(format!("Configuration {id} was not found.")))?;
    let configuration = config::Configuration::of(&row)?;
    if configuration.engine_type != engine {
        return Err(invalid(format!(
            "The configuration is for engine type {}.",
            configuration.engine_type
        ))
        .into());
    }
    let latest = configuration.latest_revision.revision;
    let revision = match value.get("Revision") {
        Some(Raw::Number(number)) => number
            .parse()
            .ok()
            .filter(|number| (1..=latest).contains(number))
            .ok_or_else(|| invalid(format!("Revision {number} does not exist.")))?,
        _ => latest,
    };
    Ok(Some(Revision {
        id: id.into(),
        revision,
    }))
}

/// The broker that a request describes, without its configuration.
fn requested(input: &Fields) -> Result<Broker> {
    let member = |name| text(input, name).to_owned();
    let mut broker = Broker {
        phase: "creating".into(),
        publicly_accessible: rules::flag(input, "PubliclyAccessible") == Some(true),
        auto_minor_version_upgrade: rules::flag(input, "AutoMinorVersionUpgrade") != Some(false),
        engine_type: member("EngineType"),
        engine_version: member("EngineVersion"),
        deployment_mode: member("DeploymentMode"),
        host_instance_type: member("HostInstanceType"),
        storage_type: member("StorageType"),
        creator_request_id: member("CreatorRequestId"),
        ..Broker::default()
    };
    if input.contains_key("EngineVersion") && broker.engine_version.is_empty() {
        return Err(invalid("EngineVersion is empty.").into());
    }
    if !(1..=64).contains(&broker.host_instance_type.len())
        || broker.engine_version.len() > 32
        || broker.creator_request_id.len() > 64
    {
        return Err(invalid(
            "HostInstanceType, EngineVersion or CreatorRequestId is empty or too long.",
        )
        .into());
    }
    rules::upgrade(&broker)?;
    if broker.storage_type == "EFS" && broker.engine_type == "RABBITMQ" {
        return Err(invalid("EFS storage is not supported for RabbitMQ.").into());
    }
    if let Some(Raw::Object(encryption)) = input.get("EncryptionOptions") {
        let owned = rules::flag(encryption, "UseAwsOwnedKey") == Some(true);
        let own = !text(encryption, "KmsKeyId").is_empty();
        if owned == own {
            return Err(invalid(
                "EncryptionOptions needs either UseAwsOwnedKey true or a KmsKeyId.",
            )
            .into());
        }
        if own {
            return Err(unsupported(
                "Customer managed keys are not checked or used; only AWS owned keys are supported.",
            )
            .into());
        }
        broker.encryption_owned = Some(owned);
    }
    broker.subnet_ids = rules::strings(input.get("SubnetIds"));
    rules::deployment(&broker)?;
    broker.security_groups = rules::security_groups(input, 125)?.unwrap_or_default();
    if let Some(window) = input.get("MaintenanceWindowStartTime") {
        broker.maintenance = Some(plain(&rules::maintenance(window)?)?);
    }
    Ok(broker)
}

pub(super) fn create(
    q: &mut Call<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    q.auth.authorize("*")?;
    rules::supported(
        q.input,
        &["LdapServerMetadata", "DataReplicationPrimaryBrokerArn"],
    )?;
    let name = text(q.input, "BrokerName");
    if !rules::word(name, 1..=50, b"_-") {
        return Err(
            invalid("BrokerName must be 1-50 letters, digits, dashes or underscores.").into(),
        );
    }
    let mut broker = requested(q.input)?;
    let tags = rules::tags(q.input)?;
    let users = rules::users(&broker.engine_type, q.input.get("Users"))?;
    broker.fingerprint = replay::fingerprint(q.input).map_err(Error::from)?;
    let now = millis(q);
    (broker.created_ms, broker.since) = (now, now);
    let (arn, id) = change(q, |q, tx| {
        let mut live = 0;
        for row in read::list(tx, "mq", &q.call.region, "broker", "")? {
            let other = Broker::of(&row)?;
            if other.state(now).is_none() {
                write::delete_row(tx, &row)?;
                continue;
            }
            live += 1;
            let token = &broker.creator_request_id;
            if !token.is_empty() && other.creator_request_id == *token {
                let earlier = replay::earlier(q.input).map_err(Error::from)?;
                if other.fingerprint != broker.fingerprint && !earlier.contains(&other.fingerprint)
                {
                    return Err(conflict(
                        "The CreatorRequestId was used with different parameters.",
                    )
                    .into());
                }
                return Ok((row.arn, row.id));
            }
            if row.name == name {
                return Err(conflict(format!("A broker named {name} already exists.")).into());
            }
        }
        if live >= rules::BROKERS {
            return Err(limit("The simulator supports at most 50 brokers per Region.").into());
        }
        let configuration = q.input.get("Configuration");
        broker.current = revision(tx, &q.call.region, configuration, &broker.engine_type)?;
        let id = format!("b-{}", issue(q, "uuid")?);
        let row = Row {
            service: "mq".into(),
            region: q.call.region.clone(),
            kind: "broker".into(),
            arn: arn(q, &format!("broker:{name}:{id}")),
            id,
            name: name.into(),
            document: broker.document()?,
            tags,
            ..Row::default()
        };
        let created = (row.arn.clone(), row.id.clone());
        insert(tx, row)?;
        for user in &users {
            user::insert(tx, &created.0, user)?;
        }
        Ok(created)
    })?;
    reply(q, &json!({"BrokerArn": arn, "BrokerId": id}))
}

/// What a list shows of a broker.
fn summary(row: &Row, broker: &Broker, now: i64) -> Result<Value> {
    Ok(json!({
        "BrokerArn": row.arn,
        "BrokerId": row.id,
        "BrokerName": row.name,
        "BrokerState": broker.state(now).unwrap_or_default(),
        "Created": stored_time(broker.created_ms)?,
        "DeploymentMode": broker.deployment_mode,
        "EngineType": broker.engine_type,
        "HostInstanceType": broker.host_instance_type,
    }))
}

pub(super) fn describe(
    q: &mut Call<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let (row, broker) = target(q)?;
    let users = user::names(q.db, &row.arn)?;
    let users = users.into_iter().map(|name| json!({"Username": name}));
    let mut answer = summary(&row, &broker, millis(q))?;
    answer["AuthenticationStrategy"] = rules::STRATEGY.into();
    answer["AutoMinorVersionUpgrade"] = broker.auto_minor_version_upgrade.into();
    answer["PubliclyAccessible"] = broker.publicly_accessible.into();
    answer["Tags"] = json!(row.tags);
    answer["Users"] = users.collect();
    // What the stored document leaves out, the answer leaves out too.
    let stored = serde_json::to_value(&broker).map_err(|_| internal())?;
    for (member, from) in [
        ("EngineVersion", "EngineVersion"),
        ("StorageType", "StorageType"),
        ("SubnetIds", "SubnetIds"),
        ("SecurityGroups", "SecurityGroups"),
        ("MaintenanceWindowStartTime", "Maintenance"),
        ("PendingEngineVersion", "PendingEngineVersion"),
        ("PendingHostInstanceType", "PendingHostInstanceType"),
        ("PendingSecurityGroups", "PendingSecurityGroups"),
    ] {
        if let Some(value) = stored.get(from) {
            answer[member] = value.clone();
        }
    }
    if broker.encryption_owned.is_some() {
        answer["EncryptionOptions"] = json!({"UseAwsOwnedKey": true});
    }
    for (member, from) in [
        ("Current", "Current"),
        ("Pending", "PendingConfig"),
        ("History", "History"),
    ] {
        if let Some(value) = stored.get(from) {
            answer["Configurations"][member] = value.clone();
        }
    }
    reply(q, &answer)
}

pub(super) fn list(
    q: &mut Call<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    q.auth.authorize("*")?;
    let page = Page::of(q, "")?;
    let now = millis(q);
    let mut brokers = Vec::new();
    for row in read::list(q.db, "mq", &q.call.region, "broker", "")? {
        let broker = Broker::of(&row)?;
        if broker.state(now).is_some() {
            brokers.push(summary(&row, &broker, now).map(|summary| (row.seq, summary)));
        }
    }
    let answer = page.cut(q, brokers, "BrokerSummaries", json!({}))?;
    reply(q, &answer)
}

pub(super) fn update(
    q: &mut Call<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let (mut row, mut broker) = target(q)?;
    rules::supported(q.input, &["LdapServerMetadata"])?;
    broker.writable(q)?;
    let mut answer = json!({"BrokerId": row.id});
    for (member, most, pending) in [
        ("EngineVersion", 32, &mut broker.pending_engine_version),
        (
            "HostInstanceType",
            64,
            &mut broker.pending_host_instance_type,
        ),
    ] {
        if let Some(Raw::String(value)) = q.input.get(member) {
            if value.is_empty() || value.len() > most {
                return Err(invalid(format!("{member} is empty or too long.")).into());
            }
            pending.clone_from(value);
            answer[member] = value.as_str().into();
        }
    }
    if let Some(groups) = rules::security_groups(q.input, 5)? {
        answer["SecurityGroups"] = json!(groups);
        broker.pending_security_groups = groups;
    }
    if let Some(on) = rules::flag(q.input, "AutoMinorVersionUpgrade") {
        broker.auto_minor_version_upgrade = on;
        answer["AutoMinorVersionUpgrade"] = on.into();
    }
    rules::upgrade(&broker)?;
    if let Some(window) = q.input.get("MaintenanceWindowStartTime") {
        let window = plain(&rules::maintenance(window)?)?;
        answer["MaintenanceWindowStartTime"] = window.clone();
        broker.maintenance = Some(window);
    }
    change(q, |q, tx| {
        let configuration = q.input.get("Configuration");
        let pending = revision(tx, &q.call.region, configuration, &broker.engine_type)?;
        if let Some(pending) = pending {
            answer["Configuration"] = json!(pending);
            broker.pending_config = Some(pending);
        }
        row.document = broker.document()?;
        Ok(write::update_row(tx, &row)?)
    })?;
    reply(q, &answer)
}

/// Start a phase of a running broker.
fn start(
    q: &mut Call<'_, '_, '_, '_>,
    mut row: Row,
    mut broker: Broker,
    phase: &str,
) -> Result<()> {
    (broker.phase, broker.since) = (phase.into(), millis(q));
    row.document = broker.document()?;
    change(q, |_, tx| Ok(write::update_row(tx, &row)?))
}

pub(super) fn reboot(
    q: &mut Call<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let (row, mut broker) = target(q)?;
    broker.writable(q)?;
    broker.apply()?;
    start(q, row, broker, "rebooting")?;
    done()
}

pub(super) fn delete(
    q: &mut Call<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let (row, broker) = target(q)?;
    broker.writable(q)?;
    let id = row.id.clone();
    start(q, row, broker, "deleting")?;
    reply(q, &json!({"BrokerId": id}))
}
