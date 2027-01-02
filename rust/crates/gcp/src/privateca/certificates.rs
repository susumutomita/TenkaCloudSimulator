//! Certificates: what the rules of a pool and a template make of a request.
use super::policy::{apply, identify, merged, read};
use super::store::*;
use super::x509::{IssuerKey, Public, Request as SigningRequest};
use super::*;

const MOST: i64 = 1000;
/// Of the certificates and what was asked for them.
const MOST_BYTES: i64 = 16 << 20;

impl Asked {
    /// The names, the extensions and the key that a request is for.
    fn config(&self) -> Result<(CertificateConfig, Public)> {
        match (&self.config, self.request.is_empty()) {
            (Some(config), true) => {
                // Before the policies: they read the extensions by ID, which
                // loses a wrong or repeated one.
                policy::check_values(config.x509.as_ref())?;
                let public = x509::public_key(config.key.as_ref())?;
                Ok((config.clone(), public))
            }
            (None, false) => {
                let request = SigningRequest::decode(&self.request)?;
                let is_sequence = self.mode == SEQUENCE;
                let config = request.config(is_sequence)?;
                let subject = config.subject.subject.as_ref();
                if !is_sequence && subject.is_some_and(|s| !s.sequence.is_empty()) {
                    return Err(wrong(
                        "Only the subjectMode RDN_SEQUENCE keeps a subject that has a part twice, or one of another type than those of the message Subject.",
                    ));
                }
                Ok((config, request.public))
            }
            _ => Err(wrong("A certificate needs either config or pemCsr.")),
        }
    }

    /// Applies the rules of the pool and of the template to a request.
    fn template(
        &self,
        mut config: CertificateConfig,
        key: &Public,
        policy: &IssuancePolicy,
        template: &CertificateTemplate,
    ) -> Result<Template> {
        let has_config = self.config.is_some();
        let refuses = |m: &IssuanceModes| if has_config { !m.config } else { !m.request };
        if policy.modes.as_ref().is_some_and(refuses) {
            return Err(wrong(
                "The issuance policy of the pool does not allow this kind of request.",
            ));
        }
        x509::check_key(key, &policy.key_types)?;
        identify(policy.identity.as_ref(), &mut config.subject);
        identify(template.identity.as_ref(), &mut config.subject);
        config.x509 = Some(apply(policy, template, config.x509.as_ref())?);
        let mut made = Template::new(&config)?;
        if made.names_nobody() {
            return Err(wrong(
                "The certificate would have no subject and no subject alternative name.",
            ));
        }
        made.subject_key = key.id()?;
        Ok(made)
    }

    /// Sets the validity: what was asked for, cut to the policies and to the
    /// lives of the issuers.
    fn period(
        &self,
        made: &mut Template,
        policy: &IssuancePolicy,
        template: &CertificateTemplate,
        chain: &[Certificate],
        now: i128,
    ) -> Result<()> {
        let limits = [
            &self.lifetime,
            &policy.most_lifetime,
            &template.most_lifetime,
        ];
        let lifetime = limits.into_iter().flatten().map(|t| nanos(t)).min();
        let mut start = now - policy.backdate.as_deref().map_or(0, nanos);
        if let Some(asked) = self.not_before.as_deref().and_then(moment::parse) {
            if !policy.is_start_free {
                return Err(wrong(
                    "The issuance policy of the pool does not allow requestedNotBeforeTime.",
                ));
            }
            let first = i128::from(chain[0].not_before) * SECOND;
            if asked > now || asked < now - MOST_BACKDATE || asked < first {
                return Err(wrong(
                    "requestedNotBeforeTime must be in the last 48 hours and in the life of the certificate authority.",
                ));
            }
            start = asked;
        }
        made.valid(start, lifetime.unwrap_or_default());
        for issuer in chain {
            made.not_after = made.not_after.min(issuer.not_after);
        }
        Ok(())
    }
}

