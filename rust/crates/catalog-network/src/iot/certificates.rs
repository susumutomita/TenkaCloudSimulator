//! Certificates of AWS IoT Core. They live in their own table, and a private
//! key is answered once and never stored.
use super::{
    BY_MARKER, answer, fields, flag, millis, not_found, object, paged, refuse, shown, words, x509,
};
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use tenka_sim_aws_catalog::{
    attach::{Attachment, Hook, Input, fault, issue, text},
    authorize::internal,
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::Raw,
    references::Result,
    store::{Error::Database, write},
    value::Failure,
};

pub(super) const HOOKS: &[Attachment] = &[
    ("iot.CreateKeysAndCertificate.handle", Hook::Handle(create)),
    (
        "iot.RegisterCertificateWithoutCA.handle",
        Hook::Handle(register),
    ),
    ("iot.DescribeCertificate.handle", Hook::Handle(describe)),
    ("iot.ListCertificates.handle", Hook::Handle(list)),
    ("iot.UpdateCertificate.handle", Hook::Handle(update)),
    ("iot.DeleteCertificate.handle", Hook::Handle(delete)),
];

// Simulator choices: the quotas page of AWS IoT Core states no count of
// certificates per Region.
const CERTIFICATES: i64 = 10_000;
/// PEM bytes of every certificate of the team.
const BYTES: i64 = 32 << 20;
/// The end of validity of the certificates that the simulator issues.
const UNTIL: (&str, i64) = ("20491231235959Z", 2_524_607_999_000);

pub(super) struct Certificate {
    id: String,
    status: String,
    mode: String,
    pem: String,
    generation: String,
    not_before: i64,
    not_after: i64,
    created: i64,
    updated: i64,
}

pub(super) fn arn(q: &Lookup<'_, '_, '_, '_>, id: &str) -> String {
    super::named(q, "cert", id)
}

fn state(message: &str) -> Failure {
    fault("conflict", "CertificateStateException", message)
}

fn conflict(message: &str) -> Failure {
    fault("conflict", "DeleteConflictException", message)
}

/// The identifier in the path. The model allows a prefix and upper case.
fn identifier(input: &Fields) -> String {
    let id = text(input, "certificateId");
    let id = id.strip_prefix("0x").unwrap_or(id);
    id.strip_prefix("0X").unwrap_or(id).to_lowercase()
}

pub(super) fn read(db: &Connection, region: &str, id: &str) -> Result<Certificate> {
    let found = db
        .query_row(
            "SELECT id,status,mode,pem,not_before,not_after,created,updated,generation FROM aws_iot_certificates WHERE region=? AND id=?",
            [region, id],
            |row| {
                Ok(Certificate {
                    id: row.get(0)?,
                    status: row.get(1)?,
                    mode: row.get(2)?,
                    pem: row.get(3)?,
                    not_before: row.get(4)?,
                    not_after: row.get(5)?,
                    created: row.get(6)?,
                    updated: row.get(7)?,
                    generation: row.get(8)?,
                })
            },
        )
        .optional()
        .map_err(Database)?;
    Ok(found.ok_or_else(|| not_found(format!("The certificate {id} does not exist.")))?)
}

/// Insert after the documented duplicate check and the local budgets.
fn store(
    q: &Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    certificate: &Certificate,
) -> Result<()> {
    let region = q.call.region.as_str();
    let (count, used, exists): (i64, i64, bool) = tx
        .query_row(
            "SELECT (SELECT count(*) FROM aws_iot_certificates WHERE region=?1),
                (SELECT COALESCE(sum(length(CAST(pem AS BLOB))),0) FROM aws_iot_certificates),
                EXISTS(SELECT 1 FROM aws_iot_certificates WHERE region=?1 AND id=?2)",
            [region, &certificate.id],
            |row| Ok((row.get(0)?, row.get(1)?, row.get(2)?)),
        )
        .map_err(Database)?;
    if exists {
        let mut refusal = fault(
            "conflict",
            "ResourceAlreadyExistsException",
            "The certificate is already registered.",
        );
        refusal.fields = fields([
            ("resourceId", words(&certificate.id)),
            ("resourceArn", words(arn(q, &certificate.id))),
        ]);
        return Err(refusal.into());
    }
    if count >= CERTIFICATES || used + certificate.pem.len() as i64 > BYTES {
        return Err(refuse(format!(
            "The simulator stores at most {CERTIFICATES} certificates per Region and 32 MiB of certificate PEM per team."
        ))
        .into());
    }
    let seq = write::next_seq(tx)?;
    write::exactly_one(tx.execute(
        "INSERT INTO aws_iot_certificates VALUES(?,?,?,?,?,?,?,?,?,?,?)",
        params![
            region,
            certificate.id,
            certificate.status,
            certificate.mode,
            certificate.pem,
            certificate.not_before,
            certificate.not_after,
            certificate.created,
            certificate.updated,
            certificate.generation,
            seq
        ],
    ))?;
    Ok(())
}

