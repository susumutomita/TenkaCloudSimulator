#![cfg(all(
    feature = "gcp-dns",
    feature = "gcp-errorreporting",
    feature = "gcp-firebasestorage",
    feature = "gcp-kms",
    feature = "gcp-licensemanager",
    feature = "gcp-privateca",
    feature = "gcp-profiler",
    feature = "gcp-secretmanager",
    feature = "gcp-storage",
    feature = "gcp-trace",
    not(target_family = "wasm")
))]
//! The services of a project that the operator chose, each step after a new
//! start. The project belongs to the process, so this file chooses only one.
use base64::{Engine, engine::general_purpose::STANDARD};
use http::{Request, header};
use serde_json::{Value, json};
use std::path::PathBuf;
use tenka_simulator::{NativeHost, Simulator, schema};

const PROJECT: &str = "projects/shop-team-a";

struct Team {
    dir: tempfile::TempDir,
}

impl Team {
    fn new() -> Self {
        Self {
            dir: tempfile::tempdir().unwrap(),
        }
    }
    fn state(&self) -> PathBuf {
        self.dir.path().join("state.db")
    }
    fn call(&self, method: &str, path: &str, body: Value) -> (u16, Value) {
        let host = NativeHost::default();
        let products = ["windows-2022".to_owned()];
        let options = schema::Options {
            gcp_project: Some(("shop-team-a", "200000000002")),
            license_manager: true,
            license_products: &products,
            firebase_storage: true,
            ..Default::default()
        };
        let db = schema::open(&self.state(), &options, &host).unwrap();
        let sim = Simulator::development(host, "127.0.0.1:9000".parse().unwrap(), db).unwrap();
        let reply = sim.handle(
            Request::builder()
                .method(method)
                .uri(format!("/_simulator/providers/gcp/{path}"))
                .header(header::HOST, "127.0.0.1:9000")
                .header(header::CONTENT_TYPE, "application/json")
                .body(if body.is_null() {
                    vec![]
                } else {
                    body.to_string().into_bytes()
                })
                .unwrap(),
        );
        let value = serde_json::from_slice(reply.body()).unwrap_or_default();
        (reply.status().as_u16(), value)
    }
    /// The answer of a call that must work.
    fn ok(&self, method: &str, path: &str, body: Value) -> Value {
        let (status, value) = self.call(method, path, body);
        assert_eq!(status, 200, "{method} {path}: {value}");
        value
    }
    fn get(&self, path: &str) -> Value {
        self.ok("GET", path, Value::Null)
    }
}

/// A time near now, as the services take it.
fn now() -> String {
    let format = time::format_description::well_known::Rfc3339;
    time::OffsetDateTime::now_utc().format(&format).unwrap()
}

#[test]
fn trace_keeps_the_spans_of_the_chosen_project() {
    let team = Team::new();
    let (at, id) = (now(), "1234567890abcdef1234567890abcdef");
    let trace = json!({"projectId":"shop-team-a","traceId":id,"spans":[
        {"spanId":"18446744073709551615","name":"checkout","startTime":at,"endTime":at}]});
    let path = format!("cloudtrace/v1/{PROJECT}/traces");
    assert_eq!(
        team.ok("PATCH", &path, json!({"traces":[trace]})),
        json!({})
    );
    let found = team.get(&format!("{path}/{id}"));
    assert_eq!(found["spans"][0]["spanId"], "18446744073709551615");
    assert_eq!(team.call("PATCH", &path, json!({"traces":[]})).0, 400);
    let other = "cloudtrace/v1/projects/tenkacloud-local/traces";
    assert_eq!(team.call("PATCH", other, json!({"traces":[trace]})).0, 403);
}

