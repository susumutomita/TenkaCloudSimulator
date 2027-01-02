//! Provider dispatch preserves the original target and both path spellings.
use http::{Request, Response, Uri};
use percent_encoding::percent_decode_str;
use std::collections::BTreeMap;
pub use tenka_sim_rules::registry::PREFIX;
use tenka_sim_rules::registry::{self, RegistrationError, Route};

#[derive(Debug, Clone)]
pub struct OriginalUri(pub Uri);

/// Leaf path after one round of percent decoding. It need not be UTF-8.
#[derive(Debug, Clone)]
pub struct DecodedPath(pub Vec<u8>);

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct NotFound;

impl NotFound {
    pub fn response(self) -> Response<Vec<u8>> {
        Response::builder()
            .status(404)
            .header("Content-Type", "text/plain; charset=utf-8")
            .header("X-Content-Type-Options", "nosniff")
            .body(b"Provider not implemented\n".to_vec())
            .expect("constant response")
    }
}

/// Resolve the same single provider boundary and decoded leaf used by
/// Registry::route before the transport chooses how many body bytes to retain.
/// The original URI remains intact for request authentication.
pub fn aws_path(escaped: &str) -> Option<String> {
    let decoded: Vec<u8> = percent_decode_str(escaped).collect();
    let path = match registry::route(escaped, &decoded) {
        Route::Default => decoded.as_slice(),
        Route::Provider {
            name: "aws",
            decoded_tail,
            ..
        } => decoded_tail,
        _ => return None,
    };
    Some(String::from_utf8_lossy(path).into_owned())
}

pub struct Registry<H> {
    default_name: String,
    handlers: BTreeMap<String, H>,
}

impl<H> Registry<H> {
    pub fn new(default_name: impl Into<String>) -> Self {
        Self {
            default_name: default_name.into(),
            handlers: BTreeMap::new(),
        }
    }

    pub fn register(&mut self, name: &str, handler: H) -> Result<(), String> {
        registry::registration(name, self.handlers.contains_key(name)).map_err(|e| match e {
            RegistrationError::Invalid => "invalid provider registration".to_owned(),
            RegistrationError::Duplicate => format!("provider {name} already registered"),
        })?;
        self.handlers.insert(name.to_owned(), handler);
        Ok(())
    }

    pub fn names(&self) -> Vec<&str> {
        self.handlers.keys().map(String::as_str).collect()
    }

