//! The sessions of roles that the pinned emulator issued. The simulator has no
//! signing key of a role and cannot act for one on its own. The issuer verifies
//! the original signature and evaluates its own policies.
//!
//! Two uses need more, so a store that keeps secrets holds the signing keys in
//! memory until the session ends. Tenka can change a template, which the role's
//! signature covers, and reads a template in S3 as the role. A request for a
//! service of Tenka never reaches the issuer.
use crate::{clock, form::Form, sign::Signer};
use sha2::{Digest, Sha256};
use std::{
    collections::{HashMap, hash_map::Entry},
    sync::{
        Arc, Mutex, MutexGuard, PoisonError, Weak,
        atomic::{AtomicBool, Ordering},
    },
    time::Duration,
};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

/// How long after the end of a session the queue can stamp a message that it
/// accepted from it.
pub const PATIENCE: Duration = Duration::from_secs(60);
const MOST: usize = 1024;
type Id = [u8; 32];

/// One issued session.
#[derive(Clone, Debug)]
pub struct Grant {
    /// The secret is empty unless the store keeps it.
    pub signer: Signer,
    /// None for the operator, whose key has no end.
    pub until: Option<OffsetDateTime>,
    /// The ID of the role and the name of the session.
    pub session: String,
    /// The session may do less, or something else, than its role.
    pub limited: bool,
    /// The holder says itself what the emulator refused.
    pub told: bool,
    /// How many containers use the session. It is 0 for one that STS issued here.
    lent: usize,
}

impl Grant {
    /// The operator is a caller without limits.
    pub fn operator(signer: &Signer) -> Self {
        Self {
            signer: signer.clone(),
            until: None,
            session: String::new(),
            limited: false,
            told: false,
            lent: 0,
        }
    }

    pub fn live(&self, now: OffsetDateTime) -> bool {
        self.until.is_none_or(|end| now < end)
    }
}

#[derive(Default)]
struct State {
    grants: HashMap<Id, Grant>,
    /// The ends of limited sessions by their names. A message that such a session
    /// sent to Tenka can outlive its grant.
    narrow: HashMap<String, OffsetDateTime>,
}

#[derive(Default)]
pub struct Grants {
    state: Mutex<State>,
    keep: AtomicBool,
}

/// Gives a lent session back at its end.
pub struct Loan(Option<(Weak<Grants>, Id)>);

impl Drop for Loan {
    fn drop(&mut self) {
        let Some((grants, id)) = self.0.take() else {
            return;
        };
        let Some(grants) = grants.upgrade() else {
            return;
        };
        if let Entry::Occupied(mut entry) = grants.state().grants.entry(id) {
            match entry.get().lent {
                0 => {}
                1 => {
                    entry.remove();
                }
                _ => entry.get_mut().lent -= 1,
            }
        };
    }
}

fn id(key: &str, token: &str) -> Id {
    Sha256::digest(format!("{key}\0{token}")).into()
}

/// The parameters that leave a session with exactly the permissions of its role. A
/// session policy narrows them, and a condition can depend on a session tag.
const PLAIN: [&str; 6] = [
    "Action",
    "Version",
    "RoleArn",
    "RoleSessionName",
    "DurationSeconds",
    "ExternalId",
];

/// A session in an answer of STS to AssumeRole.
#[derive(Clone, Debug)]
pub struct Issued {
    pub signer: Signer,
    pub until: OffsetDateTime,
    pub session: String,
}

impl Issued {
    pub fn parse(answer: &[u8]) -> Option<Self> {
        if answer.len() > 128 << 10 {
            return None;
        }
        let text = std::str::from_utf8(answer).ok()?;
        let document = roxmltree::Document::parse(text).ok()?;
        let only = |node: roxmltree::Node<'_, '_>, name: &str| {
            let mut found = node
                .children()
                .filter(|child| child.tag_name().name() == name)
                .map(|child| child.id());
            let first = found.next()?;
            found.next().is_none().then(|| document.get_node(first))?
        };
        let root = document.root_element();
        if root.tag_name().name() != "AssumeRoleResponse" {
            return None;
        }
        let result = only(root, "AssumeRoleResult")?;
        let credentials = only(result, "Credentials")?;
        let text = |name: &str| Some(only(credentials, name)?.text()?.to_owned());
        let session = only(result, "AssumedRoleUser")
            .and_then(|user| only(user, "AssumedRoleId")?.text())
            .unwrap_or_default();
        Some(Self {
            signer: Signer {
                key: text("AccessKeyId")?,
                secret: text("SecretAccessKey").unwrap_or_default(),
                token: text("SessionToken")?,
            },
            until: OffsetDateTime::parse(&text("Expiration")?, &Rfc3339).ok()?,
            session: session.to_owned(),
        })
    }
}

