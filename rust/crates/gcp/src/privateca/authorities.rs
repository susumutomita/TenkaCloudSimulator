//! Certificate authorities: how they are made, put under an issuer, and go.
use super::policy::{merged, read};
use super::store::*;
use super::x509::{IssuerKey, Public, issued_by};
use super::*;

const SELF_SIGNED: &str = "SELF_SIGNED";
const MOST: usize = 20;
const MAX_CHAIN: usize = 10;

impl CertificateAuthority {
    fn check(&self) -> Result<()> {
        let is_short = self.lifetime.as_ref().is_none_or(|t| nanos(t) < SECOND);
        let Some(config) = &self.config else {
            return Err(wrong(INCOMPLETE));
        };
        if self.kind.is_empty() || self.key.algorithm.is_empty() || is_short {
            return Err(wrong(INCOMPLETE));
        }
        if config.key.is_some() {
            return Err(wrong(
                "config.publicKey is not for an authority: the simulator makes the key that keySpec describes.",
            ));
        }
        if let Some(urls) = &self.urls {
            x509::check_urls(&urls.issuers)?;
            x509::check_urls(&urls.lists)?;
        }
        Ok(())
    }

    /// The certificate that it asks for, without its key.
    fn template(&self) -> Result<Template> {
        let template = Template::new(self.config.as_ref().ok_or("a checked config")?)?;
        if !template.is_ca || !template.signs_certificates_and_lists() {
            return Err(wrong(
                "config.x509Config of an authority needs caOptions.isCa, and certSign and crlSign in keyUsage.baseKeyUsage.",
            ));
        }
        if x509::is_empty_name(&template.subject) {
            return Err(wrong("An authority needs a subject."));
        }
        template.sample()?;
        Ok(template)
    }
}
const INCOMPLETE: &str =
    "An authority needs type, config, keySpec.algorithm and a lifetime of at least one second.";

fn message(c: &Call<'_>) -> Result<CertificateAuthority> {
    read(c, "CertificateAuthority", CertificateAuthority::FIELDS)
}

pub(super) fn create(c: &Call<'_>) -> Result<Value> {
    let id = new_id(c, "certificateAuthorityId")?;
    let given = message(c)?;
    given.check()?;
    if given.subordinate.is_some() {
        return Err(wrong(
            "subordinateConfig is set when the authority is activated.",
        ));
    }
    // All that can be refused is refused before a key is made.
    let mut template = given.template()?;
    let ids = [&c.call.ids[..2], &[id.to_owned()]].concat();
    let room = |m: &Material<'_>| {
        let tx = m.transaction();
        let pool = document::<CaPool>(tx, &ids[..2])?.seq;
        let same: bool = tx.query_row(
            "SELECT count(*) FROM gcp_ca_authorities WHERE pool=? AND id=?",
            params![pool, id],
            |r| r.get(0),
        )?;
        if same {
            return Err(taken(&name(AUTHORITY, &ids)));
        }
        check_room(tx, 1)?;
        Ok(pool)
    };
    c.transact(room)?;
    let key = IssuerKey::generate(&given.key.algorithm, &LINE)?;
    let mut a = Authority {
        seq: 0,
        pool: 0,
        ids: ids.clone(),
        state: STAGED.into(),
        tier: String::new(),
        publishes: false,
        created: c.micros(),
        updated: c.micros(),
        deleted: None,
        purge_at: None,
        request: vec![],
        chain: vec![],
        issued: 0,
        last_list: 0,
        spec: given,
    };
    if a.spec.kind == SELF_SIGNED {
        let lifetime = nanos(a.spec.lifetime.as_deref().unwrap_or_default());
        template.valid(c.now, lifetime);
        template.serial = x509::new_serial(c.host)?;
        let public = Public::of(&key)?;
        template.subject_key = public.id()?;
        let own = (template.subject.clone(), template.subject_key.clone());
        a.chain = vec![template.sign(&own.0, &own.1, &public, &key)?];
    } else {
        a.request = x509::request(&template, &key)?;
        a.state = AWAITING.into();
        a.purge_at = Some(micros(c.now + GRACE));
    }
    let material = key.material()?;
    operate(c, "create", |m| {
        a.pool = room(m)?;
        a.seq = m.transaction().query_row(
            "INSERT INTO gcp_ca_authorities(pool, id, spec, state, created, updated, request) VALUES(?,?,'{}',?,?,?,?) RETURNING seq",
            params![a.pool, id, a.state, a.created, a.updated, (!a.request.is_empty()).then_some(&a.request)],
            |r| r.get(0),
        )?;
        m.put(Table::Authority, a.seq, &material)?;
        changed(m, &a)
    })
}

