//! What the policies of a service role allow to a build. A build has no AWS request
//! whose condition keys anybody knows. So a grant with a condition conveys nothing,
//! and a denial with one or a statement of another form makes the role unusable.
use crate::provision::json;
use serde_json::{Value, json};
use tenka_sim_core::policy::{Policy, normalize_json};

const LARGEST: usize = 64 << 10;
const MOST: usize = 100;
const DEEPEST: usize = 32;
const VERSION: &str = "2012-10-17";

/// What the documents of a role say together.
#[derive(Default)]
pub struct Statements {
    policy: Option<Policy>,
    count: usize,
}

impl Statements {
    /// False if the document makes the role unusable.
    #[must_use]
    pub fn add(&mut self, document: &str) -> bool {
        self.read(document).is_some()
    }

    fn read(&mut self, document: &str) -> Option<()> {
        let document = plain(document)?;
        if document.len() > LARGEST {
            return None;
        }
        let list = match only(unique(&document)?, &["Version", "Statement"])? {
            mut fields if fields.get("Version") == Some(&VERSION.into()) => {
                match fields.remove("Statement")? {
                    Value::Array(list) => list,
                    one @ Value::Object(_) => vec![one],
                    _ => return None,
                }
            }
            _ => return None,
        };
        if !(1..=MOST).contains(&list.len()) {
            return None;
        }
        for statement in list {
            let known = ["Sid", "Effect", "Action", "Resource", "Condition"];
            let fields = only(statement, &known)?;
            if fields.contains_key("Condition") {
                if fields.get("Effect") != Some(&"Allow".into()) {
                    return None;
                }
                continue;
            }
            let policy = json!({"Version": VERSION, "Statement": fields}).to_string();
            let policy = Policy::parse(policy.as_bytes()).ok()?;
            if self.count >= MOST {
                return None;
            }
            self.count += 1;
            self.policy = Some(match self.policy.take() {
                Some(known) => known.with(policy),
                None => policy,
            });
        }
        Some(())
    }

    /// Nothing if no statement says anything, which allows nothing.
    pub fn policy(self) -> Option<Policy> {
        self.policy
    }
}

pub fn allows(policy: &Policy, action: &str, resource: &str) -> bool {
    policy.evaluate(action, resource) == tenka_sim_core::policy::Decision::Allowed
}

/// IAM gives a document in the form of a URL, and the emulator sometimes as it is.
pub fn plain(document: &str) -> Option<String> {
    if document.trim_start().starts_with('{') {
        Some(document.into())
    } else {
        crate::form::unescape(document)
    }
}

/// A JSON value in which no object has a key twice.
pub fn unique(text: &str) -> Option<Value> {
    let read = json::parse(text.as_bytes())?;
    if read.json.repeats_a_key() {
        return None;
    }
    let value = serde_json::from_slice(&normalize_json(text.as_bytes())).ok()?;
    (depth(&value) <= DEEPEST).then_some(value)
}

fn depth(value: &Value) -> usize {
    let below = match value {
        Value::Array(items) => items.iter().map(depth).max(),
        Value::Object(members) => members.values().map(depth).max(),
        _ => return 0,
    };
    below.map_or(0, |deepest| deepest + 1)
}

/// The members of an object that has no others than these.
fn only(value: Value, allowed: &[&str]) -> Option<serde_json::Map<String, Value>> {
    match value {
        Value::Object(fields) if fields.keys().all(|name| allowed.contains(&name.as_str())) => {
            Some(fields)
        }
        _ => None,
    }
}

#[test]
fn a_statement_that_nobody_can_evaluate_makes_the_role_unusable() {
    let object = "arn:aws:s3:::source/app.zip";
    let document =
        |statements: &str| format!(r#"{{"Version":"2012-10-17","Statement":{statements}}}"#);
    let role = |documents: &[String]| {
        let mut role = Statements::default();
        let usable = documents.iter().all(|document| role.add(document));
        usable.then(|| role.policy())
    };
    let grant = document(r#"{"Effect":"Allow","Action":"s3:GetObject","Resource":"*"}"#);
    // The form of a URL, and a grant with a condition that conveys nothing.
    let conditional = document(
        r#"[{"Effect":"Allow","Action":"s3:PutObject","Resource":"*","Condition":{"Bool":{"aws:SecureTransport":"true"}}}]"#,
    );
    let policy = role(&[grant.clone(), crate::form::escape(&conditional)]);
    let policy = policy.flatten().unwrap();
    assert!(allows(&policy, "s3:GetObject", object) && !allows(&policy, "s3:PutObject", object));
    assert!(matches!(
        role(std::slice::from_ref(&conditional)),
        Some(None)
    ));
    let denial =
        document(r#"[{"Effect":"Deny","Action":"s3:*","Resource":"arn:aws:s3:::source/*"}]"#);
    let policy = role(&[grant.clone(), denial]).flatten().unwrap();
    assert!(!allows(&policy, "s3:GetObject", object));
    assert!(allows(
        &policy,
        "s3:GetObject",
        "arn:aws:s3:::other/app.zip"
    ));
    for unusable in [
        conditional.replace("Allow", "Deny"),
        grant.replace(r#""Action""#, r#""NotAction""#),
        grant.replace(r#""Resource":"*""#, r#""Resource":"*","Resource":"*""#),
        document("[]"),
    ] {
        assert!(role(&[unusable]).is_none());
    }
}
