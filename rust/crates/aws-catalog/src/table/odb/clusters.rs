//! VM cluster metadata. Only authorized catalog references are resolved.
use super::super::Input;
use super::{
    AUTO, Failure, Fields, INFRA, Lookup, NETWORK, Raw, Row, VM, identified, refusal, status,
    string, text,
    validation::{self, invalid},
};
use crate::{
    generate::Generator,
    mutation,
    references::Result,
    store::{
        self, page, read,
        replay::{Intent, Replay},
        write,
    },
    tags,
    value::{Canonical, project},
};
use rusqlite::Connection;
type Request<'a, 'b, 'c, 'd> = Lookup<'a, 'b, 'c, 'd>;

fn arn(q: &Request<'_, '_, '_, '_>, kind: &str, id: &str) -> String {
    if id.starts_with("arn:") {
        return id.into();
    }
    format!(
        "arn:aws:odb:{}:{}:{kind}/{id}",
        q.call.region, q.env.account
    )
}
fn row(db: &Connection, region: &str, kind: &str, id: &str) -> Result<Row> {
    match read::find_identity(db, "odb", region, kind, "", id) {
        Ok(r) => Ok(r),
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => Err(identified(
            refusal(
                "notfound",
                "ResourceNotFoundException",
                format!("The {kind} {id} does not exist."),
            ),
            kind,
            id,
        )
        .into()),
        Err(e) => Err(e.into()),
    }
}
fn created(r: &Row) -> Fields {
    let id = format!("{}Id", r.kind);
    r.document
        .iter()
        .filter(|(k, _)| {
            **k == id || matches!(k.as_str(), "displayName" | "status" | "statusReason")
        })
        .map(|(k, v)| (k.clone(), v.clone()))
        .collect()
}
fn prepare(q: &mut Request<'_, '_, '_, '_>, kind: &str) -> Result<Row> {
    let res = q
        .call
        .service
        .definition()
        .resources
        .iter()
        .find(|res| res["Kind"] == kind)
        .ok_or(store::Error::Invalid("missing ODB resource"))?;
    let name = string(q.input, "displayName").to_owned();
    let id = Generator::parse(text(res, "ID"))
        .and_then(|g| g.issue(&name, q.env.entropy))
        .map_err(|_| store::Error::Invalid("ODB identifier generation failed"))?;
    let mut r = Row {
        service: "odb".into(),
        kind: kind.into(),
        name,
        id,
        region: q.call.region.clone(),
        ..Row::default()
    };
    r.arn = q.env.arn(text(res, "ARN"), &r, None, q.input);
    r.document = q.input.clone();
    for key in [
        "clientToken",
        "tags",
        "cloudExadataInfrastructureId",
        "odbNetworkId",
        "scanListenerPortTcp",
    ] {
        r.document.remove(key);
    }
    r.document
        .insert(text(res, "IDMember").into(), Raw::String(r.id.clone()));
    r.document
        .insert(text(res, "ARNMember").into(), Raw::String(r.arn.clone()));
    status(&mut r.document);
    r.document.insert(
        "createdAt".into(),
        Canonical::Timestamp(q.env.now)
            .stored()
            .map_err(Failure::from)?,
    );
    if kind == VM {
        for (key, value) in [("licenseModel", "LICENSE_INCLUDED"), ("timeZone", "UTC")] {
            r.document
                .entry(key.into())
                .or_insert_with(|| Raw::String(value.into()));
        }
        r.document.insert(
            "listenerPort".into(),
            q.input
                .get("scanListenerPortTcp")
                .cloned()
                .unwrap_or_else(|| Raw::Number("1521".into())),
        );
    }
    if let Some(Raw::Object(values)) = q.input.get("tags") {
        for (key, value) in values {
            let Raw::String(s) = value else {
                return Err(invalid("Invalid tag value.").into());
            };
            r.tags.insert(key.clone(), s.clone());
        }
    }
    tags::check_limit(q.call.service, &r.tags).map_err(Failure::from)?;
    Ok(r)
}
fn create(q: &mut Request<'_, '_, '_, '_>, kind: &str, input: &Input) -> Result<Fields> {
    validation::cluster(kind, q.input)?;
    let mut r = prepare(q, kind)?;
    let infra_id = string(q.input, "cloudExadataInfrastructureId");
    let net_id = string(q.input, "odbNetworkId");
    q.auth
        .authorize(&arn(q, "cloud-exadata-infrastructure", infra_id))?;
    q.auth.authorize(&arn(q, "odb-network", net_id))?;
    if kind == VM {
        q.auth.action("odb:CreateDbNode", &arn(q, "db-node", "*"))?;
    }
    if q.input.contains_key("tags") {
        q.auth.action("odb:TagResource", &r.arn)?;
    }
    let now = q.env.now.unix_timestamp();
    let tx = mutation::begin(q.call.request, q.db)?;
    if let Some(intent) = Intent::new(&r, q.call.name, input, "clientToken", None)? {
        match intent.create_replay(&tx, now)? {
            Replay::Current(previous) => return Ok(created(&previous)),
            Replay::Miss => {}
            Replay::CheckBillingConflict(_) => {
                return Err(store::Error::Invalid("unexpected ODB replay result").into());
            }
        }
    }
    let infra = row(&tx, &r.region, INFRA, infra_id)?;
    let network = row(&tx, &r.region, NETWORK, net_id)?;
    for field in ["availabilityZoneId", "availabilityZone"] {
        if let (Some(a), Some(b)) = (infra.document.get(field), network.document.get(field))
            && a != b
        {
            return Err(invalid("The ODB network and the Exadata infrastructure are in different Availability Zones; a VM cluster can be deployed only into the AZ of both.").into());
        }
    }
    let others = read::list(&tx, "odb", &r.region, kind, "")?;
    if others.len() >= 10 {
        let mut f = identified(
            refusal(
                "limit",
                "ServiceQuotaExceededException",
                format!("A Region holds at most 10 {kind} resources in the simulator."),
            ),
            kind,
            &r.id,
        );
        f.fields
            .insert("quotaCode".into(), Raw::String("simulator-limit".into()));
        return Err(f.into());
    }
    let host = string(q.input, "hostname");
    if kind == VM
        && let Some(other) = others.iter().find(|o| {
            string(&o.document, "odbNetworkId") == network.id
                && string(&o.document, "hostname").to_lowercase() == host.to_lowercase()
        })
    {
        return Err(identified(
            refusal(
                "conflict",
                "ConflictException",
                format!(
                    "The hostname {host} is already used by the VM cluster {} in this ODB network.",
                    other.id
                ),
            ),
            kind,
            &other.id,
        )
        .into());
    }
    r.document
        .insert("cloudExadataInfrastructureId".into(), Raw::String(infra.id));
    r.document
        .insert("odbNetworkId".into(), Raw::String(network.id));
    r.seq = write::next_seq(&tx)?;
    write::insert_row(&tx, &r)?;
    if let Some(intent) = Intent::new(&r, q.call.name, input, "clientToken", None)? {
        intent.record(&tx, now)?;
    }
    mutation::commit(q.call.request, tx)?;
    Ok(created(&r))
}

