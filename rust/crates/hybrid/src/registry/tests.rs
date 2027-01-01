#![expect(
    clippy::disallowed_methods,
    clippy::disallowed_types,
    reason = "the engine of a test"
)]
use super::{
    layers::{EMULATOR_LAYER, digest_of},
    *,
};
use crate::{browser::site::full, form::Form, ports::Images};
use http::header::{CONTENT_LENGTH, CONTENT_RANGE, HeaderName, LOCATION, RANGE};
use http_body_util::BodyExt;
use hyper::body::Bytes;
use std::{
    collections::HashMap,
    sync::{Mutex, MutexGuard},
    time::Duration,
};

const HOST_NAME: &str = "000000000000.dkr.ecr.us-east-1.localhost:45489";
const TOKEN: &str = "Basic dGlkZQ==";
const DIGEST: HeaderName = HeaderName::from_static("docker-content-digest");

/// A registry that takes layers up to the limit of the AWS Emulator, and only
/// manifests whose layers it has.
#[derive(Default)]
struct Store {
    uploading: Vec<u8>,
    blobs: HashMap<String, Vec<u8>>,
    /// By digest, and also by tag.
    manifests: HashMap<String, Vec<u8>>,
    refuses: bool,
    seen: Vec<String>,
}

impl Store {
    fn answer(&mut self, request: &Request<Bytes>) -> Response<Bytes> {
        let (method, uri) = (request.method().as_str(), request.uri());
        let header = |name| request.headers().get(name).map(|v| v.to_str().unwrap());
        let (body, range) = (request.body(), header(CONTENT_RANGE).unwrap_or_default());
        self.seen
            .push(format!("{method} {uri} {}{range}", body.len()));
        assert!(body.len() <= 16 << 20 && header(HOST) == Some(HOST_NAME));
        let mut reply = Response::new(Bytes::new());
        let mut tell = |status: u16, name: HeaderName, value: String| {
            *reply.status_mut() = status.try_into().unwrap();
            reply.headers_mut().insert(name, value.parse().unwrap());
        };
        let rest = uri.path().strip_prefix("/v2/tides/").unwrap();
        let (kind, name) = rest.split_once('/').unwrap();
        let query = Form::parse(uri.query().unwrap_or_default()).unwrap();
        if self.refuses || header(AUTHORIZATION) != Some(TOKEN) {
            tell(403, DIGEST, String::new());
        } else if method == "POST" {
            self.uploading.clear();
            tell(202, LOCATION, "/v2/tides/blobs/uploads/a".into());
        } else if method == "PATCH" || method == "PUT" && kind == "blobs" {
            self.uploading.extend_from_slice(body);
            let digest = digest_of(&self.uploading);
            if self.uploading.len() as u64 > EMULATOR_LAYER
                || method == "PUT" && query.get("digest") != digest
            {
                tell(400, DIGEST, digest);
            } else if method == "PUT" {
                let content = std::mem::take(&mut self.uploading);
                self.blobs.insert(digest.clone(), content);
                tell(201, DIGEST, digest);
            } else {
                tell(202, LOCATION, format!("{}-", uri.path()));
                tell(202, RANGE, format!("0-{}", self.uploading.len() - 1));
            }
        } else if method == "PUT" {
            let digest = digest_of(body);
            let text = std::str::from_utf8(body).unwrap();
            let known = text.match_indices("sha256:").all(|(at, _)| {
                let digest = &text[at..at + 71];
                self.blobs.contains_key(digest) || self.manifests.contains_key(digest)
            });
            if name.starts_with("sha256:") && name != digest || !known {
                tell(400, DIGEST, digest);
            } else {
                self.manifests.insert(digest.clone(), body.to_vec());
                self.manifests.insert(name.into(), body.to_vec());
                tell(201, DIGEST, digest);
            }
        } else {
            let all = if kind == "manifests" {
                &self.manifests
            } else {
                &self.blobs
            };
            let Some(content) = all.get(name) else {
                tell(404, DIGEST, String::new());
                return reply;
            };
            tell(200, DIGEST, digest_of(content));
            tell(200, CONTENT_LENGTH, content.len().to_string());
            if method == "GET" {
                *reply.body_mut() = content.clone().into();
            }
        }
        reply
    }
}

fn registries(store: &Arc<Mutex<Store>>) -> Registries {
    let store = store.clone();
    Registries {
        ask: Box::new(|_, _, operation, _| {
            Ok(match operation {
                "DescribeRepositories" => {
                    json!({"repositories": [{"repositoryUri": format!("{HOST_NAME}/tides")}]})
                }
                _ => json!({"authorizationData": [{"authorizationToken": "dGlkZQ=="}]}),
            })
        }),
        line: Arc::new(Line {
            exchange: Arc::new(move |request| {
                let store = store.clone();
                Box::pin(async move {
                    let (parts, content) = request.into_parts();
                    let content = content.collect().await.unwrap().to_bytes();
                    let request = Request::from_parts(parts, content);
                    let answer = store.lock().unwrap().answer(&request);
                    Ok(answer.map(full))
                })
            }),
            layers: LargeLayers::new().unwrap(),
        }),
        host: HOST_NAME.into(),
        runtime: tokio::runtime::Handle::current(),
    }
}

