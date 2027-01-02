//! The public address of an instance. Its rules are in `rules`, and the way
//! into the machine is that of `Machines`.
use super::Input;
use crate::cloudformation::machines::{Exchange, Machines};
use http::{HeaderMap, HeaderValue, Request, Response, header, uri::PathAndQuery};
use std::time::Duration;
pub use tenka_sim_rules::aws::ec2::web::Refusal;
use tenka_sim_rules::{
    apigateway::download_header,
    aws::ec2::web::{self, Visit},
};

/// Of one exchange with the machine, also for a load balancer.
pub const LIMIT: Duration = Duration::from_secs(8);

pub fn matches(r: &Input) -> bool {
    let service = r.headers().get("x-simulator-service");
    let named = service.is_some_and(|name| !name.is_empty());
    !named && web::matches("", r.uri().path())
}

/// The request as the instance gets it.
pub(crate) fn outgoing(r: &Input, path: &str, host: &str) -> Result<Request<Vec<u8>>, Refusal> {
    let mut headers = HeaderMap::new();
    for (name, value) in r.headers() {
        let text = std::str::from_utf8(value.as_bytes()).map_err(|_| Refusal::Request)?;
        if web::passes(name.as_str(), text) {
            headers.append(name, value.clone());
        }
    }
    let host = HeaderValue::from_str(host).map_err(|_| Refusal::Request)?;
    headers.insert(header::HOST, host);
    let target = match r.uri().query() {
        Some(query) => format!("{path}?{query}"),
        None => path.to_owned(),
    };
    let target = PathAndQuery::try_from(target).map_err(|_| Refusal::Request)?;
    let mut request = Request::new(r.body().clone());
    *request.method_mut() = r.method().clone();
    *request.uri_mut() = target.into();
    *request.headers_mut() = headers;
    Ok(request)
}

/// The answer as a file, so that no page of an instance runs on the console's
/// origin.
pub(crate) fn download(answer: Response<Vec<u8>>) -> Response<Vec<u8>> {
    let (parts, body) = answer.into_parts();
    let mut reply = Response::new(body);
    *reply.status_mut() = parts.status;
    let headers = reply.headers_mut();
    for (name, value) in &parts.headers {
        if download_header(name.as_str()) {
            headers.append(name, value.clone());
        }
    }
    for (name, value) in DOWNLOAD {
        headers.insert(name, HeaderValue::from_static(value));
    }
    reply
}
pub(crate) const DOWNLOAD: [(header::HeaderName, &str); 5] = [
    (header::CONTENT_TYPE, "application/octet-stream"),
    (
        header::CONTENT_DISPOSITION,
        r#"attachment; filename="response.bin""#,
    ),
    (
        header::CONTENT_SECURITY_POLICY,
        "sandbox; default-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'",
    ),
    (header::X_CONTENT_TYPE_OPTIONS, "nosniff"),
    (header::CACHE_CONTROL, "no-store"),
];

pub fn serve(machines: Option<&dyn Machines>, r: &Input) -> Response<Vec<u8>> {
    let answer = || {
        let (path, body) = (r.uri().path(), r.body().len());
        let Visit {
            region,
            instance,
            port,
            path,
        } = web::visit(r.method().as_str(), path, body)?;
        let machines = machines.ok_or(Refusal::Missing)?;
        let host = format!("{instance}.simulator.invalid:{port}");
        machines.ask(Exchange {
            region,
            instance,
            port,
            source: None,
            request: outgoing(r, &path, &host)?,
            limit: LIMIT,
        })
    };
    answer().map_or_else(refuse, download)
}
fn refuse(refusal: Refusal) -> Response<Vec<u8>> {
    let message = serde_json::json!({"Message": refusal.message()});
    let message = format!("{message}\n");
    let mut reply = Response::new(message.into_bytes());
    *reply.status_mut() = http::StatusCode::from_u16(refusal.status()).expect("a status");
    let json = HeaderValue::from_static("application/json");
    reply.headers_mut().insert(header::CONTENT_TYPE, json);
    reply
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::cloudformation::machines::Requested;

    /// Answers with what it was asked.
    struct Echo;
    impl Machines for Echo {
        fn image(&self, _: &str) -> Option<String> {
            unreachable!()
        }
        fn check(&self, _: &Requested) -> Result<(), String> {
            unreachable!()
        }
        fn start(&self, _: &Requested, _: &dyn Fn() -> bool) -> Result<(), String> {
            unreachable!()
        }
        fn stop(&self, _: &Requested) -> Result<(), String> {
            unreachable!()
        }
        fn follow(&self, _: &str, _: &str, _: &mut dyn FnMut()) -> bool {
            unreachable!()
        }
        fn ask(&self, e: Exchange<'_>) -> Result<Response<Vec<u8>>, Refusal> {
            if e.port == 22 {
                return Err(Refusal::Closed);
            }
            assert!(e.source.is_none() && e.limit == LIMIT);
            let r = e.request;
            let seen = format!("{} {} {:?}", r.method(), r.uri(), r.headers());
            Ok(Response::builder()
                .status(418)
                .header("x-app-seen", seen)
                .header("content-type", "text/html")
                .header("set-cookie", "a=b")
                .body(r.into_body())
                .unwrap())
        }
    }

    #[test]
    fn an_instance_gets_the_request_without_keys_and_answers_a_file() {
        let ask = |port: u16, name: &str, value: &[u8]| {
            let path = format!("/_ec2/us-east-1/i-0123456789abcdef0/{port}/a%2Fb?x=1&x=2");
            let request = Request::put(path)
                .header("host", "127.0.0.1:1")
                .header("content-length", "2")
                .header("x-simulator-token", "secret")
                .header("cookie", "secret")
                .header(name, HeaderValue::from_bytes(value).unwrap())
                .body(b"hi".to_vec())
                .unwrap();
            serve(Some(&Echo), &request)
        };
        let reply = ask(80, "x-a", b"1");
        assert_eq!(
            (reply.status().as_u16(), &reply.body()[..]),
            (418, &b"hi"[..])
        );
        let headers = reply.headers();
        assert_eq!(
            headers["x-app-seen"],
            r#"PUT /a%2Fb?x=1&x=2 {"x-a": "1", "host": "i-0123456789abcdef0.simulator.invalid:80"}"#
        );
        assert_eq!(headers["content-type"], "application/octet-stream");
        assert_eq!(headers.get("set-cookie"), None);
        assert_eq!(ask(80, "x-a", b"\xff").status(), 400);
        let closed = ask(22, "x-a", b"1");
        assert_eq!(closed.status(), 504);
        assert!(
            closed
                .body()
                .starts_with(br#"{"Message":"The instance does not answer: no sec"#)
        );
    }
}
