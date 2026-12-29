use super::{Result, Role, rules};
use base64::{
    Engine as _, alphabet,
    engine::general_purpose::{GeneralPurpose, NO_PAD, URL_SAFE_NO_PAD},
};
use std::fmt::Write;

pub(super) fn cursor(marker: &str, action: &str) -> Result<String> {
    if marker.is_empty() {
        return Ok(String::new());
    }
    let bad = || rules::Error::invalid("Invalid pagination marker.");
    let bytes = GeneralPurpose::new(
        &alphabet::URL_SAFE,
        NO_PAD.with_decode_allow_trailing_bits(true),
    )
    .decode(marker.replace(['\r', '\n'], ""))
    .map_err(|_| bad())?;
    let key = String::from_utf8(bytes).map_err(|_| bad())?;
    let valid = if action == "ListRoles" {
        rules::role_name(&key)
    } else {
        rules::inline_name(&key)
    };
    if !valid {
        return Err(bad().into());
    }
    Ok(key)
}

pub(super) fn escape(value: &str) -> String {
    value
        .replace('&', "&amp;")
        .replace('<', "&lt;")
        .replace('>', "&gt;")
        .replace('"', "&#34;")
        .replace('\'', "&#39;")
        .replace('\t', "&#x9;")
        .replace('\r', "&#xD;")
        .replace('\n', "&#xA;")
}

pub(super) fn encoded(value: &str) -> String {
    let mut out = String::new();
    for b in value.bytes() {
        if b.is_ascii_alphanumeric() || b"-_.~".contains(&b) {
            out.push(char::from(b))
        } else {
            write!(out, "%{b:02X}").unwrap()
        }
    }
    out
}

pub(super) fn fields(role: &Role) -> String {
    let mut out = format!(
        "<RoleName>{}</RoleName><RoleId>{}</RoleId><Arn>{}</Arn><Path>/</Path><CreateDate>{}</CreateDate><AssumeRolePolicyDocument>{}</AssumeRolePolicyDocument>",
        escape(&role.name),
        escape(&role.id),
        escape(&role.arn()),
        role.created,
        encoded(&role.trust)
    );
    if !role.description.is_empty() {
        write!(
            out,
            "<Description>{}</Description>",
            escape(&role.description)
        )
        .unwrap()
    }
    write!(
        out,
        "<MaxSessionDuration>{}</MaxSessionDuration>",
        role.duration
    )
    .unwrap();
    if !role.boundary.is_empty() {
        write!(
            out,
            concat!(
                "<PermissionsBoundary><PermissionsBoundaryType>Policy</PermissionsBoundaryType>",
                "<PermissionsBoundaryArn>{}</PermissionsBoundaryArn></PermissionsBoundary>"
            ),
            escape(&role.boundary)
        )
        .unwrap()
    }
    out
}

pub(super) fn role(role: &Role) -> String {
    format!("<Role>{}</Role>", fields(role))
}

pub(super) fn policy(role: &str, name: &str, document: &str) -> String {
    format!(
        "<RoleName>{}</RoleName><PolicyName>{}</PolicyName><PolicyDocument>{}</PolicyDocument>",
        escape(role),
        escape(name),
        encoded(document)
    )
}

fn page<'a, T>(
    tag: &str,
    rows: &'a [T],
    max: usize,
    key: impl Fn(&'a T) -> &'a str,
    format: impl Fn(&T) -> String,
) -> String {
    let mut out = format!("<{tag}>");
    for row in rows.iter().take(max) {
        write!(out, "<member>{}</member>", format(row)).unwrap()
    }
    write!(
        out,
        "</{tag}><IsTruncated>{}</IsTruncated>",
        rows.len() > max
    )
    .unwrap();
    if rows.len() > max {
        write!(
            out,
            "<Marker>{}</Marker>",
            URL_SAFE_NO_PAD.encode(key(&rows[max - 1]))
        )
        .unwrap();
    }
    out
}

pub(super) fn roles(rows: &[Role], max: usize) -> String {
    page("Roles", rows, max, |r| &r.name, fields)
}

pub(super) fn names(rows: &[String], max: usize) -> String {
    page("PolicyNames", rows, max, |s| s, |s| escape(s))
}