#[test]
fn error_reporting_groups_events_and_keeps_their_log() {
    let team = Team::new();
    let base = format!("clouderrorreporting/v1beta1/{PROJECT}");
    for message in ["Payment 12 failed", "Payment 13 failed"] {
        let event = json!({"serviceContext":{"service":"checkout"},"message":message,
            "context":{"reportLocation":{"functionName":"pay","filePath":"pay.py","lineNumber":3}}});
        team.ok("POST", &format!("{base}/events:report"), event);
    }
    let groups = team.get(&format!("{base}/groupStats"));
    assert_eq!(groups["errorGroupStats"][0]["count"], "2", "{groups}");
    let mut group = groups["errorGroupStats"][0]["group"].clone();
    let id = group["groupId"].as_str().unwrap().to_owned();
    group["resolutionStatus"] = "ACKNOWLEDGED".into();
    team.ok("PUT", &format!("{base}/groups/{id}"), group.clone());
    assert_eq!(team.get(&format!("{base}/groups/{id}")), group);
    let log = json!({"resourceNames":[PROJECT],"filter":
        format!("logName=\"{PROJECT}/logs/clouderrorreporting.googleapis.com%2Freported_errors\"")});
    let logged = team.ok("POST", "logging/v2/entries:list", log.clone());
    assert_eq!(logged["entries"].as_array().unwrap().len(), 2);
    team.ok("DELETE", &format!("{base}/events"), Value::Null);
    assert_eq!(
        team.get(&format!("{base}/groupStats"))["errorGroupStats"],
        json!([])
    );
    // The source log stays when the events are deleted.
    assert_eq!(team.ok("POST", "logging/v2/entries:list", log), logged);
}

#[test]
fn dns_changes_all_records_of_a_change_or_none() {
    let team = Team::new();
    let zones = format!("dns/v1/{PROJECT}/managedZones");
    team.ok(
        "POST",
        &zones,
        json!({"name":"shop","dnsName":"shop.example.test.","description":"d"}),
    );
    let record =
        json!({"name":"www.shop.example.test.","type":"A","ttl":300,"rrdatas":["192.0.2.1"]});
    let missing =
        json!({"name":"no.shop.example.test.","type":"A","ttl":300,"rrdatas":["192.0.2.1"]});
    let (changes, records) = (
        format!("{zones}/shop/changes"),
        format!("{zones}/shop/rrsets"),
    );
    let refused = team.call(
        "POST",
        &changes,
        json!({"additions":[record],"deletions":[missing]}),
    );
    assert_eq!(refused.0, 412, "{}", refused.1);
    assert_eq!(team.get(&records)["rrsets"].as_array().unwrap().len(), 2);
    assert_eq!(
        team.ok("POST", &changes, json!({"additions":[record]}))["status"],
        "done"
    );
    let found = team.get(&format!("{records}?name=www.shop.example.test.&type=A"));
    assert_eq!(found["rrsets"][0]["rrdatas"], json!(["192.0.2.1"]));
}

#[test]
fn profiler_takes_profiles_of_an_agent_and_finished_ones() {
    let team = Team::new();
    let profile = "H4sIAAAAAAAC/+Ni4WAUYBJi42JkFGJkV2LjYFRi4mDUAokyGzEYMScXlBpx5yXm5RenJufnpRQbseQmZuYBAMzzYSI2AAAA";
    let path = format!("cloudprofiler/v2/{PROJECT}/profiles");
    let deployment = json!({"projectId":"shop-team-a","target":"checkout"});
    let started = team.ok(
        "POST",
        &path,
        json!({"profileType":["CPU"],"deployment":deployment}),
    );
    let name = started["name"].as_str().unwrap();
    let mut done = started.clone();
    done["profileBytes"] = profile.into();
    team.ok("PATCH", &format!("cloudprofiler/v2/{name}"), done);
    let offline = json!({"profileType":"CPU","deployment":deployment,"profileBytes":profile,
        "startTime":now(),"duration":"10s"});
    team.ok("POST", &format!("{path}:createOffline"), offline);
    assert_eq!(team.get(&path)["profiles"].as_array().unwrap().len(), 2);
}

