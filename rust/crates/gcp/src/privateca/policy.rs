//! The rules of a pool and of a template for what a certificate may have. Both
//! treat an extension as one unit, by the name that a policy has for it.
use super::*;

const CONFLICT: &str = "both set the extension";

/// An extension that parameters set.
#[derive(Clone)]
enum Part {
    Base(BaseKeyUsage),
    Extended(KeyUsage),
    Authority(CaOptions),
    Policies(Vec<ObjectId>),
    Ocsp(Vec<String>),
    Constraints(NameConstraints),
    Other(Extension),
}
type Parts = BTreeMap<String, Part>;

fn parts(given: Option<&X509Parameters>) -> Parts {
    let mut parts = Parts::new();
    let Some(p) = given else { return parts };
    let [_, base, extended, authority, policies, ocsp, constraints] =
        [0, 1, 2, 3, 4, 5, 6].map(|i| PARTS[i]);
    let mut put = |name: &str, part: Option<Part>| {
        if let Some(part) = part {
            parts.insert(name.into(), part);
        }
    };
    if let Some(usage) = &p.usage {
        put(base, usage.base.clone().map(Part::Base));
        let is_set = usage.extended.is_some() || !usage.unknown.is_empty();
        let rest = KeyUsage {
            base: None,
            ..usage.clone()
        };
        put(extended, is_set.then_some(Part::Extended(rest)));
    }
    put(authority, p.authority.clone().map(Part::Authority));
    let some = !p.policies.is_empty();
    put(policies, some.then(|| Part::Policies(p.policies.clone())));
    let some = !p.ocsp.is_empty();
    put(ocsp, some.then(|| Part::Ocsp(p.ocsp.clone())));
    put(constraints, p.constraints.clone().map(Part::Constraints));
    for extension in &p.additional {
        // Another ID was refused before.
        if let Ok(id) = extension.id.text() {
            put(&id, Some(Part::Other(extension.clone())));
        }
    }
    parts
}

/// The reverse of parts.
fn assemble(parts: Parts) -> X509Parameters {
    let (mut p, mut usage) = (X509Parameters::default(), KeyUsage::default());
    for part in parts.into_values() {
        match part {
            Part::Base(part) => usage.base = Some(part),
            Part::Extended(part) => (usage.extended, usage.unknown) = (part.extended, part.unknown),
            Part::Authority(part) => p.authority = Some(part),
            Part::Policies(part) => p.policies = part,
            Part::Ocsp(part) => p.ocsp = part,
            Part::Constraints(part) => p.constraints = Some(part),
            Part::Other(part) => p.additional.push(part),
        }
    }
    p.usage = (usage != KeyUsage::default()).then_some(usage);
    p
}

/// Whether the extension may pass. Without constraints each one may.
fn allows(constraints: Option<&ExtensionConstraints>, part: &str) -> bool {
    constraints.is_none_or(|c| {
        let named = |id: &ObjectId| id.text().is_ok_and(|id| id == part);
        c.known.iter().any(|known| known == part) || c.additional.iter().any(named)
    })
}

/// The extensions of a certificate: what the request asks for as far as both
/// policies let it pass, and the values that the policies set.
pub(super) fn apply(
    policy: &IssuancePolicy,
    template: &CertificateTemplate,
    asked: Option<&X509Parameters>,
) -> Result<X509Parameters> {
    let policies = [
        (parts(policy.values.as_ref()), policy.pass.as_ref()),
        (parts(template.values.as_ref()), template.pass.as_ref()),
    ];
    let mut result = parts(asked);
    result.retain(|name, _| policies.iter().all(|(_, pass)| allows(*pass, name)));
    let [(first, _), (second, _)] = &policies;
    for (values, (others, pass)) in [(first, &policies[1]), (second, &policies[0])] {
        for (name, value) in values {
            if others.contains_key(name) || !allows(*pass, name) {
                return Err(wrong(format!(
                    "The issuance policy of the pool and the certificate template conflict: {CONFLICT} {name}, or one sets it and the other does not let it pass."
                )));
            }
            result.insert(name.clone(), value.clone());
        }
    }
    Ok(assemble(result))
}

