//! The terminal entry page and standalone requests without a live STS
//! handoff. The browser never receives a code in a URL or in this page.
use super::{Access, Input, MAX_BODY, Reply, empty, error, valid_form};
use http::{Response, header};
use percent_encoding::{percent_decode, percent_decode_str};
use tenka_sim_rules::terminal::{self as rules, Entry};

const PAGE: &str = r#"<!doctype html><html lang="en"><meta charset="utf-8"><meta name="referrer" content="no-referrer"><title>Participant terminal</title><main><h1>Participant terminal / 参加者端末</h1><p>Copy the one-use terminal code from your authenticated Host problem page, then paste it here. This is an explicit manual handoff, not automatic sign-in.</p><form method="post" action="/_simulator/terminal-redeem" autocomplete="off"><label>One-use code <input type="password" name="Code" minlength="64" maxlength="64" required autocomplete="off" spellcheck="false"></label><button type="submit">Open terminal / 端末を開く</button></form></main></html>"#;

fn terminal_cookie(request: &Input, name: &str) -> bool {
    request
        .headers()
        .get_all(header::COOKIE)
        .iter()
        .filter_map(|h| h.to_str().ok())
        .flat_map(|h| h.split(';'))
        .any(|pair| {
            let Some((key, value)) = pair.trim().split_once('=') else {
                return false;
            };
            let value = value
                .strip_prefix('"')
                .and_then(|s| s.strip_suffix('"'))
                .unwrap_or(value);
            key.trim().strip_suffix("_terminal") == Some(name)
                && value
                    .bytes()
                    .all(|b| (0x20..0x7f).contains(&b) && !matches!(b, b'"' | b'\\' | b';'))
        })
}

// Parse the form before checking for a pending binding, even when no
// handoffs have been issued. A malformed form has its own status.
fn form_media(request: &Input) -> bool {
    let mime = request
        .headers()
        .get(header::CONTENT_TYPE)
        .and_then(|v| v.to_str().ok())
        .unwrap_or_default();
    let mut parts = mime.split(';');
    parts
        .next()
        .unwrap_or_default()
        .trim()
        .eq_ignore_ascii_case("application/x-www-form-urlencoded")
        && !parts.any(|p| !p.trim().is_empty() && !p.contains('='))
}
fn body_error(request: &Input, message: &'static str) -> Reply {
    let mut reply = error(400, message);
    if request.version() == http::Version::HTTP_11 && request.body().len() > MAX_BODY {
        reply
            .headers_mut()
            .insert(header::CONNECTION, http::HeaderValue::from_static("close"));
    }
    reply
}

fn code_form(request: &Input) -> bool {
    if request.body().len() > MAX_BODY || !valid_form(request.body()) {
        return false;
    }
    let mut fields = request
        .body()
        .split(|&b| b == b'&')
        .filter(|pair| !pair.is_empty());
    let Some(field) = fields.next() else {
        return false;
    };
    let mut pair = field.splitn(2, |&b| b == b'=');
    let key: Vec<u8> = percent_decode(pair.next().unwrap_or_default()).collect();
    let length = percent_decode(pair.next().unwrap_or_default()).count();
    rules::valid_code(&key, length, fields.next().is_some())
}

fn destination(body: &[u8]) -> Option<(String, String)> {
    if body.len() > MAX_BODY {
        return None;
    }
    let bytes = tenka_sim_wire::local::terminal_document(body)?;
    let fields: std::collections::BTreeMap<String, String> = serde_json::from_slice(&bytes).ok()?;
    let mut region = None;
    let mut target = None;
    for (key, value) in fields {
        match key.to_ascii_lowercase().as_str() {
            "region" => region = Some(value),
            "target" => target = Some(value),
            _ => return None,
        }
    }
    Some((region?, target?))
}

impl Access {
    /// After host/origin checks and before public console asset dispatch.
    pub(crate) fn terminal_entry(&self, request: &Input) -> Option<Reply> {
        let raw = request.uri().path();
        let path = percent_decode_str(raw).decode_utf8_lossy();
        let has = |name: &str| request.headers().get(name).is_some_and(|v| !v.is_empty());
        let route = rules::entry(rules::Request {
            path: &path,
            method: request.method().as_str(),
            query: request.uri().query().is_some_and(|q| !q.is_empty()),
            escaped: path != raw,
            origin: has("origin"),
            credentials: has("authorization")
                || has("x-simulator-token")
                || has("x-amz-security-token"),
            terminal_cookie: terminal_cookie(request, &self.cookie),
            console_cookie: self.browser_key(request).is_some(),
        });
        Some(match route {
            Entry::Continue => return None,
            Entry::Navigation => Response::builder()
                .header(header::CONTENT_TYPE, "text/html; charset=utf-8")
                .body(PAGE.as_bytes().to_vec())
                .expect("constant terminal page"),
            Entry::InvalidNavigation => error(400, "Invalid terminal navigation"),
            Entry::PostRequired => error(405, "POST required"),
            Entry::Redeem if !form_media(request) => error(400, "Invalid handoff"),
            Entry::Redeem if !code_form(request) => body_error(request, "Invalid handoff"),
            Entry::Redeem => error(403, "Handoff unavailable"),
            Entry::HandoffRequired => error(401, "Terminal handoff required"),
            Entry::MixedAuthority => error(403, "Mixed terminal authority"),
            Entry::SessionUnavailable => error(401, "Terminal session unavailable"),
        })
    }

