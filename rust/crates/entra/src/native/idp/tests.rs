//! What depends on the clock, from the request of an application to its answer.
use super::*;
use crate::{Application, Arrival, Certified, Host, Reply, Request, claims::Mapping, signing};
use base64::{Engine as _, engine::general_purpose::STANDARD};
use flate2::{Compression, write::DeflateEncoder};
use percent_encoding::{NON_ALPHANUMERIC, percent_decode_str, utf8_percent_encode};
use std::{
    io::Write as _,
    sync::{
        Mutex,
        atomic::{AtomicI64, Ordering},
    },
};

const ORIGIN: &str = "https://127.0.0.1:9000";
const TENANT: &str = "11111111-2222-4333-8444-555555555555";
const USER: &str = "66666666-7777-4888-8999-aaaaaaaaaaaa";
const START: i64 = 1_800_000_000;

/// A clock that only a test moves.
struct Clock(AtomicI64);
impl tenka_sim_core::Host for Clock {
    fn unix_millis(&self) -> i64 {
        self.0.load(Ordering::Relaxed) * 1000
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, bytes: &mut [u8]) -> Result<(), String> {
        openssl::rand::rand_bytes(bytes).map_err(|e| e.to_string())
    }
    fn sleep(&self, _: Duration) -> tenka_sim_core::Task {
        Box::pin(async {})
    }
    fn spawn(&self, _: tenka_sim_core::Task) {}
    fn log(&self, _: &str) {}
}

struct World {
    clock: Arc<Clock>,
    codes: Arc<Mutex<Vec<String>>>,
}

impl World {
    fn new() -> Self {
        Self {
            clock: Arc::new(Clock(START.into())),
            codes: Arc::default(),
        }
    }
    fn host(&self) -> Host {
        self.clock.clone()
    }
    fn wait(&self, seconds: i64) {
        self.clock.0.fetch_add(seconds, Ordering::Relaxed);
    }
    fn now(&self) -> String {
        moment::seconds(moment::now(&self.host()))
    }
    fn publish(&self) -> Publish {
        let codes = self.codes.clone();
        Box::new(move |code| {
            codes.lock().unwrap().push(code.into());
            true
        })
    }
    fn code(&self) -> String {
        self.codes.lock().unwrap().last().unwrap().clone()
    }
}

fn request(target: &str, form: Option<(&str, &str)>) -> Request {
    let mut request = Request::new(Vec::new());
    *request.uri_mut() = target.strip_prefix(ORIGIN).unwrap().parse().unwrap();
    let mut header = |name: &'static str, value: &str| {
        request.headers_mut().insert(name, value.parse().unwrap());
    };
    header("host", "127.0.0.1:9000");
    if let Some((body, cookie)) = form {
        header("origin", ORIGIN);
        header("cookie", cookie);
        header("content-type", "application/x-www-form-urlencoded");
        *request.method_mut() = http::Method::POST;
        *request.body_mut() = body.into();
    }
    request.extensions_mut().insert(Arrival {
        peer: "127.0.0.1:5".parse().unwrap(),
        tls: true,
        absolute: false,
    });
    request
}

fn between<'a>(text: &'a str, start: &str, end: &str) -> &'a str {
    let (_, rest) = text.split_once(start).expect(start);
    rest.split_once(end).expect(end).0
}

fn page(reply: &Reply) -> &str {
    std::str::from_utf8(reply.body()).unwrap()
}

/// The flow and the cookie of a sign-in form.
fn form(reply: &Reply) -> (String, String) {
    let cookie = reply.headers()["set-cookie"].to_str().unwrap();
    let flow = between(page(reply), "name=\"flow\" value=\"", "\"");
    (flow.into(), cookie.split(';').next().unwrap().into())
}

/// The document that an answer brings to the application.
fn document(reply: &Reply) -> String {
    let value = between(page(reply), "name=\"SAMLResponse\" value=\"", "\"");
    let value = value.replace("&#43;", "+");
    String::from_utf8(STANDARD.decode(value).unwrap()).unwrap()
}

fn packed(document: &str) -> String {
    let mut encoder = DeflateEncoder::new(Vec::new(), Compression::fast());
    encoder.write_all(document.as_bytes()).unwrap();
    escaped(&STANDARD.encode(encoder.finish().unwrap()))
}