fn digest(der: &[u8]) -> String {
    openssl::sha::sha256(der)
        .iter()
        .map(|b| format!("{b:02x}"))
        .collect()
}

fn create(q: &mut Lookup<'_, '_, '_, '_>, _: &Input, _: &mut Projection<'_, '_>) -> Result<Fields> {
    q.auth.authorize("*")?;
    let now = q.env.now;
    let mut serial = [0; 16];
    q.env.entropy.fill(&mut serial).map_err(|_| internal())?;
    serial[0] &= 0x7f;
    let issued = x509::issue(serial, now, UNTIL.0).map_err(|_| internal())?;
    let active = flag(q.input, "setAsActive");
    let certificate = Certificate {
        id: digest(&issued.der),
        status: if active { "ACTIVE" } else { "INACTIVE" }.into(),
        mode: "DEFAULT".into(),
        pem: x509::text(&issued.der),
        generation: issue(q, "hex:32")?,
        not_before: now.unix_timestamp() * 1000,
        not_after: UNTIL.1,
        created: millis(now),
        updated: millis(now),
    };
    let tx = mutation::begin(q.call.request, q.db)?;
    store(q, &tx, &certificate)?;
    mutation::commit(q.call.request, tx)?;
    answer(
        q,
        fields([
            ("certificateArn", words(arn(q, &certificate.id))),
            ("certificateId", words(certificate.id)),
            ("certificatePem", words(certificate.pem)),
            (
                "keyPair",
                object([
                    ("PublicKey", words(issued.public)),
                    ("PrivateKey", words(issued.private)),
                ]),
            ),
        ]),
    )
}

fn register(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let status = super::given(q.input, "status").unwrap_or("INACTIVE");
    if !matches!(status, "ACTIVE" | "INACTIVE") {
        return Err(refuse("status must be ACTIVE or INACTIVE; the other statuses cannot be set when a certificate is registered by the simulator.").into());
    }
    let accepted = x509::accept(text(q.input, "certificatePem"))
        .map_err(|reason| fault("validation", "CertificateValidationException", reason))?;
    q.auth.authorize("*")?;
    let now = millis(q.env.now);
    let certificate = Certificate {
        id: digest(&accepted.der),
        status: status.into(),
        mode: "SNI_ONLY".into(),
        pem: x509::text(&accepted.der),
        generation: issue(q, "hex:32")?,
        not_before: millis(accepted.not_before),
        not_after: millis(accepted.not_after),
        created: now,
        updated: now,
    };
    let tx = mutation::begin(q.call.request, q.db)?;
    store(q, &tx, &certificate)?;
    mutation::commit(q.call.request, tx)?;
    answer(
        q,
        fields([
            ("certificateArn", words(arn(q, &certificate.id))),
            ("certificateId", words(certificate.id)),
        ]),
    )
}

fn describe(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let id = identifier(q.input);
    let arn = arn(q, &id);
    q.auth.authorize(&arn)?;
    let found = read(q.db, &q.call.region, &id)?;
    let description = object([
        ("certificateArn", words(arn)),
        ("certificateId", words(found.id)),
        ("status", words(found.status)),
        ("certificatePem", words(found.pem)),
        ("ownedBy", words(q.env.account)),
        ("creationDate", shown(found.created)?),
        ("lastModifiedDate", shown(found.updated)?),
        ("generationId", words(found.generation)),
        ("certificateMode", words(found.mode)),
        (
            "validity",
            object([
                ("notBefore", shown(found.not_before)?),
                ("notAfter", shown(found.not_after)?),
            ]),
        ),
    ]);
    answer(q, fields([("certificateDescription", description)]))
}

