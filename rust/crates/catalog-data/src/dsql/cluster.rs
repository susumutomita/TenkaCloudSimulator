//! Creation, change and deletion of clusters. A multi-Region cluster is two
//! clusters that name each other and the same witness Region.
use super::{
    Answers, Call, allowed, change, conflict, find,
    lifecycle::{cancel, schedule, set},
    missing, once, permit, policy, refused,
};
use rusqlite::{Transaction, params};
use tenka_sim_aws_catalog::{
    admit,
    attach::{Input, arn, fault, issue, platform, requested_tags, resource, text},
    dispatch::Fields,
    raw::Raw,
    rds::clock,
    references::Result,
    store::{self, Row, read, write},
    value::{Failure, stamp},
};
use tenka_sim_rules::aws::REGIONS;

const OWNED_KEY: &str = "AWS_OWNED_KMS_KEY";
const TAGS: usize = 50;

fn invalid(message: impl Into<String>) -> Failure {
    super::invalid(message)
}

fn flag(fields: &Fields, member: &str) -> Option<bool> {
    match fields.get(member) {
        Some(Raw::Bool(flag)) => Some(*flag),
        _ => None,
    }
}

fn string<'a>(fields: &'a Fields, member: &str) -> Option<&'a str> {
    match fields.get(member) {
        Some(Raw::String(text)) => Some(text),
        _ => None,
    }
}

fn status(row: &Row) -> &str {
    text(&row.document, "status")
}

/// The multi-Region part of a request.
pub(super) struct Regional {
    pub witness: Option<String>,
    /// The clusters that it names besides the cluster itself.
    pub peers: Option<Vec<String>>,
}

pub(super) fn regional(
    input: &Fields,
    own: &str,
    region: &str,
    account: &str,
) -> std::result::Result<Option<Regional>, Failure> {
    let Some(Raw::Object(sent)) = input.get("multiRegionProperties") else {
        return Ok(None);
    };
    let witness = string(sent, "witnessRegion");
    if let Some(witness) = witness {
        if !REGIONS.contains(&witness) {
            return Err(invalid(format!(
                "witnessRegion {witness} is not a simulator Region ({}).",
                REGIONS.join(", ")
            )));
        }
        if witness == region {
            return Err(invalid(format!(
                "witnessRegion cannot be the cluster's own Region {region}."
            )));
        }
    }
    let peers = match sent.get("clusters") {
        Some(Raw::Array(named)) => Some(others(named, own, region, account)?),
        _ => None,
    };
    if peers.as_ref().is_some_and(|peers| peers.len() > 1) {
        return Err(invalid(
            "The simulator peers exactly two clusters; name one peer cluster.",
        ));
    }
    if witness.is_none() && peers.is_none() {
        return Err(invalid(
            "multiRegionProperties needs witnessRegion or clusters.",
        ));
    }
    Ok(Some(Regional {
        witness: witness.map(String::from),
        peers,
    }))
}

fn others(
    named: &[Raw],
    own: &str,
    region: &str,
    account: &str,
) -> std::result::Result<Vec<String>, Failure> {
    let mut peers = Vec::<String>::new();
    for peer in named {
        let Raw::String(peer) = peer else { continue };
        if peer == own {
            continue;
        }
        let parts = peer.split(':').collect::<Vec<_>>();
        let [_, "aws", _, place, owner, _] = parts[..] else {
            return Err(foreign(peer, account));
        };
        if owner != account || !REGIONS.contains(&place) {
            return Err(foreign(peer, account));
        }
        if place == region {
            return Err(invalid(format!(
                "The peer {peer} must be in another Region than {region}."
            )));
        }
        if !peers.contains(peer) {
            peers.push(peer.clone());
        }
    }
    Ok(peers)
}

fn foreign(peer: &str, account: &str) -> Failure {
    invalid(format!(
        "The peer {peer} must be a cluster ARN of account {account} in a simulator Region."
    ))
}

