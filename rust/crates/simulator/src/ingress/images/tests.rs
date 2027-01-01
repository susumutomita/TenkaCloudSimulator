use super::*;
use crate::{NativeHost, schema};
use base64::{Engine, engine::general_purpose::STANDARD};
use http::Response;
use serde_json::{Value, json};
use sha2::{Digest, Sha256};
use time::OffsetDateTime;

const TOKEN: &str = "fixture-operator-token-of-32-characters";
const REGION: &str = "ap-northeast-1";
const TRUST: &str = r#"{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::999999999999:root"},"Action":"sts:AssumeRole"}]}"#;

fn hex(bytes: &[u8]) -> String {
    bytes.iter().map(|b| format!("{b:02x}")).collect()
}

/// HMAC-SHA256. A key of more than one block is its digest.
fn mac(key: &[u8], text: &str) -> Vec<u8> {
    let digest = Sha256::digest(key);
    let key = if key.len() > 64 { &digest } else { key };
    let mut block = [0; 64];
    block[..key.len()].copy_from_slice(key);
    let inner = Sha256::new_with_prefix(block.map(|b| b ^ 0x36)).chain_update(text);
    let outer = Sha256::new_with_prefix(block.map(|b| b ^ 0x5c));
    outer.chain_update(inner.finalize()).finalize().to_vec()
}

/// The key, secret and session token of a caller.
type Keys = [String; 3];

struct Fixture(Simulator<NativeHost>, Keys);
impl Fixture {
    fn new() -> Self {
        let host = NativeHost::default();
        let db = schema::memory(&Default::default(), &host).unwrap();
        let operator = ["TCSIMOPERATOR", TOKEN, ""].map(String::from);
        Self(Simulator::new(host, TOKEN, db).unwrap(), operator)
    }

    /// A request of the AWS CLI, which signs each header that it sends.
    fn signed(&self, keys: &Keys, service: &str, target: &str, body: &str) -> Response<Vec<u8>> {
        let [key, secret, session] = keys;
        let now = self.0.host.unix_millis() / 1000;
        let now = OffsetDateTime::from_unix_timestamp(now).unwrap();
        let (hour, minute, second) = now.to_hms();
        let day = format!("{}{:02}{:02}", now.year(), u8::from(now.month()), now.day());
        let time = format!("{day}T{hour:02}{minute:02}{second:02}Z");
        let mut headers = BTreeMap::from([("host", "localhost"), ("x-amz-date", &time)]);
        if target.is_empty() {
            headers.insert("content-type", "application/x-www-form-urlencoded");
        } else {
            headers.insert("content-type", "application/x-amz-json-1.1");
            headers.insert("x-amz-target", target);
        }
        if !session.is_empty() {
            headers.insert("x-amz-security-token", session);
        }
        let names = headers.keys().copied().collect::<Vec<_>>().join(";");
        let fields = headers.iter().map(|(k, v)| format!("{k}:{v}\n"));
        let digest = |text: &str| hex(&Sha256::digest(text));
        let canonical = format!(
            "POST\n/\n\n{}\n{names}\n{}",
            fields.collect::<String>(),
            digest(body)
        );
        let scope = format!("{day}/{REGION}/{service}/aws4_request");
        let text = format!("AWS4-HMAC-SHA256\n{time}\n{scope}\n{}", digest(&canonical));
        let first = mac(format!("AWS4{secret}").as_bytes(), &day);
        let signing = [REGION, service, "aws4_request"]
            .iter()
            .fold(first, |key, part| mac(&key, part));
        let signature = hex(&mac(&signing, &text));
        let authorization = format!(
            "AWS4-HMAC-SHA256 Credential={key}/{scope}, SignedHeaders={names}, Signature={signature}"
        );
        let mut request = Request::post("/").header("authorization", authorization);
        for (name, value) in headers {
            request = request.header(name, value);
        }
        self.0.handle(request.body(body.into()).unwrap())
    }

    fn query(&self, service: &str, fields: &[(&str, &str)]) -> String {
        let body = form_urlencoded::Serializer::new(String::new())
            .extend_pairs(fields)
            .finish();
        let reply = self.signed(&self.1, service, "", &body);
        let text = String::from_utf8(reply.body().clone()).unwrap();
        assert_eq!(reply.status(), 200, "{text}");
        text
    }

    fn ecr(&self, keys: &Keys, operation: &str, input: &Value) -> (u16, Value) {
        let target = format!("AmazonEC2ContainerRegistry_V20150921.{operation}");
        let reply = self.signed(keys, "ecr", &target, &input.to_string());
        let body = serde_json::from_slice(reply.body()).unwrap();
        (reply.status().as_u16(), body)
    }

    fn allow(&self, statements: Value) {
        let policy = json!({"Version": "2012-10-17", "Statement": statements}).to_string();
        self.query(
            "iam",
            &[
                ("Action", "PutRolePolicy"),
                ("Version", "2010-05-08"),
                ("RoleName", "builder"),
                ("PolicyName", "inline"),
                ("PolicyDocument", &policy),
            ],
        );
    }

    /// What docker login and docker push ask from a virtual machine.
    fn machine(&self, method: &str, path: &str, token: &str, region: &str) -> Answer {
        let request = Request::builder()
            .method(method)
            .uri(path)
            .header("host", format!("{ACCOUNT}.dkr.ecr.{region}.amazonaws.com"))
            .header("authorization", format!("Basic {token}"))
            .body(())
            .unwrap();
        self.0.machine_registry(&request, &mut &b""[..])
    }
}

