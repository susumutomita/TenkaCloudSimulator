use super::*;

#[test]
fn http_namespace_lifecycle_and_receipts() {
    let mut send = metadata_requests("servicediscovery");
    let mut call = |name: &str, body, status| send("POST", name, body, status);
    let create = json!({"Name":"orchard","CreatorRequestId":"first","Description":"local"});
    let created = call("CreateHttpNamespace", create.clone(), 200);
    assert_eq!(created, call("CreateHttpNamespace", create.clone(), 200));
    call(
        "CreateHttpNamespace",
        json!({"Name":"other","CreatorRequestId":"first"}),
        400,
    );
    call("CreateHttpNamespace", json!({"Name":"orchard"}), 400);
    let op = call("GetOperation", created.clone(), 200);
    assert_eq!(op["Operation"]["Type"], "CREATE_NAMESPACE");
    assert_eq!(op["Operation"]["Status"], "SUCCESS");
    let id = op["Operation"]["Targets"]["NAMESPACE"].as_str().unwrap();
    assert!(id.starts_with("ns-"));
    let key = json!({"Id":id});
    let detail = call("GetNamespace", key.clone(), 200);
    assert_eq!(
        detail["Namespace"]["Properties"]["HttpProperties"]["HttpName"],
        "orchard"
    );
    assert_eq!(detail["Namespace"]["ServiceCount"], 0);
    assert_eq!(detail["Namespace"]["Type"], "HTTP");
    assert!(detail["Namespace"].get("OperationId").is_none());
    let arn = &detail["Namespace"]["Arn"];
    let tags = json!([{"Key":"label","Value":"blue"}]);
    call("TagResource", json!({"ResourceARN":arn,"Tags":tags}), 200);
    let tag_request = json!({"ResourceARN":arn});
    assert_eq!(
        call("ListTagsForResource", tag_request.clone(), 200)["Tags"],
        tags
    );
    call(
        "UntagResource",
        json!({"ResourceARN":arn,"TagKeys":["label"]}),
        200,
    );
    assert_eq!(
        call("ListTagsForResource", tag_request, 200)["Tags"],
        json!([])
    );
    let patch = json!({"Id":id,"UpdaterRequestId":"u","Namespace":{"Description":"updated"}});
    let changed = call("UpdateHttpNamespace", patch.clone(), 200);
    assert_eq!(changed, call("UpdateHttpNamespace", patch, 200));
    assert_eq!(
        call("GetOperation", changed, 200)["Operation"]["Type"],
        "UPDATE_NAMESPACE"
    );
    let list = call("ListNamespaces", json!({}), 200);
    assert_eq!(list["Namespaces"][0]["Description"], "updated");
    assert!(list["Namespaces"][0].get("CreatorRequestId").is_none());
    let deleted = call("DeleteNamespace", key.clone(), 200);
    assert_eq!(
        call("GetOperation", deleted, 200)["Operation"]["Type"],
        "DELETE_NAMESPACE"
    );
    call("GetNamespace", key, 400);
    assert_eq!(call("CreateHttpNamespace", create, 200), created);
    assert_eq!(
        call("ListNamespaces", json!({}), 200)["Namespaces"],
        json!([])
    );
}

