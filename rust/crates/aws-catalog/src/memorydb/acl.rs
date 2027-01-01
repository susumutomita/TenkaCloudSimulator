//! MemoryDB ACLs and user memberships share a transaction. The built-in pair
//! participates in listing and authorization but never occupies a stored row.
use super::*;
use crate::mutation;
mod change;
mod describe;
#[cfg(all(test, any(feature = "all-services", feature = "service-memorydb")))]
mod tests;

const OPEN: &str = "open-access";
const DEFAULT: &str = "default";
const BAD: &str = "stored Amazon MemoryDB ACL is invalid";
type Clusters = BTreeMap<String, Vec<String>>;

pub fn run(q: &mut Lookup<'_, '_, '_, '_>) -> Result<Fields> {
    match q.call.name {
        "CreateACL" => change::create(q),
        "UpdateACL" => change::update(q),
        "DeleteACL" => change::delete(q),
        "DescribeACLs" => describe::list(q, true),
        "DescribeUsers" => describe::list(q, false),
        "DeleteUser" => delete_user(q),
        _ => Err(store::Error::Invalid("unknown Amazon MemoryDB ACL operation").into()),
    }
}

struct Acl {
    phase: String,
    since: i64,
    users: Vec<String>,
}

impl Acl {
    fn decode(r: &Row) -> Result<Self> {
        let mut phase = String::new();
        let mut since = 0;
        let mut users = None;
        // Match encoding/json field folding. A null string element is
        // decoded as the zero value, but the slice itself must be present.
        for (key, value) in &r.document {
            let field: String = key
                .chars()
                .map(|ch| {
                    if ch == 'ſ' {
                        's'
                    } else {
                        ch.to_ascii_lowercase()
                    }
                })
                .collect();
            let bad = store::Error::Invalid(BAD);
            match (field.as_str(), value) {
                ("usernames", Raw::Null) => users = None,
                ("usernames", Raw::Array(items))
                    if items
                        .iter()
                        .all(|v| matches!(v, Raw::String(_) | Raw::Null)) =>
                {
                    users = Some(strings(Some(value)))
                }
                (_, Raw::Null) => {}
                ("phase", Raw::String(s)) => phase.clone_from(s),
                ("since", Raw::Number(n)) => since = n.parse().map_err(|_| bad)?,
                ("usernames" | "phase" | "since", _) => return Err(bad.into()),
                _ => {}
            }
        }
        if phase.is_empty() {
            return Err(store::Error::Invalid(BAD).into());
        }
        Ok(Self {
            phase,
            since,
            users: users.ok_or(store::Error::Invalid(BAD))?,
        })
    }

    fn status(&self, ms: i64) -> &str {
        if ms.wrapping_sub(self.since) < 2000 {
            &self.phase
        } else {
            "active"
        }
    }

    fn document(&self) -> Fields {
        Fields::from([
            ("UserNames".into(), array(&self.users)),
            ("Phase".into(), Raw::String(self.phase.clone())),
            ("Since".into(), Raw::Number(self.since.to_string())),
        ])
    }
}

pub fn status(row: &Row, ms: i64) -> Result<String> {
    Ok(Acl::decode(row)?.status(ms).into())
}

fn array(values: &[String]) -> Raw {
    Raw::Array(values.iter().cloned().map(Raw::String).collect())
}

fn clusters(db: &Connection, q: &Lookup<'_, '_, '_, '_>) -> Result<Clusters> {
    let mut out = Clusters::new();
    for r in read::list(db, "memorydb", &q.call.region, "cluster", "")? {
        out.entry(cluster::of(&r)?.acl_name)
            .or_default()
            .push(r.name);
    }
    Ok(out)
}

fn acl_view(
    name: &str,
    arn: &str,
    phase: &str,
    users: &[String],
    attached: Option<&Vec<String>>,
) -> Fields {
    Fields::from([
        ("Name".into(), Raw::String(name.into())),
        ("ARN".into(), Raw::String(arn.into())),
        ("Status".into(), Raw::String(phase.into())),
        ("UserNames".into(), array(users)),
        (
            "Clusters".into(),
            array(attached.map_or(&[], Vec::as_slice)),
        ),
    ])
}

fn user_view(r: &Row) -> Fields {
    let mut out = r.document.clone();
    out.insert(
        "ACLNames".into(),
        array(&strings(r.document.get("ACLNames"))),
    );
    out
}

fn required(db: &Connection, q: &Lookup<'_, '_, '_, '_>, kind: &str, name: &str) -> Result<Row> {
    row(db, q, kind, name)?.ok_or_else(|| {
        if kind == "acl" {
            fault(
                "notfound",
                "ACLNotFoundFault",
                format!("ACL {name} was not found."),
            )
        } else {
            fault(
                "notfound",
                "UserNotFoundFault",
                format!("User {name} was not found."),
            )
        }
    })
}

fn delete_user(q: &mut Lookup<'_, '_, '_, '_>) -> Result<Fields> {
    let name = text(q.input, "UserName");
    if name == DEFAULT {
        return Err(invalid("The default user cannot be deleted."));
    }
    let target = arn(q, "user", name);
    q.auth.authorize(&target)?;
    let tx = mutation::begin(q.call.request, q.db)?;
    let user = required(&tx, q, "user", name)?;
    for acl_name in strings(user.document.get("ACLNames")) {
        let Some(mut r) = row(&tx, q, "acl", &acl_name)? else {
            continue;
        };
        let mut a = Acl::decode(&r)?;
        a.users.retain(|u| u != name);
        r.document = a.document();
        write::update_row(&tx, &r)?;
    }
    let mut view = user_view(&user);
    view.insert("Status".into(), Raw::String("deleting".into()));
    write::delete_row(&tx, &user)?;
    mutation::commit(q.call.request, tx)?;
    project(q, Fields::from([("User".into(), Raw::Object(view))]))
}
