use super::*;
use std::cell::{Cell, RefCell};
use tenka_sim_aws_catalog::{
    ecr::{KIND, MODEL},
    raw::{Raw, json_object},
    store::write,
};

const REGION: &str = "ap-northeast-1";
const ACCOUNT: &str = "000000000000";
const OCI_MANIFEST: &str = "application/vnd.oci.image.manifest.v1+json";
const OCI_INDEX: &str = "application/vnd.oci.image.index.v1+json";

#[derive(Default)]
struct Local {
    denied: RefCell<&'static str>,
    now: Cell<i64>,
    random: Cell<u8>,
}
impl Process for Local {
    fn decide(
        &self,
        _: &Connection,
        action: &str,
        arn: &str,
        tags: &BTreeMap<String, String>,
    ) -> Option<String> {
        assert!(arn.starts_with("arn:aws:ecr:ap-northeast-1:000000000000:repository/"));
        assert_eq!(tags.contains_key("team"), arn.ends_with("/shop"));
        let denied = *self.denied.borrow() == action;
        Some(if denied { "implicitDeny" } else { "allowed" }.into())
    }
    fn unix_millis(&self) -> i64 {
        self.now.get()
    }
    fn random(&self, bytes: &mut [u8]) -> Result<(), String> {
        self.random.set(self.random.get() + 1);
        bytes.fill(self.random.get());
        Ok(())
    }
    fn log(&self, line: &str) {
        panic!("{line}");
    }
}

struct Fixture(State, Local);
struct Received(u16, http::HeaderMap, Vec<u8>);
impl Received {
    fn header(&self, name: &str) -> &str {
        self.1.get(name).map_or("", |v| v.to_str().unwrap())
    }
    /// The status and the error code of a refusal.
    fn refusal(&self) -> (u16, String) {
        let body: serde_json::Value = serde_json::from_slice(&self.2).unwrap();
        let code = body["errors"][0]["code"].as_str().unwrap();
        (self.0, code.into())
    }
}

