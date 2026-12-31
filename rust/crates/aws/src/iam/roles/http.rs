//! AWS Query wrapper for native IAM roles. Host/origin and simulator
//! authentication precede this adapter. Only an IAM action may enter it.
use super::{Connection, Error, Host, Params, Response, query_with_identity, rules};
use ::http::{Request, Response as Reply, Version, header};
use rules::http as admission;
use std::sync::atomic::AtomicU64;
use tenka_sim_core::{id, policy::ADMINISTRATOR};

const HEADER: &str = "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n";
const NAMESPACE: &str = "https://iam.amazonaws.com/doc/2010-05-08/";

fn decode(body: &[u8]) -> super::Result<(String, Params)> {
    if !crate::shared::query::valid_form(body) {
        return Err(rules::Error::invalid("Malformed IAM Query body.").into());
    }
    // Go reports the first unsupported field in an unordered query map.
    // Keep that iteration order for admission, then sort the accepted fields.
    let mut fields = std::collections::HashMap::new();
    let mut invalid_description = false;
    let mut duplicate = false;
    for pair in body.split(|&b| b == b'&') {
        let Some((key, value)) = form_urlencoded::parse(pair).into_owned().next() else {
            continue;
        };
        // ParseQuery retains invalid UTF-8. Distinguish it from literal U+FFFD
        // without rejecting the field before IAM evaluation and path checks.
        if key == "Description" && value.contains(char::REPLACEMENT_CHARACTER) {
            invalid_description = percent_encoding::percent_decode(pair)
                .decode_utf8()
                .is_err();
        }
        fields
            .entry(key)
            .and_modify(|_| duplicate = true)
            .or_insert(value);
    }
    let action = admission::action(
        fields.get("Version").map(String::as_str),
        fields.get("Action").map(String::as_str).unwrap_or_default(),
        duplicate,
        fields.keys().map(String::as_str),
    )?
    .to_owned();
    Ok({
        (
            action,
            Params {
                fields: fields.into_iter().collect(),
                invalid_description,
            },
        )
    })
}

fn text(s: &str) -> String {
    let mut out = String::new();
    for c in s.chars() {
        match c {
            '&' => out.push_str("&amp;"),
            '<' => out.push_str("&lt;"),
            '>' => out.push_str("&gt;"),
            '"' => out.push_str("&#34;"),
            '\'' => out.push_str("&#39;"),
            '\t' => out.push_str("&#x9;"),
            '\n' => out.push_str("&#xA;"),
            '\r' => out.push_str("&#xD;"),
            '\0'..='\x1f' | '\u{fffe}' | '\u{ffff}' => out.push('\u{fffd}'),
            _ => out.push(c),
        }
    }
    out
}

fn render(
    action: &str,
    id: &str,
    (decision, result): Response,
    version: Version,
) -> Reply<Vec<u8>> {
    let mut response = Reply::builder().header("x-amzn-requestid", id);
    if let Some(decision) = decision {
        response = response.header("x-simulator-iam-decision", decision)
    }
    let xml = match result {
        Ok(payload) => {
            response = response.header(header::CONTENT_TYPE, "text/xml");
            let result = payload
                .map(|body| format!("<{action}Result>{body}</{action}Result>"))
                .unwrap_or_default();
            format!(
                "{HEADER}<{action}Response xmlns=\"{NAMESPACE}\">{result}<ResponseMetadata><RequestId>{id}</RequestId></ResponseMetadata></{action}Response>"
            )
        }
        Err(Error { code, message }) => {
            let status = admission::status(code);
            response = response
                .status(status)
                .header(header::CONTENT_TYPE, "application/xml");
            if status == 413 && version == Version::HTTP_11 {
                response = response.header(header::CONNECTION, "close");
            }
            let kind = if status >= 500 && status != 501 {
                "Receiver"
            } else {
                "Sender"
            };
            let message = text(&message);
            format!(
                "{HEADER}<ErrorResponse xmlns=\"{NAMESPACE}\"><Error><Type>{kind}</Type><Code>{code}</Code><Message>{message}</Message></Error><RequestId>{id}</RequestId></ErrorResponse>"
            )
        }
    };
    response
        .body(xml.into_bytes())
        .expect("IAM response constants")
}