/// Refuses when there would be too many. A deleted one takes the place of a
/// live one only when it comes back.
fn check_room(tx: &Transaction<'_>, more: usize) -> Result<()> {
    let all = authorities(tx, "", &[])?;
    let live = all.iter().filter(|a| a.state != DELETED).count();
    if live >= MOST || all.len() + more > 2 * MOST {
        return Err(exhausted(format!(
            "The simulator stores at most {MOST} certificate authorities, and as many deleted ones in their grace period. Delete one with skipGracePeriod first."
        )));
    }
    Ok(())
}

/// Stores an authority and is its reply.
fn changed(m: &Material<'_>, a: &Authority) -> Result<(String, Option<Changed>)> {
    a.save(m.transaction())?;
    let stored = authority(m.transaction(), &a.ids)?;
    Ok((a.name(), Some((stored.reply()?, "CertificateAuthority"))))
}

pub(super) fn get(c: &Call<'_>) -> Result<Value> {
    c.transact(|m| authority(m.transaction(), &c.call.ids)?.reply())
}

/// The authorities of the pool in the path, by their IDs.
fn of_pool(m: &Material<'_>, c: &Call<'_>, rest: &str) -> Result<Vec<Authority>> {
    let (tx, ids) = (m.transaction(), &c.call.ids);
    document::<CaPool>(tx, ids)?;
    let rest = format!("AND d.location=? AND d.id=? {rest} ORDER BY a.id");
    authorities(tx, &rest, &[&ids[0], &ids[1]])
}

pub(super) fn list(c: &Call<'_>) -> Result<Value> {
    let all = c.transact(|m| {
        let all = of_pool(m, c, "")?;
        let shown = all.iter().map(|a| Ok((a.name(), a.reply()?)));
        shown.collect::<Result<Vec<_>>>()
    })?;
    listed(c, "certificateAuthorities", all)
}

pub(super) fn fetch_request(c: &Call<'_>) -> Result<Value> {
    c.transact(|m| {
        let a = authority(m.transaction(), &c.call.ids)?;
        a.in_state("has no signing request", &[AWAITING])?;
        Ok(json!({"pemCsr": x509::encode("CERTIFICATE REQUEST", &a.request)}))
    })
}

pub(super) fn fetch_chains(c: &Call<'_>) -> Result<Value> {
    let _: Map<String, Value> = read(c, "FetchCaCertsRequest", &[])?;
    c.transact(|m| {
        let all = of_pool(m, c, "AND a.state IN ('ENABLED','DISABLED','STAGED')")?;
        let chain = |a: &Authority| json!({"certificates": x509::encode_chain(&a.chain)});
        let chains: Vec<Value> = all.iter().map(chain).collect();
        Ok(json!({"caCerts": chains}))
    })
}