/// A stored certificate, with the chain of its issuers.
pub(super) struct Stored {
    pub seq: i64,
    pub id: String,
    pub authority: String,
    spec: Asked,
    certificate: Certificate,
    chain: Vec<Certificate>,
    created: i64,
    pub updated: i64,
    pub revoked: Option<(i64, String)>,
}

impl Stored {
    /// As the API shows it. ids are those of a path in its pool.
    pub fn reply(&self, ids: &[String]) -> Result<Value> {
        let mut reply = serde_json::to_value(&self.spec)?;
        let of_pool = |id: &String| [&ids[..2], std::slice::from_ref(id)].concat();
        if !self.id.is_empty() {
            reply["name"] = name(CERTIFICATE, &of_pool(&self.id)).into();
        }
        reply["issuerCertificateAuthority"] = name(AUTHORITY, &of_pool(&self.authority)).into();
        reply["pemCertificate"] = x509::encode("CERTIFICATE", &self.certificate.raw).into();
        reply["pemCertificateChain"] = x509::encode_chain(&self.chain);
        reply["certificateDescription"] = x509::description(&self.certificate)?;
        reply["createTime"] = at(self.created);
        reply["updateTime"] = at(self.updated);
        if let Some((time, reason)) = &self.revoked {
            reply["revocationDetails"] =
                json!({"revocationState": reason, "revocationTime": at(*time)});
        }
        Ok(reply)
    }

    /// Makes sure that it fits next to the others with this specification. When
    /// it does not, the other ones that expired go.
    fn make_room(&self, tx: &Transaction<'_>, spec: &str) -> Result<()> {
        let size = (spec.len() + self.certificate.raw.len()) as i64;
        for was_cleaned in [false, true] {
            let (count, used): (i64, i64) = tx.query_row(
                "SELECT count(*), coalesce(sum(length(CAST(spec AS BLOB))+length(certificate)), 0) FROM gcp_ca_certificates WHERE seq<>?",
                [self.seq],
                |r| Ok((r.get(0)?, r.get(1)?)),
            )?;
            if count < MOST && used + size <= MOST_BYTES {
                return Ok(());
            }
            if !was_cleaned {
                tx.execute(
                    "DELETE FROM gcp_ca_certificates WHERE expires<=? AND seq<>?",
                    [self.updated, self.seq],
                )?;
            }
        }
        Err(exhausted(format!(
            "The simulator stores at most {MOST} certificates that have not expired, with {} MiB. Delete a certificate authority first.",
            MOST_BYTES >> 20
        )))
    }

    fn keep(&self, tx: &Transaction<'_>, a: &Authority) -> Result<()> {
        let spec = serde_json::to_string(&self.spec)?;
        self.make_room(tx, &spec)?;
        let c = &self.certificate;
        tx.execute(
            "INSERT INTO gcp_ca_certificates(authority, pool, id, serial, spec, certificate, created, updated, expires) VALUES(?,?,?,?,?,?,?,?,?)",
            params![a.seq, a.pool, self.id, c.hex_serial(), spec, c.raw, self.created, self.updated, c.not_after * 1_000_000],
        )?;
        Ok(())
    }
}