pub fn handle(
    db: &mut Connection,
    host: &dyn Host,
    principal: &str,
    req: &Request<Vec<u8>>,
    _sequence: &AtomicU64,
) -> Option<Reply<Vec<u8>>> {
    let value = |name: &str| {
        req.headers()
            .get(name)
            .map(|h| h.as_bytes())
            .unwrap_or_default()
    };
    let auth = String::from_utf8_lossy(value("authorization"));
    if !admission::matches(value("x-simulator-service"), &auth) {
        return None;
    }
    let root = req.method() == "POST"
        && req.uri().path() == "/"
        && req.uri().query().is_none_or(str::is_empty);
    let parsed = admission::preflight(
        root,
        !value("x-amz-security-token").is_empty(),
        &auth,
        req.body().len(),
    )
    .map_err(Error::from)
    .and_then(|_| decode(req.body()));
    // IAM uses random text instead of the shared AWS request sequence. Obtain
    // it before any durable mutation so entropy failure cannot hide a commit.
    let Ok(token) = id::random_text(host) else {
        return Some(render("", "", (None, Err(super::failure())), req.version()));
    };
    let id = format!("iam-local-{token}");
    Some(match parsed {
        Err(e) => render("", &id, (None, Err(e)), req.version()),
        Ok((action, params)) => {
            let principal = if principal.is_empty() {
                ADMINISTRATOR
            } else {
                principal
            };
            let result = query_with_identity(
                db,
                host,
                principal,
                &action,
                &params,
                req.extensions().get(),
            );
            if action == "UpdateAccessKey"
                && result
                    .1
                    .as_ref()
                    .err()
                    .is_none_or(|e| admission::status(e.code) < 500)
            {
                super::users::audit(
                    db,
                    host,
                    req,
                    principal,
                    &params,
                    &id,
                    result.1.as_ref().err().map(|e| e.code),
                );
            }
            render(&action, &id, result, req.version())
        }
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn iam_field_limit_includes_empty_pairs() {
        let mut body = format!("Action=ListRoles&Version=2010-05-08{}", "&".repeat(9998));
        assert_eq!(decode(body.as_bytes()).unwrap().0, "ListRoles");
        body.push('&');
        let error = decode(body.as_bytes()).unwrap_err();
        assert_eq!(error.code, "ValidationError");
        assert_eq!(error.message, "Malformed IAM Query body.");
    }

    #[test]
    fn query_validation_and_response_metadata() {
        for body in [
            "Action=ListRoles&Version=2010-05-08&Action=ListRoles",
            "Action=ListRoles&Version=2010-05-08&Marker=%3",
            "Action=ListRoles&Version=2010-05-08;Marker=abc",
            "Action=ListRoles&Version=2010-05-09",
        ] {
            assert_eq!(decode(body.as_bytes()).unwrap_err().code, "ValidationError");
        }
        let (action, params) =
            decode(b"Action=GetRole&Version=2010-05-08&RoleName=A%2BB+C").unwrap();
        assert_eq!(action, "GetRole");
        assert_eq!(params["RoleName"], "A+B C");
        let (users, fields) = decode(b"Action=ListUsers&Version=2010-05-08").unwrap();
        assert_eq!(users, "ListUsers");
        assert_eq!(fields["Action"], users);
        assert_eq!(fields["Version"], "2010-05-08");
        assert_eq!(fields.len(), 2);
        assert_eq!(
            decode(b"Action=ListUsers&Version=2010-05-08&RoleName=x")
                .unwrap_err()
                .code,
            "NotImplemented"
        );
        let (list, fields) = decode(b"Action=ListPolicies&Version=2010-05-08").unwrap();
        assert_eq!(list, "ListPolicies");
        assert_eq!(fields["Action"], list);
        assert_eq!(fields["Version"], "2010-05-08");
        assert_eq!(fields.len(), 2);
        assert_eq!(
            decode(b"Action=ListPolicies&Version=2010-05-08&UserName=x")
                .unwrap_err()
                .code,
            "NotImplemented"
        );
        assert_eq!(
            decode(b"Action=UnregisteredOperation&Version=2010-05-08")
                .unwrap_err()
                .code,
            "NotImplemented"
        );
        let bad = decode(b"Action=ListRoles&Version=2010-05-08&%26%01=x").unwrap_err();
        let err = render("", "iam-local-TEST", (None, Err(bad)), Version::HTTP_11);
        assert_eq!(err.status(), 501);
        assert_eq!(err.headers()[header::CONTENT_TYPE], "application/xml");
        assert!(
            String::from_utf8(err.into_body())
                .unwrap()
                .contains("<Message>Unsupported IAM field: &amp;�</Message>")
        );
        let reply = render(
            "DeleteRole",
            "iam-local-TEST",
            (Some("allowed"), Ok(None)),
            Version::HTTP_11,
        );
        assert_eq!(reply.headers()["x-amzn-requestid"], "iam-local-TEST");
        assert_eq!(reply.headers()["x-simulator-iam-decision"], "allowed");
        assert_eq!(reply.headers()[header::CONTENT_TYPE], "text/xml");
        assert_eq!(reply.body(),format!("{HEADER}<DeleteRoleResponse xmlns=\"{NAMESPACE}\"><ResponseMetadata><RequestId>iam-local-TEST</RequestId></ResponseMetadata></DeleteRoleResponse>").as_bytes());
    }
}
