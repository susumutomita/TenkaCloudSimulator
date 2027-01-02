use super::*;
use std::collections::BTreeSet;

fn users(input: &Fields, member: &str) -> Result<Vec<String>> {
    let names = strings(input.get(member));
    let mut seen = BTreeSet::new();
    for n in &names {
        if !seen.insert(n) {
            return Err(fault(
                "conflict",
                "DuplicateUserNameFault",
                format!("User {n} is listed twice in {member}."),
            ));
        }
        if n == DEFAULT {
            return Err(invalid(
                "The default user can only be a member of the open-access ACL.",
            ));
        }
    }
    Ok(names)
}

fn membership(tx: &rusqlite::Transaction<'_>, mut user: Row, name: &str, add: bool) -> Result<()> {
    let mut names = strings(user.document.get("ACLNames"));
    names.retain(|n| n != name);
    if add {
        names.push(name.into());
    }
    user.document.insert("ACLNames".into(), array(&names));
    write::update_row(tx, &user)?;
    Ok(())
}

fn output(q: &Lookup<'_, '_, '_, '_>, view: Fields) -> Result<Fields> {
    project(q, Fields::from([("ACL".into(), Raw::Object(view))]))
}

pub(super) fn create(q: &mut Lookup<'_, '_, '_, '_>) -> Result<Fields> {
    let name = text(q.input, "ACLName");
    valid_name("ACLName", name)?;
    let members = users(q.input, "UserNames")?;
    let tags = tags(q)?;
    // CreateAcl authorizes user resources, not the new ACL.
    if members.is_empty() {
        q.auth.authorize("*")?;
    }
    for u in &members {
        let target = arn(q, "user", u);
        q.auth.authorize(&target)?;
    }
    let resource = arn(q, "acl", name);
    tag_on_create(q, &resource, &tags)?;
    let a = Acl {
        phase: "creating".into(),
        since: now(q),
        users: members,
    };
    let tx = mutation::begin(q.call.request, q.db)?;
    let region = &q.call.region;
    if name == OPEN || read::name_taken(&tx, "memorydb", region, "acl", "", name)? {
        return Err(fault(
            "conflict",
            "ACLAlreadyExistsFault",
            format!("ACL {name} already exists."),
        ));
    }
    if read::count_kind(&tx, "memorydb", region, "acl", "")? >= 100 {
        return Err(fault(
            "limit",
            "ACLQuotaExceededFault",
            "The simulator supports at most 100 ACLs per Region.",
        ));
    }
    for u in &a.users {
        membership(&tx, required(&tx, q, "user", u)?, name, true)?;
    }
    let r = Row {
        service: "memorydb".into(),
        region: region.clone(),
        kind: "acl".into(),
        id: name.into(),
        name: name.into(),
        arn: resource,
        document: a.document(),
        tags,
        seq: write::next_seq(&tx)?,
        ..Default::default()
    };
    write::insert_row(&tx, &r)?;
    mutation::commit(q.call.request, tx)?;
    output(q, acl_view(name, &r.arn, "creating", &a.users, None))
}

pub(super) fn update(q: &mut Lookup<'_, '_, '_, '_>) -> Result<Fields> {
    let name = text(q.input, "ACLName");
    let add = users(q.input, "UserNamesToAdd")?;
    let remove = users(q.input, "UserNamesToRemove")?;
    for u in &add {
        if remove.contains(u) {
            return Err(combination(format!("User {u} is both added and removed.")));
        }
    }
    if name == OPEN {
        return Err(invalid("The open-access ACL cannot be modified."));
    }
    let resource = arn(q, "acl", name);
    q.auth.authorize(&resource)?;
    for u in add.iter().chain(&remove) {
        let target = arn(q, "user", u);
        q.auth.authorize(&target)?;
    }
    let tx = mutation::begin(q.call.request, q.db)?;
    let mut r = required(&tx, q, "acl", name)?;
    let mut a = Acl::decode(&r)?;
    let phase = a.status(now(q));
    if phase != "active" {
        return Err(fault(
            "conflict",
            "InvalidACLStateFault",
            format!("ACL {name} is {phase}; it must be active."),
        ));
    }
    for u in &add {
        if a.users.contains(u) {
            return Err(fault(
                "conflict",
                "DuplicateUserNameFault",
                format!("User {u} is already a member of ACL {name}."),
            ));
        }
    }
    for u in add.iter().chain(&remove) {
        let user = required(&tx, q, "user", u)?;
        let adding = add.contains(u);
        if !adding && !a.users.contains(u) {
            return Err(invalid(format!("User {u} is not a member of ACL {name}.")));
        }
        membership(&tx, user, name, adding)?;
    }
    if !add.is_empty() || !remove.is_empty() {
        a.users.retain(|n| !remove.contains(n));
        a.users.extend(add);
        a.phase = "modifying".into();
        a.since = now(q);
        r.document = a.document();
        write::update_row(&tx, &r)?;
    }
    let attached = clusters(&tx, q)?;
    let view = acl_view(name, &r.arn, a.status(now(q)), &a.users, attached.get(name));
    mutation::commit(q.call.request, tx)?;
    output(q, view)
}

pub(super) fn delete(q: &mut Lookup<'_, '_, '_, '_>) -> Result<Fields> {
    let name = text(q.input, "ACLName");
    if name == OPEN {
        return Err(invalid("The open-access ACL cannot be deleted."));
    }
    let target = arn(q, "acl", name);
    q.auth.authorize(&target)?;
    let tx = mutation::begin(q.call.request, q.db)?;
    let r = required(&tx, q, "acl", name)?;
    let a = Acl::decode(&r)?;
    if let Some(group) = clusters(&tx, q)?.get(name).and_then(|v| v.first()) {
        return Err(fault(
            "conflict",
            "InvalidACLStateFault",
            format!("ACL {name} is associated with cluster {group}."),
        ));
    }
    for u in &a.users {
        if let Some(user) = row(&tx, q, "user", u)? {
            membership(&tx, user, name, false)?;
        }
    }
    write::delete_row(&tx, &r)?;
    mutation::commit(q.call.request, tx)?;
    output(q, acl_view(name, &r.arn, "deleting", &a.users, None))
}