pub(super) fn create(c: &Call<'_>) -> Result<Value> {
    let is_trial = flag(c, "validateOnly")?;
    let asked: Asked = read(c, "Certificate", Asked::FIELDS)?;
    if asked.mode == REFLECTED {
        return Err(wrong(
            "subjectMode REFLECTED_SPIFFE needs the identity of a workload, which the simulator does not have.",
        ));
    }
    if asked.lifetime.as_ref().is_none_or(|t| nanos(t) < SECOND) {
        return Err(wrong("lifetime must be at least one second."));
    }
    let (config, public) = asked.config()?;
    let ids = &c.call.ids;
    c.transact(|m| {
        let tx = m.transaction();
        let row = document::<CaPool>(tx, ids)?;
        let pool: CaPool = row.message()?;
        let policy = pool.policy.unwrap_or_default();
        let template = used_template(tx, &asked.template, &ids[0])?;
        let mut a = issuer(tx, c)?;
        let mut id = String::new();
        if pool.tier != DEVOPS && !is_trial {
            id = free_id(tx, c, row.seq)?;
        }
        let mut made = asked.template(config, &public, &policy, &template)?;
        asked.period(&mut made, &policy, &template, &a.chain, c.now)?;
        made.serial = x509::new_serial(c.host)?;
        if let Some(urls) = &a.spec.urls {
            made.issuer_urls.clone_from(&urls.issuers);
            made.list_urls.clone_from(&urls.lists);
        }
        let key = a.key(m)?;
        let own = &a.chain[0];
        let certificate = made.sign(&own.subject, &own.subject_key, &public, &key)?;
        x509::verify(&certificate, &a.chain, c.now)?;
        let stored = Stored {
            seq: 0,
            id,
            authority: a.id().into(),
            spec: asked,
            certificate,
            chain: a.chain.clone(),
            created: c.micros(),
            updated: c.micros(),
            revoked: None,
        };
        let mut reply = stored.reply(ids)?;
        if is_trial {
            if let Some(members) = reply.as_object_mut() {
                members.remove("pemCertificate");
            }
            return Ok(reply);
        }
        a.issued += 1;
        a.save(tx)?;
        if !stored.id.is_empty() {
            stored.keep(tx, &a)?;
        }
        Ok(reply)
    })
}

impl Authority {
    pub fn key(&self, m: &Material<'_>) -> Result<IssuerKey> {
        let material = m.get(Table::Authority, self.seq)?;
        IssuerKey::read(&self.spec.key.algorithm, &material)
    }
}

fn used_template(
    tx: &Transaction<'_>,
    template: &str,
    location: &str,
) -> Result<CertificateTemplate> {
    if template.is_empty() {
        return Ok(CertificateTemplate::default());
    }
    match ids(template, &["locations", "certificateTemplates"]) {
        Some(ids) if ids[0] == location => document::<CertificateTemplate>(tx, &ids)?.message(),
        _ => Err(wrong(
            "certificateTemplate must be the name of a template of this project and location.",
        )),
    }
}

/// The authority that the request names, or the enabled one of the pool that
/// has issued the least. An expired authority issues nothing, so it is only the
/// choice when all of them expired, and then signing says so.
fn issuer(tx: &Transaction<'_>, c: &Call<'_>) -> Result<Authority> {
    const GIVEN: &str = "issuingCertificateAuthorityId";
    let pool = &c.call.ids[..2];
    if c.call.query.contains_key(GIVEN) {
        let id = new_id(c, GIVEN)?.to_owned();
        let a = authority(tx, &[pool, &[id]].concat())?;
        a.in_state("issues nothing", &[ENABLED, STAGED])?;
        return Ok(a);
    }
    let rest = "AND d.location=? AND d.id=? AND a.state='ENABLED' ORDER BY a.issued, a.seq";
    let mut found = authorities(tx, rest, &[&pool[0], &pool[1]])?;
    if found.is_empty() {
        return Err(precondition(format!(
            "The pool {} has no certificate authority in the state ENABLED.",
            pool[1]
        )));
    }
    let lives = |a: &Authority| {
        let mut ends = a.chain.iter().map(|c| i128::from(c.not_after) * SECOND);
        ends.all(|end| c.now <= end)
    };
    let valid = found.iter().position(lives).unwrap_or(0);
    Ok(found.swap_remove(valid))
}

fn free_id(tx: &Transaction<'_>, c: &Call<'_>, pool: i64) -> Result<String> {
    let id = new_id(c, "certificateId")?.to_owned();
    let same: bool = tx.query_row(
        "SELECT count(*) FROM gcp_ca_certificates WHERE pool=? AND id=?",
        params![pool, id],
        |r| r.get(0),
    )?;
    if same {
        let ids = [&c.call.ids[..2], &[id]].concat();
        return Err(taken(&name(CERTIFICATE, &ids)));
    }
    Ok(id)
}