/// The witness and the peers that a stored cluster names.
fn named(row: &Row) -> (String, Vec<String>) {
    let Some(Raw::Object(stored)) = row.document.get("multiRegionProperties") else {
        return Default::default();
    };
    let peers = match stored.get("clusters") {
        Some(Raw::Array(clusters)) => clusters.as_slice(),
        _ => &[],
    };
    let peers = peers.iter().filter_map(|peer| match peer {
        Raw::String(peer) if *peer != row.arn => Some(peer.clone()),
        _ => None,
    });
    (text(stored, "witnessRegion").into(), peers.collect())
}

fn name(row: &mut Row, witness: &str, peers: &[String]) {
    let clusters = std::iter::once(&row.arn).chain(peers);
    let clusters = clusters.cloned().map(Raw::String).collect();
    let properties = Fields::from([
        ("witnessRegion".into(), Raw::String(witness.into())),
        ("clusters".into(), Raw::Array(clusters)),
    ]);
    row.document
        .insert("multiRegionProperties".into(), Raw::Object(properties));
}

/// A named peer, which must wait for its setup with the same witness and name
/// nobody but this cluster. No cluster is in its own witness Region, so the
/// two Regions and the witness are always three.
fn peer(tx: &Transaction<'_>, own: &str, witness: &str, arn: &str) -> Result<Row> {
    let peer = match read::find_arn(tx, "dsql", arn) {
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            let message = format!("The peer cluster {arn} does not exist.");
            return Err(missing(arn, "cluster", message).into());
        }
        found => found?,
    };
    let (shared, back) = named(&peer);
    let problem = if status(&peer) != "PENDING_SETUP" {
        "is not in PENDING_SETUP.".into()
    } else if shared != witness {
        format!("uses witness Region {shared}, not {witness}.")
    } else if back.first().is_some_and(|back| back != own) {
        "already names another peer.".into()
    } else {
        return Ok(peer);
    };
    Err(invalid(format!("The peer cluster {arn} {problem}")).into())
}

/// What encrypts a cluster. A key of the customer must be an enabled key of
/// this account and Region.
fn encryption(
    q: &Call<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    key: &str,
    state: &str,
) -> Result<Raw> {
    let details = |kind: &str, state: &str| {
        Fields::from([
            ("encryptionType".into(), Raw::String(kind.into())),
            ("encryptionStatus".into(), Raw::String(state.into())),
        ])
    };
    if key == OWNED_KEY {
        return Ok(Raw::Object(details(key, "ENABLED")));
    }
    if key.contains("alias/") {
        return Err(invalid("The simulator does not resolve KMS aliases for kmsEncryptionKey; pass a key ID or a key ARN.").into());
    }
    let region = &q.call.region;
    let (arn, enabled) = platform(q).kms_key(tx, region, key)?.ok_or_else(|| {
        invalid(format!(
            "The KMS key {key} does not exist in account {} and Region {region}.",
            q.env.account
        ))
    })?;
    if !enabled {
        return Err(invalid(format!(
            "The KMS key {key} is disabled or pending deletion."
        ))
        .into());
    }
    let mut details = details("CUSTOMER_MANAGED_KMS_KEY", state);
    details.insert("kmsKeyArn".into(), Raw::String(arn));
    Ok(Raw::Object(details))
}

fn answer(row: &mut Row, out: &mut Answers<'_, '_>) -> Result<Fields> {
    let (id, arn) = (row.id.clone(), row.arn.clone());
    set(&mut row.document, "identifier", &id);
    set(&mut row.document, "arn", &arn);
    Ok(out.output(row)?)
}

/// Answer with a changed cluster and store it.
fn save(tx: &Transaction<'_>, mut row: Row, out: &mut Answers<'_, '_>) -> Result<Fields> {
    let result = answer(&mut row, out)?;
    write::update_row(tx, &row)?;
    Ok(result)
}

