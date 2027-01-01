use super::*;

fn default_user(q: &Lookup<'_, '_, '_, '_>) -> Fields {
    Fields::from([
        ("Name".into(), Raw::String(DEFAULT.into())),
        ("ARN".into(), Raw::String(arn(q, "user", DEFAULT))),
        ("Status".into(), Raw::String("active".into())),
        ("AccessString".into(), Raw::String("on ~* &* +@all".into())),
        ("ACLNames".into(), array(&[OPEN.into()])),
        (
            "Authentication".into(),
            Raw::Object(Fields::from([(
                "Type".into(),
                Raw::String("no-password".into()),
            )])),
        ),
    ])
}

pub(super) fn list(q: &mut Lookup<'_, '_, '_, '_>, acl: bool) -> Result<Fields> {
    let (kind, key, builtin, collection) = if acl {
        ("acl", "ACLName", OPEN, "ACLs")
    } else {
        if q.input.contains_key("Filters") {
            return Err(combination("Filters is not supported by the simulator."));
        }
        ("user", "UserName", DEFAULT, "Users")
    };
    let name = match q.input.get(key) {
        Some(Raw::String(n)) => Some(n.as_str()),
        _ => None,
    };
    let (limit, after, continued) = page(q, kind)?;
    let target = arn(q, kind, name.unwrap_or("*"));
    q.auth.authorize(&target)?;
    let attached = if acl {
        clusters(q.db, q)?
    } else {
        Clusters::new()
    };
    let built_in = || {
        Raw::Object(if acl {
            acl_view(
                OPEN,
                &arn(q, kind, OPEN),
                "active",
                &[DEFAULT.into()],
                attached.get(OPEN),
            )
        } else {
            default_user(q)
        })
    };
    let stored = |r: &Row| -> Result<Raw> {
        if !acl {
            return Ok(Raw::Object(user_view(r)));
        }
        let a = Acl::decode(r)?;
        Ok(Raw::Object(acl_view(
            &r.name,
            &r.arn,
            a.status(now(q)),
            &a.users,
            attached.get(&r.name),
        )))
    };
    let mut out = Fields::new();
    let mut items = Vec::new();
    if let Some(n) = name {
        items.push(if n == builtin {
            built_in()
        } else {
            stored(&required(q.db, q, kind, n)?)?
        });
    } else {
        // The first page may contain only the built-in entry. Its cursor
        // still carries the original sequence, including zero.
        if !continued {
            items.push(built_in());
        }
        let mut last = after;
        for r in read::list(q.db, "memorydb", &q.call.region, kind, "")? {
            if r.seq <= after {
                continue;
            }
            if items.len() == limit {
                out.insert("NextToken".into(), Raw::String(token(q, kind, last)));
                break;
            }
            items.push(stored(&r)?);
            last = r.seq;
        }
    }
    out.insert(collection.into(), Raw::Array(items));
    project(q, out)
}
