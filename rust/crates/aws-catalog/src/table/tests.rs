use super::*;
use crate::{dispatch::Dispatcher, route::Index};
use http::Request;
use serde_json::json;
struct Random(u8);
impl Entropy for Random {
    fn fill(&mut self, bytes: &mut [u8]) -> anyhow::Result<()> {
        self.0 += 1;
        bytes.fill(self.0);
        Ok(())
    }
}
struct Caller(bool);
impl Policy for Caller {
    fn decide(&mut self, _: &str, _: &str, _: &str) -> std::result::Result<String, Failure> {
        Ok(if self.0 { "allowed" } else { "explicit-deny" }.into())
    }
}
#[cfg(any(feature = "all-services", feature = "service-textract"))]
#[test]
fn adapter_lifecycle_through_dispatch() {
    let index = Index::new(vec![crate::load("textract").unwrap()]).unwrap();
    let d = Dispatcher {
        index: &index,
        regions: &["us-east-1".into()],
        default_principal: "user",
    };
    let db = store::testing::db();
    let mut rng = Random(0);
    let mut send = |op: &str, body: Value, allow: bool, status: u16| {
        let req = Request::post("/")
            .header("x-amz-target", format!("Textract.{op}"))
            .header("content-type", "application/x-amz-json-1.1")
            .body(body.to_string().into_bytes())
            .unwrap();
        let rep = d.serve(
            &req,
            "rid",
            &mut Tables {
                rds: Default::default(),
                quota: None,
                objects: None,
                db: &db,
                account: "000000000000",
                now: OffsetDateTime::UNIX_EPOCH,
                entropy: &mut rng,
                policy: &mut Caller(allow),
                audit: &mut |_, _| {},
            },
        );
        assert_eq!(
            rep.status(),
            status,
            "{op}: {}",
            String::from_utf8_lossy(rep.body())
        );
        serde_json::from_slice::<Value>(rep.body()).unwrap()
    };
    let create = json!({"AdapterName":"demo","FeatureTypes":["QUERIES"],"ClientRequestToken":"same","Tags":{"team":"a"}});
    let id = send("CreateAdapter", create.clone(), true, 200)["AdapterId"].clone();
    assert_eq!(id, "111111111111");
    assert_eq!(
        send("CreateAdapter", create.clone(), true, 200)["AdapterId"],
        id
    );
    let mut changed = create.clone();
    changed["AdapterName"] = "different".into();
    send("CreateAdapter", changed, true, 400);
    let key = json!({"AdapterId":id});
    send("DeleteAdapter", key.clone(), false, 403);
    assert_eq!(
        send("GetAdapter", key.clone(), true, 200)["Tags"]["team"],
        "a"
    );
    assert_eq!(
        send("ListAdapters", json!({}), true, 200)["Adapters"][0]["AdapterId"],
        id
    );
    send(
        "UpdateAdapter",
        json!({"AdapterId":id,"Description":"updated"}),
        true,
        200,
    );
    let arn = "arn:aws:textract:us-east-1:000000000000:/adapters/111111111111";
    send(
        "TagResource",
        json!({"ResourceARN":arn,"Tags":{"k":"v"}}),
        true,
        200,
    );
    assert_eq!(
        send("ListTagsForResource", json!({"ResourceARN":arn}), true, 200)["Tags"]["k"],
        "v"
    );
    send(
        "UntagResource",
        json!({"ResourceARN":arn,"TagKeys":["k"]}),
        true,
        200,
    );
    let row = store::read::find_arn(&db, "textract", arn).unwrap();
    assert_eq!(
        row.document["Description"],
        crate::raw::Raw::String("updated".into())
    );
    assert_eq!((row.seq, row.generation, row.tags.len()), (1, 4, 1));
    send("DeleteAdapter", key.clone(), true, 200);
    send("GetAdapter", key, true, 400);
    send("CreateAdapter", create, true, 400);
    assert!(
        store::read::list_kind(&db, "textract", "adapter")
            .unwrap()
            .is_empty()
    );
}

#[cfg(any(feature = "all-services", feature = "service-timestream-write"))]
#[test]
fn timestream_settings_through_dispatch() {
    let index = Index::new(vec![crate::load("timestream-write").unwrap()]).unwrap();
    let d = Dispatcher {
        index: &index,
        regions: &["us-east-1".into()],
        default_principal: "user",
    };
    let db = store::testing::db();
    let mut rng = Random(0);
    let mut send = |op: &str, body: Value| {
        let req = Request::post("/")
            .header("x-amz-target", format!("Timestream_20181101.{op}"))
            .header("content-type", "application/x-amz-json-1.0")
            .body(body.to_string().into_bytes())
            .unwrap();
        let rep = d.serve(
            &req,
            "rid",
            &mut Tables {
                rds: Default::default(),
                quota: None,
                objects: None,
                db: &db,
                account: "000000000000",
                now: OffsetDateTime::UNIX_EPOCH,
                entropy: &mut rng,
                policy: &mut Caller(true),
                audit: &mut |_, _| {},
            },
        );
        assert_eq!(
            rep.status(),
            200,
            "{op}: {}",
            String::from_utf8_lossy(rep.body())
        );
        serde_json::from_slice::<Value>(rep.body()).unwrap()
    };
    let database = json!({"DatabaseName":"fixture_db"});
    send("CreateDatabase", database.clone());
    let mut table = json!({"DatabaseName":"fixture_db","TableName":"metrics"});
    let retention = "MemoryStoreRetentionPeriodInHours";
    assert_eq!(
        send("CreateTable", table.clone())["Table"]["RetentionProperties"][retention],
        6
    );
    let mut write = table.clone();
    write["Records"] =
        json!([{"Time":"0","MeasureName":"cpu","MeasureValue":"5","MeasureValueType":"BIGINT"}]);
    assert_eq!(
        send("WriteRecords", write.clone())["RecordsIngested"]["Total"],
        1
    );
    write["Records"][0]["Version"] = json!(2);
    write["Records"][0]["MeasureValue"] = json!("8");
    assert_eq!(
        send("WriteRecords", write)["RecordsIngested"]["MemoryStore"],
        1
    );
    table["RetentionProperties"] =
        json!({"MemoryStoreRetentionPeriodInHours":12,"MagneticStoreRetentionPeriodInDays":30});
    send("UpdateTable", table);
    let listed = send("ListTables", database);
    assert_eq!(listed["Tables"][0]["TableName"], "metrics");
    assert_eq!(listed["Tables"][0]["RetentionProperties"][retention], 12);
    let saved: (String, i64, i64) = db
        .query_row(
            "SELECT value,version,expires FROM aws_timestream_records",
            [],
            |row| Ok((row.get(0)?, row.get(1)?, row.get(2)?)),
        )
        .unwrap();
    assert_eq!(saved, ("8".into(), 2, 43_200_000_000_000));
}