fn escaped(text: &str) -> String {
    utf8_percent_encode(text, NON_ALPHANUMERIC).to_string()
}

const PREFIXES: &str = "xmlns:p=\"urn:oasis:names:tc:SAML:2.0:protocol\" \
    xmlns=\"urn:oasis:names:tc:SAML:2.0:assertion\" Version=\"2.0\"";

struct App {
    world: World,
    key: signing::SigningKey,
    fixture: Fixture,
}

impl App {
    fn new() -> Self {
        let world = World::new();
        let (key, certificate) = signing::create("app", START - 60, START + 86_400).unwrap();
        let user = Subject::User {
            tenant: TENANT.into(),
            user: USER.into(),
        };
        let fixture =
            Fixture::prepare_interactive(ORIGIN, world.publish(), user, world.host()).unwrap();
        let provider = ServiceProvider {
            entity_id: "urn:example:app".into(),
            acs: "https://127.0.0.1:9001/acs".into(),
            signing_certificate_der: certificate,
            logout_acs: "https://127.0.0.1:9001/bye".into(),
        };
        fixture.enroll(provider.clone()).unwrap();
        assert!(fixture.enroll(provider).is_err());
        Self {
            world,
            key,
            fixture,
        }
    }

    fn send(&self, address: &str, document: &str) -> Reply {
        let algorithm = escaped("http://www.w3.org/2001/04/xmldsig-more#rsa-sha256");
        let query = format!(
            "SAMLRequest={}&RelayState=a%2Bb&SigAlg={algorithm}",
            packed(document)
        );
        let signature = self.key.sign_sha256(query.as_bytes()).unwrap();
        let signature = escaped(&STANDARD.encode(signature));
        let target = format!("{address}?{query}&Signature={signature}");
        self.fixture.handle(&request(&target, None))
    }

    fn open(&self, id: &str, issued: &str) -> Reply {
        let sso = self.fixture.public().sso_url;
        let document = format!(
            "<p:AuthnRequest {PREFIXES} ID=\"{id}\" IssueInstant=\"{issued}\" Destination=\"{sso}\" \
             AssertionConsumerServiceURL=\"https://127.0.0.1:9001/acs\" \
             ProtocolBinding=\"urn:oasis:names:tc:SAML:2.0:bindings:HTTP-POST\">\
             <Issuer>urn:example:app</Issuer><p:NameIDPolicy \
             Format=\"urn:oasis:names:tc:SAML:2.0:nameid-format:persistent\"/></p:AuthnRequest>"
        );
        self.send(&sso, &document)
    }

    fn enter(&self, (flow, cookie): &(String, String)) -> Reply {
        let body = format!("flow={flow}&code={}", self.world.code());
        let sso = self.fixture.public().sso_url;
        self.fixture.handle(&request(&sso, Some((&body, cookie))))
    }

    /// Signs out with the name and the session of a response.
    fn leave(&self, response: &str) -> Reply {
        let logout = self.fixture.public().logout_url;
        let now = self.world.now();
        let name = between(response, "<saml:NameID", "</saml:NameID>");
        let session = between(response, "SessionIndex=\"", "\"");
        let document = format!(
            "<p:LogoutRequest {PREFIXES} ID=\"_bye\" IssueInstant=\"{now}\" Destination=\"{logout}\">\
             <Issuer>urn:example:app</Issuer><NameID{name}</NameID>\
             <p:SessionIndex>{session}</p:SessionIndex></p:LogoutRequest>"
        );
        self.send(&logout, &document)
    }
}

#[test]
fn a_signed_request_gets_a_signed_answer_and_later_a_sign_out() {
    let app = App::new();
    let opened = form(&app.open("_one", &app.world.now()));
    let answer = app.enter(&opened);
    assert_eq!(answer.status(), 200);
    assert!(page(&answer).contains("name=\"RelayState\" value=\"a&#43;b\""));
    let response = document(&answer);
    assert!(response.contains("InResponseTo=\"_one\""));
    assert!(response.contains("SessionNotOnOrAfter=\"2027-01-15T08:05:00Z\""));
    assert_eq!(app.enter(&opened).status(), 400, "a code works once");
    assert_eq!(
        app.open("_one", &app.world.now()).status(),
        400,
        "so does a request"
    );

    let left = app.leave(&response);
    assert!(document(&left).contains("InResponseTo=\"_bye\""));
    assert_eq!(app.leave(&response).status(), 400, "a session ends once");
}