impl Grants {
    fn state(&self) -> MutexGuard<'_, State> {
        self.state.lock().unwrap_or_else(PoisonError::into_inner)
    }

    /// Holds the signing keys of the sessions from now on.
    pub fn keep_secrets(&self) {
        self.keep.store(true, Ordering::Release);
    }

    /// Admits a session that the emulator issued without this process, such as that
    /// of a Lambda function, until the caller gives it back. The caller has
    /// confirmed with the issuer whose session it is.
    pub fn lend(self: &Arc<Self>, signer: Signer, session: &str, until: OffsetDateTime) -> Loan {
        let id = id(&signer.key, &signer.token);
        let mut state = self.state();
        let lent = match state.grants.get(&id) {
            Some(grant) if grant.lent == 0 => return Loan(None),
            Some(grant) => grant.lent,
            None => 0,
        };
        state.grants.insert(
            id,
            Grant {
                signer,
                until: Some(until),
                session: session.into(),
                limited: false,
                told: false,
                lent: lent + 1,
            },
        );
        Loan(Some((Arc::downgrade(self), id)))
    }

    /// Finds a session by its access key alone. It proves nothing about who sends a
    /// request.
    pub fn with_key(&self, key: &str) -> Option<Grant> {
        let now = clock::now();
        let state = self.state();
        let found = state
            .grants
            .values()
            .find(|grant| grant.signer.key == key && grant.live(now));
        found.cloned()
    }

    /// A live session. Nobody may use its identity after its end.
    pub fn find(&self, key: &str, token: &str) -> Option<Grant> {
        let now = clock::now();
        let state = self.state();
        let found = state.grants.get(&id(key, token));
        found.filter(|grant| grant.live(now)).cloned()
    }

    /// Whether a session with this name can have been limited when it sent a
    /// message.
    pub fn limits(&self, session: &str, sent: OffsetDateTime) -> bool {
        let state = self.state();
        state
            .narrow
            .get(session)
            .is_some_and(|end| sent < *end + PATIENCE)
    }

    /// Records the session in `answer`, which the issuer gave to `request`. Session
    /// tags can pass from one session to the next, so a session is limited if the
    /// one that requested it was.
    pub fn remember(&self, request: &Form, answer: &[u8], limited: bool) -> bool {
        let now = clock::now();
        let keep = self.keep.load(Ordering::Acquire);
        let Some(mut issued) = Issued::parse(answer) else {
            return false;
        };
        let bounds = Duration::from_secs(12 * 3600 + 60);
        let (key, token) = (&issued.signer.key, &issued.signer.token);
        if keep && issued.signer.secret.is_empty() // Every request for a stack would fail.
            || issued.until <= now
            || issued.until > now + bounds
            || !(8..=128).contains(&key.len())
            || key.starts_with("TCSIM")
            || !(8..=16384).contains(&token.len())
        {
            return false;
        }
        let limited = limited || request.iter().any(|(name, _)| !PLAIN.contains(&name));
        let id = id(key, token);
        if !keep {
            issued.signer.secret.clear();
        }
        let mut state = self.state();
        // Every look at a grant checks its end, so an old key only waits here to be
        // forgotten.
        state.grants.retain(|_, grant| grant.live(now));
        state.narrow.retain(|_, end| now <= *end + 10 * PATIENCE);
        if state.grants.contains_key(&id) || state.grants.len() >= MOST {
            return false;
        }
        if limited {
            let end = state
                .narrow
                .entry(issued.session.clone())
                .or_insert(issued.until);
            *end = issued.until.max(*end);
        }
        state.grants.insert(
            id,
            Grant {
                signer: issued.signer,
                until: Some(issued.until),
                session: issued.session,
                limited,
                told: false,
                lent: 0,
            },
        );
        true
    }

    /// Forgets the keys of sessions that ended.
    pub fn forget_ended(&self) {
        let now = clock::now();
        self.state().grants.retain(|_, grant| grant.live(now));
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    pub fn answer(key: &str, until: OffsetDateTime) -> Vec<u8> {
        format!(
            "<AssumeRoleResponse xmlns=\"https://sts.amazonaws.com/doc/2011-06-15/\"><AssumeRoleResult><Credentials><AccessKeyId>{key}</AccessKeyId><SecretAccessKey>secret-of-role</SecretAccessKey><SessionToken>token-of-role</SessionToken><Expiration>{}</Expiration></Credentials><AssumedRoleUser><AssumedRoleId>AROA:one</AssumedRoleId></AssumedRoleUser></AssumeRoleResult></AssumeRoleResponse>",
            until.format(&Rfc3339).unwrap()
        )
        .into_bytes()
    }

    #[test]
    fn a_session_is_known_until_its_end_and_keeps_its_limits() {
        let grants = Arc::new(Grants::default());
        let end = clock::now() + Duration::from_secs(600);
        let plain = Form::of([("Action", "AssumeRole"), ("RoleArn", "a")]);
        assert!(grants.remember(&plain, &answer("ASIAPLAIN1", end), false));
        assert!(!grants.remember(&plain, &answer("ASIAPLAIN1", end), false));
        let grant = grants.find("ASIAPLAIN1", "token-of-role").unwrap();
        assert!(!grant.limited && grant.signer.secret.is_empty());
        assert!(grants.find("ASIAPLAIN1", "another").is_none());
        grants.keep_secrets();
        let mut narrow = plain.clone();
        narrow.set("Policy", "{}");
        assert!(grants.remember(&narrow, &answer("ASIANARROW", end), false));
        let grant = grants.with_key("ASIANARROW").unwrap();
        assert!(grant.limited && !grant.signer.secret.is_empty());
        assert!(grants.limits("AROA:one", clock::now()));
        for wrong in [
            answer("TCSIMABCD", end),
            answer("ASIAOLD111", clock::now() - Duration::from_secs(1)),
            b"<Other/>".to_vec(),
        ] {
            assert!(!grants.remember(&plain, &wrong, false));
        }
    }

    #[test]
    fn a_lent_session_ends_with_its_last_user() {
        let grants = Arc::new(Grants::default());
        let signer = Signer {
            key: "ASIALENT11".into(),
            secret: "s".into(),
            token: "t".into(),
        };
        let end = clock::now() + Duration::from_secs(60);
        let one = grants.lend(signer.clone(), "AROA:f", end);
        let two = grants.lend(signer, "AROA:f", end);
        drop(one);
        assert!(grants.with_key("ASIALENT11").is_some());
        drop(two);
        assert!(grants.with_key("ASIALENT11").is_none());
    }
}