#[test]
fn license_manager_serves_the_products_of_the_operator() {
    let team = Team::new();
    let place = format!("{PROJECT}/locations/us-central1");
    let path = format!("licensemanager/v1/{place}/configurations");
    let users = json!({"userCountBilling":{"userCount":3}});
    let configuration = |product: &str| {
        json!({"displayName":"Windows","product":format!("{place}/products/{product}"),
            "licenseType":"LICENSE_TYPE_PER_MONTH_PER_USER",
            "currentBillingInfo":users,"nextBillingInfo":users})
    };
    let make = format!("{path}?configurationId=windows");
    assert_ne!(team.call("POST", &make, configuration("unknown-1")).0, 200);
    let made = team.ok("POST", &make, configuration("windows-2022"));
    assert_eq!(made["metadata"]["verb"], "create");
    let operation = format!("licensemanager/v1/{}", made["name"].as_str().unwrap());
    assert_eq!(team.get(&operation)["done"], true);
    team.ok(
        "PATCH",
        &format!("{path}/windows?updateMask=displayName"),
        json!({"displayName":"New"}),
    );
    assert_eq!(team.get(&format!("{path}/windows"))["displayName"], "New");
    team.ok("DELETE", &format!("{path}/windows"), Value::Null);
    assert_eq!(
        team.call("GET", &format!("{path}/windows"), Value::Null).0,
        404
    );
}

#[test]
fn firebase_storage_links_buckets_of_the_project() {
    let team = Team::new();
    let bucket = format!("firebasestorage/v1beta/{PROJECT}/buckets/shop-images");
    assert_eq!(
        team.call("POST", &format!("{bucket}:addFirebase"), json!({}))
            .0,
        404
    );
    team.ok(
        "POST",
        "storage/v1/b?project=shop-team-a",
        json!({"name":"shop-images"}),
    );
    let linked = team.ok("POST", &format!("{bucket}:addFirebase"), json!({}));
    assert_eq!(linked["name"], "projects/200000000002/buckets/shop-images");
    assert_eq!(team.get(&bucket), linked);
    team.ok("POST", &format!("{bucket}:removeFirebase"), json!({}));
    assert_eq!(team.call("GET", &bucket, Value::Null).0, 404);
}

#[test]
fn kms_uses_the_version_that_encrypted_until_it_is_destroyed() {
    let team = Team::new();
    let rings = format!("cloudkms/v1/{PROJECT}/locations/us-east1/keyRings");
    team.ok("POST", &format!("{rings}?keyRingId=app"), json!({}));
    let keys = format!("{rings}/app/cryptoKeys");
    let key = json!({"purpose":"ENCRYPT_DECRYPT","destroyScheduledDuration":"86400s"});
    team.ok("POST", &format!("{keys}?cryptoKeyId=disk"), key);
    let disk = format!("{keys}/disk");
    let plain = json!({"plaintext":"aGVsbG8=","additionalAuthenticatedData":"YQ=="});
    let sealed = team.ok("POST", &format!("{disk}:encrypt"), plain);
    let open = |additional: &str| {
        let box_ =
            json!({"ciphertext":sealed["ciphertext"],"additionalAuthenticatedData":additional});
        team.call("POST", &format!("{disk}:decrypt"), box_)
    };
    team.ok("POST", &format!("{disk}/cryptoKeyVersions"), json!({}));
    let second = json!({"cryptoKeyVersionId":"2"});
    team.ok("POST", &format!("{disk}:updatePrimaryVersion"), second);
    let (status, opened) = open("YQ==");
    assert_eq!((status, &opened["plaintext"]), (200, &json!("aGVsbG8=")));
    assert_eq!(opened["usedPrimary"], false);
    assert_eq!(open("Yg==").0, 400, "other additional data");
    let first = format!("{disk}/cryptoKeyVersions/1");
    let gone = team.ok("POST", &format!("{first}:destroy"), json!({}));
    assert_eq!(gone["state"], "DESTROY_SCHEDULED");
    assert_eq!(open("YQ==").1["error"]["status"], "FAILED_PRECONDITION");
    let back = team.ok("POST", &format!("{first}:restore"), json!({}));
    assert_eq!(back["state"], "DISABLED");
}

