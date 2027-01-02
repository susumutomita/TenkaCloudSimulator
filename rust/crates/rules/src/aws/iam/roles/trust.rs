//! The explicit principal subset of AssumeRolePolicyDocument.
use super::{Error, inline_byte};
use crate::policy::Node;
use alloc::{collections::BTreeMap, format, string::String, vec, vec::Vec};

type Object = BTreeMap<String, Node>;
fn object(value: Node) -> Option<Object> {
    let Node::Object(fields) = value else {
        return None;
    };
    let count = fields.len();
    let map: Object = fields.into_iter().collect();
    (map.len() == count).then_some(map)
}
fn text(value: Node) -> Option<String> {
    match value {
        Node::Text(s) => Some(s),
        Node::Null => Some(String::new()),
        _ => None,
    }
}
fn strings(value: Option<Node>) -> Option<Vec<String>> {
    match value {
        None => Some(Vec::new()),
        Some(Node::Array(items)) => items.into_iter().map(text).collect(),
        Some(item) => Some(vec![text(item)?]),
    }
}
fn account(s: &str) -> bool {
    s.len() == 12 && s.bytes().all(|b| b.is_ascii_digit())
}
fn aws_principal(s: &str) -> bool {
    if account(s) {
        return true;
    }
    let Some((id, path)) = s
        .strip_prefix("arn:aws:iam::")
        .and_then(|s| s.split_once(':'))
    else {
        return false;
    };
    account(id)
        && (path == "root"
            || path
                .strip_prefix("user/")
                .or_else(|| path.strip_prefix("role/"))
                .is_some_and(|p| !p.is_empty() && p.bytes().all(|b| inline_byte(b) || b == b'/')))
}
fn service_principal(s: &str) -> bool {
    s.strip_suffix(".amazonaws.com").is_some_and(|p| {
        !p.is_empty()
            && p.bytes()
                .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || matches!(b, b'.' | b'-'))
    })
}

struct Statement {
    effect: String,
    action: Vec<String>,
    aws: Vec<String>,
    service: Vec<String>,
    condition: Option<BTreeMap<String, BTreeMap<String, Vec<String>>>>,
}
impl Statement {
    fn read(value: Node) -> Option<Self> {
        let mut fields = object(value)?;
        let mut principal = object(fields.remove("Principal")?)?;
        let aws = strings(principal.remove("AWS"))?;
        let service = strings(principal.remove("Service"))?;
        let effect = text(fields.remove("Effect").unwrap_or(Node::Null))?;
        let action = strings(fields.remove("Action"))?;
        text(fields.remove("Sid").unwrap_or(Node::Null))?;
        let condition = match fields.remove("Condition") {
            None | Some(Node::Null) => None,
            Some(input) => {
                let mut map = BTreeMap::new();
                for (op, values) in object(input)? {
                    let mut keys = BTreeMap::new();
                    if !matches!(values, Node::Null) {
                        for (key, value) in object(values)? {
                            keys.insert(key, strings(Some(value))?);
                        }
                    }
                    map.insert(op, keys);
                }
                Some(map)
            }
        };
        (principal.is_empty() && fields.is_empty()).then_some(Self {
            effect,
            action,
            aws,
            service,
            condition,
        })
    }
    fn external_ids(&self) -> Option<&[String]> {
        let conditions = self.condition.as_ref()?;
        let equals = conditions.get("StringEquals")?;
        if conditions.len() != 1 || equals.len() != 1 {
            return None;
        }
        Some(equals.get("sts:ExternalId")?)
    }
    fn validate(&self) -> Result<(), Error> {
        if !matches!(self.effect.as_str(), "Allow" | "Deny")
            || self.action != ["sts:AssumeRole"]
            || !(1..=10).contains(&(self.service.len() + self.aws.len()))
        {
            return Err(Error::malformed(
                "Only Allow/Deny, sts:AssumeRole and explicit Service/AWS principals are supported.",
            ));
        }
        if (!self.aws.is_empty() && !self.service.is_empty())
            || !self.aws.iter().all(|s| aws_principal(s))
            || (self.condition.is_some()
                && (self.aws.is_empty()
                    || !self.external_ids().is_some_and(|ids| {
                        (1..=10).contains(&ids.len())
                            && ids.iter().all(|id| {
                                (2..=1224).contains(&id.len())
                                    && id
                                        .bytes()
                                        .all(|b| inline_byte(b) || matches!(b, b':' | b'/'))
                            })
                    })))
        {
            return Err(Error::malformed(
                "Only explicit AWS or Service principals and StringEquals sts:ExternalId trust conditions are supported.",
            ));
        }
        if !self.service.iter().all(|s| service_principal(s)) {
            return Err(Error::malformed(
                "Use an explicit supported service principal.",
            ));
        }
        Ok(())
    }
}
pub struct Trust(Vec<Statement>);
impl Trust {
    /// As `allows_service`, but one statement about the service that denies
    /// it or has a condition is enough to refuse.
    pub fn allows_service_outright(&self, service: &str) -> bool {
        let mut about = self
            .0
            .iter()
            .filter(|s| s.service.iter().any(|name| name == service))
            .peekable();
        about.peek().is_some() && about.all(|s| s.effect == "Allow" && s.condition.is_none())
    }
    pub fn allows_service(&self, service: &str) -> bool {
        let mut allowed = false;
        for s in &self.0 {
            if s.condition.is_none() && s.service.iter().any(|name| name == service) {
                if s.effect == "Deny" {
                    return false;
                }
                allowed = true;
            }
        }
        allowed
    }
    pub fn malformed() -> Error {
        Error::malformed("Use the bounded Service/AWS-principal trust policy subset.")
    }
    fn read(value: Node) -> Option<Self> {
        let mut fields = object(value)?;
        let version = text(fields.remove("Version")?)?;
        let statements = match fields.remove("Statement")? {
            Node::Array(items) => items,
            item => vec![item],
        };
        if !fields.is_empty() || version != "2012-10-17" || !(1..=10).contains(&statements.len()) {
            return None;
        }
        Some(Self(
            statements
                .into_iter()
                .map(Statement::read)
                .collect::<Option<_>>()?,
        ))
    }
    pub fn validate(value: Node) -> Result<Self, Error> {
        let trust = Self::read(value).ok_or_else(Self::malformed)?;
        for s in &trust.0 {
            s.validate()?
        }
        Ok(trust)
    }
    pub fn allows(&self, account: &str, principal: &str, arn: &str, external: &str) -> bool {
        let caller = if arn.starts_with(&format!("arn:aws:sts::{account}:assumed-role/")) {
            format!("arn:aws:iam::{account}:role/{principal}")
        } else {
            arn.into()
        };
        let root = format!("arn:aws:iam::{account}:root");
        let mut allowed = false;
        for s in &self.0 {
            if s.aws
                .iter()
                .any(|p| p == &caller || p == account || p == &root)
                && s.external_ids()
                    .is_none_or(|ids| ids.iter().any(|id| id == external))
            {
                if s.effect == "Deny" {
                    return false;
                }
                allowed = true;
            }
        }
        allowed
    }
}
