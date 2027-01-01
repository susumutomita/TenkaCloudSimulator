//! The operations of keys. A new key is made, and a key is used, outside of the
//! transaction.
use super::{
    Call, Failure, Outcome, Result,
    crypto::{Failed, Key, Public, RsaNumbers},
    input::{Body, NEW_KEY, OLD_KEY, USE, base64url, decode},
    store::Entry,
};
use serde_json::{Value, json};
use std::{
    sync::{Condvar, Mutex},
    time::Duration,
};
use tenka_sim_rules::azure::keyvault::{
    self as rules, Settings, Use, bad,
    keys::{Curve, Spec, Wish, broken, cipher, misfit, signature, unsupported},
};

impl From<Failed> for Failure {
    fn from(_: Failed) -> Self {
        Self::Internal
    }
}

/// Where a key comes from: a new one of a kind, or a private JSON Web Key.
pub(super) enum Source {
    New(Spec),
    Read(Body),
}

/// A key in the forms in which it is stored.
pub(super) struct Made {
    spec: Spec,
    private: Vec<u8>,
    public: Value,
}

/// One core at most makes keys.
pub(super) struct Turn {
    pub taken: Mutex<bool>,
    free: Condvar,
}

impl Turn {
    pub const fn new() -> Self {
        Self {
            taken: Mutex::new(false),
            free: Condvar::new(),
        }
    }

    /// Make or read the key, one at a time. The wait ends before the server
    /// gives up on the answer, so that no key is stored whose creator got none.
    pub fn make(&self, source: &Source, wait: Duration) -> Result<Made> {
        struct End<'a>(&'a Turn);
        impl Drop for End<'_> {
            fn drop(&mut self) {
                if let Ok(mut taken) = self.0.taken.lock() {
                    *taken = false;
                }
                self.0.free.notify_one();
            }
        }
        let taken = self.taken.lock().map_err(|_| Failure::Internal)?;
        let (mut taken, _) = self
            .free
            .wait_timeout_while(taken, wait, |taken| *taken)
            .map_err(|_| Failure::Internal)?;
        if *taken {
            return Err(rules::busy().into());
        }
        *taken = true;
        drop(taken);
        let _end = End(self);
        let key = match source {
            Source::New(spec) => Key::generate(*spec)?,
            Source::Read(key) => read_key(key)?,
        };
        let public = match key.public()? {
            Public::Rsa { n, e } => {
                json!({"kty": "RSA", "n": base64url(&n), "e": base64url(&e)})
            }
            Public::Ec { curve, x, y } => {
                json!({"kty": "EC", "crv": curve.name(), "x": base64url(&x), "y": base64url(&y)})
            }
        };
        Ok(Made {
            spec: key.spec()?,
            private: key.store()?,
            public,
        })
    }
}

fn read_key(key: &Body) -> Result<Key> {
    match key.text("kty") {
        Some("RSA") => read_rsa(key),
        Some("EC") => read_ec(key),
        _ => Err(unsupported().into()),
    }
}

fn bits(number: &[u8]) -> i64 {
    let zeros = number.iter().take_while(|&&byte| byte == 0).count();
    number.get(zeros).map_or(0, |first| {
        8 * (number.len() - zeros) as i64 - i64::from(first.leading_zeros())
    })
}

fn read_rsa(key: &Body) -> Result<Key> {
    let number = |name| decode(key.text(name)).ok_or_else(broken);
    let (n, e, d) = (number("n")?, number("e")?, number("d")?);
    let (p, q) = (number("p")?, number("q")?);
    let given = ["dp", "dq", "qi"].map(|name| key.has(name).then(|| number(name)).transpose());
    let [dp, dq, qi] = given;
    let crt = match (dp?, dq?, qi?) {
        (Some(dp), Some(dq), Some(qi)) => Some([dp, dq, qi]),
        _ => None,
    };
    if ["crv", "x", "y"].iter().any(|name| key.has(name)) || bits(&e) > 31 {
        return Err(broken().into());
    }
    Spec::rsa(bits(&n))?;
    let numbers = RsaNumbers { n, e, d, p, q, crt };
    Ok(Key::from_rsa(&numbers).map_err(|_| broken())?)
}

fn read_ec(key: &Body) -> Result<Key> {
    let curve = key
        .text("crv")
        .and_then(Curve::named)
        .ok_or_else(unsupported)?;
    // Some libraries leave out the zeros at the start.
    let number = |name| {
        let data = decode(key.text(name)).filter(|data| data.len() <= curve.bytes())?;
        let mut number = vec![0; curve.bytes() - data.len()];
        number.extend(data);
        Some(number)
    };
    let (Some(x), Some(y), Some(d)) = (number("x"), number("y"), number("d")) else {
        return Err(broken().into());
    };
    let rsa = ["n", "e", "p", "q", "dp", "dq", "qi"];
    if rsa.iter().any(|name| key.has(name)) {
        return Err(broken().into());
    }
    Ok(Key::from_ec(curve, &x, &y, &d).map_err(|_| broken())?)
}