/// A row before its certificates are parsed.
type Raw = (Stored, [Vec<u8>; 2]);

/// Those of the pool in the path. The ones of a deleted authority do not show
/// until it is back.
fn rows(
    tx: &Transaction<'_>,
    ids: &[String],
    rest: &str,
    values: &[&dyn ToSql],
) -> Result<Vec<Raw>> {
    let row = document::<CaPool>(tx, ids)?;
    if row.message::<CaPool>()?.tier == DEVOPS {
        return Err(precondition(
            "The certificates of a pool of the tier DEVOPS are not stored. They cannot be read, listed or revoked.",
        ));
    }
    let all = [&[&row.seq as &dyn ToSql], values].concat();
    tx.prepare(&format!(
        "SELECT c.seq, c.id, a.id, c.spec, c.certificate, a.chain, c.created, c.updated, c.revoked, c.reason
 FROM gcp_ca_certificates c JOIN gcp_ca_authorities a ON a.seq=c.authority WHERE c.pool=? AND a.state<>'DELETED' {rest}"
    ))?
    .query_and_then(&*all, |r| {
        let revoked: Option<i64> = r.get(8)?;
        let reason: Option<String> = r.get(9)?;
        let stored = Stored {
            seq: r.get(0)?,
            id: r.get(1)?,
            authority: r.get(2)?,
            spec: serde_json::from_str(&r.get::<_, String>(3)?)?,
            certificate: Certificate::default(),
            chain: vec![],
            created: r.get(6)?,
            updated: r.get(7)?,
            revoked: revoked.map(|at| (at, reason.unwrap_or_default())),
        };
        Ok((stored, [r.get(4)?, r.get(5)?]))
    })?
    .collect()
}

fn parsed((mut stored, [certificate, chain]): Raw) -> Result<Stored> {
    stored.certificate = x509::parse_all(&certificate)?
        .pop()
        .ok_or("a certificate")?;
    stored.chain = x509::parse_all(&chain)?;
    Ok(stored)
}

pub(super) fn certificate(tx: &Transaction<'_>, ids: &[String]) -> Result<Stored> {
    let found = rows(tx, ids, "AND c.id=?", &[&ids[2]])?.pop();
    parsed(found.ok_or_else(|| not_found(&name(CERTIFICATE, ids)))?)
}

pub(super) fn get(c: &Call<'_>) -> Result<Value> {
    c.transact(|m| certificate(m.transaction(), &c.call.ids)?.reply(&c.call.ids))
}

pub(super) fn list(c: &Call<'_>) -> Result<Value> {
    let all = c.transact(|m| rows(m.transaction(), &c.call.ids, "ORDER BY c.id", &[]))?;
    let id = |raw: &Raw| raw.0.id.clone();
    let (page, next) = front::page(&c.call.query, "certificates", MAX_PAGE, all, id)?;
    let mut reply = Map::new();
    if !page.is_empty() {
        let shown = page.into_iter().map(|raw| parsed(raw)?.reply(&c.call.ids));
        let shown: Vec<Value> = shown.collect::<Result<_>>()?;
        reply.insert("certificates".into(), shown.into());
    }
    if let Some(next) = next {
        reply.insert("nextPageToken".into(), next.into());
    }
    Ok(reply.into())
}

pub(super) fn patch(c: &Call<'_>) -> Result<Value> {
    let given: Asked = read(c, "Certificate", Asked::FIELDS)?;
    c.transact(|m| {
        let tx = m.transaction();
        let mut stored = certificate(tx, &c.call.ids)?;
        stored.spec = merged(c, &["labels"], Asked::FIELDS, &stored.spec, &given)?;
        stored.updated = c.micros();
        let spec = serde_json::to_string(&stored.spec)?;
        stored.make_room(tx, &spec)?;
        tx.execute(
            "UPDATE gcp_ca_certificates SET spec=?, updated=? WHERE seq=?",
            params![spec, stored.updated, stored.seq],
        )?;
        stored.reply(&c.call.ids)
    })
}
