use super::{handle, hooks, spec};
use crate::OWNER;
use http::Request;
use rusqlite::Connection;
use serde_json::{Value, json};
use std::time::Duration;
use tenka_sim_core::{Host, Task};
use tenka_sim_rules::azure::SUBSCRIPTION;

#[test]
fn every_declared_hook_has_a_counterpart_when_storage_is_linked() {
    #[cfg(all(feature = "blob", feature = "queue"))]
    assert_eq!(hooks::missing(), Vec::<String>::new());
    #[cfg(not(all(feature = "blob", feature = "queue")))]
    {
        let storage = [
            "",
            "/blobServices",
            "/blobServices/containers",
            "/queueServices",
            "/queueServices/queues",
        ]
        .map(|child| format!("Microsoft.Storage/storageAccounts{child}"));
        assert_eq!(hooks::missing(), storage);
    }
    assert!(spec::types().count() > 50);
}

struct Fixture;
impl Host for Fixture {
    fn unix_millis(&self) -> i64 {
        1_790_000_000_000
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, bytes: &mut [u8]) -> Result<(), String> {
        bytes.fill(7);
        Ok(())
    }
    fn sleep(&self, _: Duration) -> Task {
        Box::pin(async {})
    }
    fn spawn(&self, _: Task) {}
    fn log(&self, _: &str) {}
}

/// A template writes through the providers, in the order of its references. A
/// check of it writes nothing, and a failure keeps what does not depend on it.
#[test]
fn a_template_is_checked_previewed_and_deployed() {
    let mut db = Connection::open_in_memory().unwrap();
    db.execute_batch(include_str!("../../../../generated/schema/default.sql"))
        .unwrap();
    db.execute_batch("INSERT OR IGNORE INTO azure_arm_sequence VALUES(1,1)")
        .unwrap();
    let group = format!("/subscriptions/{SUBSCRIPTION}/resourceGroups/rg1");
    let mut send = |method: &str, path: &str, version: &str, body: &Value| {
        let request = Request::builder()
            .method(method)
            .uri(format!("{group}{path}?api-version={version}"))
            .body(if body.is_null() {
                Vec::new()
            } else {
                body.to_string().into()
            })
            .unwrap();
        let answer = handle(&Fixture, &OWNER, &request, || Ok::<_, ()>(&mut db)).unwrap();
        let body: Value = serde_json::from_slice(answer.body()).unwrap_or_default();
        (answer.status().as_u16(), body)
    };
    let group_body = json!({"location":"eastus"});
    assert_eq!(send("PUT", "", "2025-04-01", &group_body).0, 201);

    let request = |more: Value, resources: Value| {
        let mut template = json!({
            "$schema":"https://schema.management.azure.com/schemas/2019-04-01/deploymentTemplate.json#",
            "contentVersion":"1.0.0.0","resources":resources
        });
        for (name, value) in more.as_object().unwrap() {
            template[name] = value.clone();
        }
        json!({"properties":{"mode":"Incremental","template":template}})
    };
    let identity = |name: &str, more: Value| {
        let mut out = json!({
            "type":"Microsoft.ManagedIdentity/userAssignedIdentities","apiVersion":"2024-11-30",
            "name":name,"location":"eastus"
        });
        for (name, value) in more.as_object().unwrap() {
            out[name] = value.clone();
        }
        out
    };
    let good = request(
        json!({
            "parameters":{"count":{"type":"int","defaultValue":2},
                "password":{"type":"securestring","defaultValue":"hunter2"}},
            "variables":{"prefix":"[concat('id', '-')]"},
            "outputs":{"name":{"type":"string","value":"[reference('last', '2024-11-30', 'Full').tags.from]"},
                "secret":{"type":"securestring","value":"[parameters('password')]"}}
        }),
        json!([
            identity(
                "last",
                json!({"dependsOn":["all"],"tags":{"from":"[variables('prefix')]"}})
            ),
            identity(
                "[concat(variables('prefix'), copyIndex())]",
                json!({"copy":{"name":"all","count":"[parameters('count')]"}})
            )
        ]),
    );
    let deployment = "/providers/Microsoft.Resources/deployments/d";
    let identities = "/providers/Microsoft.ManagedIdentity/userAssignedIdentities";
    let api = "2026-06-01";
    let (status, preview) = send("POST", &format!("{deployment}/whatIf"), api, &good);
    let changes = preview["properties"]["changes"].as_array().unwrap();
    assert_eq!((status, changes.len()), (200, 3));
    let (status, _) = send("POST", &format!("{deployment}/validate"), api, &good);
    assert_eq!(status, 200);
    let (_, list) = send("GET", identities, "2024-11-30", &Value::Null);
    assert_eq!(list["value"], json!([]));

    let (status, made) = send("PUT", deployment, api, &good);
    assert_eq!(
        (status, &made["properties"]["outputs"]["name"]["value"]),
        (201, &json!("id-"))
    );
    assert!(!made.to_string().contains("hunter2"));
    let (_, list) = send("GET", identities, "2024-11-30", &Value::Null);
    assert_eq!(list["value"].as_array().unwrap().len(), 3);

    let subnet = json!({
        "type":"Microsoft.Network/virtualNetworks/subnets","apiVersion":"2026-03-01",
        "name":"none/s","properties":{"addressPrefix":"10.0.0.0/24"}
    });
    let failing = json!([
        identity("after", json!({"dependsOn":["none/s"]})),
        subnet,
        identity("other", json!({}))
    ]);
    let (status, failed) = send("PUT", deployment, api, &request(json!({}), failing));
    let error = &failed["properties"]["error"];
    assert_eq!(
        (status, &error["details"][0]["code"]),
        (201, &json!("ParentResourceNotFound"))
    );
    let mut find = |name| {
        let path = format!("{identities}/{name}");
        send("GET", &path, "2024-11-30", &Value::Null).0
    };
    assert_eq!((find("after"), find("other")), (404, 200));

    // The longest chain of variables ends with an error and not with the
    // stack of the thread.
    let mut chain = json!({"v255":1});
    for i in 0..255 {
        chain[format!("v{i}")] = json!(format!(
            "[{}variables('v{}'){}]",
            "if(true(), ".repeat(60),
            i + 1,
            ", 0)".repeat(60)
        ));
    }
    let output = json!({"o":{"type":"int","value":"[variables('v0')]"}});
    let deep = request(json!({"variables":chain,"outputs":output}), json!([]));
    let (status, refused) = send("PUT", deployment, api, &deep);
    let message = refused["error"]["message"].as_str().unwrap();
    assert!(
        status == 400 && message.contains("more than 256 levels"),
        "{message}"
    );
}