#[cfg(any(
    feature = "all-services",
    feature = "service-schemas",
    feature = "service-sesv2"
))]
fn rest<'a>(
    service: &'static str,
    db: &'a rusqlite::Connection,
) -> impl FnMut(&str, &str, Value, u16) -> Value + 'a {
    let model = crate::load(service).unwrap();
    let signing = model.model().signing_name().to_owned();
    let index = Index::new(vec![model]).unwrap();
    let regions = ["us-east-1".into()];
    let mut now = OffsetDateTime::UNIX_EPOCH;
    let mut rng = Random(0);
    move |method: &str, path: &str, body: Value, status: u16| {
        now += time::Duration::SECOND;
        let d = Dispatcher {
            index: &index,
            regions: &regions,
            default_principal: "user",
        };
        let req = Request::builder()
            .method(method)
            .uri(path)
            .header("x-simulator-service", &signing)
            .header("content-type", "application/json")
            .body(if body.is_null() {
                Vec::new()
            } else {
                body.to_string().into_bytes()
            })
            .unwrap();
        let rep = d.serve(
            &req,
            "rid",
            &mut Tables {
                rds: Default::default(),
                quota: None,
                objects: None,
                db,
                account: "000000000000",
                now,
                entropy: &mut rng,
                policy: &mut Caller(true),
                audit: &mut |_, _| {},
            },
        );
        assert_eq!(
            rep.status(),
            status,
            "{method} {path}: {}",
            String::from_utf8_lossy(rep.body())
        );
        if rep.body().is_empty() {
            Value::Null
        } else {
            serde_json::from_slice::<Value>(rep.body()).unwrap()
        }
    }
}

#[cfg(any(feature = "all-services", feature = "service-sesv2"))]
#[test]
fn ses_template_list_keeps_metadata_separate_from_replaced_content() {
    let db = store::testing::db();
    let mut send = rest("sesv2", &db);
    let templates = "/v2/email/templates";
    let detail = "/v2/email/templates/welcome";
    let first = json!({"Subject":"Welcome","Text":"First version"});
    send(
        "POST",
        templates,
        json!({"TemplateName":"welcome","TemplateContent":first}),
        200,
    );
    assert_eq!(
        send("GET", detail, Value::Null, 200)["TemplateContent"],
        first
    );
    let list = send("GET", templates, Value::Null, 200);
    assert_eq!(
        list["TemplatesMetadata"],
        json!([{"TemplateName":"welcome","CreatedTimestamp":1}])
    );
    let updated = json!({"Subject":"Updated","Html":"<p>Second version</p>"});
    send("PUT", detail, json!({"TemplateContent":updated}), 200);
    assert_eq!(
        send("GET", detail, Value::Null, 200)["TemplateContent"],
        updated
    );
    assert_eq!(send("GET", templates, Value::Null, 200), list);
    send("DELETE", detail, Value::Null, 200);
    send("GET", detail, Value::Null, 404);
    assert_eq!(
        send("GET", templates, Value::Null, 200)["TemplatesMetadata"],
        json!([])
    );
}

#[cfg(any(feature = "all-services", feature = "service-sesv2"))]
#[test]
fn ses_template_pages_resume_after_the_previous_template_is_deleted() {
    let db = store::testing::db();
    let mut send = rest("sesv2", &db);
    let templates = "/v2/email/templates";
    for name in ["weekly", "daily"] {
        send(
            "POST",
            templates,
            json!({"TemplateName":name,"TemplateContent":{"Subject":name,"Text":"Example"}}),
            200,
        );
    }
    let page = "/v2/email/templates?PageSize=1";
    let first = send("GET", page, Value::Null, 200);
    assert_eq!(
        first["TemplatesMetadata"],
        json!([{"TemplateName":"weekly","CreatedTimestamp":1}])
    );
    let token = first["NextToken"].as_str().unwrap();
    send("DELETE", "/v2/email/templates/weekly", Value::Null, 200);
    let last = send(
        "GET",
        &format!("{page}&NextToken={token}"),
        Value::Null,
        200,
    );
    assert_eq!(
        last["TemplatesMetadata"],
        json!([{"TemplateName":"daily","CreatedTimestamp":2}])
    );
    assert!(last.get("NextToken").is_none());
    send("DELETE", "/v2/email/templates/daily", Value::Null, 200);
}

#[cfg(any(feature = "all-services", feature = "service-sesv2"))]
#[test]
fn ses_contact_list_replaces_omitted_fields_and_releases_the_single_slot() {
    let db = store::testing::db();
    let mut send = rest("sesv2", &db);
    let lists = "/v2/email/contact-lists";
    let detail = "/v2/email/contact-lists/news";
    let topics = json!([{"TopicName":"weekly","DisplayName":"Weekly","DefaultSubscriptionStatus":"OPT_OUT"}]);
    send(
        "POST",
        lists,
        json!({"ContactListName":"news","Description":"first","Topics":topics}),
        200,
    );
    let other = json!({"ContactListName":"other"});
    send("POST", lists, other.clone(), 400);
    let initial = send("GET", detail, Value::Null, 200);
    assert_eq!(initial["Topics"], topics);
    assert_eq!(initial["Description"], "first");
    send("PUT", detail, json!({"Description":"second"}), 200);
    let changed = send("GET", detail, Value::Null, 200);
    assert!(changed.get("Topics").is_none());
    assert_eq!(changed["Description"], "second");
    assert_eq!(changed["CreatedTimestamp"], initial["CreatedTimestamp"]);
    assert!(
        changed["LastUpdatedTimestamp"].as_i64().unwrap()
            > initial["LastUpdatedTimestamp"].as_i64().unwrap()
    );
    assert_eq!(
        send("GET", lists, Value::Null, 200)["ContactLists"],
        json!([{"ContactListName":"news","LastUpdatedTimestamp":changed["LastUpdatedTimestamp"]}])
    );
    send("PUT", detail, json!({"Topics":topics}), 200);
    let replaced = send("GET", detail, Value::Null, 200);
    assert!(replaced.get("Description").is_none());
    assert_eq!(replaced["Topics"], topics);
    send("DELETE", detail, Value::Null, 200);
    send("POST", lists, other, 200);
    send("DELETE", "/v2/email/contact-lists/other", Value::Null, 200);
    assert_eq!(
        send("GET", lists, Value::Null, 200)["ContactLists"],
        json!([])
    );
}