/// Takes the names away that a policy does not let pass.
pub(super) fn identify(constraints: Option<&IdentityConstraints>, asked: &mut SubjectConfig) {
    let Some(c) = constraints else { return };
    if !c.subject {
        asked.subject = None;
    }
    if !c.other_names {
        asked.other_names = None;
    }
}

fn check_pass(constraints: Option<&ExtensionConstraints>) -> Result<()> {
    let mut ids = constraints.iter().flat_map(|c| &c.additional);
    ids.try_for_each(|id| id.text().map(drop))
}

/// Refuses values that no certificate could have.
pub(super) fn check_values(given: Option<&X509Parameters>) -> Result<()> {
    if given.is_none() {
        return Ok(());
    }
    let config = CertificateConfig {
        x509: given.cloned(),
        ..Default::default()
    };
    Template::new(&config)?.sample().map(drop)
}

const SHORT: &str = "maximumLifetime must be at least one second.";
fn check_lifetime(most: Option<&String>) -> Result<()> {
    if most.is_some_and(|most| nanos(most) < SECOND) {
        return Err(wrong(SHORT));
    }
    Ok(())
}

/// One of the two resources that only hold what a caller sets.
pub(super) trait Document: Serialize + DeserializeOwned + Default {
    const COLLECTION: &'static str;
    /// Of the create method, with the ID.
    const PARAMETER: &'static str;
    const MESSAGE: &'static str;
    const MOST: usize;
    /// The fields that patch changes.
    const CHANGEABLE: &'static [&'static str];
    const SHAPE: Fields;
    /// Whether the message has its times.
    const IS_TIMED: bool;
    fn check(&self) -> Result<()>;
}

impl Document for CaPool {
    const COLLECTION: &'static str = "caPools";
    const PARAMETER: &'static str = "caPoolId";
    const MESSAGE: &'static str = "CaPool";
    const MOST: usize = 10;
    const CHANGEABLE: &'static [&'static str] = &["issuancePolicy", "publishingOptions", "labels"];
    const SHAPE: Fields = Self::FIELDS;
    const IS_TIMED: bool = false;

    fn check(&self) -> Result<()> {
        if self.tier.is_empty() {
            return Err(wrong("The tier of a pool is required."));
        }
        if let Some(o) = &self.publishing {
            if o.certificate || o.format == "DER" {
                return Err(wrong(
                    "The simulator publishes nothing at a URL, so publishCaCert must be false and encodingFormat PEM. With publishCrl the revocation lists are made for the methods of the API.",
                ));
            }
            if o.lists && self.tier == DEVOPS {
                return Err(wrong(
                    "A pool of the tier DEVOPS has no certificate revocation lists.",
                ));
            }
        }
        let Some(policy) = &self.policy else {
            return Ok(());
        };
        let is_wrong = |most: &String| policy.is_start_free || nanos(most) > MOST_BACKDATE;
        if policy.backdate.as_ref().is_some_and(is_wrong) {
            return Err(wrong(
                "backdateDuration must be at most 48 hours and cannot be used with allowRequesterSpecifiedNotBeforeTime.",
            ));
        }
        check_lifetime(policy.most_lifetime.as_ref())?;
        let mut types = policy.key_types.iter();
        if types.any(|t| t.rsa.is_some() == t.curve.is_some()) {
            return Err(wrong(
                "Each of allowedKeyTypes has either rsa or ellipticCurve.",
            ));
        }
        check_values(policy.values.as_ref())?;
        check_pass(policy.pass.as_ref())
    }
}

impl Document for CertificateTemplate {
    const COLLECTION: &'static str = "certificateTemplates";
    const PARAMETER: &'static str = "certificateTemplateId";
    const MESSAGE: &'static str = "CertificateTemplate";
    const MOST: usize = 50;
    const CHANGEABLE: &'static [&'static str] = &[
        "description",
        "predefinedValues",
        "identityConstraints",
        "passthroughExtensions",
        "maximumLifetime",
        "labels",
    ];
    const SHAPE: Fields = Self::FIELDS;
    const IS_TIMED: bool = true;

    fn check(&self) -> Result<()> {
        check_lifetime(self.most_lifetime.as_ref())?;
        check_values(self.values.as_ref())?;
        check_pass(self.pass.as_ref())
    }
}

