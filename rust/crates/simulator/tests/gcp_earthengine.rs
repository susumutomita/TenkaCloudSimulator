#![cfg(all(
    feature = "gcp-earthengine",
    feature = "gcp-storage",
    not(target_family = "wasm")
))]
//! Earth Engine over HTTP, each step after a new start. The project belongs to
//! the process, so this file chooses only one.
use http::{Request, header};
use serde_json::{Value, json};
use tenka_simulator::{NativeHost, Simulator, schema};

const NIR: [u16; 8] = [30, 10, 0, 40, 60, 20, 80, 10];
const RED: [u16; 8] = [10, 10, 10, 10, 20, 20, 20, 30];
const ROOT: &str = "earthengine/v1/projects/shop-team-a";

struct Team(tempfile::TempDir);

impl Team {
    fn new() -> Self {
        let team = Self(tempfile::tempdir().unwrap());
        let bucket = json!({"name":"scenes"}).to_string().into_bytes();
        team.ok("POST", "storage/v1/b?project=shop-team-a", bucket);
        let upload = "upload/storage/v1/b/scenes/o?uploadType=media&name=field.tif";
        team.ok("POST", upload, geotiff());
        team
    }
    fn send(&self, method: &str, path: &str, body: Vec<u8>, identity: &str) -> (u16, Vec<u8>) {
        let host = NativeHost::default();
        let options = schema::Options {
            gcp_project: Some(("shop-team-a", "200000000002")),
            ..Default::default()
        };
        let db = schema::open(&self.0.path().join("state.db"), &options, &host).unwrap();
        let sim = Simulator::development(host, "127.0.0.1:9000".parse().unwrap(), db).unwrap();
        let mut request = Request::builder()
            .method(method)
            .uri(format!("/_simulator/providers/gcp/{path}"))
            .header(header::HOST, "127.0.0.1:9000")
            .header(header::CONTENT_TYPE, "application/json");
        if !identity.is_empty() {
            request = request.header("x-simulator-principal", identity);
        }
        let reply = sim.handle(request.body(body).unwrap());
        (reply.status().as_u16(), reply.into_body())
    }
    fn ok(&self, method: &str, path: &str, body: Vec<u8>) -> Vec<u8> {
        let (status, reply) = self.send(method, path, body, "");
        let text = String::from_utf8_lossy(&reply);
        assert_eq!(status, 200, "{method} {path}: {text}");
        reply
    }
    fn call(&self, method: &str, path: &str, body: &Value) -> (u16, Value) {
        let body = match body {
            Value::Null => vec![],
            body => body.to_string().into_bytes(),
        };
        let (status, reply) = self.send(method, &format!("{ROOT}{path}"), body, "");
        (status, serde_json::from_slice(&reply).unwrap_or_default())
    }
    fn import(&self, name: &str, object: &str) -> Value {
        let (status, operation) = self.call(
            "POST",
            "/image:import",
            &json!({"requestId":name,"imageManifest":{"name":asset(name),
                "tilesets":[{"sources":[{"uris":[format!("gs://scenes/{object}")]}]}],
                "bands":[{"id":"NIR","tilesetBandIndex":0},{"id":"RED","tilesetBandIndex":1}],
                "missingData":{"values":[0]},"startTime":"2026-01-01T09:00:00+09:00"}}),
        );
        assert_eq!(status, 200, "{operation}");
        operation
    }
    fn value(&self, graph: &Value) -> (u16, Value) {
        let body = json!({"expression":{"result":"0","values":{"0":graph}}});
        self.call("POST", "/value:compute", &body)
    }
}

fn asset(name: &str) -> String {
    format!("projects/shop-team-a/assets/{name}")
}