/// Runs a change of the authority in the path, which must be in one of these
/// states.
fn change(
    c: &Call<'_>,
    verb: &str,
    why: &str,
    states: &[&str],
    work: impl FnOnce(&Material<'_>, &mut Authority) -> Result<()>,
) -> Result<Value> {
    operate(c, verb, |m| {
        let mut a = authority(m.transaction(), &c.call.ids)?;
        a.in_state(why, states)?;
        work(m, &mut a)?;
        a.updated = c.micros();
        changed(m, &a)
    })
}

pub(super) fn patch(c: &Call<'_>) -> Result<Value> {
    let given = message(c)?;
    let issuers = issuers(given.subordinate.as_ref())?;
    change(
        c,
        "update",
        "cannot be updated",
        &[ENABLED, STAGED],
        |m, a| {
            let changeable = ["labels", "subordinateConfig", "userDefinedAccessUrls"];
            let fields = CertificateAuthority::FIELDS;
            let next = merged(c, &changeable, fields, &a.spec, &given)?;
            next.check()?;
            let before = std::mem::replace(&mut a.spec, next).subordinate;
            if before == a.spec.subordinate {
                return Ok(());
            }
            if a.chain.len() < 2 {
                return Err(wrong(
                    "Only a subordinate authority that was activated has a subordinateConfig to change.",
                ));
            }
            let own = a.chain[0].clone();
            link(m, a, own, issuers, c.now)
        },
    )
}

/// Reads and checks the chain that a caller gives.
fn issuers(config: Option<&SubordinateConfig>) -> Result<Vec<Certificate>> {
    let Some(given) = config.and_then(|c| c.chain.as_ref()) else {
        return Ok(vec![]);
    };
    if !(1..MAX_CHAIN).contains(&given.certificates.len()) {
        return Err(wrong_length());
    }
    let read = given.certificates.iter();
    let chain: Vec<_> = read
        .map(|text| x509::decode_certificate(text))
        .collect::<Result<_>>()?;
    for (i, issuer) in chain.iter().enumerate() {
        issued_by(issuer, chain.get(i + 1).unwrap_or(issuer))?;
    }
    Ok(chain)
}

fn wrong_length() -> Fault {
    wrong(format!(
        "The chain of issuers needs 1 to {} certificates.",
        MAX_CHAIN - 1
    ))
}

/// Puts the authority with this certificate under the issuers of its
/// subordinateConfig. They are given if it has a chain.
fn link(
    m: &Material<'_>,
    a: &mut Authority,
    own: Certificate,
    given: Vec<Certificate>,
    now: i128,
) -> Result<()> {
    let either = "subordinateConfig needs either certificateAuthority or pemIssuerChain.";
    let Some(config) = &a.spec.subordinate else {
        return Err(wrong(either));
    };
    if config.authority.is_empty() == config.chain.is_none() {
        return Err(wrong(either));
    }
    let chain = if config.chain.is_some() {
        given
    } else {
        let Some(ids) = ids(&config.authority, AUTHORITY) else {
            return Err(wrong(
                "subordinateConfig.certificateAuthority must be the name of an authority of this project.",
            ));
        };
        let issuer = authority(m.transaction(), &ids)?;
        issuer.in_state("issues nothing", &[ENABLED, DISABLED, STAGED])?;
        issuer.chain
    };
    if !(1..MAX_CHAIN).contains(&chain.len()) {
        return Err(wrong_length());
    }
    issued_by(&own, &chain[0])?;
    x509::verify(&own, &chain, now)?;
    a.chain = [vec![own], chain].concat();
    Ok(())
}

pub(super) fn activate(c: &Call<'_>) -> Result<Value> {
    let given: Activation = read(c, "ActivateCertificateAuthorityRequest", Activation::FIELDS)?;
    let own = x509::decode_certificate(&given.certificate)?;
    let issuers = issuers(given.subordinate.as_ref())?;
    change(c, "activate", "cannot be activated", &[AWAITING], |m, a| {
        let request = x509::parse_request(&a.request)?;
        let is_kept = |asked: &x509::Extended| {
            let same = |x: &x509::Extended| x.id == asked.id && x.value == asked.value;
            own.extensions.iter().any(same)
        };
        let same = own.public.info == request.public.info
            && own.subject == request.subject
            && request.extensions.iter().all(is_kept);
        // Without a key ID a revocation list cannot name its issuer.
        if !same || own.subject_key.is_empty() {
            return Err(wrong(
                "Fields in the CSR were modified or removed in the signed CA certificate.",
            ));
        }
        a.spec.subordinate = given.subordinate;
        a.state = STAGED.into();
        a.purge_at = None;
        link(m, a, own, issuers, c.now)
    })
}

pub(super) fn enable(c: &Call<'_>) -> Result<Value> {
    let _: Map<String, Value> = read(c, "EnableCertificateAuthorityRequest", &[])?;
    change(
        c,
        "enable",
        "cannot be enabled",
        &[STAGED, DISABLED],
        |_, a| {
            a.state = ENABLED.into();
            Ok(())
        },
    )
}

pub(super) fn disable(c: &Call<'_>) -> Result<Value> {
    // Nothing in the simulator depends on an authority.
    let fields: Fields = &[("ignoreDependentResources", message::Kind::Flag)];
    let _: Map<String, Value> = read(c, "DisableCertificateAuthorityRequest", fields)?;
    change(
        c,
        "disable",
        "cannot be disabled",
        &[ENABLED, STAGED],
        |_, a| {
            a.state = DISABLED.into();
            Ok(())
        },
    )
}

pub(super) fn undelete(c: &Call<'_>) -> Result<Value> {
    let _: Map<String, Value> = read(c, "UndeleteCertificateAuthorityRequest", &[])?;
    change(c, "undelete", "is not deleted", &[DELETED], |m, a| {
        a.state = DISABLED.into();
        (a.deleted, a.purge_at) = (None, None);
        check_room(m.transaction(), 0)
    })
}

pub(super) fn delete(c: &Call<'_>) -> Result<Value> {
    let is_final = flag(c, "skipGracePeriod")?;
    let ignores = flag(c, "ignoreActiveCertificates")?;
    flag(c, "ignoreDependentResources")?;
    operate(c, "delete", |m| {
        let tx = m.transaction();
        let mut a = authority(tx, &c.call.ids)?;
        a.in_state("cannot be deleted", &[AWAITING, DISABLED, STAGED])?;
        let active: i64 = tx.query_row(
            "SELECT count(*) FROM gcp_ca_certificates WHERE authority=? AND revoked IS NULL AND expires>?",
            [a.seq, c.micros()],
            |r| r.get(0),
        )?;
        if active > 0 && !ignores {
            return Err(precondition(format!(
                "The certificate authority {} has {active} active certificates. Revoke them, or set ignoreActiveCertificates.",
                a.id()
            )));
        }
        // One that was never activated does not come back.
        let is_gone = is_final || a.state == AWAITING;
        a.state = DELETED.into();
        a.updated = c.micros();
        a.deleted = Some(a.updated);
        a.purge_at = Some(if is_gone {
            a.updated
        } else {
            micros(c.now + GRACE)
        });
        let reply = changed(m, &a)?;
        if is_gone {
            tx.execute("DELETE FROM gcp_ca_authorities WHERE seq=?", [a.seq])?;
        }
        Ok(reply)
    })
}