    /// Called after normal authentication. A simulator token on its own
    /// cannot establish a participant STS binding.
    pub(crate) fn terminal_issue(&self, request: &Input) -> Option<Reply> {
        if percent_decode_str(request.uri().path()).decode_utf8_lossy() != rules::ISSUE {
            return None;
        }
        if request.method() != "POST" {
            return Some(empty(405));
        }
        if !destination(request.body())
            .is_some_and(|(region, target)| rules::valid_target(region, target))
        {
            return Some(body_error(request, "Invalid terminal target"));
        }
        Some(error(403, "Participant STS credentials required"))
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use http::Request;

    #[test]
    fn navigation_and_unknown_redemption() {
        let access = Access::new(&"a".repeat(64)).unwrap();
        let page = "/_simulator/terminal";
        let request = |method: &str, path: &str, origin: &str, body: &str| {
            let req = Request::builder()
                .method(method)
                .uri(path)
                .header(header::ORIGIN, origin)
                .header(header::CONTENT_TYPE, "application/x-www-form-urlencoded")
                .body(body.as_bytes().to_vec())
                .unwrap();
            access.terminal_entry(&req).unwrap()
        };
        let response = request("GET", page, "", "");
        assert_eq!(response.status(), 200);
        assert_eq!(
            response.headers()[header::CONTENT_TYPE],
            "text/html; charset=utf-8"
        );
        let source = include_str!("../../../../../internal/server/terminal_handoff.go");
        let markup = source
            .split_once("io.WriteString(w, `")
            .unwrap()
            .1
            .split_once('`')
            .unwrap()
            .0;
        assert_eq!(response.body(), markup.as_bytes());
        assert_eq!(request("POST", page, "", "").status(), 400);
        assert_eq!(
            request("GET", "/_simulator/terminal?Code=x", "", "").status(),
            400
        );
        let redeem = "/_simulator/terminal-redeem";
        let code = format!("Code={}", "a".repeat(64));
        let origin = "http://localhost";
        assert_eq!(request("POST", redeem, "", &code).status(), 405);
        assert_eq!(request("GET", redeem, origin, &code).status(), 405);
        for body in [
            "Code=a",
            "Code=%xx",
            &format!("{code}&{code}"),
            &format!("{code}&x=1"),
        ] {
            assert_eq!(request("POST", redeem, origin, body).status(), 400);
        }
        assert_eq!(request("POST", redeem, origin, &code).status(), 403);
    }

    #[test]
    fn standalone_requests_never_issue_or_select_a_terminal() {
        let access = Access::new(&"a".repeat(64)).unwrap();
        let post = |body: &str| {
            access
                .terminal_issue(
                    &Request::post(rules::ISSUE)
                        .body(body.as_bytes().to_vec())
                        .unwrap(),
                )
                .unwrap()
        };
        for body in [
            "{",
            r#"{"Target":"i-12345678","Region":"us-east-1","Port":22}"#,
            r#"{"Target":"i-12345678","Region":"us-east-1"}{}"#,
            r#"{"Target":"i-12345678","Region":"mars-1"}"#,
            r#"{"Target":"i-1234","Region":"us-east-1"}"#,
            r#"{"Target":"i-ABCDEF12","Region":"us-east-1"}"#,
            r#"{"Target":"i-12345678","Region":"us-east-1","region":"us-east-1"}"#,
        ] {
            assert_eq!(post(body).status(), 400);
        }
        let denied = post(r#"{"Target":"i-12345678","Region":"us-east-1"}"#);
        assert_eq!(denied.status(), 403);
        assert_eq!(denied.body(), b"Participant STS credentials required\n");
        for suffix in ["context", "channel/id", "control"] {
            let req = Request::get(format!("/_simulator/v1/terminal-{suffix}"));
            let mut req = req.body(vec![]).unwrap();
            assert_eq!(
                access.terminal_entry(&req).unwrap().body(),
                b"Terminal handoff required\n"
            );
            req.headers_mut().insert(
                header::COOKIE,
                format!("{}=x", access.cookie).parse().unwrap(),
            );
            assert!(access.terminal_entry(&req).is_none());
            req.headers_mut().insert(
                header::COOKIE,
                format!("{}_terminal=x", access.cookie).parse().unwrap(),
            );
            assert_eq!(
                access.terminal_entry(&req).unwrap().body(),
                b"Terminal session unavailable\n"
            );
            req.headers_mut()
                .insert("x-simulator-token", "local".parse().unwrap());
            assert_eq!(access.terminal_entry(&req).unwrap().status(), 403);
        }
    }
}