/// 4 x 2 pixels of 10 m in UTM zone 54 north, from 500000 east and 4000000 north.
fn geotiff() -> Vec<u8> {
    let pixels: Vec<u8> = NIR
        .iter()
        .zip(RED)
        .flat_map(|(nir, red)| [*nir, red])
        .flat_map(u16::to_le_bytes)
        .collect();
    let shorts = |values: &[u16]| values.iter().flat_map(|v| v.to_le_bytes()).collect();
    let doubles = |values: &[f64]| values.iter().flat_map(|v| v.to_le_bytes()).collect();
    let tags: [(u16, u16, Vec<u8>); 13] = [
        (256, 3, shorts(&[4])),
        (257, 3, shorts(&[2])),
        (258, 3, shorts(&[16, 16])),
        (259, 3, shorts(&[1])),
        (273, 4, 8u32.to_le_bytes().into()),
        (277, 3, shorts(&[2])),
        (278, 3, shorts(&[2])),
        (279, 4, (pixels.len() as u32).to_le_bytes().into()),
        (284, 3, shorts(&[1])),
        (339, 3, shorts(&[1, 1])),
        (33550, 12, doubles(&[10.0, 10.0, 0.0])),
        (
            33922,
            12,
            doubles(&[0.0, 0.0, 0.0, 500_000.0, 4_000_000.0, 0.0]),
        ),
        (
            34735,
            3,
            shorts(&[1, 1, 0, 2, 1024, 0, 1, 1, 3072, 0, 1, 32654]),
        ),
    ];
    let directory = 8 + pixels.len();
    let after = directory + 2 + tags.len() * 12 + 4;
    let mut file = [b"II*\0", &(directory as u32).to_le_bytes()[..], &pixels].concat();
    let mut more = vec![];
    file.extend((tags.len() as u16).to_le_bytes());
    for (tag, kind, mut data) in tags {
        let size = [2, 4, 8][usize::from(kind).saturating_sub(3).min(2)];
        file.extend([tag.to_le_bytes(), kind.to_le_bytes()].concat());
        file.extend(((data.len() / size) as u32).to_le_bytes());
        if data.len() > 4 {
            let place = (after + more.len()) as u32;
            more.extend(data);
            data = place.to_le_bytes().into();
        }
        data.resize(4, 0);
        file.extend(data);
    }
    file.extend([0; 4]);
    [file, more].concat()
}

fn call(name: &str, arguments: Value) -> Value {
    json!({"functionInvocationValue":{"functionName":name,"arguments":arguments}})
}
fn field() -> Value {
    call("Image.load", json!({"id":{"constantValue":asset("field")}}))
}

#[test]
fn an_imported_image_is_computed_and_read_after_each_start() {
    let team = Team::new();
    let operation = team.import("field", "field.tif");
    assert_eq!(operation["metadata"]["state"], "SUCCEEDED", "{operation}");
    // The Go version keeps the same text as a BLOB.
    rusqlite::Connection::open(team.0.path().join("state.db"))
        .unwrap()
        .execute(
            "UPDATE gcp_earthengine_operations SET document=CAST(document AS BLOB)",
            [],
        )
        .unwrap();
    let name = operation["name"].as_str().unwrap();
    let kept = team.ok("GET", &format!("earthengine/v1/{name}"), vec![]);
    assert_eq!(
        serde_json::from_slice::<Value>(&kept).unwrap()["metadata"],
        operation["metadata"]
    );
    let image = team.call("GET", "/assets/field", &Value::Null).1;
    assert_eq!(image["startTime"], "2026-01-01T00:00:00Z", "{image}");
    assert_eq!(image["bands"][1]["id"], "RED");

    // The left half of the second column counts half. The zero is masked.
    let part = call(
        "GeometryConstructors.Rectangle",
        json!({"coordinates":{"constantValue":[500_000,3_999_980,500_015,4_000_000]},"geodesic":{"constantValue":false},
            "crs":call("Projection", json!({"crs":{"constantValue":"EPSG:32654"}}))}),
    );
    for (reducer, geometry, nir) in [
        ("Reducer.sum", None, 250.0),
        ("Reducer.count", None, 7.0),
        ("Reducer.sum", Some(&part), 90.0 + 30.0 * 128.0 / 255.0),
    ] {
        let mut arguments = json!({"image":field(),"reducer":call(reducer, json!({}))});
        if let Some(geometry) = geometry {
            arguments["geometry"] = geometry.clone();
        }
        let (status, reply) = team.value(&call("Image.reduceRegion", arguments));
        assert_eq!(status, 200, "{reply}");
        let found = reply["result"]["NIR"].as_f64().unwrap();
        assert!((found - nir).abs() < 1e-9, "{reducer}: {reply}");
    }

    let index = call("Image.normalizedDifference", json!({"input":field()}));
    let body = json!({"fileFormat":"NPY","expression":{"result":"0","values":{"0":index}}});
    let path = format!("{ROOT}/image:computePixels");
    let array = team.ok("POST", &path, body.to_string().into_bytes());
    assert!(array.starts_with(b"\x93NUMPY\x01\0"));
    let cells: Vec<f32> = array[array.len() - 32..]
        .as_chunks()
        .0
        .iter()
        .map(|cell| f32::from_le_bytes(*cell))
        .collect();
    assert_eq!(cells, [0.5, 0.0, 0.0, 0.6, 0.5, 0.0, 0.6, -0.5]);
    let window = json!({"fileFormat":"NPY","bandIds":["RED"],"grid":{"crsCode":"EPSG:32654","dimensions":{"width":2,"height":1},
        "affineTransform":{"scaleX":10,"scaleY":-10,"translateX":500_020,"translateY":3_999_990}}});
    let path = format!("{ROOT}/assets/field:getPixels");
    let array = team.ok("POST", &path, window.to_string().into_bytes());
    assert!(array.ends_with(&[20, 0, 30, 0]));
}