#[test]
fn a_machine_signs_in_with_the_password_of_its_role() {
    let sim = Fixture::new();
    let role = [
        ("Action", "CreateRole"),
        ("Version", "2010-05-08"),
        ("RoleName", "builder"),
        ("AssumeRolePolicyDocument", TRUST),
    ];
    sim.query("iam", &role);
    for (name, team) in [("shop", "green"), ("other", "blue")] {
        let input = json!({"repositoryName": name, "tags": [{"Key": "team", "Value": team}]});
        assert_eq!(sim.ecr(&sim.1, "CreateRepository", &input).0, 200);
    }
    let tagged = json!({"StringEquals": {"aws:ResourceTag/team": "green"}});
    let statements = json!([
        {"Effect": "Allow", "Action": "ecr:GetAuthorizationToken", "Resource": "*"},
        {"Effect": "Allow", "Action": ["ecr:InitiateLayerUpload", "ecr:ListImages"], "Resource": "*", "Condition": tagged},
    ]);
    sim.allow(statements);
    let assumed = sim.query(
        "sts",
        &[
            ("Action", "AssumeRole"),
            ("Version", "2011-06-15"),
            ("RoleArn", &format!("arn:aws:iam::{ACCOUNT}:role/builder")),
            ("RoleSessionName", "machine"),
        ],
    );
    let keys = ["AccessKeyId", "SecretAccessKey", "SessionToken"].map(|name| {
        let rest = assumed.split(&format!("<{name}>")).nth(1).unwrap();
        rest.split('<').next().unwrap().to_owned()
    });
    let password = |keys: &Keys| {
        let (status, body) = sim.ecr(keys, "GetAuthorizationToken", &json!({}));
        assert_eq!(status, 200, "{body}");
        let data = &body["authorizationData"][0];
        let registry = format!("https://{ACCOUNT}.dkr.ecr.{REGION}.amazonaws.com");
        assert_eq!(data["proxyEndpoint"], registry);
        data["authorizationToken"].as_str().unwrap().to_owned()
    };
    let listed = |name| sim.ecr(&keys, "ListImages", &json!({"repositoryName": name}));
    assert_eq!(listed("shop"), (200, json!({"imageIds": []})));
    assert_eq!(listed("other").0, 403);

    let token = password(&keys);
    let login = |token: &str, region: &str| sim.machine("GET", "/v2/", token, region).status();
    assert_eq!(login(&token, REGION), 200);
    let refused = sim.machine("GET", "/v2/", "", REGION);
    assert_eq!(refused.status(), 401);
    assert!(
        refused.headers()["www-authenticate"]
            .to_str()
            .unwrap()
            .starts_with("Basic realm=")
    );
    assert_eq!(login(&token, "us-east-1"), 401);
    assert_eq!(login(&password(&sim.1), REGION), 401);
    let forged = STANDARD.encode(format!("AWS:{}", "0".repeat(96)));
    assert_eq!(login(&forged, REGION), 401);

    let upload = |name| {
        let path = format!("/v2/{name}/blobs/uploads/");
        sim.machine("POST", &path, &token, REGION).status()
    };
    assert_eq!(
        (upload("shop").as_u16(), upload("other").as_u16()),
        (202, 403)
    );
    // The password follows the role: its rights now, and its end.
    sim.allow(json!([{"Effect": "Allow", "Action": "ecr:GetAuthorizationToken", "Resource": "*"}]));
    assert_eq!(upload("shop"), 403);
    for (action, policy) in [
        ("DeleteRolePolicy", Some(("PolicyName", "inline"))),
        ("DeleteRole", None),
    ] {
        let mut fields = vec![
            ("Action", action),
            ("Version", "2010-05-08"),
            ("RoleName", "builder"),
        ];
        fields.extend(policy);
        sim.query("iam", &fields);
    }
    assert_eq!(login(&token, REGION), 401);
}

#[test]
fn only_a_simulator_without_a_login_has_a_public_registry() {
    let host = format!("{ACCOUNT}.dkr.ecr.{REGION}.amazonaws.com");
    let request = || Request::get("/v2/").header("host", &host).body(()).unwrap();
    let locked = Fixture::new().0;
    assert!(!locked.has_registry(&host));
    assert_eq!(locked.registry(&request(), &mut &b""[..]).status(), 403);

    let db = schema::memory(&Default::default(), &NativeHost::default()).unwrap();
    let address = "127.0.0.1:9000".parse().unwrap();
    let open = Simulator::development(NativeHost::default(), address, db).unwrap();
    assert!(open.has_registry(&host));
    assert!(!open.has_registry("127.0.0.1:9000"));
    let answer = open.registry(&request(), &mut &b""[..]);
    assert_eq!(
        (answer.status().as_u16(), &answer.headers()["cache-control"]),
        (200, &HeaderValue::from_static("no-store"))
    );
    let mut foreign = request();
    let origin = HeaderValue::from_static("https://example.com");
    foreign.headers_mut().insert(header::ORIGIN, origin);
    assert_eq!(open.registry(&foreign, &mut &b""[..]).status(), 403);
}