pub(super) fn create(
    q: &mut Call<'_, '_, '_, '_>,
    input: &Input,
    out: &mut Answers<'_, '_>,
) -> Result<Fields> {
    let declared = resource(q, "cluster")?;
    let id = issue(q, declared["ID"].as_str().unwrap_or_default())?;
    let arn = arn(q, "cluster", &id)?;
    permit(q, "CreateCluster", &[&arn])?;
    let tags = requested_tags(q, "tags");
    if tags.len() > TAGS {
        let message = format!("At most {TAGS} tags are supported per resource.");
        return Err(fault("tags", "", message).into());
    }
    if !tags.is_empty() {
        permit(q, "TagResource", &[&arn])?;
    }
    let regional = regional(q.input, &arn, &q.call.region, q.env.account)?;
    let regional = match regional {
        None => None,
        Some(regional) => {
            let witness = regional.witness.ok_or_else(|| {
                invalid("CreateCluster needs multiRegionProperties.witnessRegion to create a multi-Region cluster.")
            })?;
            permit(q, "PutMultiRegionProperties", &[&arn])?;
            permit(q, "PutWitnessRegion", &[&arn])?;
            let peers = regional.peers.unwrap_or_default();
            if let Some(peer) = peers.first() {
                permit(q, "AddPeerCluster", &[&arn, peer])?;
            }
            Some((witness, peers))
        }
    };
    let text = string(q.input, "policy");
    let bypass = flag(q.input, "bypassPolicyLockoutSafetyCheck");
    if bypass.is_some() && text.is_none() {
        return Err(invalid("bypassPolicyLockoutSafetyCheck needs a policy.").into());
    }
    if let Some(text) = text {
        permit(q, "PutClusterPolicy", &[&arn])?;
        policy::check(q, text, &arn, bypass == Some(true))?;
    }
    let now = clock(q.env.now);
    let mut row = Row {
        service: "dsql".into(),
        region: q.call.region.clone(),
        kind: "cluster".into(),
        id: id.clone(),
        name: id.clone(),
        arn: arn.clone(),
        tags,
        ..Row::default()
    };
    set(&mut row.document, "identifier", &id);
    set(&mut row.document, "arn", &arn);
    set(&mut row.document, "creationTime", &stamp::format(now));
    set(&mut row.document, "status", "CREATING");
    let protected = flag(q.input, "deletionProtectionEnabled").unwrap_or(true);
    row.document
        .insert("deletionProtectionEnabled".into(), Raw::Bool(protected));
    change(q, |q, tx| {
        once(q, tx, input, |q| {
            let key = string(q.input, "kmsEncryptionKey").unwrap_or(OWNED_KEY);
            let details = encryption(q, tx, key, "ENABLED")?;
            row.document.insert("encryptionDetails".into(), details);
            if let Some((witness, peers)) = &regional {
                for other in peers {
                    peer(tx, &arn, witness, other)?;
                }
                // The peer cannot name a cluster that did not exist, so this
                // one waits until the peer does.
                set(&mut row.document, "status", "PENDING_SETUP");
                name(&mut row, witness, peers);
            } else {
                schedule(&mut row.document, now, "ACTIVE");
            }
            admit::insert(tx, declared, &mut row, None)?;
            if let Some(text) = text {
                tx.execute(
                    "INSERT INTO aws_dsql_policies VALUES(?,?,?,1,1)",
                    params![row.region, row.id, text],
                )
                .map_err(store::Error::from)?;
            }
            answer(&mut row, out)
        })
    })
}

fn waiting(row: &Row) -> Failure {
    let (id, status) = (&row.id, status(row));
    conflict(
        id,
        format!("The cluster {id} is {status}; wait until it is ACTIVE."),
    )
}