#[test]
fn what_the_service_does_not_do_is_refused_and_changes_nothing() {
    let team = Team::new();
    let failed = team.import("field", "none.tif");
    assert_eq!(failed["metadata"]["state"], "FAILED", "{failed}");
    assert_eq!(team.call("GET", "/assets/field", &Value::Null).0, 404);

    let folder = json!({"type":"FOLDER"});
    assert_eq!(team.call("POST", "/assets?assetId=a", &folder).0, 200);
    assert_eq!(team.call("POST", "/assets?assetId=a/b", &folder).0, 200);
    for (method, path, body, status) in [
        ("POST", "/assets?assetId=a", &folder, 409),
        ("POST", "/assets?assetId=none/b", &folder, 404),
        ("DELETE", "/assets/a", &Value::Null, 400),
        ("GET", "/assets/a?fields=name", &Value::Null, 400),
        ("POST", "/image:export", &json!({}), 501),
        (
            "PATCH",
            "/assets/a",
            &json!({"asset":{"properties":{"a":true}}}),
            400,
        ),
    ] {
        let (found, reply) = team.call(method, path, body);
        assert_eq!(found, status, "{method} {path}: {reply}");
    }
    let page = team.call("GET", "/assets/a:listAssets", &Value::Null).1;
    assert_eq!(page["assets"][0]["name"], asset("a/b"), "{page}");

    let learner = team.send("GET", &format!("{ROOT}/assets/a"), vec![], "learner");
    assert_eq!(learner.0, 403);
    let other = "earthengine/v1/projects/tenkacloud-local/assets/a";
    assert_eq!(team.send("GET", other, vec![], "").0, 403);
    for (graph, status) in [
        (
            call("Image.load", json!({"id":{"constantValue":"LANDSAT/LC08"}})),
            400,
        ),
        (call("Image.focal_mean", json!({})), 501),
        (json!({"valueReference":"0"}), 400),
        (json!({"constantValue":1,"integerValue":"1"}), 400),
    ] {
        let (found, reply) = team.value(&graph);
        assert_eq!(found, status, "{graph}: {reply}");
    }
}

/// A test has the same stack of 2 MiB as a thread that serves a request.
#[test]
fn a_value_may_have_more_levels_than_its_graph() {
    let team = Team::new();
    let compute = |values: usize| {
        let mut graph = serde_json::Map::new();
        for at in 1..=values {
            let inner = match at {
                1 => json!({"constantValue":"<é"}),
                at => json!({"valueReference":(at - 1).to_string()}),
            };
            let nested = (0..120).fold(inner, |of, _| json!({"arrayValue":{"values":[of]}}));
            graph.insert(at.to_string(), nested);
        }
        let all: Vec<_> = (1..=values)
            .map(|at| json!({"valueReference":at.to_string()}))
            .collect();
        graph.insert("all".into(), json!({"arrayValue":{"values":all}}));
        let body = json!({"expression":{"result":"all","values":graph}});
        let path = format!("{ROOT}/value:compute");
        let (status, reply) = team.send("POST", &path, body.to_string().into_bytes(), "");
        (status, String::from_utf8(reply).unwrap())
    };
    let (status, reply) = compute(2);
    let list = |levels: usize| format!(r#"{}"\u003cé"{}"#, "[".repeat(levels), "]".repeat(levels));
    assert_eq!(
        (status, reply),
        (
            200,
            format!(r#"{{"result":[{},{}]}}"#, list(120), list(240))
        )
    );
    let (status, reply) = compute(40);
    assert_eq!((status, reply.matches('[').count()), (200, 1 + 120 * 820));
    let (status, reply) = compute(76);
    assert_eq!(status, 400, "{reply}");
    assert!(reply.contains("Computed value too large."), "{reply}");
}