#[cfg(any(feature = "all-services", feature = "service-sesv2"))]
#[test]
fn ses_configuration_sets_list_names_and_keep_options_on_duplicate_create() {
    let db = store::testing::db();
    let mut send = rest("sesv2", &db);
    let sets = "/v2/email/configuration-sets";
    let detail = "/v2/email/configuration-sets/demo";
    let options = json!({"ReputationMetricsEnabled":false});
    let name = json!({"ConfigurationSetName":"demo"});
    send(
        "POST",
        sets,
        json!({"ConfigurationSetName":"demo","ReputationOptions":options}),
        200,
    );
    send("POST", sets, name.clone(), 400);
    assert_eq!(
        send("GET", detail, Value::Null, 200)["ReputationOptions"],
        options
    );
    assert_eq!(
        send("GET", sets, Value::Null, 200)["ConfigurationSets"],
        json!(["demo"])
    );
    send("DELETE", detail, Value::Null, 200);
    send("GET", detail, Value::Null, 404);
    send("POST", sets, name, 200);
    assert!(
        send("GET", detail, Value::Null, 200)
            .get("ReputationOptions")
            .is_none()
    );
    send("DELETE", detail, Value::Null, 200);
}

#[cfg(any(feature = "all-services", feature = "service-schemas"))]
#[test]
fn schema_versions_keep_their_numbers_after_removal() {
    let db = store::testing::db();
    let mut send = rest("schemas", &db);
    let registry = "/v1/registries/name/shop";
    let path = "/v1/registries/name/shop/schemas/name/order";
    let content = |title: &str| json!({"Type":"JSONSchemaDraft4","Content":json!({"title":title}).to_string()});
    send("POST", registry, json!({}), 201);
    assert_eq!(
        send("POST", path, content("first"), 201)["SchemaVersion"],
        "1"
    );
    assert_eq!(
        send("PUT", path, content("second"), 200)["SchemaVersion"],
        "2"
    );
    assert_eq!(
        send("PUT", path, content("second"), 200)["SchemaVersion"],
        "2"
    );
    send("DELETE", &format!("{path}/version/2"), Value::Null, 204);
    assert_eq!(
        send("GET", path, Value::Null, 200)["Content"],
        content("first")["Content"]
    );
    assert_eq!(
        send("PUT", path, content("third"), 200)["SchemaVersion"],
        "3"
    );
    send("DELETE", path, Value::Null, 204);
    assert!(
        store::read::list_kind(&db, "schemas", "schemaVersion")
            .unwrap()
            .is_empty()
    );
}

#[cfg(any(feature = "all-services", feature = "service-odb"))]
#[test]
fn odb_records_stay_unprovisioned_and_retries_reuse_the_cluster() {
    let index = Index::new(vec![crate::load("odb").unwrap()]).unwrap();
    let d = Dispatcher {
        index: &index,
        regions: &["us-east-1".into()],
        default_principal: "user",
    };
    let db = store::testing::db();
    let mut rng = Random(0);
    let mut send = |op: &str, body: Value| {
        let req = Request::post("/")
            .header("x-amz-target", format!("Odb.{op}"))
            .header("content-type", "application/x-amz-json-1.0")
            .body(body.to_string().into_bytes())
            .unwrap();
        let rep = d.serve(
            &req,
            "rid",
            &mut Tables {
                rds: Default::default(),
                quota: None,
                objects: None,
                db: &db,
                account: "000000000000",
                now: OffsetDateTime::UNIX_EPOCH,
                entropy: &mut rng,
                policy: &mut Caller(true),
                audit: &mut |_, _| {},
            },
        );
        assert_eq!(
            rep.status(),
            200,
            "{op}: {}",
            String::from_utf8_lossy(rep.body())
        );
        serde_json::from_slice::<Value>(rep.body()).unwrap()
    };
    let net = send(
        "CreateOdbNetwork",
        json!({"displayName":"local_net","availabilityZoneId":"use1-az4","clientSubnetCidr":"10.1.0.0/24","backupSubnetCidr":"10.1.1.0/24"}),
    );
    let infra = send(
        "CreateCloudExadataInfrastructure",
        json!({"displayName":"local_exa","shape":"Exadata.X9M","availabilityZoneId":"use1-az4","computeCount":2,"storageCount":3}),
    );
    let input = json!({"cloudExadataInfrastructureId":infra["cloudExadataInfrastructureId"],"odbNetworkId":net["odbNetworkId"],"displayName":"local_avm","autonomousDataStorageSizeInTBs":5,"cpuCoreCountPerNode":4,"memoryPerOracleComputeUnitInGBs":2,"totalContainerDatabases":2,"clientToken":"local-replay-01"});
    let created = send("CreateCloudAutonomousVmCluster", input.clone());
    assert_eq!(created["status"], "FAILED");
    assert_eq!(created, send("CreateCloudAutonomousVmCluster", input));
    let listed = send(
        "ListCloudAutonomousVmClusters",
        json!({"cloudExadataInfrastructureId":infra["cloudExadataInfrastructureId"]}),
    );
    let rows = listed["cloudAutonomousVmClusters"].as_array().unwrap();
    assert_eq!(rows.len(), 1);
    assert_eq!(
        rows[0]["cloudAutonomousVmClusterId"],
        created["cloudAutonomousVmClusterId"]
    );
    assert_eq!(rows[0]["odbNetworkId"], net["odbNetworkId"]);
}

#[cfg(feature = "all-services")]
#[test]
fn foreign_account_precedes_provider_and_iam_checks() {
    let index = Index::new(vec![crate::load("appmesh").unwrap().with_service_checks()]).unwrap();
    let dispatcher = Dispatcher {
        index: &index,
        regions: &["us-east-1".into()],
        default_principal: "user",
    };
    let req=Request::put("/v20190125/meshes/example/virtualServices?meshOwner=111111111111")
       .header("x-simulator-service","appmesh")
       .body(json!({"virtualServiceName":"service","spec":{"provider":{"virtualNode":{"virtualNodeName":"node"}}}}).to_string().into_bytes()).unwrap();
    let response = dispatcher.serve(
        &req,
        "rid",
        &mut Tables {
            rds: Default::default(),
            quota: None,
            objects: None,
            db: &store::testing::db(),
            account: "000000000000",
            now: OffsetDateTime::UNIX_EPOCH,
            entropy: &mut Random(0),
            policy: &mut Caller(false),
            audit: &mut |_, _| {},
        },
    );
    let body = String::from_utf8_lossy(response.body());
    assert_eq!(response.status(), 400, "{body}");
    assert!(
        body.contains("meshOwner must be the simulator account 000000000000."),
        "{body}"
    );
}

