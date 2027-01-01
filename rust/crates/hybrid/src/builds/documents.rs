//! What the policies of a service role allow to a build. A build has no AWS request
//! whose condition keys anybody knows. So a grant with a condition conveys nothing,
//! and a denial with one or a statement of another form makes the role unusable.
use crate::provision::json;
use serde_json::{Value, json};
use tenka_sim_core::policy::{Decision, Policy, normalize_json};

const LARGEST: usize = 64 << 10;
const MOST: usize = 100;
const DEEPEST: usize = 32;
const VERSION: &str = "2012-10-17";

/// The statements of a role, each one as a policy of its own.
#[derive(Default)]
pub struct Statements(Vec<Policy>);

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
            if self.0.len() >= MOST {
                return None;
            }
            self.0.push(policy);
        }
        Some(())
    }

    /// A denial in one statement wins over every grant.
    pub fn allow(&self, action: &str, resource: &str) -> bool {
        let mut allowed = false;
        for statement in &self.0 {
            match statement.evaluate(action, resource) {
                Decision::Allowed => allowed = true,
                Decision::ImplicitDeny => {}
                _ => return false,
            }
        }
        allowed
    }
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
    let document = |statements: &str| format!(r#"{{"Version":"2012-10-17","Statement":{statements}}}"#);
    let grant = r#"{"Effect":"Allow","Action":"s3:GetObject","Resource":"*"}"#;
    let mut role = Statements::default();
    assert!(role.add(&document(grant)));
    assert!(role.allow("s3:GetObject", object) && !role.allow("s3:PutObject", object));
    // The form of a URL, and a grant with a condition that conveys nothing.
    let conditional = r#"[{"Effect":"Allow","Action":"s3:PutObject","Resource":"*","Condition":{"Bool":{"aws:SecureTransport":"true"}}}]"#;
    assert!(role.add(&crate::form::escape(&document(conditional))));
    assert!(!role.allow("s3:PutObject", object));
    let denial = r#"[{"Effect":"Deny","Action":"s3:*","Resource":"arn:aws:s3:::source/*"}]"#;
    assert!(role.add(&document(denial)) && !role.allow("s3:GetObject", object));
    for unusable in [
        conditional.replace("Allow", "Deny"),
        grant.replace(r#""Action""#, r#""NotAction""#),
        grant.replace(r#""Resource":"*""#, r#""Resource":"*","Resource":"*""#),
        "[]".into(),
    ] {
        assert!(!role.add(&document(&unusable)), "{unusable}");
    }
}