/// Newest first unless the request asks for the oldest.
fn list(q: &mut Lookup<'_, '_, '_, '_>, _: &Input, _: &mut Projection<'_, '_>) -> Result<Fields> {
    q.auth.authorize("*")?;
    let ascending = flag(q.input, "ascendingOrder");
    let order = if ascending { "ASC" } else { "DESC" };
    let mut statement = q
        .db
        .prepare(&format!(
            "SELECT seq,id,status,mode,created FROM aws_iot_certificates WHERE region=? ORDER BY seq {order}"
        ))
        .map_err(Database)?;
    let found = statement
        .query_map([&q.call.region], |row| {
            let (id, created): (String, i64) = (row.get(1)?, row.get(4)?);
            let item = fields([
                ("certificateArn", words(arn(q, &id))),
                ("certificateId", words(id)),
                ("status", words(row.get::<_, String>(2)?)),
                ("certificateMode", words(row.get::<_, String>(3)?)),
            ]);
            Ok((row.get::<_, i64>(0)?, item, created))
        })
        .and_then(|rows| rows.collect::<rusqlite::Result<Vec<_>>>())
        .map_err(Database)?;
    let items = found
        .into_iter()
        .map(|(seq, mut item, created)| {
            item.insert("creationDate".into(), shown(created)?);
            Ok((seq, Raw::Object(item)))
        })
        .collect::<Result<Vec<_>>>()?;
    paged(q, items, order, ascending, &BY_MARKER, "certificates")
}

/// Whether the status changes. REVOKED is final.
fn change(from: &str, to: &str) -> std::result::Result<bool, Failure> {
    if from == to {
        return Ok(false);
    }
    if from == "REVOKED" {
        return Err(state("A revoked certificate's status cannot be changed."));
    }
    Ok(true)
}

fn update(q: &mut Lookup<'_, '_, '_, '_>, _: &Input, _: &mut Projection<'_, '_>) -> Result<Fields> {
    let id = identifier(q.input);
    let status = text(q.input, "newStatus");
    if !matches!(status, "ACTIVE" | "INACTIVE" | "REVOKED") {
        return Err(refuse("newStatus must be ACTIVE, INACTIVE or REVOKED: PENDING_TRANSFER and PENDING_ACTIVATION are internal to AWS IoT and REGISTER_INACTIVE is deprecated.").into());
    }
    let arn = arn(q, &id);
    q.auth.authorize(&arn)?;
    let generation = issue(q, "hex:32")?;
    let region = &q.call.region;
    let tx = mutation::begin(q.call.request, q.db)?;
    let found = read(&tx, region, &id)?;
    if change(&found.status, status)? {
        write::exactly_one(tx.execute(
            "UPDATE aws_iot_certificates SET status=?, updated=?, generation=? WHERE region=? AND id=? AND generation=?",
            params![status, millis(q.env.now), generation, region, id, found.generation],
        ))?;
    }
    mutation::commit(q.call.request, tx)?;
    Ok(Fields::new())
}

/// Whether a certificate in this state can go.
fn removable(
    status: &str,
    things: i64,
    policies: i64,
    force: bool,
) -> std::result::Result<(), Failure> {
    if status == "ACTIVE" {
        return Err(state(
            "An ACTIVE certificate cannot be deleted; set it INACTIVE with UpdateCertificate first.",
        ));
    }
    if things > 0 {
        return Err(conflict(
            "The certificate is attached to a thing; detach it with DetachThingPrincipal first.",
        ));
    }
    if policies > 0 && !force {
        return Err(conflict(
            "The certificate has attached policies; detach them with DetachPolicy or use forceDelete.",
        ));
    }
    Ok(())
}

fn delete(q: &mut Lookup<'_, '_, '_, '_>, _: &Input, _: &mut Projection<'_, '_>) -> Result<Fields> {
    let id = identifier(q.input);
    let arn = arn(q, &id);
    q.auth.authorize(&arn)?;
    let region = &q.call.region;
    let tx = mutation::begin(q.call.request, q.db)?;
    let found = read(&tx, region, &id)?;
    let (things, policies) = tx
        .query_row(
            "SELECT (SELECT count(*) FROM aws_iot_thing_principals WHERE region=?1 AND certificate=?2),(SELECT count(*) FROM aws_iot_policy_targets WHERE region=?1 AND certificate=?2)",
            [region, &id],
            |row| Ok((row.get(0)?, row.get(1)?)),
        )
        .map_err(Database)?;
    removable(
        &found.status,
        things,
        policies,
        flag(q.input, "forceDelete"),
    )?;
    tx.execute(
        "DELETE FROM aws_iot_policy_targets WHERE region=? AND certificate=?",
        [region, &id],
    )
    .map_err(Database)?;
    write::exactly_one(tx.execute(
        "DELETE FROM aws_iot_certificates WHERE region=? AND id=? AND generation=?",
        [region, &id, &found.generation],
    ))?;
    mutation::commit(q.call.request, tx)?;
    Ok(Fields::new())
}