fn list(q: &mut Request<'_, '_, '_, '_>, kind: &str) -> Result<Fields> {
    let id = string(q.input, "cloudExadataInfrastructureId");
    let filter = q.input.contains_key("cloudExadataInfrastructureId");
    let target = if filter {
        arn(q, "cloud-exadata-infrastructure", id)
    } else {
        "*".into()
    };
    q.auth.authorize(&target)?;
    let limit = match q.input.get("maxResults") {
        Some(Raw::Number(n)) => n
            .parse::<usize>()
            .map_err(|_| invalid("Invalid maxResults."))?,
        _ => 10,
    };
    let region = &q.call.region;
    let op = q.call.name;
    let after = match q.input.get("nextToken") {
        Some(Raw::String(t)) => page::page_after(t, op, region, id)
            .ok_or_else(|| invalid("The nextToken is not valid for this request."))?,
        _ => 0,
    };
    let tx = q.db.unchecked_transaction().map_err(store::Error::from)?;
    let parent = if filter {
        Some(row(&tx, region, INFRA, id)?.id)
    } else {
        None
    };
    let mut items = vec![];
    let mut out = Fields::new();
    let mut last = 0;
    for r in read::list(&tx, "odb", region, kind, "")? {
        if r.seq <= after
            || parent
                .as_ref()
                .is_some_and(|p| string(&r.document, "cloudExadataInfrastructureId") != p)
        {
            continue;
        }
        if items.len() == limit {
            out.insert(
                "nextToken".into(),
                Raw::String(page::page_token(op, region, id, last)),
            );
            break;
        }
        last = r.seq;
        items.push(Raw::Object(r.document));
    }
    out.insert(format!("{kind}s"), Raw::Array(items));
    Ok(out)
}

pub(in crate::table) fn run(q: &mut Request<'_, '_, '_, '_>, input: &Input) -> Result<Fields> {
    let name = q.call.name;
    let (kind, resource) = if name.contains("Autonomous") {
        (AUTO, "cloud-autonomous-vm-cluster")
    } else {
        (VM, "cloud-vm-cluster")
    };
    let fields = if name.starts_with("Create") {
        create(q, kind, input)?
    } else if name.starts_with("List") {
        list(q, kind)?
    } else {
        let id = string(q.input, &format!("{kind}Id"));
        q.auth.authorize(&arn(q, resource, id))?;
        if name.starts_with("Get") {
            let r = row(q.db, &q.call.region, kind, id)?;
            Fields::from([(kind.into(), Raw::Object(r.document))])
        } else {
            if kind == VM {
                q.auth.action("odb:DeleteDbNode", &arn(q, "db-node", "*"))?;
            }
            let tx = mutation::begin(q.call.request, q.db)?;
            let r = row(&tx, &q.call.region, kind, id)?;
            write::delete_row(&tx, &r)?;
            mutation::commit(q.call.request, tx)?;
            Fields::new()
        }
    };
    let model = q.call.service.model();
    let output = model.operations[name]
        .output
        .as_deref()
        .ok_or(store::Error::Invalid("missing ODB output"))?;
    match project(model, output, &Raw::Object(fields), 0) {
        Some(Raw::Object(doc)) => Ok(doc),
        _ => Err(store::Error::Invalid("cannot project ODB output").into()),
    }
}
