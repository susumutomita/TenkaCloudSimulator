//! Read-only local questions use a service signing name even for JSON APIs.
use super::*;
use http::header::{ALLOW, CACHE_CONTROL, HeaderValue};
use serde_json::Value;

pub(crate) fn find<'a>(index: &'a Index, r: &Request<Vec<u8>>) -> Option<(&'a Service, &'a Value)> {
    if !header(r, "x-amz-target").is_empty() {
        return None;
    }
    let path = percent_encoding::percent_decode_str(r.uri().path())
        .decode_utf8()
        .ok()?;
    if !path.starts_with("/_") {
        return None;
    }
    let signing = crate::route::rest_service(r);
    index
        .services()
        .iter()
        .filter(|s| s.model().signing_name() == signing)
        .find_map(|s| {
            s.definition()
                .questions
                .iter()
                .find(|q| q["Path"] == path.as_ref())
                .map(|q| (s, q))
        })
}

fn parameters(spec: &Value, query: &str) -> Result<form::Form, Fault> {
    let names = |key: &str| {
        spec[key]
            .as_array()
            .into_iter()
            .flatten()
            .filter_map(Value::as_str)
            .collect::<Vec<_>>()
    };
    let required = names("Required");
    let optional = names("Optional");
    if let Some(fields) = form::fields(query.as_bytes())
        && required.iter().all(|k| fields.contains_key(k.as_bytes()))
        && fields.iter().all(|(k, v)| {
            v.len() == 1
                && !v[0].is_empty()
                && required.iter().chain(&optional).any(|s| s.as_bytes() == k)
        })
    {
        return Ok(fields);
    }
    let mut message = format!("Send {}", required.join(", "));
    if !optional.is_empty() {
        message.push_str(&format!(" and optionally {}", optional.join(", ")))
    }
    Err(Fault::invalid(message + ", each once and with a value."))
}

impl Dispatcher<'_> {
    pub(super) fn question(
        &self,
        r: &Request<Vec<u8>>,
        id: &str,
        executor: &mut dyn Executor,
    ) -> Option<Reply> {
        let (s, q) = find(self.index, r)?;
        let name = q["Op"].as_str()?;
        let mut reply = if r.method() != http::Method::GET {
            let (code, _, message) = failure::mapped(s, name, &Fault::invalid("Use GET."), None);
            let mut reply = response::error(Some(s.model()), &code, 405, &message, id);
            reply
                .headers_mut()
                .insert(ALLOW, HeaderValue::from_static("GET"));
            reply
        } else {
            let mut answer = || -> Result<Vec<u8>, Failure> {
                let params = parameters(q, r.uri().query().unwrap_or_default())?;
                let endpoint = region::region(s, r, self.regions)?;
                let mut call = self.context(s, name, &endpoint, r, id);
                call.region = endpoint.clone();
                let mut body = raw::encode(&executor.answer(&call, params)?)?;
                body.push(b'\n');
                Ok(body)
            };
            match answer() {
                Ok(body) => Response::builder()
                    .header("content-type", "application/json")
                    .body(body)
                    .unwrap(),
                Err(e) => fail(s, name, e, id),
            }
        };
        reply
            .headers_mut()
            .insert(CACHE_CONTROL, HeaderValue::from_static("no-store"));
        Some(reply)
    }
}

#[cfg(all(
    test,
    any(feature = "all-services", feature = "service-network-firewall")
))]
mod tests {
    use super::*;
    struct Reader(usize);
    impl Executor for Reader {
        fn available(&self, _: &Service, _: &str) -> bool {
            true
        }
        fn answer(&mut self, call: &Context<'_>, p: form::Form) -> Result<Raw, Failure> {
            assert_eq!(call.name, "DescribeFirewall");
            assert_eq!(call.principal, "reader");
            assert_eq!(p[b"host".as_slice()][0], b"a b");
            self.0 += 1;
            Ok(Raw::Bool(true))
        }
        fn execute(
            &mut self,
            _: &Context<'_>,
            _: BTreeMap<String, Canonical>,
            _: &mut Option<String>,
        ) -> Option<Result<Fields, Failure>> {
            unreachable!()
        }
        fn audit(&mut self, _: &Context<'_>, _: &Reply) {
            unreachable!()
        }
    }
    #[test]
    fn private_get_is_strict_and_not_a_history_event() {
        let service = crate::load("network-firewall").unwrap();
        let signing = service.model().signing_name().to_owned();
        let index = Index::new(vec![service]).unwrap();
        let d = Dispatcher {
            index: &index,
            regions: &["us-east-1".into()],
            default_principal: "reader",
        };
        let mut reader = Reader(0);
        let good = "firewall=f&protocol=tcp&source=a&destination=b&host=a+b";
        for (method, extra, status) in [
            ("GET", "", 200),
            ("POST", "", 405),
            ("GET", "&unknown=a", 400),
            ("GET", "&ho%73t=c", 400),
            ("GET", "&sni=", 400),
            ("GET", "&sni=%", 400),
            ("GET", ";x", 400),
        ] {
            let mut r = Request::builder()
                .method(method)
                .uri(format!("/%5fnetwork-firewall/evaluate?{good}{extra}"))
                .header("x-simulator-service", &signing)
                .body(vec![])
                .unwrap();
            assert!(index.owns(&r));
            let reply = d.serve(&r, "rid", &mut reader);
            assert_eq!(reply.status(), status, "{reply:?}");
            assert_eq!(reply.headers()["cache-control"], "no-store");
            if status == 405 {
                assert_eq!(reply.headers()["allow"], "GET")
            }
            if status == 200 {
                assert_eq!(reply.body(), b"true\n")
            }
            r.headers_mut()
                .insert("x-amz-target", HeaderValue::from_static("Other.Op"));
            assert!(find(&index, &r).is_none());
            r.headers_mut().remove("x-amz-target");
            r.headers_mut().insert(
                "authorization",
                HeaderValue::from_static("Credential=x/y/z/other/a"),
            );
            assert!(find(&index, &r).is_none());
        }
        assert_eq!(reader.0, 1);
    }
}