#[test]
fn saved_service_is_scoped_and_blocks_namespace_deletion() {
    let db = store::testing::db();
    let tx = db.unchecked_transaction().unwrap();
    let ns = "ns-1111111111111111";
    let service = "srv-2222222222222222";
    for (seq, kind, parent, id, name) in [
        (1, "namespace", "", ns, "orchard"),
        (2, "service", ns, service, "fruit"),
    ] {
        let arn = format!("arn:aws:servicediscovery:us-east-1:000000000000:{kind}/{id}");
        let mut doc =
            json!({"Arn":arn,"Id":id,"Name":name,"Type":"HTTP","ResourceOwner":"000000000000"});
        if kind == "service" {
            doc["NamespaceId"] = ns.into();
            doc["Revision"] = 1.into();
        }
        write::insert_row(
            &tx,
            &Row {
                service: "servicediscovery".into(),
                region: "us-east-1".into(),
                kind: kind.into(),
                parent: parent.into(),
                id: id.into(),
                name: name.into(),
                arn,
                seq,
                document: crate::attach::document(&doc).unwrap(),
                ..Default::default()
            },
        )
        .unwrap();
    }
    tx.commit().unwrap();
    let mut send = with_metadata("servicediscovery", db);
    let saved = send("POST", "GetService", json!({"Id":service}), 200);
    assert_eq!(saved["Service"]["NamespaceId"], ns);
    assert_eq!(saved["Service"]["Name"], "fruit");
    assert!(saved["Service"].get("Revision").is_none());
    send("POST", "DeleteNamespace", json!({"Id":ns}), 400);
    assert_eq!(
        saved,
        send(
            "POST",
            "GetService",
            json!({"Id":saved["Service"]["Arn"]}),
            200
        )
    );
    send("POST", "GetService", json!({"Id":"fruit"}), 400);
}

#[test]
fn shared_receipt_limit_rolls_back_namespace_and_operation() {
    let db = store::testing::db();
    db.execute_batch(
        "WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<9999)
         INSERT INTO aws_cloudmap_operations(region,id,ns,service,instance,kind,created)
         SELECT 'us-east-1',printf('op-%d',i),'ns-example','','','CREATE_NAMESPACE',0 FROM n;
         INSERT INTO aws_cloudmap_operations(region,id,ns,service,instance,kind,created)
         VALUES('us-east-1','old','ns-example','','','CREATE_NAMESPACE',-86400000);",
    )
    .unwrap();
    let mut call = with_metadata("servicediscovery", db);
    call("POST", "GetOperation", json!({"OperationId":"old"}), 400);
    // One free slot fits the operation alone, but cannot also hold its receipt.
    let res = call(
        "POST",
        "CreateHttpNamespace",
        json!({"Name":"sample","CreatorRequestId":"one"}),
        400,
    );
    assert_eq!(res["__type"], "ResourceLimitExceeded", "{res}");
    assert_eq!(
        call("POST", "ListNamespaces", json!({}), 200)["Namespaces"],
        json!([])
    );
    call("POST", "CreateHttpNamespace", json!({"Name":"sample"}), 200);
}

#[test]
fn namespace_limit_counts_live_rows_in_region() {
    let db = store::testing::db();
    let tx = db.unchecked_transaction().unwrap();
    for seq in 1..=49 {
        let id = format!("ns-{seq:016}");
        let name = format!("sample{seq}");
        let arn = format!("arn:aws:servicediscovery:us-east-1:000000000000:namespace/{id}");
        let doc =
            json!({"Arn":arn,"Id":id,"Name":name,"Type":"HTTP","ResourceOwner":"000000000000"});
        write::insert_row(
            &tx,
            &Row {
                service: "servicediscovery".into(),
                region: "us-east-1".into(),
                kind: "namespace".into(),
                id,
                name,
                arn,
                seq,
                document: crate::attach::document(&doc).unwrap(),
                ..Default::default()
            },
        )
        .unwrap();
    }
    tx.commit().unwrap();
    let mut call = with_metadata("servicediscovery", db);
    call(
        "POST",
        "CreateHttpNamespace",
        json!({"Name":"fiftieth"}),
        200,
    );
    let next = json!({"Name":"another"});
    let err = call("POST", "CreateHttpNamespace", next.clone(), 400);
    assert_eq!(err["__type"], "ResourceLimitExceeded");
    call(
        "POST",
        "DeleteNamespace",
        json!({"Id":"ns-0000000000000001"}),
        200,
    );
    call("POST", "CreateHttpNamespace", next, 200);
}