#[cfg(all(feature = "blob", feature = "queue"))]
#[test]
fn storage_account_reads_require_the_shared_account() {
    let mut db = Connection::open_in_memory().unwrap();
    db.execute_batch(include_str!("../../../../generated/schema/default.sql"))
        .unwrap();
    let subscription = format!("/subscriptions/{SUBSCRIPTION}");
    let group = format!("{subscription}/resourceGroups/demo");
    let collection = "/providers/Microsoft.Storage/storageAccounts";
    let id = format!("{group}{collection}/example123");
    let get = |db: &mut Connection, path: &str| {
        let request = Request::get(format!("{path}?api-version=2026-09-01"))
            .header("host", "localhost:9000")
            .body(Vec::new())
            .unwrap();
        let answer = handle(&Fixture, &OWNER, &request, || Ok::<_, ()>(db)).unwrap();
        let body: Value = serde_json::from_slice(answer.body()).unwrap();
        (answer.status().as_u16(), body)
    };
    let list = format!("{subscription}{collection}");
    let by_group = format!("{group}{collection}");
    assert_eq!(get(&mut db, &list), (200, json!({"value":[]})));
    for path in [&by_group, &id] {
        let (status, error) = get(&mut db, path);
        assert_eq!(status, 404);
        assert_eq!(error["error"]["code"], "ResourceGroupNotFound");
    }
    let seed = |path: &str, parent: &str, kind: &str, doc: &Value, seq: i64| {
        db.execute(
            "INSERT INTO azure_arm_resources VALUES(lower(?1),?1,?2,lower(?3),lower(?4),?5,?6,1)",
            rusqlite::params![path, SUBSCRIPTION, parent, kind, doc.to_string(), seq],
        )
        .unwrap();
    };
    seed(
        &group,
        &subscription,
        "Microsoft.Resources/resourceGroups",
        &json!({"id":group,"name":"demo"}),
        1,
    );
    let mut expected = json!({"id":id,"name":"example123","type":"Microsoft.Storage/storageAccounts",
      "location":"eastus","kind":"StorageV2","sku":{"name":"Standard_LRS"},"properties":{"provisioningState":"Succeeded"}});
    seed(
        &id,
        &group,
        "Microsoft.Storage/storageAccounts",
        &expected,
        2,
    );
    let (status, error) = get(&mut db, &format!("{by_group}/missing"));
    assert_eq!(status, 404);
    assert_eq!(error["error"]["code"], "ResourceNotFound");
    for path in [&id, &list, &by_group] {
        assert_eq!(get(&mut db, path).0, 501);
    }
    db.execute(
        "INSERT INTO azure_blob_accounts VALUES(?1,'example123',?2,zeroblob(32))",
        [tenka_sim_rules::azure::ENV, OWNER.get()],
    )
    .unwrap();
    expected["properties"]["primaryEndpoints"] = json!({
        "blob":"http://localhost:9000/_simulator/providers/azure/example123/",
        "queue":"http://localhost:9000/_simulator/providers/azure-queue/example123/"
    });
    assert_eq!(get(&mut db, &id), (200, expected.clone()));
    for path in [&list, &by_group] {
        assert_eq!(get(&mut db, path), (200, json!({"value":[expected]})));
    }
}