/// Reads the message of a request.
pub(super) fn read<T: DeserializeOwned>(c: &Call<'_>, name: &str, fields: Fields) -> Result<T> {
    let given = c.decode(name, NO_MEMBER, fields)?;
    Ok(serde_json::from_value(Value::Object(given))?)
}

/// A stored message with the fields of given that the mask of the query names.
pub(super) fn merged<T: Serialize + DeserializeOwned>(
    c: &Call<'_>,
    changeable: &[&str],
    fields: Fields,
    stored: &T,
    given: &T,
) -> Result<T> {
    let object = |message: &T| match serde_json::to_value(message) {
        Ok(Value::Object(members)) => Ok(members),
        _ => Err("a message that is no object"),
    };
    let (stored, given) = (object(stored)?, object(given)?);
    let next = message::merge(c.query("updateMask"), changeable, fields, &stored, &given)?;
    Ok(serde_json::from_value(Value::Object(next))?)
}

pub(super) fn create<T: Document>(c: &Call<'_>) -> Result<Value> {
    let id = new_id(c, T::PARAMETER)?;
    let given: T = read(c, T::MESSAGE, T::SHAPE)?;
    given.check()?;
    operate(c, "create", |m| {
        let row = store::insert(m.transaction(), c, id, &given)?;
        Ok((row.name::<T>(), Some(row.reply::<T>()?)))
    })
}

pub(super) fn get<T: Document>(c: &Call<'_>) -> Result<Value> {
    c.transact(|m| {
        let row = store::document::<T>(m.transaction(), &c.call.ids)?;
        Ok(row.reply::<T>()?.0)
    })
}

pub(super) fn list<T: Document>(c: &Call<'_>) -> Result<Value> {
    let all = c.transact(|m| {
        store::documents::<T>(
            m.transaction(),
            "AND location=? ORDER BY id",
            &[&c.call.ids[0]],
        )
    })?;
    let mut shown = Vec::with_capacity(all.len());
    for row in all {
        shown.push((row.id.clone(), row.reply::<T>()?.0));
    }
    listed(c, T::COLLECTION, shown)
}

pub(super) fn patch<T: Document>(c: &Call<'_>) -> Result<Value> {
    let given: T = read(c, T::MESSAGE, T::SHAPE)?;
    operate(c, "update", |m| {
        let tx = m.transaction();
        let mut row = store::document::<T>(tx, &c.call.ids)?;
        let stored: T = row.message()?;
        let next = merged(c, T::CHANGEABLE, T::SHAPE, &stored, &given)?;
        next.check()?;
        row.spec = serde_json::to_string(&next)?;
        row.updated = c.micros();
        tx.execute(
            "UPDATE gcp_ca_documents SET spec=?, updated=? WHERE seq=?",
            params![row.spec, row.updated, row.seq],
        )?;
        Ok((row.name::<T>(), Some(row.reply::<T>()?)))
    })
}

pub(super) fn remove<T: Document>(c: &Call<'_>) -> Result<Value> {
    // Nothing in the simulator depends on a pool or a template.
    flag(c, "ignoreDependentResources")?;
    operate(c, "delete", |m| {
        let tx = m.transaction();
        let row = store::document::<T>(tx, &c.call.ids)?;
        let name = row.name::<T>();
        if !store::authorities(tx, "AND d.seq=? LIMIT 1", &[&row.seq])?.is_empty() {
            return Err(precondition(format!(
                "The pool {name} has certificate authorities, or deleted ones in their grace period."
            )));
        }
        tx.execute("DELETE FROM gcp_ca_documents WHERE seq=?", [row.seq])?;
        Ok((name, None))
    })
}