#[cfg(feature = "all-services")]
#[test]
fn terminology_put_merges_tags_preserves_creation_and_rejects_bad_file() {
    let index = Index::new(vec![crate::load("translate").unwrap()]).unwrap();
    let dispatcher = Dispatcher {
        index: &index,
        regions: &["us-east-1".into()],
        default_principal: "user",
    };
    let db = store::testing::db();
    let send = |time: i64, file: &str, key: &str, status: u16| {
        let req=Request::post("/").header("x-amz-target","AWSShineFrontendService_20170701.ImportTerminology")
            .body(json!({"Name":"demo","MergeStrategy":"OVERWRITE","TerminologyData":{"File":file,"Format":"CSV"},"Tags":[{"Key":key,"Value":"one"}]}).to_string().into_bytes()).unwrap();
        let reply = dispatcher.serve(
            &req,
            "rid",
            &mut Tables {
                rds: Default::default(),
                quota: None,
                objects: None,
                db: &db,
                account: "000000000000",
                now: OffsetDateTime::from_unix_timestamp(time).unwrap(),
                entropy: &mut Random(0),
                policy: &mut Caller(true),
                audit: &mut |_, _| {},
            },
        );
        assert_eq!(
            reply.status(),
            status,
            "{}",
            String::from_utf8_lossy(reply.body())
        );
        store::read::find(&db, "translate", "us-east-1", "terminology", "", "demo").unwrap()
    };
    let before = send(1, "ZW4samEKYSxiCg==", "team", 200);
    let after = send(2, "ZW4sZnIKYSxiCg==", "kind", 200);
    assert_eq!(after.tags.len(), 2);
    assert_eq!(before.seq, after.seq);
    assert_eq!(before.document["CreatedAt"], after.document["CreatedAt"]);
    assert_ne!(
        before.document["TargetLanguageCodes"],
        after.document["TargetLanguageCodes"]
    );
    assert!(!after.document.contains_key("TerminologyData"));
    assert_eq!(send(3, "YQ==", "other", 400), after);
}

#[cfg(feature = "all-services")]
#[test]
fn rds_describe_uses_the_checked_identifier() {
    let index = Index::new(vec![crate::load("rds").unwrap()]).unwrap();
    let d = Dispatcher {
        index: &index,
        regions: &["us-east-1".into()],
        default_principal: "user",
    };
    let db = store::testing::db();
    let mut rng = Random(0);
    for body in [
        "Action=CreateDBInstance&DBInstanceIdentifier=Sample&DBInstanceClass=db.t3.micro&Engine=mysql",
        "Action=DescribeDBInstances&DBInstanceIdentifier=SaMpLe",
    ] {
        let req = Request::post("/")
            .header("x-simulator-service", "rds")
            .header("content-type", "application/x-www-form-urlencoded")
            .body(format!("Version=2014-10-31&{body}").into_bytes())
            .unwrap();
        let rep = d.serve(
            &req,
            "rid",
            &mut Tables {
                rds: Default::default(),
                quota: None,
                objects: None,
                db: &db,
                account: "000000000000",
                now: OffsetDateTime::UNIX_EPOCH,
                entropy: &mut rng,
                policy: &mut Caller(true),
                audit: &mut |_, _| {},
            },
        );
        let xml = String::from_utf8_lossy(rep.body());
        assert_eq!(rep.status(), 200, "{xml}");
        assert!(
            xml.contains("<DBInstanceIdentifier>sample</DBInstanceIdentifier>"),
            "{xml}"
        );
    }
}

#[test]
fn repository_suffix_rule_matches_the_literal_go_suffix() {
    let check = |s: &str| {
        repository_name(&Fields::from([(
            "repositoryName".into(),
            crate::raw::Raw::String(s.into()),
        )]))
    };
    assert!(check("fixture.git.backup").is_ok());
    assert!(check("fixture.GIT").is_ok());
    assert_eq!(
        check("fixture.git").err().unwrap().code.as_deref(),
        Some("InvalidRepositoryNameException")
    );
}

#[test]
fn portal_metadata_requires_the_whole_portal_identifier() {
    use crate::raw::Raw;
    let lookup = |value: &str| {
        portal_lookup(&Fields::from([(
            "portalArn".into(),
            Raw::String(value.into()),
        )]))
    };
    let portal =
        "arn:aws:workspaces-web:us-east-1:000000000000:portal/12345678-1234-1234-1234-123456789abc";
    assert!(lookup(portal).is_ok());
    assert!(lookup(&format!("{portal}/settings")).is_err());
    assert!(lookup(&portal.replace("portal/", "browserSettings/")).is_err());
    assert!(change::requires_workflow(
        "workspaces-web",
        "delete",
        "portal",
        "DeletePortal"
    ));
}

#[test]
fn empty_package_tags_preserve_go_character_limits() {
    use crate::raw::Raw;
    let check = |key: &str, text: &str| {
        let tags = Fields::from([(key.into(), Raw::String(text.into()))]);
        package_tags(&Fields::from([("tags".into(), Raw::Object(tags))]))
    };
    assert!(package_tags(&Fields::new()).is_ok());
    assert!(check(&"月".repeat(128), "fixture").is_ok());
    assert!(check(&"月".repeat(129), "fixture").is_err());
    assert!(check("aws:reserved", "fixture").is_err());
    assert!(check("label", "two\nlines").is_err());
}

#[cfg(feature = "all-services")]
#[test]
fn appflow_tags_round_trip_on_flows_and_reject_profiles() {
    let service = crate::load("appflow").unwrap().with_service_checks();
    let index = Index::new(vec![service]).unwrap();
    let dispatcher = Dispatcher {
        index: &index,
        regions: &["us-east-1".into()],
        default_principal: "user",
    };
    let db = store::testing::db();
    let prefix = "arn:aws:appflow:us-east-1:000000000000:";
    let tx = db.unchecked_transaction().unwrap();
    write::insert_row(
        &tx,
        &Row {
            service: "appflow".into(),
            region: "us-east-1".into(),
            kind: "flow".into(),
            id: "demo".into(),
            name: "demo".into(),
            arn: format!("{prefix}flow/demo"),
            tags: BTreeMap::from([("stage".into(), "dev".into())]),
            seq: 1,
            ..Row::default()
        },
    )
    .unwrap();
    tx.commit().unwrap();
    let send = |method: &str, target: &str, status: u16| {
        let arn = format!("{prefix}{target}")
            .replace(':', "%3A")
            .replace('/', "%2F");
        let query = if method == "DELETE" {
            "?tagKeys=team"
        } else {
            ""
        };
        let body = if method == "POST" {
            br#"{"tags":{"team":"blue"}}"#.to_vec()
        } else {
            vec![]
        };
        let req = Request::builder()
            .method(method)
            .uri(format!("/tags/{arn}{query}"))
            .header("x-simulator-service", "appflow")
            .header("content-type", "application/json")
            .body(body)
            .unwrap();
        let rep = dispatcher.serve(
            &req,
            "rid",
            &mut Tables {
                rds: Default::default(),
                quota: None,
                objects: None,
                db: &db,
                account: "000000000000",
                now: OffsetDateTime::UNIX_EPOCH,
                entropy: &mut Random(0),
                policy: &mut Caller(true),
                audit: &mut |_, _| {},
            },
        );
        assert_eq!(
            rep.status(),
            status,
            "{method} {target} {}",
            String::from_utf8_lossy(rep.body())
        );
        if status == 400 {
            assert_eq!(rep.headers()["x-amzn-errortype"], "ValidationException");
        }
        serde_json::from_slice::<Value>(rep.body()).unwrap()
    };
    for method in ["POST", "GET", "DELETE"] {
        let error = send(method, "connectorprofile/demo", 400);
        assert_eq!(error["message"], "A connector profile cannot be tagged.");
    }
    send("POST", "flow/demo", 200);
    assert_eq!(
        send("GET", "flow/demo", 200)["tags"],
        json!({"stage":"dev","team":"blue"})
    );
    send("DELETE", "flow/demo", 200);
    assert_eq!(
        send("GET", "flow/demo", 200)["tags"],
        json!({"stage":"dev"})
    );
}

