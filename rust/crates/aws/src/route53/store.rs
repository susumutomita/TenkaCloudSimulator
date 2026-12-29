//! A successful DML row count does not imply successful persistence.
//! Verify the final state after receipt insertion and retention triggers.
use super::*;
use crate::parameters::wire::encode;
type Records = BTreeMap<(String, String), Record>;
fn check(ok: bool) -> Result<()> {
    if ok { Ok(()) } else { Err(internal()) }
}
fn generate(host: &dyn Host, prefix: &str) -> Result<String> {
    Ok(format!(
        "{prefix}{}",
        id::random_hex::<15>(host)
            .map_err(|_| internal())?
            .to_ascii_uppercase()
    ))
}
fn defaults(name: &str) -> [Record; 2] {
    let make = |kind: &str, ttl, body: String| Record {
        name: name.into(),
        kind: kind.into(),
        ttl: Some(ttl),
        values: vec![body],
    };
    [
        make("NS", 172800, NS.into()),
        make(
            "SOA",
            900,
            format!("{NS} hostmaster.simulator.invalid. 1 7200 900 1209600 86400"),
        ),
    ]
}
pub(super) fn zone(tx: &Transaction<'_>, id: &str) -> Result<Zone> {
    tx.query_row("SELECT id,name,reference,comment,(SELECT count(*) FROM aws_route53_records WHERE zone=?1) FROM aws_route53_zones WHERE id=?1",[id],|r|Ok(Zone{id:r.get(0)?,name:r.get(1)?,reference:r.get(2)?,comment:r.get(3)?,count:r.get(4)?})).optional()?.ok_or_else(||Error("NoSuchHostedZone","Hosted zone does not exist.".into()))
}
fn records(tx: &Transaction<'_>, id: &str) -> Result<Records> {
    let mut stmt=tx.prepare("SELECT r.name,r.type,r.document,z.name FROM aws_route53_records r JOIN aws_route53_zones z ON z.id=r.zone WHERE r.zone=?")?;
    let mut rows = stmt.query([id])?;
    let mut out = Records::new();
    while let Some(row) = rows.next()? {
        let key = (row.get::<_, String>(0)?, row.get::<_, String>(1)?);
        let rec: Record = serde_json::from_str(&row.get::<_, String>(2)?)?;
        let name: String = row.get(3)?;
        check(key.0 == rec.name && key.1 == rec.kind)?;
        if matches!(rec.kind.as_str(), "NS" | "SOA") {
            check(defaults(&name).contains(&rec))?;
        } else {
            check(rec.clone().canonical(&name).map_err(|_| internal())? == rec)?;
        }
        out.insert(key, rec);
    }
    Ok(out)
}
fn save(tx: &Transaction<'_>, id: &str, r: &Record) -> Result<()> {
    check(
        tx.execute(
            "INSERT INTO aws_route53_records(zone,name,type,document) VALUES(?,?,?,?)",
            params![id, r.name, r.kind, encode(r)],
        )? == 1,
    )
}
fn receipt(tx: &Transaction<'_>, host: &dyn Host, comment: String) -> Result<Receipt> {
    let count = || {
        tx.query_row("SELECT count(*) FROM aws_route53_changes", [], |r| {
            r.get::<_, i64>(0)
        })
    };
    let n = count()?;
    check(n <= 10000)?;
    if n == 10000 {
        check(tx.execute("DELETE FROM aws_route53_changes WHERE rowid=(SELECT min(rowid) FROM aws_route53_changes)",[])?==1)?;
    }
    let id = generate(host, "C")?;
    let r = Receipt {
        id: format!("/change/{id}"),
        status: "INSYNC".into(),
        submitted_at: clock::timestamp(host).map_err(|_| internal())?,
        comment,
    };
    let doc = encode(&r);
    check(tx.execute("INSERT INTO aws_route53_changes VALUES(?,?)", [&id, &doc])? == 1)?;
    let saved: String = tx.query_row(
        "SELECT document FROM aws_route53_changes WHERE id=?",
        [&id],
        |r| r.get(0),
    )?;
    check(saved == doc && count()? == (n + 1).min(10000))?;
    Ok(r)
}
pub(super) fn get_change(tx: &Transaction<'_>, id: &str) -> Result<Receipt> {
    let doc: String = tx
        .query_row(
            "SELECT document FROM aws_route53_changes WHERE id=?",
            [id],
            |r| r.get(0),
        )
        .optional()?
        .ok_or_else(|| Error("NoSuchChange", "Change does not exist.".into()))?;
    Ok(serde_json::from_str(&doc)?)
}
pub(super) fn create(
    tx: &Transaction<'_>,
    host: &dyn Host,
    name: String,
    reference: String,
    comment: String,
) -> Result<(Zone, Receipt)> {
    let name = dns::name(&name)?;
    if name.matches('.').count() < 2 {
        return Err(invalid("Public zones require at least two DNS labels."));
    }
    if !(1..=128).contains(&reference.len())
        || !dns::text(&reference)
        || comment.len() > 256
        || !dns::text(&comment)
    {
        return Err(invalid(
            "CallerReference (1..128) and Comment (0..256) must be valid text.",
        ));
    }
    if tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM aws_route53_zones WHERE reference=?)",
        [&reference],
        |r| r.get::<_, bool>(0),
    )? {
        return Err(Error(
            "HostedZoneAlreadyExists",
            "CallerReference has already been used; use GetHostedZone for the existing zone."
                .into(),
        ));
    }
    if tx.query_row("SELECT count(*) FROM aws_route53_zones", [], |r| {
        r.get::<_, i64>(0)
    })? >= 100
    {
        return Err(Error(
            "TooManyHostedZones",
            "Simulator permits 100 public zones.".into(),
        ));
    }
    let id = generate(host, "Z")?;
    check(
        tx.execute(
            "INSERT INTO aws_route53_zones VALUES(?,?,?,?)",
            [&id, &name, &reference, &comment],
        )? == 1,
    )?;
    let entries = defaults(&name);
    for r in &entries {
        save(tx, &id, r)?;
    }
    let change = receipt(tx, host, String::new())?;
    let (z, saved) = snapshot(tx, &id)?;
    check(
        z.id == id
            && z.name == name
            && z.reference == reference
            && z.comment == comment
            && z.count == 2
            && saved == entries,
    )?;
    Ok((z, change))
}
pub(super) fn snapshot(tx: &Transaction<'_>, id: &str) -> Result<(Zone, Vec<Record>)> {
    Ok((zone(tx, id)?, records(tx, id)?.into_values().collect()))
}
pub(super) fn change(
    tx: &Transaction<'_>,
    host: &dyn Host,
    id: &str,
    comment: String,
    changes: Vec<Change>,
) -> Result<Receipt> {
    if !(1..=100).contains(&changes.len()) || comment.len() > 256 || !dns::text(&comment) {
        return Err(invalid(
            "Batch requires 1..100 changes and a bounded comment.",
        ));
    }
    let zone = zone(tx, id)?;
    let mut state = records(tx, id)?;
    let previous = state.len();
    let bad = |s: &str| Error("InvalidChangeBatch", s.into());
    for change in changes {
        let r = change.record.canonical(&zone.name)?;
        let key = (r.name.clone(), r.kind.clone());
        match change.action.as_str() {
            "CREATE" if state.contains_key(&key) => return Err(bad("Record already exists.")),
            "UPSERT" | "CREATE" => {
                state.insert(key, r);
            }
            "DELETE" => {
                if state.remove(&key) != Some(r) {
                    return Err(bad("DELETE must exactly match an existing record."));
                }
            }
            _ => return Err(invalid("Action must be CREATE, UPSERT or DELETE.")),
        }
    }
    if state.len() > 1000 {
        return Err(bad("Simulator permits 1000 RRsets per zone."));
    }
    if state
        .keys()
        .any(|(name, kind)| kind != "CNAME" && state.contains_key(&(name.clone(), "CNAME".into())))
    {
        return Err(bad("CNAME cannot coexist with other record types."));
    }
    check(tx.execute("DELETE FROM aws_route53_records WHERE zone=?", [id])? == previous)?;
    for r in state.values() {
        save(tx, id, r)?;
    }
    let result = receipt(tx, host, comment)?;
    check(records(tx, id)? == state)?;
    Ok(result)
}
pub(super) fn remove(tx: &Transaction<'_>, host: &dyn Host, id: &str) -> Result<Receipt> {
    if zone(tx, id)?.count != 2 {
        return Err(Error(
            "HostedZoneNotEmpty",
            "Delete non-default records before deleting the zone.".into(),
        ));
    }
    check(tx.execute("DELETE FROM aws_route53_zones WHERE id=?", [id])? == 1)?;
    let result = receipt(tx, host, String::new())?;
    let remaining:i64=tx.query_row("SELECT (SELECT count(*) FROM aws_route53_zones WHERE id=?1)+(SELECT count(*) FROM aws_route53_records WHERE zone=?1)",[id],|r|r.get(0))?;
    check(remaining == 0)?;
    Ok(result)
}