#[test]
fn a_parameter_renders_the_secret_that_its_text_names() {
    let team = Team::new();
    let secrets = format!("secretmanager/v1/{PROJECT}/secrets");
    let automatic = json!({"replication":{"automatic":{}}});
    team.ok("POST", &format!("{secrets}?secretId=db"), automatic);
    for value in ["b2xk", "bmV3"] {
        let payload = json!({"payload":{"data":value}});
        team.ok("POST", &format!("{secrets}/db:addVersion"), payload);
    }
    let latest = format!("{secrets}/db/versions/latest");
    let read = || team.call("GET", &format!("{latest}:access"), Value::Null);
    assert_eq!(read().1["payload"]["data"], "bmV3");
    let near = format!("parametermanager/v1/{PROJECT}/locations/global/parameters");
    team.ok(
        "POST",
        &format!("{near}?parameterId=app"),
        json!({"format":"YAML"}),
    );
    let text =
        format!("p: __REF__(//secretmanager.googleapis.com/{PROJECT}/secrets/db/versions/latest)");
    let encoded = STANDARD.encode(&text);
    let versions = format!("{near}/app/versions");
    let version = json!({"payload":{"data":encoded}});
    team.ok(
        "POST",
        &format!("{versions}?parameterVersionId=v1"),
        version,
    );
    let render = || team.call("GET", &format!("{versions}/v1:render"), Value::Null);
    assert_eq!(render().1["renderedPayload"], "cDogbmV3", "p: new");
    team.ok(
        "POST",
        &format!("{secrets}/db/versions/2:destroy"),
        json!({}),
    );
    assert_eq!(read().1["error"]["status"], "FAILED_PRECONDITION");
    assert_eq!(render().0, 400);
}

#[test]
fn an_authority_issues_and_revokes_after_a_new_start() {
    let team = Team::new();
    let pools = format!("privateca/v1/{PROJECT}/locations/us-east1/caPools");
    let pool = json!({"tier":"ENTERPRISE","publishingOptions":{"publishCrl":true}});
    team.ok("POST", &format!("{pools}?caPoolId=web"), pool);
    let roots = format!("{pools}/web/certificateAuthorities");
    let usage = json!({"baseKeyUsage":{"certSign":true,"crlSign":true}});
    let root = json!({"type":"SELF_SIGNED","keySpec":{"algorithm":"EC_P256_SHA256"},
        "lifetime":"864000s","config":{"subjectConfig":{"subject":{"commonName":"root"}},
        "x509Config":{"caOptions":{"isCa":true},"keyUsage":usage}}});
    team.ok(
        "POST",
        &format!("{roots}?certificateAuthorityId=root"),
        root,
    );
    let certificates = format!("{pools}/web/certificates");
    let make = format!("{certificates}?certificateId=shop");
    let key = "-----BEGIN PUBLIC KEY-----\n\
        MCowBQYDK2VwAyEAGb9ECWmEzf6FQbrBZ9w7lshQhqowtrbLDFw4rXAxZuE=\n\
        -----END PUBLIC KEY-----\n";
    let asked = json!({"lifetime":"99999999s","config":{
        "subjectConfig":{"subjectAltName":{"dnsNames":["shop.example.com"]}},"x509Config":{},
        "publicKey":{"format":"PEM","key":STANDARD.encode(key)}}});
    let (_, early) = team.call("POST", &make, asked.clone());
    assert_eq!(early["error"]["status"], "FAILED_PRECONDITION");
    team.ok("POST", &format!("{roots}/root:enable"), json!({}));
    let shop = team.ok("POST", &make, asked);
    let about = &shop["certificateDescription"];
    assert_eq!(about["subjectDescription"]["notAfterTime"], {
        let root = team.get(&format!("{roots}/root"));
        root["caCertificateDescriptions"][0]["subjectDescription"]["notAfterTime"].clone()
    });
    assert_eq!(about["authorityKeyId"]["keyId"].as_str().unwrap().len(), 40);
    assert_eq!(team.get(&format!("{certificates}/shop")), shop);
    let reason = json!({"reason":"KEY_COMPROMISE"});
    team.ok("POST", &format!("{certificates}/shop:revoke"), reason);
    let lists = team.get(&format!("{roots}/root/certificateRevocationLists"));
    let revoked = &lists["certificateRevocationLists"][0]["revokedCertificates"][0];
    assert_eq!(revoked["certificate"], shop["name"]);
    assert_eq!(
        revoked["hexSerialNumber"],
        about["subjectDescription"]["hexSerialNumber"]
    );
}