#[test]
fn appstream_checks_tag_suffix_and_nested_text_before_storage() {
    use crate::raw::Raw;
    let check = |key: &str, value: &str| {
        let tags = Fields::from([(key.into(), Raw::String(value.into()))]);
        appstream::tags(&Fields::from([("Tags".into(), Raw::Object(tags))]))
    };
    assert!(check("!教室 2", "one\ttwo\r\n").is_ok());
    for key in ["", "aws:reserved", "教!室", "\u{0085}"] {
        assert_eq!(
            check(key, "fixture").unwrap_err().code.as_deref(),
            Some("InvalidParameterCombinationException")
        );
    }
    assert!(check("room", "a\u{7f}").is_err());
    let nested = Raw::Array(vec![Raw::Object(Fields::from([(
        "name".into(),
        Raw::String("a\u{1}".into()),
    )]))]);
    assert!(appstream::tags(&Fields::from([("nested".into(), nested)])).is_err());
}

#[test]
fn project_auto_update_requires_an_explicit_moderation_feature() {
    use crate::raw::Raw;
    let mut fields = Fields::new();
    assert!(project_updates(&fields).is_ok());
    fields.insert("AutoUpdate".into(), Raw::String("DISABLED".into()));
    assert_eq!(
        project_updates(&fields).unwrap_err().code.as_deref(),
        Some("InvalidParameterException")
    );
    fields.insert("Feature".into(), Raw::String("CUSTOM_LABELS".into()));
    assert!(project_updates(&fields).is_err());
    fields.insert("Feature".into(), Raw::String("CONTENT_MODERATION".into()));
    assert!(project_updates(&fields).is_ok());
}

#[cfg(any(
    feature = "all-services",
    feature = "service-mediapackage-vod",
    feature = "service-mediatailor"
))]
fn media_request(db: &Connection, service: &str, path: &str, body: Value, status: u16) -> Value {
    let index = Index::new(vec![crate::load(service).unwrap().with_service_checks()]).unwrap();
    let dispatcher = Dispatcher {
        index: &index,
        regions: &["us-east-1".into()],
        default_principal: "user",
    };
    let request = Request::builder()
        .method(if body.is_null() { "GET" } else { "POST" })
        .uri(path)
        .header("x-simulator-service", service)
        .header("content-type", "application/json")
        .body(if body.is_null() {
            vec![]
        } else {
            body.to_string().into_bytes()
        })
        .unwrap();
    let reply = dispatcher.serve(
        &request,
        "rid",
        &mut Tables {
            rds: Default::default(),
            quota: None,
            objects: None,
            db,
            account: "000000000000",
            now: OffsetDateTime::UNIX_EPOCH,
            entropy: &mut Random(0),
            policy: &mut Caller(true),
            audit: &mut |_, _| {},
        },
    );
    assert_eq!(
        reply.status(),
        status,
        "{path}: {}",
        String::from_utf8_lossy(reply.body())
    );
    serde_json::from_slice(reply.body()).unwrap()
}

