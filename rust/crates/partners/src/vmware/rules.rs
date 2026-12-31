//! Decisions for already decoded inventory requests. No storage or wire types.
#[derive(Debug)]
pub(super) struct Fault(pub u16, pub &'static str, pub String);

pub(super) fn invalid(message: impl Into<String>) -> Fault {
    Fault(400, "INVALID_REQUEST", message.into())
}

pub(super) fn missing(kind: &str, id: &str) -> Fault {
    Fault(404, "NOT_FOUND", format!("There is no {kind} {id}."))
}

pub(super) fn unsupported(message: &str) -> Fault {
    Fault(501, "NOT_SUPPORTED", message.into())
}

#[derive(Clone, Copy, PartialEq)]
pub(super) enum Operation<'a> {
    Orgs,
    Org,
    Accounts,
    Sddcs,
    Sddc(&'a str),
    Primary(&'a str),
    Rename(&'a str),
    Delete(&'a str),
    Tasks,
    Task(&'a str),
    Cancel(&'a str),
}

pub(super) fn route<'a>(method: &str, path: &[&'a str]) -> Result<Operation<'a>, Fault> {
    use Operation::*;
    Ok(match (method, path) {
        ("GET", []) => Orgs,
        ("GET", [_]) => Org,
        ("GET", [_, "account-link", "connected-accounts"]) => Accounts,
        ("GET", [_, "sddcs"]) => Sddcs,
        ("GET", [_, "sddcs", "provision-spec"]) => {
            return Err(unsupported(
                "TenkaCloud Simulator does not serve this operation of VMware Cloud on AWS.",
            ));
        }
        ("GET", [_, "sddcs", id]) => Sddc(id),
        ("GET", [_, "sddcs", id, "primarycluster"]) => Primary(id),
        ("PATCH", [_, "sddcs", id]) => Rename(id),
        ("DELETE", [_, "sddcs", id]) => Delete(id),
        ("GET", [_, "tasks"]) => Tasks,
        ("GET", [_, "tasks", id]) => Task(id),
        ("POST", [_, "tasks", id]) => Cancel(id),
        (
            _,
            []
            | [_]
            | [_, "account-link", "connected-accounts"]
            | [_, "sddcs" | "tasks"]
            | [_, "sddcs" | "tasks", _]
            | [_, "sddcs", _, "primarycluster"],
        ) => {
            return Err(Fault(
                405,
                "METHOD_NOT_ALLOWED",
                format!("The path does not take the method {method}."),
            ));
        }
        _ => return Err(Fault(404, "NOT_FOUND", "The API has no such path.".into())),
    })
}

pub(super) fn access(subject: &str, owner: &str, listing: bool) -> Result<bool, Fault> {
    if subject.is_empty() {
        return Err(Fault(
            401,
            "UNAUTHENTICATED",
            "A valid access token of this simulator is required.".into(),
        ));
    }
    if owner == subject {
        return Ok(true);
    }
    if listing {
        return Ok(false);
    }
    Err(forbidden())
}

pub(super) fn forbidden() -> Fault {
    Fault(
        403,
        "FORBIDDEN",
        "The identity is not a member of the organization.".into(),
    )
}

pub(super) fn text(field: &str, value: &str) -> Result<(), Fault> {
    if value.is_empty()
        || value.chars().count() > 128
        || value.chars().any(|c| c.is_ascii_control())
    {
        return Err(invalid(format!(
            "{field} must be a text of 1 to 128 characters."
        )));
    }
    Ok(())
}

#[derive(Default)]
pub(super) struct Options {
    pub include_deleted: bool,
    pub retain: bool,
    pub other_provider: bool,
}

pub(super) fn options(op: Operation<'_>, query: &[(&str, &str)]) -> Result<Options, Fault> {
    use Operation::*;
    let mut opts = Options::default();
    for (index, &(key, value)) in query.iter().enumerate() {
        let label = format!(
            "The query parameter {:?}",
            key.chars().take(64).collect::<String>()
        );
        if query[..index].iter().any(|(k, _)| *k == key) {
            return Err(invalid(format!("{label} is there more than once.")));
        }
        let field = format!("The query parameter {key}");
        match (op, key) {
            (Sddcs | Tasks, "$filter") => {
                if !value.is_empty() {
                    return Err(unsupported(
                        "The query parameter $filter is not served by TenkaCloud Simulator.",
                    ));
                }
            }
            (Sddcs, "includeDeleted") | (Delete(_), "retain_configuration" | "force") => {
                if !matches!(value, "" | "true" | "false") {
                    return Err(invalid(format!("{field} must be true or false.")));
                }
                if key == "includeDeleted" {
                    opts.include_deleted = value == "true";
                }
                if key == "retain_configuration" {
                    opts.retain = value == "true";
                }
            }
            (Accounts, "provider") | (Cancel(_), "action") | (Delete(_), "template_name") => {
                if value.is_empty() {
                    continue;
                }
                text(&field, value)?;
                match op {
                    Accounts => match value {
                        "AWS" => (),
                        "ZEROCLOUD" | "ZeroCloud" => opts.other_provider = true,
                        _ => {
                            return Err(invalid(
                                "The query parameter provider must be one of AWS, ZEROCLOUD, ZeroCloud.",
                            ));
                        }
                    },
                    Cancel(_) if value != "cancel" => {
                        return Err(invalid("The query parameter action must be one of cancel."));
                    }
                    _ => (),
                }
            }
            _ => return Err(invalid(format!("{label} is not known."))),
        }
    }
    Ok(opts)
}

pub(super) fn editable(id: &str, state: &str, retain: bool) -> Result<(), Fault> {
    if state == "DELETED" {
        return Err(invalid(format!("The SDDC {id} is DELETED.")));
    }
    if retain {
        return Err(invalid(
            "The configuration can be kept as a template only for an SDDC that is active. TenkaCloud Simulator runs no ESXi host, vCenter Server or NSX.",
        ));
    }
    Ok(())
}
