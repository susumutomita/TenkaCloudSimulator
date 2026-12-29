//! Management route matching after authentication, before leaf dispatch.
use http::{Method, Request, Response, StatusCode, header};
use percent_encoding::{NON_ALPHANUMERIC, percent_decode_str, utf8_percent_encode};
use std::borrow::Cow;
use tenka_sim_rules::management as rules;

fn decoded(path: &str) -> Cow<'_, str> {
    percent_decode_str(path).decode_utf8_lossy()
}

/// Apply the same segment match during body collection and dispatch.
pub fn iam_path(path: &str) -> bool {
    let mut parts = path.splitn(5, '/');
    let (Some(""), Some(root), Some(version), Some(service), Some(_)) = (
        parts.next(),
        parts.next(),
        parts.next(),
        parts.next(),
        parts.next(),
    ) else {
        return false;
    };
    rules::iam_prefix([&decoded(root), &decoded(version), &decoded(service)])
}

// Go's URL.String escapes the entire Path field, including percent signs
// already present in a cleaned escaped path. The query stays verbatim.
fn location(request: &Request<Vec<u8>>) -> Option<String> {
    let raw = request.uri().path();
    let original = decoded(raw);
    if !rules::reaches_mux(&original) {
        return None;
    }
    let path = rules::clean(raw, request.method() == Method::CONNECT);
    let target = if rules::subtree(&path, &decoded(&path)) {
        format!("{}/", rules::clean(&original, false))
    } else if path != raw {
        path.into_owned()
    } else {
        return None;
    };
    const PATH: &percent_encoding::AsciiSet = &NON_ALPHANUMERIC
        .remove(b'$')
        .remove(b'&')
        .remove(b'+')
        .remove(b',')
        .remove(b'-')
        .remove(b'.')
        .remove(b'/')
        .remove(b':')
        .remove(b';')
        .remove(b'=')
        .remove(b'@')
        .remove(b'_')
        .remove(b'~');
    let mut target = utf8_percent_encode(&target, PATH).to_string();
    if let Some(query) = request.uri().query().filter(|q| !q.is_empty()) {
        target.push('?');
        target.push_str(query);
    }
    Some(target)
}

pub(crate) fn redirect(request: &Request<Vec<u8>>) -> Option<Response<Vec<u8>>> {
    let target = location(request)?;
    let mut reply = Response::builder()
        .status(StatusCode::TEMPORARY_REDIRECT)
        .header(header::LOCATION, &target);
    if matches!(*request.method(), Method::GET | Method::HEAD) {
        reply = reply.header(header::CONTENT_TYPE, "text/html; charset=utf-8");
    }
    let body = if request.method() == Method::GET {
        let escaped = target
            .replace('&', "&amp;")
            .replace('<', "&lt;")
            .replace('>', "&gt;")
            .replace('"', "&#34;")
            .replace('\'', "&#39;");
        format!("<a href=\"{escaped}\">Temporary Redirect</a>.\n\n").into_bytes()
    } else {
        Vec::new()
    };
    Some(reply.body(body).expect("URI is a valid location"))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn iam_unescapes_segments_without_changing_boundaries() {
        for suffix in [
            "/v1/iam/",
            "/v1/i%61m/principals",
            "/v%31/iam/principals%2Falice%2Fpolicy",
        ] {
            assert!(iam_path(&format!("/_simulator{suffix}")), "{suffix}");
        }
        for suffix in [
            "/v1/iam",
            "/v1/iam%2Fprincipals",
            "/v1%2Fiam/principals",
            "/providers/aws/v1/iam/",
        ] {
            assert!(!iam_path(&format!("/_simulator{suffix}")), "{suffix}");
        }
    }

    #[test]
    fn management_redirects_preserve_query_and_escape_only_after_cleaning() {
        for (suffix, want) in [
            ("/providers", "/providers/"),
            ("/./providers", "/providers/"),
            ("//providers", "/providers/"),
            ("/prov%69ders", "/providers/"),
            ("/v1/iam//principals", "/v1/iam/principals"),
            ("/v1/iam//%61lice", "/v1/iam/%2561lice"),
            ("/v1/iam/../iam", "/v1/iam/"),
            ("/v1/iam/.", "/v1/iam/"),
            ("//v1/iam", "/v1/iam/"),
            ("//health", "/health"),
            ("/unknown//x", "/unknown/x"),
        ] {
            let request = Request::get(format!("/_simulator{suffix}?x=%2F&y=2"))
                .body(vec![])
                .unwrap();
            let reply = redirect(&request).unwrap();
            assert_eq!(reply.status(), 307);
            assert_eq!(
                reply.headers()[header::LOCATION],
                format!("/_simulator{want}?x=%2F&y=2")
            );
            assert_eq!(
                reply.body(),
                format!("<a href=\"/_simulator{want}?x=%2F&amp;y=2\">Temporary Redirect</a>.\n\n")
                    .as_bytes()
            );
        }
    }

    #[test]
    fn untouched_provider_paths_and_early_management_rejections() {
        for path in [
            "/bucket/../a//b",
            "/_simulator/providers/missing//x",
            "/_simulator/providers/aws/../x",
            "/_simulator/prov%69ders/aws/../x",
            "/_simulator/v1/iam",
            "/_simulator/v1//iam",
            "/_simulator/v1/unknown//path",
            "/_simulator/v1/iam/%2E%2E/principals",
        ] {
            let request = Request::get(path).body(vec![]).unwrap();
            assert!(redirect(&request).is_none(), "{path}");
        }
    }
}