#[cfg(any(feature = "all-services", feature = "service-mediapackage-vod"))]
#[test]
fn media_vod_describe_returns_stored_tags_or_public_missing_name() {
    let mut db = store::testing::db();
    let tx = db.transaction().unwrap();
    write::insert_row(
        &tx,
        &Row {
            service: "mediapackage-vod".into(),
            kind: "packagingConfiguration".into(),
            region: "us-east-1".into(),
            name: "demo".into(),
            id: "demo".into(),
            seq: 1,
            arn: "arn:aws:mediapackage-vod:us-east-1:000000000000:packaging-configurations/demo"
                .into(),
            document: crate::raw::json_object(br#"{"Id":"demo","PackagingGroupId":"group"}"#)
                .unwrap(),
            tags: [("team".into(), "blue".into())].into(),
            ..Default::default()
        },
    )
    .unwrap();
    tx.commit().unwrap();
    let stored = media_request(
        &db,
        "mediapackage-vod",
        "/packaging_configurations/demo",
        Value::Null,
        200,
    );
    assert_eq!(stored["tags"], json!({"team":"blue"}));
    assert_eq!(stored["id"], "demo");
    let reply = media_request(
        &db,
        "mediapackage-vod",
        "/packaging_configurations/missing",
        Value::Null,
        404,
    );
    assert_eq!(
        reply["Message"], "Packaging configuration missing does not exist.",
        "{reply}"
    );
}

#[cfg(any(feature = "all-services", feature = "service-mediatailor"))]
#[test]
fn media_prefetch_all_shares_a_cursor_with_omitted_schedule_type() {
    let mut db = store::testing::db();
    let tx = db.transaction().unwrap();
    for (seq, name, kind, parent, schedule, stream) in [
        (1, "demo", "playbackConfiguration", "", "", ""),
        (2, "one", "prefetchSchedule", "demo", "SINGLE", "a"),
        (3, "two", "prefetchSchedule", "demo", "RECURRING", "a"),
        (4, "other", "prefetchSchedule", "demo", "SINGLE", "b"),
    ] {
        let doc = json!({"Name":name, "ScheduleType":schedule, "StreamId":stream});
        write::insert_row(
            &tx,
            &Row {
                service: "mediatailor".into(),
                kind: kind.into(),
                parent: parent.into(),
                region: "us-east-1".into(),
                name: name.into(),
                id: name.into(),
                seq,
                arn: format!("arn:aws:mediatailor:us-east-1:000000000000:{kind}/{name}"),
                document: crate::raw::json_object(doc.to_string().as_bytes()).unwrap(),
                ..Default::default()
            },
        )
        .unwrap();
    }
    tx.commit().unwrap();
    let list = |body| media_request(&db, "mediatailor", "/prefetchSchedule/demo", body, 200);
    let first = list(json!({"ScheduleType":"ALL","StreamId":"a","MaxResults":1}));
    assert_eq!(first["Items"][0]["Name"], "one", "{first}");
    let second = list(json!({"StreamId":"a","NextToken":first["NextToken"]}));
    assert_eq!(second["Items"].as_array().unwrap().len(), 1);
    assert_eq!(second["Items"][0]["Name"], "two");
    let single = list(json!({"ScheduleType":"SINGLE","StreamId":"a"}));
    assert_eq!(single["Items"].as_array().unwrap().len(), 1);
    assert_eq!(single["Items"][0]["Name"], "one");
}

#[cfg(feature = "all-services")]
#[test]
fn media_tag_checks_match_the_declared_operations() {
    use crate::raw::Raw;
    for (model, name, code) in [
        ("medialive", "CreateTags", "BadRequestException"),
        (
            "mediapackage",
            "TagResource",
            "UnprocessableEntityException",
        ),
    ] {
        let service = crate::load(model).unwrap();
        assert!(supported(&service, name), "{model}.{name}");
        let Route::Declared { spec, .. } = service.route(name) else {
            panic!("missing {model}.{name}")
        };
        let validate = validator(&service, spec).unwrap();
        let check = |key: &str, text: &str| {
            let tags = Fields::from([(key.into(), Raw::String(text.into()))]);
            validate(&Fields::from([("Tags".into(), Raw::Object(tags))]))
        };
        assert!(check("team", "blue").is_ok());
        let reserved = check("AwS:team", "blue").unwrap_err();
        assert_eq!(reserved.code.as_deref(), Some(code));
        assert_eq!(check("team", "a\nb").is_err(), model == "mediapackage");
        if model == "mediapackage" {
            assert!(check("line\nbreak", "blue").is_err());
            for count in [50, 51] {
                let tags = (0..count)
                    .map(|i| (format!("key{i}"), Raw::String("blue".into())))
                    .collect();
                let result = validate(&Fields::from([("Tags".into(), Raw::Object(tags))]));
                assert_eq!(result.is_ok(), count == 50);
            }
        }
        let mut changed = spec.clone();
        changed["Lookup"] = json!("Id");
        assert!(validator(&service, &changed).is_none());
    }
}

#[cfg(any(feature = "all-services", feature = "service-controltower"))]
#[test]
fn published_baselines_are_regional_and_page_in_catalog_order() {
    let service = crate::load("controltower").unwrap().with_service_checks();
    for name in [
        "ListEnabledBaselines",
        "GetEnabledBaseline",
        "EnableBaseline",
        "ListLandingZones",
    ] {
        assert!(!supported(&service, name), "{name}");
    }
    let index = Index::new(vec![service]).unwrap();
    let dispatcher = Dispatcher {
        index: &index,
        regions: &["us-east-1".into()],
        default_principal: "user",
    };
    let db = store::testing::db();
    let send = |path: &str, body: Value, status: u16| {
        let request = Request::post(path)
            .header("x-simulator-service", "controltower")
            .header("content-type", "application/json")
            .body(body.to_string().into_bytes())
            .unwrap();
        let reply = dispatcher.serve(
            &request,
            "rid",
            &mut Tables {
                rds: Default::default(),
                quota: None,
                objects: None,
                db: &db,
                account: "000000000000",
                now: OffsetDateTime::UNIX_EPOCH,
                entropy: &mut Random(0),
                policy: &mut Caller(true),
                audit: &mut |_, _| {},
            },
        );
        assert_eq!(
            reply.status(),
            status,
            "{path}: {}",
            String::from_utf8_lossy(reply.body())
        );
        serde_json::from_slice::<Value>(reply.body()).unwrap()
    };
    let first = send("/list-baselines", json!({"maxResults":4}), 200);
    let rows = first["baselines"].as_array().unwrap();
    assert_eq!(rows.len(), 4);
    assert_eq!(
        rows[0]["arn"],
        "arn:aws:controltower:us-east-1::baseline/4T4HA1KMO10S6311"
    );
    assert_eq!(rows[3]["name"], "AWSControlTowerBaseline");
    let last = send(
        "/list-baselines",
        json!({"nextToken":first["nextToken"]}),
        200,
    );
    assert_eq!(last["baselines"].as_array().unwrap().len(), 3);
    assert_eq!(last["baselines"][2]["name"], "BackupBaseline");
    assert!(last.get("nextToken").is_none());
    for row in rows.iter().chain(last["baselines"].as_array().unwrap()) {
        let read = send(
            "/get-baseline",
            json!({"baselineIdentifier":row["arn"]}),
            200,
        );
        assert_eq!(&read, row);
        assert!(read.get("id").is_none());
    }
    send(
        "/get-baseline",
        json!({"baselineIdentifier":"arn:aws:controltower:us-west-2::baseline/4T4HA1KMO10S6311"}),
        404,
    );
    send(
        "/get-baseline",
        json!({"baselineIdentifier":"missing"}),
        400,
    );
    send("/list-baselines", json!({"maxResults":3}), 400);
    send("/list-baselines", json!({"maxResults":101}), 400);
    send("/list-baselines", json!({"nextToken":"unknown"}), 400);
}

#[cfg(any(
    feature = "all-services",
    feature = "service-transfer",
    feature = "service-ds",
    feature = "service-managedblockchain",
    feature = "service-pcs",
    feature = "service-signer",
    feature = "service-nova-act",
    feature = "service-connecthealth"
))]
fn metadata(db: &Connection, service: &str, operation: &str, body: Value, status: u16) -> Value {
    let model = crate::load(service).unwrap().with_service_checks();
    let signing = model.model().signing_name().to_owned();
    let index = Index::new(vec![model]).unwrap();
    let dispatcher = Dispatcher {
        index: &index,
        regions: &["us-east-1".into()],
        default_principal: "user",
    };
    let request = if operation.starts_with('/') {
        Request::builder()
            .method(if body.is_null() { "GET" } else { "POST" })
            .uri(operation)
            .header("x-simulator-service", signing)
            .header("content-type", "application/json")
            .body(if body.is_null() {
                vec![]
            } else {
                body.to_string().into_bytes()
            })
            .unwrap()
    } else {
        let version = if service == "pcs" { "1.0" } else { "1.1" };
        Request::post("/")
            .header("x-amz-target", operation)
            .header("content-type", format!("application/x-amz-json-{version}"))
            .body(body.to_string().into_bytes())
            .unwrap()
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
            now: OffsetDateTime::UNIX_EPOCH,
            entropy: &mut Random(0),
            policy: &mut Caller(true),
            audit: &mut |_, _| {},
        },
    );
    assert_eq!(
        reply.status(),
        status,
        "{operation}: {}",
        String::from_utf8_lossy(reply.body())
    );
    serde_json::from_slice(reply.body()).unwrap()
}