#[test]
fn requests_sessions_and_runs_end() {
    let app = App::new();
    let sent = app.world.now();
    let opened = form(&app.open("_one", &sent));
    app.world.wait(120);
    assert_eq!(
        app.enter(&opened).status(),
        400,
        "two minutes after the request"
    );
    assert_eq!(app.open("_two", &sent).status(), 400, "an old request");

    let opened = form(&app.open("_two", &app.world.now()));
    let response = document(&app.enter(&opened));
    app.world.wait(300);
    assert_eq!(app.leave(&response).status(), 400, "an old session");

    let metadata = request(&app.fixture.public().metadata_url, None);
    assert_eq!(app.fixture.handle(&metadata).status(), 200);
    app.world.wait(8 * 60 * 60);
    assert_eq!(app.fixture.handle(&metadata).status(), 410);
}

/// A directory with one application.
struct Shop(Certified);
impl Applications for Shop {
    fn subject(&self) -> (String, String) {
        (TENANT.into(), USER.into())
    }
    fn by_client(&self, app_id: &str) -> Option<Application> {
        (app_id == "app").then(|| Application {
            app_id: app_id.into(),
            name: "Bakery".into(),
            reply_urls: vec!["https://bakery.example/acs".into()],
            assigned: true,
            mapping: Mapping::default(),
            signing: Some(self.0.clone()),
        })
    }
    fn by_identifier(&self, entity_id: &str) -> Option<Application> {
        (entity_id == "urn:bakery").then(|| self.by_client("app"))?
    }
}

#[test]
fn a_directory_signs_in_with_a_code_or_like_a_person() {
    let world = World::new();
    let (key, certificate) = signing::create("shop", START - 60, START + 86_400).unwrap();
    let shop = Shop(Certified {
        signer: Arc::new(key),
        certificate,
    });
    let config = TenantConfig {
        applications: Arc::new(shop),
        origin: ORIGIN.into(),
        local_replies: vec![
            LocalReply::parse("https://*.example=https://127.0.0.1:9001/*").unwrap(),
        ],
        until: START + 3600,
        publish: world.publish(),
        code_file: "/tmp/code".into(),
    };
    let tenant = Tenant::new(config, world.host()).unwrap();
    let address = tenant.public().sign_in_url;
    let document_of = format!(
        "<p:AuthnRequest {PREFIXES} ID=\"_one\" IssueInstant=\"2001-02-03T04:05:06Z\">\
         <Issuer>urn:bakery</Issuer></p:AuthnRequest>"
    );
    let target = format!("{address}?SAMLRequest={}", packed(&document_of));
    let open = || form(&tenant.handle(&request(&target, None)));
    let enter = |(flow, cookie): &(String, String), field: &str, value: &str| {
        let body = format!("flow={flow}&{field}={}", escaped(value));
        tenant.handle(&request(&address, Some((&body, cookie))))
    };

    // Two forms at the same time: the code of the first one is still good for
    // the second one, and for no later one.
    let (first, second) = (open(), open());
    let code = world.code();
    let answer = enter(&first, "code", &code);
    assert!(page(&answer).contains("action=\"https://127.0.0.1:9001/bakery/acs\""));
    assert!(document(&answer).contains("Recipient=\"https://bakery.example/acs\""));
    assert_eq!(enter(&open(), "code", &code).status(), 400);
    assert_eq!(enter(&second, "code", &code).status(), 200);

    let member = tenant.member();
    let form = open();
    assert_eq!(enter(&form, "loginfmt", &member.email).status(), 200);
    assert_eq!(enter(&form, "passwd", &member.password).status(), 200);
    assert_eq!(enter(&form, "otc", "wrong").status(), 400);
    world.wait(300);
    let late = enter(&form, "otc", "wrong");
    assert!(
        !page(&late).contains("name=\"otc\""),
        "the form is no longer open"
    );

    let upper = tenant.public().metadata_url.replace("metadata", "Metadata");
    let path = percent_decode_str(upper.strip_prefix(ORIGIN).unwrap())
        .decode_utf8()
        .unwrap();
    assert!(tenant.handles(&path) && !tenant.handles("/v1.0/users"));
    world.wait(3600);
    assert_eq!(tenant.handle(&request(&target, None)).status(), 410);
}