pub(super) fn update(
    q: &mut Call<'_, '_, '_, '_>,
    input: &Input,
    out: &mut Answers<'_, '_>,
) -> Result<Fields> {
    let id = allowed(q)?;
    let mut row = find(q.db, &q.call.region, id)?;
    let protected = flag(q.input, "deletionProtectionEnabled");
    let key = string(q.input, "kmsEncryptionKey");
    let regional = regional(q.input, &row.arn, &q.call.region, q.env.account)?;
    if protected.is_none() && key.is_none() && regional.is_none() {
        return Err(invalid("UpdateCluster needs deletionProtectionEnabled, kmsEncryptionKey or multiRegionProperties.").into());
    }
    let (mut witness, mut peers) = named(&row);
    if let Some(regional) = &regional {
        permit(q, "PutMultiRegionProperties", &[&row.arn])?;
        if let Some(asked) = &regional.witness {
            permit(q, "PutWitnessRegion", &[&row.arn])?;
            witness.clone_from(asked);
        }
        if let Some(asked) = &regional.peers {
            for peer in asked.iter().filter(|peer| !peers.contains(peer)) {
                permit(q, "AddPeerCluster", &[&row.arn, peer])?;
            }
            // The official permissions name only the removed peer for this.
            for peer in peers.iter().filter(|peer| !asked.contains(peer)) {
                permit(q, "RemovePeerCluster", &[peer])?;
            }
            peers.clone_from(asked);
        }
    }
    change(q, |q, tx| {
        once(q, tx, input, |q| {
            let active = status(&row) == "ACTIVE";
            match status(&row) {
                "CREATING" | "UPDATING" => return Err(waiting(&row).into()),
                "DELETING" | "PENDING_DELETE" => {
                    let message = format!("The cluster {} is being deleted.", row.id);
                    return Err(conflict(&row.id, message).into());
                }
                _ => {}
            }
            let now = clock(q.env.now);
            if let Some(protected) = protected {
                row.document
                    .insert("deletionProtectionEnabled".into(), Raw::Bool(protected));
            }
            if let Some(key) = key {
                let details = encryption(q, tx, key, "UPDATING")?;
                row.document.insert("encryptionDetails".into(), details);
                schedule(&mut row.document, now, "");
            }
            if active {
                if regional.is_some() {
                    return Err(invalid("multiRegionProperties can change only while the cluster is in PENDING_SETUP.").into());
                }
                set(&mut row.document, "status", "UPDATING");
                schedule(&mut row.document, now, "ACTIVE");
                return save(tx, row, out);
            }
            // The cluster waits for its setup until both clusters name each other.
            if regional.is_some() {
                name(&mut row, &witness, &peers);
                for arn in &peers {
                    let mut other = peer(tx, &row.arn, &witness, arn)?;
                    if named(&other).1.is_empty() {
                        continue;
                    }
                    for half in [&mut row, &mut other] {
                        set(&mut half.document, "status", "CREATING");
                        schedule(&mut half.document, now, "ACTIVE");
                    }
                    write::update_row(tx, &other)?;
                }
            }
            save(tx, row, out)
        })
    })
}

pub(super) fn delete(
    q: &mut Call<'_, '_, '_, '_>,
    input: &Input,
    out: &mut Answers<'_, '_>,
) -> Result<Fields> {
    let id = allowed(q)?;
    let mut row = find(q.db, &q.call.region, id)?;
    change(q, |q, tx| {
        once(q, tx, input, |q| {
            let active = status(&row) == "ACTIVE";
            match status(&row) {
                "DELETING" | "PENDING_DELETE" => return answer(&mut row, out),
                "CREATING" | "UPDATING" => return Err(waiting(&row).into()),
                _ => {}
            }
            if flag(&row.document, "deletionProtectionEnabled") == Some(true) {
                return Err(refused(
                    "deletionProtectionEnabled",
                    format!(
                        "The cluster {} has deletion protection enabled; turn it off with UpdateCluster first.",
                        row.id
                    ),
                )
                .into());
            }
            let now = clock(q.env.now);
            set(&mut row.document, "status", "DELETING");
            schedule(&mut row.document, now, "DELETED");
            let peers = named(&row).1;
            let peer = match peers.first().filter(|_| active) {
                Some(arn) => match read::find_arn(tx, "dsql", arn) {
                    Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => None,
                    found => Some(found?),
                },
                None => None,
            };
            if let Some(mut peer) = peer {
                // A cluster waits for its peer, and both leave together.
                set(&mut row.document, "status", "PENDING_DELETE");
                cancel(&mut row.document);
                if status(&peer) == "PENDING_DELETE" {
                    schedule(&mut row.document, now, "DELETING");
                    schedule(&mut peer.document, now, "DELETING");
                    write::update_row(tx, &peer)?;
                }
            }
            save(tx, row, out)
        })
    })
}