#[cfg(any(
    feature = "all-services",
    feature = "service-transfer",
    feature = "service-ds"
))]
fn directory_and_transfer_fixture() -> (Connection, &'static str) {
    let mut db = store::testing::db();
    let tx = db.transaction().unwrap();
    let arn = "arn:aws:transfer:us-east-1:000000000000:profile/p-12345678901234567";
    for (seq, service, kind, id, resource) in [
        (1, "transfer", "profile", "p-12345678901234567", arn),
        (
            4,
            "transfer",
            "workflow",
            "w-12345678901234567",
            "arn:aws:transfer:us-east-1:000000000000:workflow/w-12345678901234567",
        ),
        (
            2,
            "ds",
            "directory",
            "d-0123456789",
            "arn:aws:ds:us-east-1:000000000000:directory/d-0123456789",
        ),
        (
            3,
            "ds",
            "directory",
            "d-1234567890",
            "arn:aws:ds:us-east-1:000000000000:directory/d-1234567890",
        ),
    ] {
        let document = if service == "ds" {
            crate::attach::document(&json!({"DirectoryId":id,"Name":"demo.example","Stage":"Active","DataAccessStatus":"Disabled"})).unwrap()
        } else if kind == "profile" {
            crate::attach::document(
                &json!({"Arn":resource,"ProfileId":id,"ProfileType":"LOCAL","As2Id":"demo"}),
            )
            .unwrap()
        } else {
            crate::attach::document(&json!({"Arn":resource,"WorkflowId":id,"Description":"sample"}))
                .unwrap()
        };
        write::insert_row(
            &tx,
            &Row {
                service: service.into(),
                region: "us-east-1".into(),
                kind: kind.into(),
                id: id.into(),
                name: id.into(),
                arn: resource.into(),
                seq,
                document,
                tags: [("team".into(), "blue".into())].into(),
                ..Default::default()
            },
        )
        .unwrap();
    }
    tx.commit().unwrap();
    (db, arn)
}

#[cfg(any(
    feature = "all-services",
    feature = "service-transfer",
    feature = "service-ds",
    feature = "service-managedblockchain"
))]
fn assert_unsupported(name: &str, excluded: &[&str]) {
    let service = crate::load(name).unwrap().with_service_checks();
    for op in excluded {
        assert!(!supported(&service, op), "{name}.{op}");
    }
}

#[cfg(any(feature = "all-services", feature = "service-transfer"))]
#[test]
fn stored_transfer_metadata_only() {
    let (db, arn) = directory_and_transfer_fixture();
    assert_unsupported(
        "transfer",
        &["ListServers", "DescribeWorkflow", "CreateProfile"],
    );
    let profiles = |kind: &str| {
        metadata(
            &db,
            "transfer",
            "TransferService.ListProfiles",
            json!({"ProfileType":kind}),
            200,
        )
    };
    assert_eq!(profiles("LOCAL")["Profiles"][0]["Arn"], arn);
    assert_eq!(profiles("PARTNER")["Profiles"], json!([]));
    let detail = metadata(
        &db,
        "transfer",
        "TransferService.DescribeProfile",
        json!({"ProfileId":"p-12345678901234567"}),
        200,
    );
    assert_eq!(detail["Profile"]["As2Id"], "demo");
    let workflows = metadata(
        &db,
        "transfer",
        "TransferService.ListWorkflows",
        json!({}),
        200,
    );
    assert_eq!(workflows["Workflows"][0]["Description"], "sample");
    let tags = |arn: &str, status| {
        metadata(
            &db,
            "transfer",
            "TransferService.ListTagsForResource",
            json!({"Arn":arn}),
            status,
        )
    };
    assert_eq!(
        tags(arn, 200)["Tags"],
        json!([{"Key":"team","Value":"blue"}])
    );
    tags("arn:aws:transfer:us-east-1:000000000000:access/demo", 400);
}

#[cfg(any(feature = "all-services", feature = "service-ds"))]
#[test]
fn stored_directory_metadata_only() {
    let (db, _) = directory_and_transfer_fixture();
    assert_unsupported(
        "ds",
        &["CreateMicrosoftAD", "DescribeTrusts", "DeleteDirectory"],
    );
    let dirs = |input, status| {
        metadata(
            &db,
            "ds",
            "DirectoryService_20150416.DescribeDirectories",
            input,
            status,
        )
    };
    let first = dirs(json!({"Limit":1}), 200);
    assert_eq!(first["DirectoryDescriptions"].as_array().unwrap().len(), 1);
    let last = dirs(json!({"NextToken":first["NextToken"],"Limit":0}), 200);
    assert_eq!(
        last["DirectoryDescriptions"][0]["DirectoryId"],
        "d-1234567890"
    );
    let named = dirs(json!({"DirectoryIds":["d-0123456789"]}), 200);
    assert_eq!(
        named["DirectoryDescriptions"],
        json!([{"DirectoryId":"d-0123456789","Name":"demo.example","Stage":"Active"}])
    );
    dirs(json!({"DirectoryIds":[]}), 400);
    dirs(json!({"DirectoryIds":["d-9999999999"]}), 400);
}

#[cfg(any(feature = "all-services", feature = "service-managedblockchain"))]
#[test]
fn regional_network_metadata_pages_and_projects_details() {
    assert_unsupported(
        "managedblockchain",
        &["CreateNetwork", "ListMembers", "GetNode"],
    );
    let db = store::testing::db();
    for (seq, id, name, region) in [
        (1, "n-demo", "first", "us-east-1"),
        (2, "n-other", "remote", "us-west-2"),
        (3, "n-test", "second", "us-east-1"),
    ] {
        db.execute("INSERT INTO aws_mb_networks(region,id,seq,name,framework_version,edition,voting,tags,created_ms) VALUES(?,?,?,?,'2.2','STARTER','{}','{\"team\":\"blue\"}',1234)",rusqlite::params![region,id,seq,name]).unwrap();
    }
    let get = |path: &str, status| metadata(&db, "managedblockchain", path, Value::Null, status);
    let page = get("/networks?maxResults=1", 200);
    assert_eq!(page["Networks"][0]["Name"], "first", "{page}");
    let token = page["NextToken"].as_str().unwrap();
    let last = get(&format!("/networks?nextToken={token}"), 200);
    assert_eq!(last["Networks"].as_array().unwrap().len(), 1);
    assert_eq!(last["Networks"][0]["Name"], "second");
    assert!(last["Networks"][0].get("Tags").is_none());
    assert_eq!(
        get("/networks?name=first", 200)["Networks"],
        page["Networks"]
    );
    get(&format!("/networks?name=first&nextToken={token}"), 400);
    let detail = get("/networks/n-demo", 200);
    assert_eq!(detail["Network"]["Tags"]["team"], "blue");
    assert_eq!(
        detail["Network"]["Arn"],
        "arn:aws:managedblockchain:us-east-1::networks/n-demo"
    );
    assert_eq!(
        detail["Network"]["CreationDate"],
        "1970-01-01T00:00:01.234Z"
    );
    assert_eq!(get("/networks?status=DELETING", 200)["Networks"], json!([]));
    get("/networks?maxResults=11", 400);
    get("/networks/n-other", 404);
}

