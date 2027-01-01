//! Exercise the read routes against local rows without requiring create operations.
use super::{Decisions, NoEntropy, Row, db, fields, insert_row};
use crate::{dispatch::Dispatcher, route::Index, table::Tables};
use http::Request;
use rusqlite::Connection;
use serde_json::{Value, json};

fn seed(db: &mut Connection, service: &str, kind: &str, seq: i64, doc: &Value) {
    let name = doc["Name"].as_str().unwrap();
    let tx = db.transaction().unwrap();
    insert_row(
        &tx,
        &Row {
            service: service.into(),
            kind: kind.into(),
            region: "us-east-1".into(),
            id: doc["Id"].as_str().unwrap_or(name).into(),
            name: name.into(),
            arn: doc["Arn"]
                .as_str()
                .or_else(|| doc["TrailARN"].as_str())
                .unwrap()
                .into(),
            seq,
            document: fields(&doc.to_string()),
            ..Default::default()
        },
    )
    .unwrap();
    tx.commit().unwrap();
}

fn serve(index: &Index, db: &Connection, request: Request<Vec<u8>>, status: u16) -> Value {
    let dispatcher = Dispatcher {
        index,
        regions: &["us-east-1".into(), "us-west-2".into()],
        default_principal: "caller",
    };
    let reply = dispatcher.serve(
        &request,
        "rid",
        &mut Tables {
            rds: Default::default(),
            quota: None,
            objects: None,
            db,
            account: "000000000000",
            now: time::OffsetDateTime::UNIX_EPOCH,
            entropy: &mut NoEntropy,
            policy: &mut Decisions::default(),
            audit: &mut |_, _| {},
        },
    );
    assert_eq!(
        reply.status(),
        status,
        "{request:?}: {}",
        String::from_utf8_lossy(reply.body())
    );
    serde_json::from_slice(reply.body()).unwrap()
}

#[test]
fn cloudtrail_lists_summaries_and_describes_configuration() {
    let index = Index::new(vec![crate::load("cloudtrail").unwrap()]).unwrap();
    let summary = json!({
        "Name": "sample",
        "HomeRegion": "us-east-1",
        "TrailARN": "arn:aws:cloudtrail:us-east-1:000000000000:trail/sample"
    });
    let mut trail = summary.clone();
    trail["S3BucketName"] = json!("sample-bucket");

    let mut stored = db();
    seed(&mut stored, "cloudtrail", "trail", 1, &trail);
    let send = |region: &str, op: &str, input: Value, status: u16| {
        let target = format!("com.amazonaws.cloudtrail.v20131101.CloudTrail_20131101.{op}");
        let request = http::Request::post("/")
            .header("x-amz-target", target)
            .header("x-simulator-region", region)
            .header("content-type", "application/x-amz-json-1.1")
            .body(input.to_string().into_bytes())
            .unwrap();

        serve(&index, &stored, request, status)
    };
    for identifier in [&summary["Name"], &summary["TrailARN"]] {
        let input = json!({"Name": identifier});
        assert_eq!(
            send("us-east-1", "GetTrail", input.clone(), 200),
            json!({"Trail":trail})
        );
        let absent = send("us-west-2", "GetTrail", input, 400);
        assert_eq!(absent["__type"], "TrailNotFoundException");
    }
    assert_eq!(
        send("us-west-2", "ListTrails", json!({}), 200),
        json!({"Trails":[]})
    );
    assert_eq!(
        send("us-west-2", "DescribeTrails", json!({}), 200),
        json!({"trailList":[]})
    );

    assert_eq!(
        send("us-east-1", "ListTrails", json!({}), 200),
        json!({"Trails":[summary]})
    );
    assert_eq!(
        send(
            "us-east-1",
            "DescribeTrails",
            json!({"includeShadowTrails":true}),
            200
        ),
        json!({"trailList":[trail]})
    );
    send(
        "us-east-1",
        "DescribeTrails",
        json!({"trailNameList":["sample"]}),
        400,
    );
}

#[test]
fn wireless_profile_pages_and_details_are_scoped_by_kind_and_region() {
    let index = Index::new(vec![crate::load("iotwireless").unwrap()]).unwrap();
    let mut stored = db();
    // Reuse IDs across profile kinds so a lookup by ID alone cannot pass.
    let profiles = [
        (
            "deviceProfile",
            "/device-profiles",
            "DeviceProfile",
            json!({"MacVersion":"1.0.3"}),
        ),
        (
            "serviceProfile",
            "/service-profiles",
            "ServiceProfile",
            json!({"AddGwMetadata":true}),
        ),
    ];
    let summary = |resource: &str, id: i64| {
        json!({
            "Id": id.to_string(),
            "Name": format!("sample-{id}"),
            "Arn": format!("arn:aws:iotwireless:us-east-1:000000000000:{resource}/{id}")
        })
    };
    let mut seq = 0;
    for (kind, _, resource, settings) in &profiles {
        for id in 1..=2 {
            seq += 1;
            let mut doc = summary(resource, id);
            doc["LoRaWAN"] = settings.clone();
            seed(&mut stored, "iotwireless", kind, seq, &doc);
        }
    }
    let get = |region: &str, path: &str| {
        let request = Request::get(path)
            .header("x-simulator-service", "iotwireless")
            .header("x-simulator-region", region)
            .body(vec![])
            .unwrap();
        serve(&index, &stored, request, 200)
    };
    for (_, path, resource, settings) in profiles {
        let key = format!("{resource}List");
        assert_eq!(get("us-west-2", path), json!({&key:[]}));
        let mut first = get("us-east-1", &format!("{path}?maxResults=1"));
        let token = first.as_object_mut().unwrap().remove("NextToken").unwrap();
        let next = get(
            "us-east-1",
            &format!("{path}?nextToken={}", token.as_str().unwrap()),
        );
        for (id, page) in [(1, first), (2, next)] {
            let summary = summary(resource, id);
            assert_eq!(page, json!({&key:[summary]}));
            let mut detail = summary;
            detail["LoRaWAN"] = settings.clone();
            assert_eq!(get("us-east-1", &format!("{path}/{id}")), detail);
        }
    }
}
