//! Local policy management uses the same team database as native IAM.
use http::{Request, Response, header};
use tenka_sim_aws::identity::{Error, mutate};
use tenka_sim_core::policy::{Identities, Policy};
use tenka_sim_rules::identity_api::{Operation, operation};

type Reply = Response<Vec<u8>>;
fn json(status: u16, mut text: String) -> Reply {
    if status != 204 {
        text.push('\n');
    }
    Response::builder()
        .status(status)
        .header(header::CONTENT_TYPE, "application/json")
        .body(text.into_bytes())
        .unwrap()
}
fn fail(status: u16, msg: &str) -> Reply {
    let text = serde_json::json!({"error":msg}).to_string();
    json(
        status,
        text.replace('&', r"\u0026")
            .replace('<', r"\u003c")
            .replace('>', r"\u003e")
            .replace('\u{2028}', r"\u2028")
            .replace('\u{2029}', r"\u2029"),
    )
}
fn mutation_error(e: Error, saving: bool) -> Reply {
    let status = match e {
        Error::Conflict(_) => 409,
        Error::PreconditionFailed => 412,
        Error::ServiceUnavailable => 503,
        Error::Internal(_) => {
            return fail(
                500,
                if saving {
                    "Could not save identity policy."
                } else {
                    "Could not delete identity policy."
                },
            );
        }
    };
    fail(status, &e.to_string())
}
pub fn handle(db: &mut rusqlite::Connection, selected: &str, req: &Request<Vec<u8>>) -> Reply {
    let path = percent_encoding::percent_decode_str(req.uri().path()).decode_utf8_lossy();
    let cond = req
        .headers()
        .get(header::IF_NONE_MATCH)
        .map_or(&[][..], |v| v.as_bytes());
    let op = match operation(
        selected,
        &path,
        req.method().as_str(),
        cond,
        req.body().len(),
    ) {
        Ok(op) => op,
        Err((status, reason)) => return fail(status, reason),
    };
    match op {
        Operation::List => match Identities::new(db).names() {
            Ok(mut names) => {
                names.sort();
                json(200, serde_json::json!({"principals":names}).to_string())
            }
            Err(_) => fail(500, "Could not read identity state."),
        },
        Operation::Get(name) => match Identities::new(db).policy(name) {
            Ok(Some(p)) => match p.document() {
                Ok(text) => json(200, text),
                Err(_) => fail(500, "Could not read identity policy."),
            },
            Ok(None) => fail(404, "Principal not found."),
            Err(_) => fail(500, "Could not read identity policy."),
        },
        Operation::Put(name, create) => {
            let policy = match Policy::parse(req.body()) {
                Ok(p) => p,
                Err(e) => return fail(400, &e.to_string()),
            };
            match mutate(db, name, Some(&policy), create) {
                Ok(()) => match policy.document() {
                    Ok(text) => json(200, text),
                    Err(_) => fail(500, "Could not save identity policy."),
                },
                Err(e) => mutation_error(e, true),
            }
        }
        Operation::Delete(name) => match mutate(db, name, None, false) {
            Ok(()) => json(204, String::new()),
            Err(e) => mutation_error(e, false),
        },
    }
}

#[cfg(all(test, not(target_family = "wasm")))]
mod tests {
    use super::*;
    use crate::{NativeHost, schema};

    #[test]
    fn create_once_then_read_and_remove() {
        let mut db = schema::memory(&Default::default(), &NativeHost::default()).unwrap();
        let mut call = |principal: &str, method: &str, doc: &[u8]| {
            let request = Request::builder()
                .method(method)
                .uri("/_simulator/v1/iam/principals/reader/policy")
                .header(header::IF_NONE_MATCH, "*")
                .body(doc.to_vec())
                .unwrap();
            handle(&mut db, principal, &request)
        };
        let doc=br#"{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:ListAllMyBuckets","Resource":"*"}]}"#;
        assert_eq!(call("reader", "PUT", doc).status(), 403);
        assert_eq!(call("", "GET", b"").status(), 404);
        let saved = call("", "PUT", doc);
        assert_eq!(saved.status(), 200);
        assert_eq!(call("", "PUT", doc).status(), 412);
        assert_eq!(call("", "PUT", &[0; 32769]).status(), 413);
        assert_eq!(call("","PUT",b"not-json").body(),b"{\"error\":\"unsupported or invalid policy: invalid character 'o' in literal null (expecting 'u')\"}\n");
        assert_eq!(call("", "GET", b"").body(), saved.body());
        assert_eq!(call("", "DELETE", b"").status(), 204);
        assert_eq!(call("", "GET", b"").status(), 404);
    }
}