async fn ask(
    registry: &Registry,
    method: &str,
    path: &str,
    content: &[u8],
    range: &str,
) -> (u16, HeaderMap, Bytes) {
    let mut request = Request::builder()
        .method(method)
        .uri(format!("/v2/tides/{path}"))
        .header(HOST, HOST_NAME.to_uppercase())
        .header(CONNECTION, "authorization")
        .header(AUTHORIZATION, TOKEN);
    if !range.is_empty() {
        request = request.header(CONTENT_RANGE, range);
    }
    let content = full(content.to_vec());
    let reply = registry.serve(request.body(content).unwrap()).await;
    let (parts, content) = reply.into_parts();
    let content = content.collect().await.unwrap().to_bytes();
    (parts.status.as_u16(), parts.headers, content)
}

fn ctx() -> Ctx {
    Ctx::lasting(Duration::from_secs(30))
}

fn lock(store: &Arc<Mutex<Store>>) -> MutexGuard<'_, Store> {
    store.lock().unwrap()
}

#[tokio::test(flavor = "multi_thread")]
async fn a_layer_goes_in_parts() {
    let store = Arc::<Mutex<Store>>::default();
    let registries = registries(&store);
    let registry = registries.registry(&ctx(), "us-east-1").unwrap().unwrap();
    const START: &str = "/v2/tides/blobs/uploads/a";
    let layer = b"tide wave".repeat((20 << 20) / 9);
    let (part, rest) = (8 << 20, layer.len() - (16 << 20));
    let digest = digest_of(&layer);
    let named = format!("?digest={digest}");
    let encoded = named.replace(':', "%3A");
    for (method, query, range, size, want) in [
        (
            "PATCH",
            "",
            "0-20",
            layer.len(),
            vec![
                format!("PATCH {START} {part}"),
                format!("PATCH {START}- {part}"),
                format!("PATCH {START}-- {rest}"),
            ],
        ),
        (
            "PUT",
            named.as_str(),
            "",
            layer.len(),
            vec![
                format!("PATCH {START} {part}"),
                format!("PATCH {START}- {part}"),
                format!("PUT {START}--{encoded} {rest}"),
            ],
        ),
        ("PATCH", "", "0-8", 9, vec![format!("PATCH {START} 90-8")]),
    ] {
        *lock(&store) = Store::default();
        let path = format!("blobs/uploads/a{query}");
        let (status, _, _) = ask(&registry, method, &path, &layer[..size], range).await;
        assert!(status < 300, "{status}");
        assert_eq!(lock(&store).seen, want);
    }
    assert_eq!(lock(&store).blobs.len(), 0);
}