#[cfg(not(all(feature = "blob", feature = "queue")))]
#[test]
fn account_listing_requires_both_storage_services() {
    let mut db = Connection::open_in_memory().unwrap();
    let request = Request::get(format!("/subscriptions/{SUBSCRIPTION}/providers/Microsoft.Storage/storageAccounts?api-version=2026-09-01"))
        .body(Vec::new()).unwrap();
    let answer = handle(&Fixture, &OWNER, &request, || Ok::<_, ()>(&mut db)).unwrap();
    assert_eq!(answer.status(), 501);
}

#[cfg(all(feature = "blob", feature = "queue"))]
#[test]
fn storage_management_shares_containers_and_queues() {
    let mut db = Connection::open_in_memory().unwrap();
    db.execute_batch(include_str!("../../../../generated/schema/default.sql"))
        .unwrap();
    db.execute_batch("INSERT OR IGNORE INTO azure_arm_sequence VALUES(1,1)")
        .unwrap();
    let sub = format!("/subscriptions/{SUBSCRIPTION}");
    let group = format!("{sub}/resourceGroups/demo");
    let base = format!("{group}/providers/Microsoft.Storage/storageAccounts/sample123");
    let check = format!("{sub}/providers/Microsoft.Storage/checkNameAvailability");
    let name = json!({"name":"sample123","type":"Microsoft.Storage/storageAccounts"});
    let mut send = |method: &str, path: &str, body: Value, status: u16| {
        let version = if !path.contains("/providers/") {
            "2025-04-01"
        } else {
            "2026-09-01"
        };
        let uri = if path.contains('?') {
            path.to_owned()
        } else {
            format!("{path}?api-version={version}")
        };
        let request = Request::builder()
            .method(method)
            .uri(uri)
            .header("host", "localhost:9000")
            .body(if body.is_null() {
                Vec::new()
            } else {
                body.to_string().into()
            })
            .unwrap();
        let reply = handle(&Fixture, &OWNER, &request, || Ok::<_, ()>(&mut db)).unwrap();
        let result: Value = serde_json::from_slice(reply.body()).unwrap_or_default();
        assert_eq!(reply.status().as_u16(), status, "{method} {path}: {result}");
        result
    };
    send("PUT", &group, json!({"location":"eastus"}), 201);
    assert_eq!(
        send("POST", &check, name.clone(), 200)["nameAvailable"],
        true
    );
    let account = json!({"location":"eastus","kind":"StorageV2","sku":{"name":"Standard_LRS"}});
    let other = format!("{sub}/resourceGroups/other");
    let doc = send("PUT", &base, account.clone(), 200);
    assert_eq!(
        doc["properties"]["primaryEndpoints"]["blob"],
        "http://localhost:9000/_simulator/providers/azure/sample123/"
    );
    send("PUT", &other, json!({"location":"eastus"}), 201);
    let duplicate = base.replace(&group, &other);
    assert_eq!(
        send("PUT", &duplicate, account.clone(), 409)["error"]["code"],
        "StorageAccountAlreadyTaken"
    );
    send("GET", &duplicate, Value::Null, 404);
    assert_eq!(doc["sku"]["tier"], "Standard");
    assert_eq!(doc["properties"]["primaryLocation"], "eastus");
    assert_eq!(
        send("POST", &check, name.clone(), 200)["reason"],
        "AlreadyExists"
    );
    send("PATCH", &base, json!({"tags":{"color":"blue"}}), 200);
    assert_eq!(
        send("GET", &base, Value::Null, 200)["tags"]["color"],
        "blue"
    );
    send("PATCH", &base, json!({"sku":{"name":"Standard_ZRS"}}), 400);
    for service in ["blobServices", "queueServices"] {
        let path = format!("{base}/{service}/default");
        assert_eq!(send("GET", &path, Value::Null, 200)["name"], "default");
        send(
            "PUT",
            &path,
            json!({"properties":{"cors":{"corsRules":[]}}}),
            200,
        );
    }
    assert_eq!(
        send("GET", &format!("{base}/blobServices"), Value::Null, 200)["value"][0]["name"],
        "default"
    );
    let containers = format!("{base}/blobServices/default/containers");
    let container = format!("{containers}/demo");
    send(
        "PUT",
        &container,
        json!({"properties":{"metadata":{"color":"red"}}}),
        201,
    );
    send(
        "PATCH",
        &container,
        json!({"properties":{"metadata":{"color":"blue"}}}),
        200,
    );
    let got = send("GET", &container, Value::Null, 200);
    assert_eq!(got["properties"]["metadata"]["color"], "blue");
    assert_eq!(send("GET", &containers, Value::Null, 200)["value"][0], got);
    let queues = format!("{base}/queueServices/default/queues");
    let queue = format!("{queues}/demo");
    send(
        "PUT",
        &queue,
        json!({"properties":{"metadata":{"color":"red"}}}),
        400,
    );
    send("PUT", &queue, json!({}), 200);
    assert_eq!(
        send("GET", &queue, Value::Null, 200)["properties"]["approximateMessageCount"],
        0
    );
    assert_eq!(
        send("GET", &queues, Value::Null, 200)["value"][0]["name"],
        "demo"
    );
    send("PUT", &format!("{queues}/demo2"), json!({}), 200);
    let page = send(
        "GET",
        &format!("{queues}?api-version=2026-09-01&$maxpagesize=1&$filter=demo"),
        Value::Null,
        200,
    );
    assert_eq!(page["value"][0]["name"], "demo");
    let next = page["nextLink"]
        .as_str()
        .unwrap()
        .strip_prefix("http://localhost:9000/_simulator/providers/azure-arm")
        .unwrap();
    let last = send("GET", next, Value::Null, 200);
    assert_eq!(last["value"][0]["name"], "demo2");
    assert!(last.get("nextLink").is_none());
    let wrong = send("GET", &next.replace("=demo&", "=other&"), Value::Null, 400);
    assert_eq!(wrong["error"]["code"], "InvalidSkipToken");
    send("DELETE", &queue, Value::Null, 204);
    send("GET", &queue, Value::Null, 404);
    send("DELETE", &container, Value::Null, 200);
    send("GET", &container, Value::Null, 404);
    send("PUT", &container, json!({}), 201);
    send("PUT", &queue, json!({}), 200);
    send("DELETE", &base, Value::Null, 200);
    assert_eq!(send("POST", &check, name, 200)["nameAvailable"], true);
    send("PUT", &base, account, 200);
    for path in [&queues, &containers] {
        assert_eq!(send("GET", path, Value::Null, 200)["value"], json!([]));
    }
    send(
        "PUT",
        &container,
        json!({"properties":{"metadata":{"color":"green"}}}),
        201,
    );
    send("PUT", &queue, json!({}), 200);
    let tx = db.transaction().unwrap();
    let blob = crate::blob::accounts::Account::at(&tx, "sample123");
    assert_eq!(
        blob.container("demo").unwrap().unwrap().metadata["color"],
        "green"
    );
    assert!(
        crate::queue::accounts::Account::at(&tx, "sample123")
            .queue(&Fixture, "demo")
            .unwrap()
            .is_some()
    );
}
