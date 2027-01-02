//! Connect configuration records only. No calls, contacts or flow execution.
use crate::{
    attach::{self, Attachment, Checked, Hook, Input, text},
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    raw::Raw,
    references::Result,
    remove,
};
use regex::Regex;
use std::sync::LazyLock;

pub(crate) const HOOKS: &[Attachment] = &[
    ("connect.TagResource.check", Hook::Check(tags)),
    ("connect.TagResource", Hook::Handle(tag)),
    ("connect.UntagResource", Hook::Handle(attach::generic)),
    ("connect.ListTagsForResource", Hook::Handle(attach::generic)),
    ("connect.CreateInstance.check", Hook::Check(instance)),
    ("connect.CreateHoursOfOperation.check", Hook::Check(tags)),
    ("connect.CreateQueue.check", Hook::Check(queue)),
    ("connect.CreateQuickConnect.check", Hook::Check(quick)),
    ("connect.UpdateQuickConnectConfig.check", Hook::Check(quick)),
    ("connect.CreateAgentStatus.check", Hook::Check(tags)),
    ("connect.DeleteInstance", Hook::Handle(delete)),
    ("connect.DeleteHoursOfOperation", Hook::Handle(delete)),
    ("connect.DeleteQueue", Hook::Handle(delete)),
    ("connect.DeleteQuickConnect", Hook::Handle(delete)),
];

// The contact-flow hooks are for creating and projecting flows. These four
// declarations only need the catalog's authorized, transactional deletion.
fn delete(q: &mut Lookup, _: &Input, out: &mut Projection) -> Result<Fields> {
    let kind = crate::members::text(q.call.spec, "Resource");
    remove::run(q, attach::resource(q, kind)?, out)
}

fn tag(q: &mut Lookup, input: &Input, out: &mut Projection) -> Result<Fields> {
    q.call
        .service
        .checked(q.call.spec, &mut q.input.clone(), q.env.now)?;
    attach::generic(q, input, out)
}

fn tags(input: &mut Fields) -> Checked {
    static KEY: LazyLock<Regex> = LazyLock::new(|| {
        Regex::new(r"^[\p{L}\p{Z}\p{N}_.:/=+\-@]{1,128}$").expect("Connect tag key")
    });
    if let Some(Raw::Object(values)) = input.get("tags").or_else(|| input.get("Tags")) {
        for (key, v) in values {
            if key.starts_with("aws:") || !KEY.is_match(key) {
                return Err(attach::refuse(
                    "InvalidParameterException",
                    r"Tag keys must match ^(?!aws:)[\p{L}\p{Z}\p{N}_.:/=+\-@]*$ and be 1 to 128 characters long.",
                ));
            }
            if matches!(v,Raw::String(s) if s.contains('\0')) {
                return Err(attach::refuse(
                    "InvalidParameterException",
                    "Tag values must not contain NUL characters.",
                ));
            }
        }
    }
    Ok(())
}

fn instance(input: &mut Fields) -> Checked {
    if input.contains_key("DirectoryId") {
        return Err(attach::refuse(
            "InvalidRequestException",
            "DirectoryId is not supported: Amazon Connect does not use the directories of AWS Directory Service, which are records without a domain controller.",
        ));
    }
    tags(input)?;
    if let Some(Raw::String(alias)) = input.get("InstanceAlias")
        && (alias.is_empty()
            || alias.starts_with("d-")
            || alias.starts_with('-')
            || alias.ends_with('-')
            || !alias
                .bytes()
                .all(|b| b.is_ascii_alphanumeric() || b == b'-'))
    {
        return Err(attach::refuse(
            "InvalidRequestException",
            r"InstanceAlias must match ^(?!d-)([\da-zA-Z]+)([-]*[\da-zA-Z])*$.",
        ));
    }
    if text(input, "IdentityManagementType") != "CONNECT_MANAGED" {
        return Err(attach::refuse(
            "InvalidRequestException",
            "IdentityManagementType must be CONNECT_MANAGED: no identity provider exists, and Amazon Connect does not use the directories of AWS Directory Service.",
        ));
    }
    Ok(())
}

fn queue(input: &mut Fields) -> Checked {
    tags(input)?;
    if input.contains_key("OutboundEmailConfig") {
        return Err(attach::refuse(
            "InvalidRequestException",
            "OutboundEmailConfig is not supported: no email address exists in the simulator.",
        ));
    }
    if let Some(Raw::Object(caller)) = input.get("OutboundCallerConfig")
        && caller.contains_key("OutboundCallerIdNumberId")
    {
        return Err(attach::refuse(
            "InvalidRequestException",
            "OutboundCallerIdNumberId is not supported: no phone number can be claimed in the simulator.",
        ));
    }
    Ok(())
}

fn quick(input: &mut Fields) -> Checked {
    tags(input)?;
    if let Some(Raw::Object(c)) = input.get("QuickConnectConfig")
        && (text(c, "QuickConnectType") != "QUEUE"
            || !matches!(c.get("QueueConfig"), Some(Raw::Object(_))))
    {
        return Err(attach::refuse(
            "InvalidRequestException",
            "QuickConnectType must be QUEUE with a QueueConfig: no user, phone number or flow destination exists in the simulator.",
        ));
    }
    Ok(())
}

#[test]
fn only_local_record_settings() {
    let mut input=crate::raw::json_object(br#"{"InstanceAlias":"my--office","IdentityManagementType":"CONNECT_MANAGED","Tags":{"team":"blue"}}"#).unwrap();
    instance(&mut input).unwrap();
    input.insert("InstanceAlias".into(), Raw::String("d-office".into()));
    assert!(instance(&mut input).is_err());
    input.insert("OutboundEmailConfig".into(), Raw::Object(Fields::new()));
    assert!(queue(&mut input).is_err());
    input.insert("QuickConnectConfig".into(), Raw::Object(Fields::new()));
    assert!(quick(&mut input).is_err());
}