#[tokio::test(flavor = "multi_thread")]
async fn a_layer_above_the_limit_of_the_emulator_stays_here() {
    let store = Arc::<Mutex<Store>>::default();
    let registries = registries(&store);
    let registry = registries.registry(&ctx(), "us-east-1").unwrap().unwrap();
    let large = b"tide wave\n".repeat(EMULATOR_LAYER as usize / 10 + 1);
    let (digest, size) = (digest_of(&large), large.len());
    let send = async |method: &str, path: &str, content: &[u8]| {
        let (status, headers, content) = ask(&registry, method, path, content, "").await;
        let named = headers
            .get(DIGEST)
            .map(|one| one.to_str().unwrap().to_owned());
        (status, named.unwrap_or_default(), headers, content)
    };
    // Docker sends a layer and then its digest. Nobody else gets a word in.
    assert_eq!(send("POST", "blobs/uploads/", b"").await.0, 202);
    let (status, _, headers, _) = send("PATCH", "blobs/uploads/a", &large).await;
    assert_eq!(
        (status, headers[RANGE].to_str().unwrap()),
        (202, &*format!("0-{}", size - 1))
    );
    let blob = format!("blobs/{digest}");
    assert_eq!(send("HEAD", &blob, b"").await.0, 404);
    let (status, named, ..) = send("PUT", &format!("blobs/uploads/a-?digest={digest}"), b"").await;
    assert_eq!((status, named), (201, digest.clone()));
    assert!(lock(&store).blobs.values().all(|mark| mark.len() < 300));
    for (method, length) in [("HEAD", 0), ("GET", size)] {
        let (status, named, headers, content) = send(method, &blob, b"").await;
        assert_eq!((status, named), (200, digest.clone()));
        assert_eq!(headers[CONTENT_LENGTH], size.to_string());
        assert!(content[..] == large[..length]);
    }
    // The manifest keeps its text and digest for clients.
    let config =
        br#"{"architecture":"amd64","os":"linux","config":{"Entrypoint":null,"Cmd":["tide"]}}"#;
    let named = digest_of(config);
    let path = format!("blobs/uploads/c?digest={named}");
    assert_eq!(send("PUT", &path, config).await.0, 201);
    let manifest = format!(
        r#"{{"schemaVersion":2, "config":{{"digest":"{named}","size":{}}}, "layers":[{{"digest":"{digest}","size":{size}}}]}}"#,
        config.len()
    );
    let own = digest_of(manifest.as_bytes());
    for reference in [own.as_str(), "wave"] {
        let path = format!("manifests/{reference}");
        let (status, named, ..) = send("PUT", &path, manifest.as_bytes()).await;
        assert_eq!((status, named), (201, own.clone()));
        let (status, named, headers, content) = send("GET", &path, b"").await;
        assert_eq!((status, named), (200, own.clone()));
        assert_eq!(headers[CONTENT_LENGTH], manifest.len().to_string());
        assert_eq!(content, manifest);
    }
    let other = digest_of(&lock(&store).manifests["wave"]);
    assert_ne!(other, own);
    // A function gets the same image, by the digest of a client or of the emulator.
    let find = |reference: String| {
        let uri = format!("{HOST_NAME}/tides{reference}");
        tokio::task::block_in_place(|| {
            let image = registries.find(&ctx(), &uri, "000000000000", "x86_64")?;
            Ok::<_, anyhow::Error>((image.digest().to_owned(), image.command().to_vec()))
        })
    };
    for reference in [":wave".into(), format!("@{own}"), format!("@{other}")] {
        let found = find(reference).unwrap();
        assert_eq!(found, (own.clone(), vec!["tide".to_owned()]));
    }
    let failure = find(":none".into()).unwrap_err().to_string();
    assert_eq!(failure, "the registry does not have it");
    // The emulator still decides who stores a layer.
    lock(&store).refuses = true;
    let refused = large.to_ascii_uppercase();
    assert_eq!(send("PATCH", "blobs/uploads/d", &refused).await.0, 403);
    let layers = &registries.line.layers;
    assert!(layers.find(&digest_of(&refused)).is_none() && layers.find(&digest).is_some());
}

/// The engine gets a whole image in the format of `docker save`, or ends before it
/// takes a part of one for the image.
#[cfg(unix)]
#[tokio::test(flavor = "multi_thread")]
async fn an_engine_loads_a_whole_image() {
    use std::os::unix::fs::PermissionsExt;
    let store = Arc::<Mutex<Store>>::default();
    let registries = registries(&store);
    let (layer, config) = (b"a layer".to_vec(), br#"{"architecture":"arm64"}"#.to_vec());
    let (named, about) = (digest_of(&layer), digest_of(&config));
    let manifest = format!(
        r#"{{"config":{{"digest":"{about}","size":{}}},"layers":[{{"digest":"{named}","size":7}},{{"digest":"{named}","size":7}}]}}"#,
        config.len()
    );
    {
        let mut store = lock(&store);
        store.blobs.insert(named.clone(), layer);
        store.blobs.insert(about, config);
        store.manifests.insert("latest".into(), manifest.into());
    }
    let directory = tempfile::tempdir().unwrap();
    let (engine, copy) = (
        directory.path().join("docker"),
        directory.path().join("image"),
    );
    let write = |script: &str| {
        std::fs::write(&engine, format!("#!/bin/sh\n{script}\n")).unwrap();
        std::fs::set_permissions(&engine, std::fs::Permissions::from_mode(0o700)).unwrap();
    };
    let image = tokio::task::block_in_place(|| {
        registries.find(
            &ctx(),
            &format!("{HOST_NAME}/tides"),
            "000000000000",
            "arm64",
        )
    })
    .unwrap();
    let load = || {
        let mut engine = tokio::process::Command::new(&engine);
        engine.args(["load", "--quiet"]);
        let loaded = tokio::task::block_in_place(|| image.load(&ctx(), engine));
        loaded.map_err(|error| error.to_string())
    };
    write(&format!(
        "[ \"$*\" = 'load --quiet' ] && cat > '{}'",
        copy.display()
    ));
    assert_eq!(load(), Ok(()));
    let mut archive = tar::Archive::new(std::fs::File::open(&copy).unwrap());
    let names = archive.entries().unwrap().map(|entry| {
        let entry = entry.unwrap();
        (entry.path().unwrap().display().to_string(), entry.size())
    });
    let names = names.collect::<Vec<_>>();
    assert_eq!(names.len(), 3);
    assert_eq!(names[0].0, "manifest.json");
    assert_eq!(names[2], (format!("{}.tar", &named[7..]), 7));
    write("cat > /dev/null; echo no room >&2; exit 1");
    let failure = "the container engine cannot load it: no room";
    assert_eq!(load(), Err(failure.into()));
    lock(&store).blobs.insert(named, b"another".to_vec());
    write("cat > /dev/null");
    assert_eq!(load(), Err("a layer of it is damaged".into()));
}