impl Entry {
    /// The kind of a stored key.
    pub fn spec(&self) -> Result<Spec> {
        if let Some(name) = self.public["crv"].as_str() {
            return Ok(Spec::Ec(Curve::named(name).ok_or(Failure::Internal)?));
        }
        let modulus = decode(self.public["n"].as_str()).ok_or(Failure::Internal)?;
        Spec::rsa(bits(&modulus)).map_err(|_| Failure::Internal)
    }
}

impl Call<'_> {
    /// Add a version with a new key of this kind, when it is made.
    fn store_new(&self, object: Option<i64>, spec: Spec, settings: Settings) -> Result<Outcome> {
        match self.made {
            Some(made) if made.spec == spec => self.store(object, settings, made),
            _ => Ok(Outcome::Wanted(Source::New(spec))),
        }
    }

    fn store(&self, object: Option<i64>, settings: Settings, made: &Made) -> Result<Outcome> {
        let entry = self.add(object, settings, made.public.clone(), &made.private)?;
        self.bundle(&entry)
    }

    pub fn create_key(&self) -> Result<Outcome> {
        let body = Body::read(self.asked.body, NEW_KEY)?;
        let spec = Spec::new(&Wish {
            kty: body.text("kty"),
            curve: body.text("crv"),
            size: body.number("key_size"),
            exponent: body.number("public_exponent"),
            released: body.has("release_policy"),
        })?;
        let settings = Settings {
            operations: spec.operations(body.key_operations())?,
            ..Settings::default()
        }
        .apply(self.kind(), &body.attributes(), body.tags())?;
        self.store_new(self.room()?, spec, settings)
    }

    /// Add a version with a new key of the same kind. It keeps the tags and the
    /// operations. The times nbf and exp belong to the old key.
    pub fn rotate_key(&self) -> Result<Outcome> {
        let old = self.find(false)?;
        let object = self.room()?;
        let settings = Settings {
            operations: old.settings.operations.clone(),
            tags: old.settings.tags.clone(),
            ..Settings::default()
        };
        self.store_new(object, old.spec()?, settings)
    }

    pub fn import_key(&self) -> Result<Outcome> {
        let mut body = Body::read(self.asked.body, OLD_KEY)?;
        let key = body.take("key").ok_or_else(|| bad("The key is missing."))?;
        if body.flag("Hsm") || body.has("release_policy") || key.has("k") || key.has("key_hsm") {
            return Err(unsupported().into());
        }
        let settings = Settings::default().apply(self.kind(), &body.attributes(), body.tags())?;
        let object = self.room()?;
        let Some(made) = self.made else {
            return Ok(Outcome::Wanted(Source::Read(key)));
        };
        let settings = Settings {
            operations: made.spec.operations(key.key_operations())?,
            ..settings
        };
        self.store(object, settings, made)
    }

    /// Check that a key may do the operation, and leave the work for later. The
    /// names of the operations are those in key_ops, which can forbid them.
    pub fn use_key(&self, operation: Use) -> Result<Outcome> {
        let body = Body::read(self.asked.body, USE)?;
        let id = self.asked.target.operation.id;
        let symmetric = ["iv", "aad", "tag"].iter().any(|name| body.has(name));
        let algorithm = body
            .text("alg")
            .filter(|_| !symmetric && body.has("digest") == (operation == Use::Verify))
            .ok_or_else(|| {
                bad(format!("The operation {id} needs alg and value, verify also digest. The members iv, aad and tag are for symmetric keys."))
            })?;
        let value = decode(body.text("value"));
        let digest = match body.text("digest") {
            None => Some(Vec::new()),
            digest => decode(digest),
        };
        let (Some(value), Some(digest)) = (value, digest) else {
            return Err(bad("A value is not base64url or is too long.").into());
        };
        let entry = self.find(false)?;
        entry.settings.usable(operation, self.asked.now)?;
        Ok(Outcome::Later(Work {
            operation,
            algorithm: algorithm.to_owned(),
            value,
            digest,
            id: self.describe(&entry, true)["kid"].take(),
            private: self.material(&entry)?,
        }))
    }
}

/// An operation with a stored key.
pub(super) struct Work {
    operation: Use,
    algorithm: String,
    value: Vec<u8>,
    /// What a signature to verify belongs to.
    digest: Vec<u8>,
    id: Value,
    private: Vec<u8>,
}

impl Work {
    pub fn finish(self) -> Result<Value> {
        let key = Key::read(&self.private)?;
        let spec = key.spec()?;
        let out = match self.operation {
            Use::Verify => {
                let algorithm = signature(&self.algorithm, spec, self.digest.len())?;
                let valid = key.verify(algorithm, &self.digest, &self.value)?;
                return Ok(json!({"value": valid}));
            }
            Use::Sign => {
                let algorithm = signature(&self.algorithm, spec, self.value.len())?;
                key.sign(algorithm, &self.value)
            }
            Use::Encrypt | Use::Wrap => key.encrypt(cipher(&self.algorithm, spec)?, &self.value),
            Use::Decrypt | Use::Unwrap => key.decrypt(cipher(&self.algorithm, spec)?, &self.value),
        };
        let out = out.map_err(|_| misfit())?;
        Ok(json!({"kid": self.id, "value": base64url(&out)}))
    }
}