impl Fixture {
    fn new() -> Self {
        let mut db = Connection::open_in_memory().unwrap();
        db.execute_batch(include_str!("../../../../../generated/schema/default.sql"))
            .unwrap();
        db.execute("INSERT INTO aws_catalog_sequence VALUES(1,1)", [])
            .unwrap();
        let tx = db.transaction().unwrap();
        for (name, settings) in [
            (
                "shop",
                r#"{"imageTagMutability":"IMMUTABLE_WITH_EXCLUSION","imageTagMutabilityExclusionFilters":[{"filter":"latest*","filterType":"WILDCARD"}]}"#,
            ),
            ("team/other", r#"{"imageTagMutability":"MUTABLE"}"#),
        ] {
            let Ok(Raw::Object(document)) = json_object(settings.as_bytes()).map(Raw::Object)
            else {
                panic!("{settings}")
            };
            let mut row = Row {
                service: MODEL.into(),
                kind: KIND.into(),
                id: name.into(),
                name: name.into(),
                region: REGION.into(),
                arn: rules::arn(REGION, ACCOUNT, name),
                generation: 1,
                document,
                ..Row::default()
            };
            if name == "shop" {
                row.tags.insert("team".into(), "green".into());
            }
            row.seq = write::next_seq(&tx).unwrap();
            write::insert_row(&tx, &row).unwrap();
        }
        tx.commit().unwrap();
        Self(Arc::new(Mutex::new(db)), Local::default())
    }

    fn send(&self, method: &str, path: &str, headers: &[(&str, &str)], body: &[u8]) -> Received {
        let mut request = Request::builder().method(method).uri(path);
        for (name, value) in headers {
            request = request.header(*name, *value);
        }
        let registry = Registry {
            state: &self.0,
            process: &self.1,
            region: REGION,
            account: ACCOUNT,
        };
        let answer = registry.serve(&request.body(()).unwrap(), &mut &*body);
        let (head, content) = answer.into_parts();
        let bytes = match content {
            Content::Bytes(bytes) => bytes,
            Content::Layer(layer) => layer
                .collect::<Result<Vec<_>, _>>()
                .unwrap_or_else(|_| panic!("the layer broke"))
                .concat(),
        };
        Received(head.status.as_u16(), head.headers, bytes)
    }

    fn push_layer(&self, name: &str, bytes: &[u8]) -> String {
        let started = self.send("POST", &format!("/v2/{name}/blobs/uploads/"), &[], b"");
        assert_eq!(started.0, 202);
        let (first, rest) = bytes.split_at(bytes.len() / 2);
        let upload = started.header("location");
        let sent = self.send("PATCH", upload, &[], first);
        assert_eq!(sent.0, 202);
        assert_eq!(sent.header("range"), format!("0-{}", first.len() - 1));
        let digest = layer::digest(bytes);
        let ended = self.send("PUT", &format!("{upload}?digest={digest}"), &[], rest);
        assert_eq!(
            (ended.0, ended.header("docker-content-digest")),
            (201, &*digest)
        );
        digest
    }

    fn put(&self, name: &str, reference: &str, media: &str, manifest: &str) -> Received {
        let path = format!("/v2/{name}/manifests/{reference}");
        self.send(
            "PUT",
            &path,
            &[("content-type", media)],
            manifest.as_bytes(),
        )
    }

    fn count(&self, table: &str) -> i64 {
        let query = format!("SELECT count(*) FROM {table}");
        let db = self.0.lock().unwrap();
        db.query_row(&query, [], |r| r.get(0)).unwrap()
    }
}

fn manifest(config: &[u8], layer: &[u8]) -> String {
    let part = |media: &str, bytes: &[u8]| serde_json::json!({"mediaType": media, "digest": layer::digest(bytes), "size": bytes.len()});
    serde_json::json!({
        "schemaVersion": 2,
        "mediaType": OCI_MANIFEST,
        "config": part("application/vnd.oci.image.config.v1+json", config),
        "layers": [part("application/vnd.oci.image.layer.v1.tar+gzip", layer)],
    })
    .to_string()
}

#[test]
fn an_image_can_be_pushed_and_pulled() {
    let registry = Fixture::new();
    for path in ["/v2/", "/v2"] {
        let hello = registry.send("GET", path, &[], b"");
        let version = hello.header("docker-distribution-api-version");
        assert_eq!((hello.0, version), (200, "registry/2.0"));
    }
    let layer = vec![7; rules::PART + 10];
    let image = manifest(b"{}", &layer);
    let missing = registry.put("shop", "v1", OCI_MANIFEST, &image);
    assert_eq!(missing.refusal(), (400, "MANIFEST_BLOB_UNKNOWN".into()));
    registry.push_layer("shop", b"{}");
    let digest = registry.push_layer("shop", &layer);
    let stored = registry.put("shop", "v1", OCI_MANIFEST, &image);
    assert_eq!(stored.0, 201);

    let pulled = registry.send("GET", "/v2/shop/manifests/v1", &[], b"");
    assert_eq!((pulled.0, &*pulled.2), (200, image.as_bytes()));
    assert_eq!(pulled.header("content-type"), OCI_MANIFEST);
    assert_eq!(pulled.header("x-simulator-iam-decision"), "allowed");
    let path = format!("/v2/shop/blobs/{digest}");
    assert_eq!(registry.send("GET", &path, &[], b"").2, layer);
    let size = layer.len().to_string();
    let head = registry.send("HEAD", &path, &[], b"");
    assert_eq!((head.header("content-length"), head.2.len()), (&*size, 0));
    // A client that lost its connection asks for the rest.
    let from = format!("bytes={}-", rules::PART - 5);
    let rest = registry.send("GET", &path, &[("range", &from)], b"");
    assert_eq!((rest.0, rest.2), (206, vec![7; 15]));
    let beyond = registry.send("GET", &path, &[("range", "bytes=99999999-")], b"");
    assert_eq!(beyond.0, 416);

    // The other repository does not have the layer, although it is stored.
    let other = format!("/v2/team/other/blobs/{digest}");
    let unknown = registry.send("GET", &other, &[], b"");
    assert_eq!(unknown.refusal(), (404, "BLOB_UNKNOWN".into()));
    registry.push_layer("team/other", &layer);
    assert_eq!(registry.send("HEAD", &other, &[], b"").0, 200);
    assert_eq!(registry.count("aws_ecr_blobs"), 2);
}

#[test]
fn a_tag_moves_only_when_the_repository_lets_it() {
    let registry = Fixture::new();
    registry.push_layer("shop", b"layer");
    let images = [&b"{}"[..], b"{ }"].map(|config| {
        registry.push_layer("shop", config);
        manifest(config, b"layer")
    });
    for tag in ["v1", "latest-1"] {
        assert_eq!(registry.put("shop", tag, OCI_MANIFEST, &images[0]).0, 201);
        assert_eq!(registry.put("shop", tag, OCI_MANIFEST, &images[0]).0, 201);
    }
    let moved = registry.put("shop", "v1", OCI_MANIFEST, &images[1]);
    assert_eq!(moved.refusal(), (400, "TAG_INVALID".into()));
    assert_eq!(registry.count("aws_ecr_images"), 1);
    let moved = registry.put("shop", "latest-1", OCI_MANIFEST, &images[1]);
    assert_eq!(moved.0, 201);

    // An index names the manifests of its platforms, which must be stored.
    let child = |body: &str| serde_json::json!({"mediaType": OCI_MANIFEST, "digest": layer::digest(body.as_bytes()), "size": body.len()});
    let index = |children: &[serde_json::Value]| {
        serde_json::json!({"schemaVersion": 2, "mediaType": OCI_INDEX, "manifests": children})
            .to_string()
    };
    let absent = registry.put("shop", "all", OCI_INDEX, &index(&[child("{}")]));
    assert_eq!(absent.refusal(), (400, "MANIFEST_BLOB_UNKNOWN".into()));
    let all = index(&[child(&images[0]), child(&images[1])]);
    assert_eq!(registry.put("shop", "all", OCI_INDEX, &all).0, 201);

    let mut db = registry.0.lock().unwrap();
    let arn = rules::arn(REGION, ACCOUNT, "shop");
    let digests = [&*images[0], &*images[1], &*all].map(|body| layer::digest(body.as_bytes()));
    let parent = store::parent(&db, &arn, &digests[0]).unwrap();
    assert_eq!(parent.as_ref(), Some(&digests[2]));
    let sizes = store::sizes(&db, &arn).unwrap();
    assert_eq!(digests.each_ref().map(|d| sizes[d]), [7, 8, 8]);
    let stored = store::list(&db, &arn).unwrap();
    let tags = stored.iter().map(|image| image.tags.join(","));
    assert_eq!(tags.collect::<Vec<_>>(), ["v1", "latest-1", "all"]);
    // The layer that both images share stays until the last of them is gone.
    let tx = db.transaction().unwrap();
    store::delete(&tx, &arn, stored[0].id).unwrap();
    tx.commit().unwrap();
    assert!(
        blob(&db, &arn, &layer::digest(b"{}"))
            .ok()
            .unwrap()
            .is_none()
    );
    assert!(
        blob(&db, &arn, &layer::digest(b"layer"))
            .ok()
            .unwrap()
            .is_some()
    );
}

#[test]
fn each_request_needs_its_own_action() {
    let registry = Fixture::new();
    let digest = registry.push_layer("shop", b"layer");
    let uploads = "/v2/shop/blobs/uploads/";
    let started = registry.send("POST", uploads, &[], b"");
    let upload = started.header("location");
    let (blob, ended) = (
        format!("/v2/shop/blobs/{digest}"),
        format!("{upload}?digest={digest}"),
    );
    let body = manifest(b"{}", b"layer");
    let typed = [("content-type", OCI_MANIFEST)];
    for (action, method, path) in [
        ("BatchCheckLayerAvailability", "HEAD", &*blob),
        ("GetDownloadUrlForLayer", "GET", &blob),
        ("InitiateLayerUpload", "POST", uploads),
        ("UploadLayerPart", "PATCH", upload),
        ("UploadLayerPart", "GET", upload),
        ("UploadLayerPart", "DELETE", upload),
        ("CompleteLayerUpload", "PUT", &ended),
        ("BatchGetImage", "GET", "/v2/shop/manifests/v1"),
        ("PutImage", "PUT", "/v2/shop/manifests/v1"),
        // A caller without the right does not learn which repositories exist.
        ("BatchGetImage", "GET", "/v2/absent/manifests/v1"),
    ] {
        let action = Box::leak(format!("ecr:{action}").into_boxed_str());
        registry.1.denied.replace(action);
        let denied = registry.send(method, path, &typed, body.as_bytes());
        assert_eq!(denied.refusal(), (403, "DENIED".into()), "{action} {path}");
        assert_eq!(denied.header("x-simulator-iam-decision"), "implicitDeny");
    }
    registry.1.denied.replace("");
    let absent = registry.send("GET", "/v2/absent/manifests/v1", &[], b"");
    assert_eq!(absent.refusal(), (404, "NAME_UNKNOWN".into()));
}

#[test]
fn an_upload_keeps_only_bytes_with_the_declared_digest() {
    struct Cut;
    impl Body for Cut {
        fn part(&mut self, _: usize) -> Result<Vec<u8>, Incomplete> {
            Err(Incomplete)
        }
    }
    let registry = Fixture::new();
    let start = || {
        let started = registry.send("POST", "/v2/shop/blobs/uploads/", &[], b"");
        started.header("location").to_owned()
    };
    let digest = layer::digest(b"layer");
    let upload = start();
    let wrong = registry.send("PUT", &format!("{upload}?digest={digest}"), &[], b"other");
    assert_eq!(wrong.refusal(), (400, "DIGEST_INVALID".into()));
    let ended = registry.send("GET", &upload, &[], b"");
    assert_eq!(ended.refusal(), (404, "BLOB_UPLOAD_UNKNOWN".into()));

    let upload = start();
    let chunk = |range: &str, body: &[u8]| {
        let length = body.len().to_string();
        let headers = [("content-range", range), ("content-length", &*length)];
        let sent = registry.send("PATCH", &upload, &headers, body);
        (sent.0, sent.header("range").to_owned())
    };
    assert_eq!(chunk("0-1", b"la"), (202, "0-1".into()));
    assert_eq!(chunk("3-4", b"er"), (416, "0-1".into()));
    assert_eq!(chunk("2-4", b"yer"), (202, "0-4".into()));
    let request = Request::patch(&*upload).body(()).unwrap();
    let served = Registry {
        state: &registry.0,
        process: &registry.1,
        region: REGION,
        account: ACCOUNT,
    };
    assert_eq!(served.serve(&request, &mut Cut).status(), 400);
    let ended = registry.send("PUT", &format!("{upload}?digest={digest}"), &[], b"");
    assert_eq!(ended.0, 201);

    // Uploads that nobody ends stop counting after their life.
    for _ in 0..rules::UPLOADS {
        start();
    }
    let full = registry.send("POST", "/v2/shop/blobs/uploads/", &[], b"");
    assert_eq!(full.refusal(), (403, "DENIED".into()));
    registry.1.now.set(rules::UPLOAD_LIFE_MS + 1);
    start();
    assert_eq!(registry.count("aws_ecr_blobs"), 2);
}