#[cfg(any(
    feature = "all-services",
    feature = "service-pcs",
    feature = "service-signer",
    feature = "service-nova-act",
    feature = "service-connecthealth"
))]
fn stored_inventory(service: &str, docs: &[(&str, &str, &str, Value)]) -> Connection {
    let mut db = store::testing::db();
    let tx = db.transaction().unwrap();
    for (i, (kind, id, parent, doc)) in docs.iter().enumerate() {
        write::insert_row(
            &tx,
            &Row {
                service: service.into(),
                kind: (*kind).into(),
                id: (*id).into(),
                parent: (*parent).into(),
                region: "us-east-1".into(),
                seq: i as i64 + 1,
                arn: doc["arn"].as_str().unwrap().into(),
                name: doc["name"].as_str().unwrap_or(id).into(),
                document: crate::attach::document(doc).unwrap(),
                tags: [("team".into(), "blue".into())].into(),
                ..Default::default()
            },
        )
        .unwrap();
    }
    tx.commit().unwrap();
    db
}

#[cfg(any(feature = "all-services", feature = "service-pcs"))]
#[test]
fn pcs_summary_clock_and_cluster_scope() {
    let cluster = "pcs_1234567890";
    let arn = "arn:aws:pcs:us-east-1:000000000000:cluster/pcs_1234567890";
    let db = stored_inventory(
        "pcs",
        &[
            (
                "cluster",
                cluster,
                "",
                json!({"id":cluster,"arn":arn,"name":"demo","status":"CREATING","createdAt":"1969-12-31T23:59:58Z","simulatorLifecycle":true}),
            ),
            (
                "cluster",
                "pcs_2222222222",
                "",
                json!({"id":"pcs_2222222222","arn":"arn:aws:pcs:us-east-1:000000000000:cluster/pcs_2222222222","name":"legacy","status":"CREATING","createdAt":"1969-12-31T23:59:00Z"}),
            ),
            (
                "queue",
                "pcs_3333333333",
                cluster,
                json!({"arn":format!("{arn}/queue/pcs_3333333333"),"clusterId":cluster,"name":"queued","status":"CREATING","createdAt":"1969-12-31T23:59:59Z","simulatorLifecycle":true}),
            ),
            (
                "computeNodeGroup",
                "pcs_4444444444",
                cluster,
                json!({"arn":format!("{arn}/computenodegroup/pcs_4444444444"),"clusterId":cluster,"name":"group","status":"ACTIVE"}),
            ),
        ],
    );
    let send = |op: &str, body| {
        metadata(
            &db,
            "pcs",
            &format!("AWSParallelComputingService.{op}"),
            body,
            200,
        )
    };
    let list = send("ListClusters", json!({}));
    assert_eq!(list["clusters"][0]["status"], "ACTIVE", "{list}");
    assert_eq!(list["clusters"][1]["status"], "CREATING");
    assert!(list["clusters"][0].get("simulatorLifecycle").is_none());
    let queues = send("ListQueues", json!({"clusterIdentifier":cluster}));
    assert_eq!(queues["queues"][0]["status"], "CREATING");
    assert_eq!(
        send("ListQueues", json!({"clusterIdentifier":"legacy"}))["queues"],
        json!([])
    );
    let groups = send("ListComputeNodeGroups", json!({"clusterIdentifier":"demo"}));
    assert_eq!(groups["computeNodeGroups"][0]["name"], "group");
}

#[cfg(any(feature = "all-services", feature = "service-signer"))]
#[test]
fn signer_profile_metadata_and_tags() {
    let arn = "arn:aws:signer:us-east-1:000000000000:/signing-profiles/demo";
    let db = stored_inventory(
        "signer",
        &[(
            "signingProfile",
            "1234567890",
            "",
            json!({"arn":arn,"name":"demo","profileName":"demo","platformId":"AWSLambda-SHA384-ECDSA","status":"Canceled"}),
        )],
    );
    let get = |path: &str, status| metadata(&db, "signer", path, Value::Null, status);
    assert_eq!(
        get("/signing-profiles", 200)["profiles"][0]["status"],
        "Canceled"
    );
    assert_eq!(
        get(
            "/signing-profiles?platformId=Notation-OCI-SHA384-ECDSA",
            200
        )["profiles"],
        json!([])
    );
    assert_eq!(get("/signing-profiles/demo", 200)["profileName"], "demo");
    get("/signing-profiles?includeCanceled=true", 400);
    assert_eq!(
        get(
            "/tags/arn%3Aaws%3Asigner%3Aus-east-1%3A000000000000%3A%2Fsigning-profiles%2Fdemo",
            200
        )["tags"]["team"],
        "blue"
    );
}

#[cfg(any(feature = "all-services", feature = "service-nova-act"))]
#[test]
fn nova_definition_inventory_is_separate_from_runs() {
    let db = stored_inventory(
        "nova-act",
        &[(
            "workflowDefinition",
            "demo",
            "",
            json!({"arn":"arn:aws:nova-act:us-east-1:000000000000:workflow-definition/demo","workflowDefinitionName":"demo","name":"demo","status":"ACTIVE","description":"sample"}),
        )],
    );
    let list = metadata(
        &db,
        "nova-act",
        "/workflow-definitions",
        json!({"sortOrder":"Ascending"}),
        200,
    );
    let item = &list["workflowDefinitionSummaries"][0];
    assert_eq!(item["workflowDefinitionName"], "demo", "{list}");
    assert!(item.get("description").is_none());
    let detail = metadata(
        &db,
        "nova-act",
        "/workflow-definitions/demo",
        Value::Null,
        200,
    );
    assert_eq!(detail["description"], "sample");
}

#[cfg(any(feature = "all-services", feature = "service-connecthealth"))]
#[test]
fn connect_health_only_domain_summaries_and_tags() {
    let arn = "arn:aws:health-agent:us-east-1:000000000000:domain/dom-12345678901234567";
    let db = stored_inventory(
        "connecthealth",
        &[(
            "domain",
            "dom-12345678901234567",
            "",
            json!({"arn":arn,"domainId":"dom-12345678901234567","name":"demo","status":"ACTIVE"}),
        )],
    );
    let get = |path: &str, status| metadata(&db, "connecthealth", path, Value::Null, status);
    assert_eq!(
        get("/domain?status=ACTIVE", 200)["domains"][0]["name"],
        "demo"
    );
    assert_eq!(get("/domain?status=DELETED", 200)["domains"], json!([]));
    let path = "/tags/arn%3Aaws%3Ahealth-agent%3Aus-east-1%3A000000000000%3Adomain%2Fdom-12345678901234567";
    assert_eq!(get(path, 200)["tags"]["team"], "blue");
    get(&format!("{path}%2Fsubscription%2Fdemo"), 400);
}