    pub fn route(&self, mut request: Request<Vec<u8>>) -> Result<(&H, Request<Vec<u8>>), NotFound> {
        let original = request.uri().clone();
        let decoded: Vec<u8> = percent_decode_str(original.path()).collect();
        let (handler, path) = match registry::route(original.path(), &decoded) {
            Route::Reject => return Err(NotFound),
            Route::Default => (
                self.handlers.get(&self.default_name).ok_or(NotFound)?,
                decoded,
            ),
            Route::Provider {
                name,
                escaped_tail,
                decoded_tail,
            } => {
                let handler = self.handlers.get(name).ok_or(NotFound)?;
                let mut target = escaped_tail.to_owned();
                if let Some(query) = original.query() {
                    target.push('?');
                    target.push_str(query);
                }
                let mut parts = original.clone().into_parts();
                parts.path_and_query = Some(target.parse().map_err(|_| NotFound)?);
                *request.uri_mut() = Uri::from_parts(parts).map_err(|_| NotFound)?;
                (handler, decoded_tail.to_vec())
            }
        };
        request.extensions_mut().insert(OriginalUri(original));
        request.extensions_mut().insert(DecodedPath(path));
        Ok((handler, request))
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn request(target: &str) -> Request<Vec<u8>> {
        Request::get(target).body(Vec::new()).unwrap()
    }

    #[test]
    fn independent_providers_can_coexist() {
        let mut r = Registry::new("first");
        assert!(r.route(request("/")).is_err());
        r.register("second", 2).unwrap();
        r.register("first", 1).unwrap();
        assert_eq!(r.names(), ["first", "second"]);
        assert_eq!(
            r.register("first", 3).unwrap_err(),
            "provider first already registered"
        );
        for (target, handler, path) in [
            ("/native/path", 1, "/native/path"),
            (
                "/_simulator/providers/second/native/path",
                2,
                "/native/path",
            ),
            ("/_simulator/providers/second", 2, "/"),
            ("/_simulator/providers/second/", 2, "/"),
        ] {
            let (selected, q) = r.route(request(target)).unwrap();
            assert_eq!(*selected, handler);
            assert_eq!(q.uri().path(), path);
            assert_eq!(
                q.extensions().get::<DecodedPath>().unwrap().0,
                path.as_bytes()
            );
        }
        for name in ["", "A", "aB", "-a", "1", "a_b", "a/b", "é", &"a".repeat(33)] {
            assert_eq!(
                r.register(name, 4).unwrap_err(),
                "invalid provider registration"
            );
        }
        r.register("a1-", 5).unwrap();
        r.register(&"z".repeat(32), 6).unwrap();
    }

    #[test]
    fn escaped_tail_and_context() {
        #[derive(Clone)]
        struct Actor(&'static str);
        let mut r = Registry::new("aws");
        for name in ["aws", "azure", "gcp"] {
            r.register(name, name).unwrap();
        }
        for (tail, decoded) in [
            ("/", "/"),
            ("/bucket/a%2Fb", "/bucket/a/b"),
            ("/bucket/a%2fb", "/bucket/a/b"),
            ("/bucket/a%252Fb", "/bucket/a%2Fb"),
            ("/bucket/%E6%97%A5%E6%9C%AC", "/bucket/日本"),
            ("/bucket/../name", "/bucket/../name"),
            ("/bucket/%2E%2E/name", "/bucket/../name"),
            ("/bucket/a//b", "/bucket/a//b"),
            ("/bucket/%25", "/bucket/%"),
            (
                "/account/container%2Fother/blob",
                "/account/container/other/blob",
            ),
        ] {
            for provider in ["", "aws", "azure", "gcp"] {
                let prefix = if provider.is_empty() {
                    String::new()
                } else {
                    format!("{PREFIX}{provider}")
                };
                let query = "same=a%2Fb&same=a%252Fb";
                let target = format!("{prefix}{tail}?{query}");
                let q = Request::get(&target)
                    .extension(Actor("bound-participant"))
                    .header("X-Test-Identity", "exercise-user")
                    .body(Vec::new())
                    .unwrap();
                let (selected, q) = r.route(q).unwrap();
                assert_eq!(
                    *selected,
                    if provider.is_empty() { "aws" } else { provider }
                );
                assert_eq!(q.uri().path(), tail);
                assert_eq!(q.uri().query(), Some(query));
                assert_eq!(
                    q.extensions().get::<OriginalUri>().unwrap().0.to_string(),
                    target
                );
                assert_eq!(
                    q.extensions().get::<DecodedPath>().unwrap().0,
                    decoded.as_bytes()
                );
                assert_eq!(
                    q.extensions().get::<Actor>().unwrap().0,
                    "bound-participant"
                );
                assert_eq!(q.headers()["X-Test-Identity"], "exercise-user");
            }
        }
    }

    #[test]
    fn encoded_provider_boundary_and_unknown_refused() {
        let mut r = Registry::new("aws");
        r.register("aws", ()).unwrap();
        for suffix in [
            "%61ws/bucket",
            "aws%2Fbucket/key",
            "aws%252Fbucket/key",
            "missing/",
            "%E6%97%A5/",
            "/bucket",
        ] {
            let response = r
                .route(request(&format!("{PREFIX}{suffix}")))
                .unwrap_err()
                .response();
            assert_eq!(response.status(), 404);
            assert_eq!(
                response.headers()["content-type"],
                "text/plain; charset=utf-8"
            );
            assert_eq!(response.headers()["x-content-type-options"], "nosniff");
            assert_eq!(response.body(), b"Provider not implemented\n");
        }
        assert!(r.route(request("/%5fsimulator/providers/aws/")).is_err());
    }

    #[test]
    fn clone_does_not_mutate_original_url() {
        let mut r = Registry::new("aws");
        r.register("aws", ()).unwrap();
        let target = format!("http://example.org{PREFIX}aws/a%2Fb?x=y");
        let original = request(&target);
        let (_, forwarded) = r.route(original.clone()).unwrap();
        assert_eq!(original.uri().to_string(), target);
        assert_eq!(forwarded.uri(), "http://example.org/a%2Fb?x=y");
    }

    #[test]
    fn thirteen_escaped_keys_coexist() {
        let mut r = Registry::new("probe");
        r.register("probe", ()).unwrap();
        let keys = [
            "a/b",
            "a%2Fb",
            "a%2fb",
            "a%252Fb",
            "a%252fb",
            "a//b",
            "./a",
            "../a",
            "%2E/a",
            "%2E%2E/a",
            "%E6%97%A5",
            "%25E6%2597%25A5",
            "a%20b",
        ];
        let mut state = BTreeMap::new();
        for (i, key) in keys.iter().enumerate() {
            let q = Request::put(format!("{PREFIX}probe/bucket/{key}"))
                .body(format!("value-{i}").into_bytes())
                .unwrap();
            let (_, q) = r.route(q).unwrap();
            assert_eq!(q.method(), http::Method::PUT);
            state.insert(q.uri().path().to_owned(), q.into_body());
        }
        assert_eq!(state.len(), 13);
        for (i, key) in keys.iter().enumerate() {
            let (_, q) = r
                .route(request(&format!("{PREFIX}probe/bucket/{key}")))
                .unwrap();
            assert_eq!(state[q.uri().path()], format!("value-{i}").as_bytes());
        }
    }

    #[test]
    fn strict_leaf_can_reject_encoded_container_separator() {
        fn status(q: &Request<Vec<u8>>) -> u16 {
            let segments: Vec<_> = q.uri().path()[1..].split('/').collect();
            if segments.len() < 3
                || segments[..2]
                    .iter()
                    .any(|s| percent_decode_str(s).any(|c| c == b'/'))
            {
                return 400;
            }
            204
        }
        let mut r = Registry::new("strict");
        r.register("strict", status).unwrap();
        for (tail, expected) in [
            ("/account/container/blob%2Fkey", 204),
            ("/account/container/blob%252Fkey", 204),
            ("/account/container%2Fother/blob", 400),
            ("/account%2Fother/container/blob", 400),
        ] {
            let (leaf, q) = r.route(request(&format!("{PREFIX}strict{tail}"))).unwrap();
            assert_eq!(leaf(&q), expected);
        }
    }
}
