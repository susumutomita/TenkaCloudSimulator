#[cfg(any(feature = "all-services", feature = "service-servicediscovery"))]
mod cloudmap;
#[cfg(any(
    feature = "all-services",
    feature = "service-workspaces",
    feature = "service-compute-optimizer"
))]
mod definitions;
#[cfg(any(feature = "all-services", feature = "service-lexv2-models"))]
mod lex_versions;
use super::*;
use crate::{dispatch::Dispatcher, route::Index};
use http::Request;
use serde_json::json;
#[cfg(feature = "all-services")]
mod storage;
#[cfg(feature = "all-services")]
mod stored_inventory;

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
    feature = "service-controltower",
    feature = "service-managedblockchain",
    feature = "service-savingsplans",
    feature = "service-sesv2"
))]
fn rest<'a>(
    service: &'static str,
    db: &'a rusqlite::Connection,
) -> impl FnMut(&str, &str, Value, u16) -> Value + 'a {
    let model = crate::load(service).unwrap();
    let model = if matches!(
        service,
        "savingsplans" | "controltower" | "managedblockchain"
    ) {
        model.with_service_checks()
    } else {
        model
    };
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

#[cfg(feature = "all-services")]
#[test]
fn migration_hub_reads_saved_streams_and_scopes_tasks_to_their_parent() {
    use crate::raw::Raw;
    let service = crate::load("mgh").unwrap();
    for name in service.model().operations.keys() {
        assert_eq!(
            supported(&service, name),
            matches!(
                name.as_str(),
                "ListProgressUpdateStreams" | "DescribeMigrationTask"
            ),
            "{name}"
        );
    }
    let db = store::testing::db();
    let mut send = inventory_dispatch(&db, service, "AWSMigrationHub");
    let list = "ListProgressUpdateStreams";
    let get = "DescribeMigrationTask";
    let tx = db.unchecked_transaction().unwrap();
    for stream in ["tool-a", "tool-b"] {
        let mut row = Row {
            service: "mgh".into(),
            region: "us-east-1".into(),
            kind: "progressUpdateStream".into(),
            id: stream.into(),
            name: stream.into(),
            arn: format!("arn:aws:mgh:us-east-1:000000000000:progressUpdateStream/{stream}"),
            document: [(
                "ProgressUpdateStreamName".into(),
                Raw::String(stream.into()),
            )]
            .into(),
            generation: 1,
            seq: write::next_seq(&tx).unwrap(),
            ..Row::default()
        };
        write::insert_row(&tx, &row).unwrap();
        if stream == "tool-a" {
            row.kind = "migrationTask".into();
            row.parent = stream.into();
            row.name = "web-1".into();
            row.id = row.name.clone();
            row.arn.push_str("/migrationTask/web-1");
            row.seq = write::next_seq(&tx).unwrap();
            row.document = [
                ("ProgressUpdateStream".into(), Raw::String(stream.into())),
                ("MigrationTaskName".into(), Raw::String(row.name.clone())),
                (
                    "UpdateDateTime".into(),
                    Canonical::Timestamp(OffsetDateTime::UNIX_EPOCH)
                        .stored()
                        .unwrap(),
                ),
            ]
            .into();
            write::insert_row(&tx, &row).unwrap();
        }
    }
    tx.commit().unwrap();
    let first = send(list, json!({"MaxResults":1}), 200);
    let next = send(list, json!({"NextToken":first["NextToken"]}), 200);
    assert_eq!(
        first["ProgressUpdateStreamSummaryList"],
        json!([{"ProgressUpdateStreamName":"tool-a"}])
    );
    assert_eq!(
        next["ProgressUpdateStreamSummaryList"],
        json!([{"ProgressUpdateStreamName":"tool-b"}])
    );
    let task = |stream| json!({"ProgressUpdateStream":stream,"MigrationTaskName":"web-1"});
    let found = send(get, task("tool-a"), 200);
    assert_eq!(found["MigrationTask"]["ProgressUpdateStream"], "tool-a");
    assert_eq!(found["MigrationTask"]["MigrationTaskName"], "web-1");
    assert!(found["MigrationTask"]["UpdateDateTime"].is_number());
    assert!(found["MigrationTask"].get("Task").is_none());
    assert_eq!(
        send(get, task("tool-b"), 400)["__type"],
        "ResourceNotFoundException"
    );
    send(get, task("bad/name"), 400);
    send(list, json!({"MaxResults":0}), 400);
}

#[cfg(any(feature = "all-services", feature = "service-appstream"))]
fn inventory_dispatch(
    db: &Connection,
    service: Service,
    target: &'static str,
) -> impl FnMut(&str, Value, u16) -> Value {
    let mut send = inventory_http(db, service);
    move |op, body, status| {
        let req = Request::post("/")
            .header("x-amz-target", format!("{target}.{op}"))
            .header("content-type", "application/x-amz-json-1.1")
            .body(body.to_string().into_bytes())
            .unwrap();
        send(req, status)
    }
}

#[cfg(feature = "all-services")]
mod inventory;

#[cfg(any(feature = "all-services", feature = "service-appstream"))]
fn inventory_http(db: &Connection, service: Service) -> impl FnMut(Request<Vec<u8>>, u16) -> Value {
    let mut send = inventory_bytes(db, service);
    move |req, status| serde_json::from_slice(&send(req, status)).unwrap()
}

#[cfg(any(feature = "all-services", feature = "service-mgn"))]
mod mgn;

#[cfg(any(
    feature = "all-services",
    feature = "service-appstream",
    feature = "service-mgn"
))]
fn inventory_bytes(
    db: &Connection,
    service: Service,
) -> impl FnMut(Request<Vec<u8>>, u16) -> Vec<u8> {
    let index = Index::new(vec![service]).unwrap();
    let mut rng = Random(0);
    move |req: Request<Vec<u8>>, status: u16| {
        let d = Dispatcher {
            index: &index,
            regions: &["us-east-1".into()],
            default_principal: "user",
        };

        let rep = d.serve(
            &req,
            "rid",
            &mut Tables {
                rds: Default::default(),
                quota: None,
                objects: None,
                db,
                account: "000000000000",
                now: OffsetDateTime::UNIX_EPOCH,
                entropy: &mut rng,
                policy: &mut Caller(true),
                audit: &mut |_, _| {},
            },
        );
        assert_eq!(
            rep.status(),
            status,
            "{}: {}",
            req.uri(),
            String::from_utf8_lossy(rep.body())
        );
        rep.into_body()
    }
}

#[cfg(feature = "all-services")]
#[test]
fn sagemaker_reads_saved_status_without_starting_jobs_or_endpoints() {
    use crate::raw::Raw;
    let service = crate::load("sagemaker").unwrap().with_service_checks();
    for name in [
        "CreateTrainingJob",
        "CreateEndpoint",
        "UpdateEndpoint",
        "StopTrainingJob",
    ] {
        assert!(!supported(&service, name), "{name}");
    }
    let db = store::testing::db();
    let mut send = inventory_dispatch(&db, service, "SageMaker");
    for (kind, path, prefix, status, list, result, detail) in [
        (
            "trainingJob",
            "training-job",
            "TrainingJob",
            "Completed",
            "ListTrainingJobs",
            "TrainingJobSummaries",
            "DescribeTrainingJob",
        ),
        (
            "endpoint",
            "endpoint",
            "Endpoint",
            "InService",
            "ListEndpoints",
            "Endpoints",
            "DescribeEndpoint",
        ),
    ] {
        let name_key = format!("{prefix}Name");
        let status_key = format!("{prefix}Status");
        let arn_key = format!("{prefix}Arn");
        let tx = db.unchecked_transaction().unwrap();
        for name in ["sample-a", "other"] {
            let arn = format!("arn:aws:sagemaker:us-east-1:000000000000:{path}/{name}");
            let date = Raw::String("2026-01-01T00:00:00Z".into());
            let row = Row {
                service: "sagemaker".into(),
                region: "us-east-1".into(),
                kind: kind.into(),
                id: name.into(),
                name: name.into(),
                arn: arn.clone(),
                document: [
                    (name_key.clone(), Raw::String(name.into())),
                    (status_key.clone(), Raw::String(status.into())),
                    (arn_key.clone(), Raw::String(arn)),
                    ("CreationTime".into(), date.clone()),
                    ("LastModifiedTime".into(), date),
                ]
                .into(),
                seq: write::next_seq(&tx).unwrap(),
                generation: 1,
                ..Row::default()
            };
            write::insert_row(&tx, &row).unwrap();
        }
        tx.commit().unwrap();
        let page = send(
            list,
            json!({"NameContains":"sample","StatusEquals":status}),
            200,
        );
        let rows = page[result].as_array().unwrap();
        assert_eq!(rows.len(), 1);
        assert_eq!(rows[0][&name_key], "sample-a");
        let saved = send(detail, json!({(name_key.clone()):"sample-a"}), 200);
        assert_eq!(saved[&status_key], status);
        assert_eq!(saved[&arn_key], rows[0][&arn_key]);
        assert_eq!(
            send(list, json!({"StatusEquals":"Failed"}), 200)[result],
            json!([])
        );
        let edge = send(list, json!({"CreationTimeAfter":1767225600}), 200);
        assert_eq!(
            edge[result].as_array().unwrap().len(),
            if kind == "endpoint" { 2 } else { 0 }
        );
        send(detail, json!({(name_key):"bad/name"}), 400);
    }
}

#[cfg(feature = "all-services")]
#[test]
fn application_inventory_pages_by_stored_sequence_in_one_region() {
    let service = crate::load("kinesisanalyticsv2")
        .unwrap()
        .with_service_checks();
    assert!(!supported(&service, "StartApplication"));
    let db = store::testing::db();
    let mut send = inventory_dispatch(&db, service, "KinesisAnalytics_20180523");
    for (seq, region, name, mode) in [
        (7, "us-east-1", "zulu", None),
        (8, "us-west-2", "west", None),
        (20, "us-east-1", "alpha", Some("STREAMING")),
    ] {
        let arn = format!("arn:aws:kinesisanalytics:{region}:000000000000:application/{name}");
        db.execute(
            "INSERT INTO aws_flink_applications(arn,region,name,runtime,mode,version,created_ms,tags,seq)
             VALUES(?,?,?,'FLINK-1_18',?,3,0,'{}',?)",
            rusqlite::params![arn,region,name,mode,seq],
        ).unwrap();
    }
    let op = "ListApplications";
    let first = send(op, json!({"Limit":1}), 200);
    assert_eq!(
        first["ApplicationSummaries"],
        json!([{
            "ApplicationARN":"arn:aws:kinesisanalytics:us-east-1:000000000000:application/zulu",
            "ApplicationName":"zulu","ApplicationVersionId":3,"RuntimeEnvironment":"FLINK-1_18",
            "ApplicationStatus":"READY"
        }])
    );
    assert_eq!(
        first["NextToken"],
        store::page::page_token(op, "us-east-1", "", 7)
    );
    let last = send(op, json!({"NextToken":first["NextToken"]}), 200);
    let items = last["ApplicationSummaries"].as_array().unwrap();
    assert_eq!(items.len(), 1);
    assert_eq!(items[0]["ApplicationName"], "alpha");
    assert_eq!(items[0]["ApplicationMode"], "STREAMING");
    assert!(last.get("NextToken").is_none());
    assert_eq!(
        send(op, json!({"NextToken":"wrong"}), 400)["__type"],
        "InvalidRequestException"
    );
    send(op, json!({"Limit":51}), 400);
}

#[cfg(any(
    feature = "all-services",
    feature = "service-nova-act",
    feature = "service-workspaces-web",
    feature = "service-servicediscovery"
))]
fn metadata_requests(service: &'static str) -> impl FnMut(&str, &str, Value, u16) -> Value {
    with_metadata(service, store::testing::db())
}

#[cfg(any(
    feature = "all-services",
    feature = "service-frauddetector",
    feature = "service-backup"
))]
mod saved_defs;
#[cfg(any(
    feature = "all-services",
    feature = "service-nova-act",
    feature = "service-workspaces-web",
    feature = "service-servicediscovery",
    feature = "service-application-autoscaling",
    feature = "service-frauddetector",
    feature = "service-backup"
))]
fn with_metadata(
    service: &'static str,
    db: Connection,
) -> impl FnMut(&str, &str, Value, u16) -> Value {
    let model = crate::load(service).unwrap().with_service_checks();
    let unsupported = match service {
        "appstream" => Some("CreateStreamingURL"),
        "tnb" => Some("InstantiateSolNetworkInstance"),
        "mediaconnect" => Some("StartFlow"),
        _ => None,
    };
    if let Some(op) = unsupported {
        assert!(!supported(&model, op));
    }
    let prefix = model.model().metadata.target_prefix.clone();
    let signing = model.model().signing_name().to_owned();
    let index = Index::new(vec![model]).unwrap();
    let mut rng = Random(0);
    move |method, path, body, status| {
        let d = Dispatcher {
            index: &index,
            regions: &["us-east-1".into()],
            default_principal: "user",
        };
        let request = if let Some(prefix) = &prefix {
            Request::post("/")
                .header("x-amz-target", format!("{prefix}.{path}"))
                .header("content-type", "application/x-amz-json-1.1")
        } else {
            Request::builder()
                .method(method)
                .uri(path)
                .header("x-simulator-service", &signing)
                .header("content-type", "application/json")
        };
        let req = request
            .body(if body.is_null() {
                vec![]
            } else {
                serde_json::to_vec(&body).unwrap()
            })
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
            status,
            "{method} {path}: {}",
            String::from_utf8_lossy(rep.body())
        );
        if rep.body().is_empty() {
            Value::Null
        } else {
            serde_json::from_slice(rep.body()).unwrap()
        }
    }
}

#[cfg(feature = "all-services")]
#[test]
fn frauddetector_metadata_errors_through_dispatch() {
    let db = store::testing::db();
    let service = crate::load("frauddetector").unwrap().with_service_checks();
    let mut send = inventory_dispatch(&db, service, "AWSHawksNestServiceFacade");
    for (op, kind) in [
        ("DeleteVariable", "variable"),
        ("DeleteEventType", "eventType"),
    ] {
        let err = send(op, json!({"name":"absent"}), 400);
        assert_eq!(err["__type"], "ValidationException");
        assert_eq!(err["message"], format!("The {kind} absent does not exist."));
    }
    let variable =
        json!({"name":"amount","dataType":"INTEGER","dataSource":"EVENT","defaultValue":"0"});
    let mut invalid = variable.clone();
    invalid["defaultValue"] = json!("none");
    let err = send("CreateVariable", invalid, 400);
    assert_eq!(err["__type"], "ValidationException");
    assert_eq!(
        err["message"],
        r#"defaultValue "none" does not match the data type INTEGER."#
    );
    send("CreateVariable", variable.clone(), 200);
    let duplicate = send("CreateVariable", variable, 400);
    assert_eq!(duplicate["__type"], "ValidationException");
    assert_eq!(duplicate["message"], "The variable amount already exists.");
    // Only stored references. No detector runs.
    for (seq, kind, id, doc) in [
        (
            10,
            "eventType",
            "order",
            json!({"eventVariables":["amount"]}),
        ),
        (11, "model", "sample", json!({"eventTypeName":"order"})),
        (12, "detector", "check", json!({"eventTypeName":"order"})),
    ] {
        let path = if kind == "eventType" {
            "event-type"
        } else {
            kind
        };
        let arn = format!("arn:aws:frauddetector:us-east-1:000000000000:{path}/{id}");
        db.execute(
            "INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation)
             VALUES('frauddetector','us-east-1',?,'',?,?,?,?,'{}',?,1)",
            rusqlite::params![kind,id,id,arn,doc.to_string(),seq],
        ).unwrap();
    }
    for (op, name, message) in [
        (
            "DeleteVariable",
            "amount",
            "The variable amount is used by the event type order.",
        ),
        (
            "DeleteEventType",
            "order",
            "The event type order is used by the detector check.",
        ),
    ] {
        let err = send(op, json!({"name":name}), 400);
        assert_eq!(err["__type"], "ConflictException");
        assert_eq!(err["message"], message);
    }
    db.execute(
        "DELETE FROM aws_catalog_resources WHERE service='frauddetector' AND kind='detector'",
        [],
    )
    .unwrap();
    let err = send("DeleteEventType", json!({"name":"order"}), 400);
    assert_eq!(
        err["message"],
        "The event type order is used by the model sample."
    );
}

#[cfg(feature = "all-services")]
#[test]
fn appstream_block_and_application_metadata() {
    let mut call = metadata_requests("appstream");
    let mut send = |op, body, status| call("POST", op, body, status);
    let source = json!({"S3Bucket":"sample-config","S3Key":"sample.txt"});
    let mut block = json!({"Name":"sample","SourceS3Location":source});
    let missing = send("CreateAppBlock", block.clone(), 400);
    assert_eq!(missing["__type"], "ValidationException");
    assert!(
        missing["message"]
            .as_str()
            .unwrap()
            .contains("SetupScriptDetails")
    );
    let details =
        json!({"ScriptS3Location":source,"ExecutablePath":"fixture.cmd","TimeoutInSeconds":30});
    block["SetupScriptDetails"] = details.clone();
    block["PostSetupScriptDetails"] = details;
    for packaging in [None, Some("CUSTOM")] {
        let mut invalid = block.clone();
        if let Some(kind) = packaging {
            invalid["PackagingType"] = json!(kind);
        }
        let failure = send("CreateAppBlock", invalid, 400);
        assert_eq!(failure["__type"], "ValidationException");
        assert!(
            failure["message"]
                .as_str()
                .unwrap()
                .contains("PostSetupScriptDetails")
        );
    }
    block["PackagingType"] = json!("APPSTREAM2");
    let saved = send("CreateAppBlock", block, 200);
    let arn = &saved["AppBlock"]["Arn"];
    assert_eq!(saved["AppBlock"]["State"], "INACTIVE");
    assert_eq!(
        send("DescribeAppBlocks", json!({}), 200)["AppBlocks"][0]["Arn"],
        *arn
    );
    let mut app = json!({
        "Name":"demo", "IconS3Location":source, "LaunchPath":"sample",
        "Platforms":["WINDOWS_SERVER_2022"], "InstanceFamilies":["GENERAL_PURPOSE"],
        "AppBlockArn":arn, "Tags":{"aws:bad":"a"}
    });
    send("CreateApplication", app.clone(), 400);
    app.as_object_mut().unwrap().remove("Tags");
    let created = send("CreateApplication", app, 200);
    let app_arn = &created["Application"]["Arn"];
    send(
        "TagResource",
        json!({"ResourceArn":app_arn,"Tags":{"team":"demo"}}),
        200,
    );
    assert_eq!(
        send("ListTagsForResource", json!({"ResourceArn":app_arn}), 200)["Tags"]["team"],
        "demo"
    );
    send(
        "UntagResource",
        json!({"ResourceArn":app_arn,"TagKeys":["team"]}),
        200,
    );
    send(
        "UpdateApplication",
        json!({"Name":"demo","DisplayName":"Example"}),
        200,
    );
    assert_eq!(
        send("DescribeApplications", json!({}), 200)["Applications"][0]["DisplayName"],
        "Example"
    );
    send("DeleteApplication", json!({"Name":"demo"}), 200);
    send("DeleteAppBlock", json!({"Name":"sample"}), 200);
    assert_eq!(
        send("DescribeAppBlocks", json!({}), 200)["AppBlocks"],
        json!([])
    );
}

#[cfg(feature = "all-services")]
#[test]
fn tnb_empty_package_metadata() {
    let mut send = metadata_requests("tnb");
    for (path, state, list) in [
        (
            "/sol/vnfpkgm/v1/vnf_packages",
            "operationalState",
            "functionPackages",
        ),
        (
            "/sol/nsd/v1/ns_descriptors",
            "nsdOperationalState",
            "networkPackages",
        ),
    ] {
        let created = send("POST", path, json!({}), 201);
        let id = created["id"].as_str().unwrap();
        let detail = format!("{path}/{id}");
        let error = send("PATCH", &detail, json!({state:"ENABLED"}), 400);
        assert_eq!(
            error["message"],
            "Only a package with onboarded content can be enabled."
        );
        assert_eq!(send("GET", &detail, Value::Null, 200)[state], "DISABLED");
        assert_eq!(
            send("PATCH", &detail, json!({state:"DISABLED"}), 200)[state],
            "DISABLED"
        );
        assert_eq!(send("GET", path, Value::Null, 200)[list][0]["id"], id);
        let tags = format!(
            "/tags/{}",
            created["arn"].as_str().unwrap().replace('/', "%2F")
        );
        send("POST", &tags, json!({"tags":{"aws:bad":"a"}}), 400);
        send("POST", &tags, json!({"tags":{"team":"demo"}}), 200);
        assert_eq!(
            send("GET", &tags, Value::Null, 200)["tags"],
            json!({"team":"demo"})
        );
        send("DELETE", &format!("{tags}?tagKeys=team"), Value::Null, 200);
        assert_eq!(send("GET", &tags, Value::Null, 200)["tags"], json!({}));
    }
}

#[cfg(feature = "all-services")]
#[test]
fn mediaconnect_gateway_metadata() {
    let mut send = metadata_requests("mediaconnect");
    let gateways = "/v1/gateways";
    let result = send(
        "POST",
        gateways,
        json!({"name":"ground","egressCidrBlocks":["192.0.2.0/24"],"networks":[{"name":"lan","cidrBlock":"198.51.100.0/24"}]}),
        201,
    );
    let arn = result["gateway"]["gatewayArn"].as_str().unwrap();
    let path = format!("{gateways}/{arn}");
    assert_eq!(
        send("GET", &path, Value::Null, 200)["gateway"]["name"],
        "ground"
    );
    assert_eq!(
        send("GET", gateways, Value::Null, 200)["gateways"][0]["gatewayArn"],
        arn
    );
    for (write, read) in [("", "global/"), ("global/", "")] {
        let tags = format!("/tags/{write}{arn}");
        let other = format!("/tags/{read}{arn}");
        send("POST", &tags, json!({"tags":{"AwS:bad":"a"}}), 400);
        send("POST", &tags, json!({"tags":{"team":"demo"}}), 204);
        assert_eq!(
            send("GET", &other, Value::Null, 200)["tags"],
            json!({"team":"demo"})
        );
        send("DELETE", &format!("{other}?tagKeys=team"), Value::Null, 204);
        assert_eq!(send("GET", &tags, Value::Null, 200)["tags"], json!({}));
    }
    send("DELETE", &path, Value::Null, 200);
}

#[cfg(feature = "all-services")]
#[test]
fn mediaconnect_interface_metadata_uses_the_configuration_variant() {
    let mut send = metadata_requests("mediaconnect");
    let path = "/v1/routerNetworkInterface";
    let public = |cidr: &str| json!({"name":"edge","configuration":{"public":{"allowRules":[{"cidr":cidr}]}}});
    send("POST", path, public("invalid"), 400);
    let mut input = public("192.0.2.0/24");
    input["regionName"] = json!("unknown");
    send("POST", path, input.clone(), 400);
    input.as_object_mut().unwrap().remove("regionName");
    input["tags"] = json!({"AWS:reserved":"a"});
    send("POST", path, input.clone(), 400);
    input["tags"] = json!({"team":"demo"});
    let created = send("POST", path, input, 201);
    let record = &created["routerNetworkInterface"];
    assert_eq!(record["networkInterfaceType"], "PUBLIC");
    assert_eq!(record["regionName"], "us-east-1");
    let private = send(
        "POST",
        path,
        json!({"name":"private","regionName":"us-east-1","configuration":{"vpc":{"securityGroupIds":["sg-1"],"subnetId":"subnet-1"}}}),
        201,
    );
    assert_eq!(
        private["routerNetworkInterface"]["networkInterfaceType"],
        "VPC"
    );
    let detail = format!("{path}/{}", record["arn"].as_str().unwrap());
    send("PUT", &detail, json!({"name":"renamed"}), 202);
    send("PUT", &detail, json!({"configuration":{}}), 400);
    assert_eq!(
        send("GET", &detail, Value::Null, 200)["routerNetworkInterface"]["name"],
        "renamed"
    );
    assert_eq!(
        send("POST", "/v1/routerNetworkInterfaces", json!({}), 200)["routerNetworkInterfaces"]
            .as_array()
            .unwrap()
            .len(),
        2
    );
    send("DELETE", &detail, Value::Null, 200);
    send(
        "DELETE",
        &format!(
            "{path}/{}",
            private["routerNetworkInterface"]["arn"].as_str().unwrap()
        ),
        Value::Null,
        200,
    );
}

#[cfg(feature = "all-services")]
fn record(service: &str, kind: &str, id: &str, arn: &str, doc: Value) -> Connection {
    let db = store::testing::db();
    let tx = db.unchecked_transaction().unwrap();
    write::insert_row(
        &tx,
        &Row {
            service: service.into(),
            kind: kind.into(),
            region: "us-east-1".into(),
            id: id.into(),
            arn: arn.into(),
            seq: write::next_seq(&tx).unwrap(),
            document: crate::attach::document(&doc).unwrap(),
            ..Row::default()
        },
    )
    .unwrap();
    tx.commit().unwrap();
    db
}

#[cfg(feature = "all-services")]
#[test]
fn stored_resource_tag_routes_keep_their_own_checks() {
    for (service, kind, id, suffix) in [
        (
            "repostspace",
            "space",
            "demo",
            "repostspace:us-east-1:000000000000:space/demo",
        ),
        (
            "workspaces-thin-client",
            "device",
            "aaaaaaaaaaaaaaaaaaaaaaaa",
            "thinclient:us-east-1:000000000000:device/aaaaaaaaaaaaaaaaaaaaaaaa",
        ),
        (
            "vpc-lattice",
            "serviceNetwork",
            "sn-11111111111111111",
            "vpc-lattice:us-east-1:000000000000:servicenetwork/sn-11111111111111111",
        ),
        (
            "resiliencehub",
            "app",
            "11111111-1111-4111-8111-111111111111",
            "resiliencehub:us-east-1:000000000000:app/11111111-1111-4111-8111-111111111111",
        ),
    ] {
        let arn = format!("arn:aws:{suffix}");
        let mut doc = json!({"name":"sample"});
        if service == "resiliencehub" {
            doc["appArn"] = json!(arn);
        } else {
            doc["id"] = json!(id);
            doc["arn"] = json!(arn);
        }
        let mut send = with_metadata(service, record(service, kind, id, &arn, doc));
        let path = format!("/tags/{}", arn.replace('/', "%2F"));
        match service {
            "repostspace" => {
                send("GET", &format!("{path}%2Fchannel%2Fa"), Value::Null, 400);
            }
            "resiliencehub" => {
                send("GET", "/tags/invalid", Value::Null, 400);
            }
            _ => {
                send("POST", &path, json!({"tags":{"aws:reserved":"test"}}), 400);
            }
        }
        send("POST", &path, json!({"tags":{"team":"demo"}}), 200);
        assert_eq!(
            send("GET", &path, Value::Null, 200)["tags"],
            json!({"team":"demo"})
        );
        send("DELETE", &format!("{path}?tagKeys=team"), Value::Null, 200);
        assert_eq!(send("GET", &path, Value::Null, 200)["tags"], json!({}));
        if service == "workspaces-thin-client" {
            assert_eq!(
                send("GET", "/devices", Value::Null, 200)["devices"][0]["id"],
                id
            );
        }
        if service == "resiliencehub" {
            let app = send("POST", "/describe-app", json!({"appArn":arn}), 200);
            assert_eq!(app["app"]["assessmentSchedule"], "Disabled");
            assert_eq!(
                send("GET", "/list-apps?name=sample", Value::Null, 200)["appSummaries"][0]["appArn"],
                arn
            );
            assert_eq!(
                send("GET", "/list-apps?name=other", Value::Null, 200)["appSummaries"],
                json!([])
            );
        }
    }
}

#[cfg(feature = "all-services")]
#[test]
fn metadata_policy_deletion_requires_an_arn() {
    let id = "11111111-1111-4111-8111-111111111111";
    let arn = format!("arn:aws:resiliencehub:us-east-1:000000000000:resiliency-policy/{id}");
    let mut send = with_metadata(
        "resiliencehub",
        record(
            "resiliencehub",
            "resiliencyPolicy",
            id,
            &arn,
            json!({"policyArn":arn,"policyName":"demo"}),
        ),
    );
    send(
        "POST",
        "/delete-resiliency-policy",
        json!({"policyArn":id}),
        400,
    );
    let out = send(
        "POST",
        "/delete-resiliency-policy",
        json!({"policyArn":arn}),
        200,
    );
    assert_eq!(out["policyArn"], arn);
    send(
        "POST",
        "/describe-resiliency-policy",
        json!({"policyArn":arn}),
        404,
    );
}

#[cfg(feature = "all-services")]
#[test]
fn metadata_json_tags_use_the_modeled_shapes() {
    for (service, kind, tags) in [
        (
            "comprehend",
            "flywheel",
            json!([{"Key":"team","Value":"demo"}]),
        ),
        ("rekognition", "collection", json!({"team":"demo"})),
    ] {
        let arn = format!("arn:aws:{service}:us-east-1:000000000000:{kind}/sample");
        let mut send = with_metadata(service, record(service, kind, "sample", &arn, json!({})));
        if service == "comprehend" {
            send(
                "POST",
                "TagResource",
                json!({"ResourceArn":arn,"Tags":[{"Key":"AwS:key","Value":"x"}]}),
                400,
            );
        } else {
            send(
                "POST",
                "ListTagsForResource",
                json!({"ResourceArn":format!("{arn}/face/not-taggable")}),
                400,
            );
        }
        send(
            "POST",
            "TagResource",
            json!({"ResourceArn":arn,"Tags":tags}),
            200,
        );
        assert_eq!(
            send(
                "POST",
                "ListTagsForResource",
                json!({"ResourceArn":arn}),
                200
            )["Tags"],
            tags
        );
        send(
            "POST",
            "UntagResource",
            json!({"ResourceArn":arn,"TagKeys":["team"]}),
            200,
        );
    }
}

#[cfg(feature = "all-services")]
#[test]
fn workspaces_metadata_rejects_unstorable_tags_and_invalid_addresses() {
    let mut send = metadata_requests("workspaces");
    let group = send(
        "POST",
        "CreateIpGroup",
        json!({"GroupName":"office","UserRules":[{"ipRule":"192.0.2.0/24"}]}),
        200,
    );
    let id = &group["GroupId"];
    send(
        "POST",
        "UpdateRulesOfIpGroup",
        json!({"GroupId":id,"UserRules":[{"ipRule":"192.0.2.0/33"}]}),
        400,
    );
    let listed = send("POST", "DescribeIpGroups", json!({}), 200);
    assert_eq!(
        listed["Result"][0]["userRules"][0]["ipRule"],
        "192.0.2.0/24"
    );
    send(
        "POST",
        "UpdateRulesOfIpGroup",
        json!({"GroupId":id,"UserRules":[]}),
        200,
    );
    assert_eq!(
        send("POST", "DescribeIpGroups", json!({}), 200)["Result"][0]["userRules"],
        json!([])
    );
    send("POST", "DeleteIpGroup", json!({"GroupId":id}), 200);
    send(
        "POST",
        "CreateConnectionAlias",
        json!({"ConnectionString":"example.test","Tags":[{"Key":"team","Value":"demo"}]}),
        400,
    );
    let alias = send(
        "POST",
        "CreateConnectionAlias",
        json!({"ConnectionString":"example.test","Tags":[]}),
        200,
    );
    assert_eq!(
        send("POST", "DescribeConnectionAliases", json!({}), 200)["ConnectionAliases"][0]["AliasId"],
        alias["AliasId"]
    );
    send(
        "POST",
        "DeleteConnectionAlias",
        json!({"AliasId":alias["AliasId"]}),
        200,
    );
}

#[cfg(feature = "all-services")]
#[test]
fn lattice_tag_missing_includes_requested_arn_and_type() {
    let mut send = metadata_requests("vpc-lattice");
    for (resource, kind) in [
        ("servicenetwork/sn-11111111111111111", "servicenetwork"),
        (
            "service/svc-11111111111111111/listener/listener-22222222222222222",
            "listener",
        ),
    ] {
        let arn = format!("arn:aws:vpc-lattice:us-east-1:000000000000:{resource}");
        let error = send(
            "POST",
            &format!("/tags/{}", arn.replace('/', "%2F")),
            json!({"tags":{"team":"demo"}}),
            404,
        );
        assert_eq!(error["resourceId"], arn);
        assert_eq!(error["resourceType"], kind);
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
        "CreateLandingZone",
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
    let zone = "arn:aws:controltower:us-east-1:000000000000:landingzone/0123456789abcdef";
    let doc = json!({"arn":zone,"version":"4.0","manifest":{"backup":{}}});
    db.execute("INSERT INTO aws_catalog_resources VALUES('controltower','us-east-1','landingZone','','0123456789abcdef','',?1,?2,'{}',5,1)",[zone,&doc.to_string()]).unwrap();
    assert_eq!(
        send("/list-landingzones", json!({}), 200)["landingZones"],
        json!([{"arn":zone}])
    );
    let detail = send(
        "/get-landingzone",
        json!({"landingZoneIdentifier":zone}),
        200,
    );
    assert_eq!(detail["landingZone"]["status"], "ACTIVE");
    assert_eq!(detail["landingZone"]["latestAvailableVersion"], "4.0");
    let first_id = "11111111-1111-1111-1111-111111111111";
    let second_id = "22222222-2222-2222-2222-222222222222";
    for (seq, id, at) in [(1, first_id, -7_776_000_000_i64), (2, second_id, 0)] {
        db.execute("INSERT INTO aws_ct_operations VALUES(?1,'us-east-1',?2,'ENABLE_CONTROL','control','target','enabled',?3)", rusqlite::params![id,seq,at]).unwrap();
    }
    let list = "/list-control-operations";
    let latest = send(list, json!({"maxResults":1}), 200);
    assert_eq!(
        latest["controlOperations"][0]["operationIdentifier"],
        second_id
    );
    let token = latest["nextToken"].as_str().unwrap();
    send(
        list,
        json!({"nextToken":token,"filter":{"statuses":["FAILED"]}}),
        400,
    );
    let older = send(list, json!({"nextToken":token}), 200);
    let detail = send(
        "/get-control-operation",
        json!({"operationIdentifier":first_id}),
        200,
    );
    assert_eq!(detail["controlOperation"]["operationIdentifier"], first_id);
    assert_eq!(older["controlOperations"][0], detail["controlOperation"]);
    db.execute("UPDATE aws_ct_operations SET at_ms=at_ms-1 WHERE seq=1", [])
        .unwrap();
    send(
        "/get-control-operation",
        json!({"operationIdentifier":first_id}),
        404,
    );
    db.execute("INSERT INTO aws_ct_landing_zone_operations VALUES(?1,'us-east-1',3,'CREATE','sample failure',0)",[first_id]).unwrap();
    let detail = send(
        "/get-landingzone-operation",
        json!({"operationIdentifier":first_id}),
        200,
    );
    assert_eq!(
        detail["operationDetails"]["statusMessage"],
        "sample failure"
    );
    let summary = send(
        "/list-landingzone-operations",
        json!({"filter":{"statuses":["FAILED"]}}),
        200,
    );
    assert_eq!(
        summary["landingZoneOperations"],
        json!([{"operationIdentifier":first_id,"operationType":"CREATE","status":"FAILED"}])
    );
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
        &["ListServers", "DescribeWorkflow", "CreateConnector"],
    );
    let call = |name: &str, body, status| {
        metadata(
            &db,
            "transfer",
            &format!("TransferService.{name}"),
            body,
            status,
        )
    };
    call(
        "CreateProfile",
        json!({"As2Id":"bad id","ProfileType":"PARTNER"}),
        400,
    );
    let created = call(
        "CreateProfile",
        json!({"As2Id":"partner","ProfileType":"PARTNER"}),
        200,
    );
    let id = created["ProfileId"].as_str().unwrap();
    let key = json!({"ProfileId":id});
    let refs = json!(["cert-0123456789abcdef1", "cert-0123456789abcdef2"]);
    call(
        "UpdateProfile",
        json!({"ProfileId":id,"CertificateIds":refs}),
        200,
    );
    let profile = call("DescribeProfile", key.clone(), 200);
    assert_eq!(profile["Profile"]["CertificateIds"], refs);
    assert_eq!(profile["Profile"]["As2Id"], "partner");
    call("DeleteProfile", key.clone(), 200);
    call("DescribeProfile", key, 400);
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
    let tags = |operation: &str, body| {
        metadata(
            &db,
            "ds",
            &format!("DirectoryService_20150416.{operation}"),
            body,
            200,
        )
    };
    let id = "d-0123456789";
    tags(
        "AddTagsToResource",
        json!({"ResourceId":id,"Tags":[{"Key":"team","Value":"green"}]}),
    );
    assert_eq!(
        tags("ListTagsForResource", json!({"ResourceId":id}))["Tags"],
        json!([{"Key":"team","Value":"green"}])
    );
    assert_eq!(
        tags("ListTagsForResource", json!({"ResourceId":id,"Limit":0}))["Tags"],
        json!([{"Key":"team","Value":"green"}])
    );
    metadata(
        &db,
        "ds",
        "DirectoryService_20150416.ListTagsForResource",
        json!({"ResourceId":id,"Limit":1}),
        400,
    );
    tags(
        "RemoveTagsFromResource",
        json!({"ResourceId":id,"TagKeys":["team"]}),
    );
    assert_eq!(
        tags("ListTagsForResource", json!({"ResourceId":id}))["Tags"],
        json!([])
    );
    assert_eq!(
        tags("ListTagsForResource", json!({"ResourceId":"d-1234567890"}))["Tags"][0]["Value"],
        "blue"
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
        &["CreateNetwork", "CreateMember", "GetNode"],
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
    for (seq, name) in [(1, "demo"), (2, "sample")] {
        db.execute("INSERT INTO aws_mb_members(region,id,network_id,seq,name,admin_username,tags,created_ms) VALUES('us-east-1',?1,'n-demo',?2,?1,'fixture','{}',1234)",rusqlite::params![name,seq]).unwrap();
    }
    let members = get("/networks/n-demo/members?maxResults=1", 200);
    assert_eq!(
        members["Members"][0]["Arn"],
        "arn:aws:managedblockchain:us-east-1:000000000000:members/demo"
    );
    let cursor = members["NextToken"].as_str().unwrap();
    let rest = get(&format!("/networks/n-demo/members?nextToken={cursor}"), 200);
    assert_eq!(rest["Members"][0]["Name"], "sample");
    get(&format!("/networks/n-test/members?nextToken={cursor}"), 400);
    assert_eq!(
        get("/networks/n-demo/members?isOwned=false", 200)["Members"],
        json!([])
    );
    // ListMembers has no modeled ResourceNotFoundException and falls back to validation.
    get("/networks/n-other/members", 400);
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

#[cfg(feature = "all-services")]
#[test]
fn stored_firewalls_filter_before_paging() {
    let db = store::testing::db();
    let mut send = inventory_dispatch(
        &db,
        crate::load("network-firewall")
            .unwrap()
            .with_service_checks(),
        "NetworkFirewall_20201112",
    );
    let tx = db.unchecked_transaction().unwrap();
    for (seq, vpc) in [
        (1, "vpc-11111111"),
        (2, "vpc-22222222"),
        (3, "vpc-11111111"),
    ] {
        let name = format!("test-{seq}");
        write::insert_row(
            &tx,
            &Row {
                service: "network-firewall".into(),
                region: "us-east-1".into(),
                kind: "firewall".into(),
                id: name.clone(),
                arn: format!("arn:aws:network-firewall:us-east-1:000000000000:firewall/{name}"),
                name,
                seq,
                document: crate::attach::document(&json!({"VpcId":vpc})).unwrap(),
                ..Row::default()
            },
        )
        .unwrap();
    }
    tx.commit().unwrap();
    let first = send(
        "ListFirewalls",
        json!({"MaxResults":1,"VpcIds":["vpc-11111111"]}),
        200,
    );
    assert_eq!(first["Firewalls"][0]["FirewallName"], "test-1");
    let last = send(
        "ListFirewalls",
        json!({"NextToken":first["NextToken"],"VpcIds":["vpc-11111111"]}),
        200,
    );
    assert_eq!(last["Firewalls"][0]["FirewallName"], "test-3");
    send(
        "ListFirewalls",
        json!({"NextToken":first["NextToken"]}),
        400,
    );
}

#[cfg(feature = "all-services")]
#[test]
fn stored_flink_metadata_and_history() {
    let db = store::testing::db();
    let mut send = inventory_dispatch(
        &db,
        crate::load("kinesisanalyticsv2")
            .unwrap()
            .with_service_checks(),
        "KinesisAnalytics_20180523",
    );
    let arn = "arn:aws:kinesisanalytics:us-east-1:000000000000:application/demo";
    let many: Vec<_> = (0..51)
        .map(|i| json!({"Key":format!("item{i}"),"Value":"v"}))
        .collect();
    let err = send("TagResource", json!({"ResourceARN":arn,"Tags":many}), 400);
    assert_eq!(err["__type"], "TooManyTagsException");
    db.execute("INSERT INTO aws_flink_applications VALUES(?,'us-east-1','demo',NULL,'FLINK-1_18',NULL,2,1234,'{}',1)",[arn]).unwrap();
    for (id, runtime) in [(1, "FLINK-1_15"), (2, "FLINK-1_18")] {
        db.execute("INSERT INTO aws_flink_versions VALUES(?,?,'arn:aws:iam::000000000000:role/demo',1234,?,NULL)",rusqlite::params![arn,id,runtime]).unwrap();
    }
    let id = "12345678-1234-1234-1234-123456789012";
    db.execute(
        "INSERT INTO aws_flink_failed_starts VALUES(?,1,?,2000,'sample')",
        [arn, id],
    )
    .unwrap();
    let app = json!({"ApplicationName":"demo"});
    db.execute(
        "UPDATE aws_flink_versions SET code='{}' WHERE version=2",
        [],
    )
    .unwrap();
    send(
        "DeleteApplication",
        json!({"ApplicationName":"demo","CreateTimestamp":1}),
        500,
    );
    db.execute(
        "UPDATE aws_flink_versions SET code=NULL WHERE version=2",
        [],
    )
    .unwrap();
    assert_eq!(
        send("DescribeApplication", app.clone(), 200)["ApplicationDetail"]["ApplicationVersionId"],
        2
    );
    assert_eq!(
        send(
            "DescribeApplicationVersion",
            json!({"ApplicationName":"demo","ApplicationVersionId":1}),
            200
        )["ApplicationVersionDetail"]["RuntimeEnvironment"],
        "FLINK-1_15"
    );
    let first = send(
        "ListApplicationVersions",
        json!({"ApplicationName":"demo","Limit":1}),
        200,
    );
    assert_eq!(
        send(
            "ListApplicationVersions",
            json!({"ApplicationName":"demo","NextToken":first["NextToken"]}),
            200
        )["ApplicationVersionSummaries"][0]["ApplicationVersionId"],
        2
    );
    assert_eq!(
        send("ListApplicationOperations", app.clone(), 200)["ApplicationOperationInfoList"][0]["OperationId"],
        id
    );
    assert_eq!(
        send(
            "DescribeApplicationOperation",
            json!({"ApplicationName":"demo","OperationId":id}),
            200
        )["ApplicationOperationInfoDetails"]["OperationFailureDetails"]["ErrorInfo"]["ErrorString"],
        "sample"
    );
    send(
        "TagResource",
        json!({"ResourceARN":arn,"Tags":[{"Key":"team","Value":"blue"}]}),
        200,
    );
    assert_eq!(
        send("ListTagsForResource", json!({"ResourceARN":arn}), 200)["Tags"][0]["Value"],
        "blue"
    );
    send(
        "UntagResource",
        json!({"ResourceARN":arn,"TagKeys":["team"]}),
        200,
    );
    assert_eq!(
        send("ListTagsForResource", json!({"ResourceARN":arn}), 200)["Tags"],
        json!([])
    );
    send(
        "DeleteApplication",
        json!({"ApplicationName":"demo","CreateTimestamp":2}),
        400,
    );
    send(
        "DeleteApplication",
        json!({"ApplicationName":"demo","CreateTimestamp":1}),
        200,
    );
    send("DescribeApplication", app, 400);
}

#[cfg(any(feature = "all-services", feature = "service-appstream"))]
#[test]
fn appstream_deletes_only_unassociated_metadata() {
    let db = store::testing::db();
    let service = crate::load("appstream").unwrap().with_service_checks();
    let mut send = inventory_dispatch(&db, service, "PhotonAdminProxyService");
    let stack = json!({"Name":"desk"});
    assert_eq!(send("DescribeStacks", json!({}), 200)["Stacks"], json!([]));
    send("CreateStack", stack.clone(), 200);
    send(
        "UpdateStack",
        json!({"Name":"desk","Description":"local"}),
        200,
    );
    assert_eq!(
        send("DescribeStacks", json!({}), 200)["Stacks"][0]["Description"],
        "local"
    );
    send("DeleteStack", stack.clone(), 200);
    assert_eq!(send("DescribeStacks", json!({}), 200)["Stacks"], json!([]));
    assert_eq!(
        send("DeleteStack", stack.clone(), 400)["__type"],
        "ResourceNotFoundException"
    );
    let created = send("CreateStack", stack.clone(), 200);

    // Fleet creation is outside this path. Seed a stopped fleet and its link.
    let arn = "arn:aws:appstream:us-east-1:000000000000:fleet/pool";
    let doc = json!({"Name":"pool","Arn":arn,"FleetType":"ELASTIC","State":"STOPPED","InstanceType":"stream.standard.small","ComputeCapacityStatus":{"Desired":0,"Running":0,"InUse":0,"Available":0}});
    db.execute("INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation)
        VALUES('appstream','us-east-1','fleet','','pool','pool',?,?,'{}',50,1)", [arn,&doc.to_string()]).unwrap();
    db.execute(
        "INSERT INTO aws_appstream_fleet_stacks(fleet,stack) VALUES(?,?)",
        [arn, created["Stack"]["Arn"].as_str().unwrap()],
    )
    .unwrap();
    let fleet = json!({"Name":"pool"});
    for (op, input) in [
        ("DeleteFleet", fleet.clone()),
        ("DeleteStack", stack.clone()),
    ] {
        assert_eq!(send(op, input, 400)["__type"], "ResourceInUseException");
    }
    assert_eq!(
        send("DescribeFleets", json!({}), 200)["Fleets"][0]["State"],
        "STOPPED"
    );
    assert_eq!(
        db.execute(
            "DELETE FROM aws_appstream_fleet_stacks WHERE fleet=?",
            [arn]
        )
        .unwrap(),
        1
    );
    let mut occupied = doc.clone();
    occupied["ComputeCapacityStatus"]["InUse"] = json!(1);
    let replace = |value: &Value| {
        db.execute(
            "UPDATE aws_catalog_resources SET document=? WHERE arn=?",
            [&value.to_string(), arn],
        )
        .unwrap()
    };
    assert_eq!(replace(&occupied), 1);
    send("DeleteFleet", fleet.clone(), 501);
    assert_eq!(replace(&doc), 1);
    send("DeleteFleet", fleet.clone(), 200);
    assert_eq!(
        send("DeleteFleet", fleet, 400)["__type"],
        "ResourceNotFoundException"
    );
    assert_eq!(send("DescribeFleets", json!({}), 200)["Fleets"], json!([]));
    send("DeleteStack", stack, 200);
}

#[cfg(any(feature = "all-services", feature = "service-savingsplans"))]
#[test]
fn existing_plan_tags_do_not_change_plan_state() {
    let db = store::testing::db();
    let id = "11111111-1111-4111-8111-111111111111";
    db.execute("INSERT INTO aws_sp_plans(id,offering,commitment,upfront,recurring,start_ms,end_ms,status,tags)
        VALUES(?,'{}','','','',0,0,'queued-deleted','{}')",[id]).unwrap();
    let arn = format!("arn:aws:savingsplans::000000000000:savingsplan/{id}");
    let mut send = rest("savingsplans", &db);
    let key = json!({"resourceArn":arn});
    send(
        "POST",
        "/TagResource",
        json!({"resourceArn":arn,"tags":{"team":"blue"}}),
        200,
    );
    assert_eq!(
        send("POST", "/ListTagsForResource", key.clone(), 200)["tags"],
        json!({"team":"blue"})
    );
    send(
        "POST",
        "/UntagResource",
        json!({"resourceArn":arn,"tagKeys":["team"]}),
        200,
    );
    assert_eq!(
        send("POST", "/ListTagsForResource", key, 200)["tags"],
        json!({})
    );
    assert_eq!(
        db.query_row("SELECT status FROM aws_sp_plans", [], |r| r
            .get::<_, String>(0))
            .unwrap(),
        "queued-deleted"
    );
    let service = crate::load("savingsplans").unwrap().with_service_checks();
    for name in [
        "CreateSavingsPlan",
        "ReturnSavingsPlan",
        "DeleteQueuedSavingsPlan",
    ] {
        assert!(!supported(&service, name));
    }
}

#[cfg(any(feature = "all-services", feature = "service-appstream"))]
#[test]
fn appstream_updates_stored_fleet_descriptions() {
    let db = store::testing::db();
    let service = crate::load("appstream").unwrap().with_service_checks();
    let mut send = inventory_dispatch(&db, service, "PhotonAdminProxyService");
    let op = "UpdateFleet";
    let change = json!({"Name":"studio","DisplayName":"Desk","Description":"first"});
    assert_eq!(
        send(op, change.clone(), 400)["__type"],
        "ResourceNotFoundException"
    );

    // Independent fixture for an existing Elastic fleet. No create or start.
    let arn = "arn:aws:appstream:us-east-1:000000000000:fleet/studio";
    let mut fleet = json!({
        "Name":"studio", "Arn":arn, "FleetType":"ELASTIC", "State":"STOPPED",
        "InstanceType":"stream.standard.small", "Platform":"AMAZON_LINUX2",
        "MaxConcurrentSessions":2, "VpcConfig":{"SubnetIds":["local-a","local-b"]},
        "ComputeCapacityStatus":{"Desired":0,"Running":0,"InUse":0,"Available":0}
    });
    db.execute("INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation)
        VALUES('appstream','us-east-1','fleet','','studio','studio',?,?,'{}',20,1)", [arn,&fleet.to_string()]).unwrap();
    let missing_platform = json!({"Name":"incomplete","FleetType":"ELASTIC","State":"STOPPED",
        "InstanceType":"stream.standard.small","ComputeCapacityStatus":fleet["ComputeCapacityStatus"]});
    db.execute("INSERT INTO aws_catalog_resources VALUES('appstream','us-east-1','fleet','','incomplete','incomplete',?,?,'{}',21,1)",
        [arn.replace("/studio","/incomplete"),missing_platform.to_string()]).unwrap();
    let error = send(
        op,
        json!({"Name":"incomplete","DisplayName":"rejected"}),
        400,
    );
    assert_eq!(error["__type"], "InvalidParameterCombinationException");
    assert_eq!(
        error["Message"],
        "Elastic fleets need Platform WINDOWS_SERVER_2019 or AMAZON_LINUX2."
    );
    assert!(
        send("DescribeFleets", json!({"Names":["incomplete"]}), 200)["Fleets"][0]
            .get("DisplayName")
            .is_none()
    );
    fleet["DisplayName"] = json!("Desk");
    fleet["Description"] = json!("first");
    assert_eq!(send(op, change, 200)["Fleet"], fleet);
    fleet["Description"] = json!("second");
    assert_eq!(
        send(op, json!({"Name":"studio","Description":"second"}), 200)["Fleet"],
        fleet
    );
    send(
        op,
        json!({"Name":"studio","DisplayName":"ignored","InstanceType":"stream.standard.large"}),
        501,
    );
    assert_eq!(
        send("DescribeFleets", json!({"Names":["studio"]}), 200)["Fleets"],
        json!([fleet])
    );
    send("DeleteFleet", json!({"Name":"studio"}), 200);
}

#[cfg(any(feature = "all-services", feature = "service-managedblockchain"))]
#[test]
fn fabric_labels_leave_network_metadata_unchanged() {
    let db = store::testing::db();
    db.execute("INSERT INTO aws_mb_networks(region,id,seq,name,framework_version,edition,voting,tags,created_ms) VALUES('us-east-1','n-demo',1,'sample','2.2','STARTER','{}','{}',1234)",[]).unwrap();
    let mut send = rest("managedblockchain", &db);
    let path = "/tags/arn%3Aaws%3Amanagedblockchain%3Aus-east-1%3A%3Anetworks%2Fn-demo";
    send("POST", path, json!({"Tags":{"team":"blue"}}), 200);
    assert_eq!(send("GET", path, Value::Null, 200)["Tags"]["team"], "blue");
    send("DELETE", &format!("{path}?tagKeys=team"), Value::Null, 200);
    assert_eq!(send("GET", path, Value::Null, 200)["Tags"], json!({}));
    let full = (0..50)
        .map(|i| (format!("label{i}"), "v"))
        .collect::<std::collections::BTreeMap<_, _>>();
    send("POST", path, json!({"Tags":full}), 200);
    send(
        "POST",
        path,
        json!({"Tags":{"extra":"v","label0":"changed"}}),
        400,
    );
    assert_eq!(send("GET", path, Value::Null, 200)["Tags"], json!(full));
    assert_eq!(
        db.query_row("SELECT name FROM aws_mb_networks", [], |r| r
            .get::<_, String>(0))
            .unwrap(),
        "sample"
    );
}

#[cfg(any(feature = "all-services", feature = "service-controltower"))]
#[test]
fn control_labels_do_not_change_governance() {
    let db = store::testing::db();
    let arn = "arn:aws:controltower:us-east-1:000000000000:enabledcontrol/AAAAAAAAAAAAAAAA";
    db.execute("INSERT INTO aws_ct_enabled_controls VALUES(?,'us-east-1',1,'sample','local','[]','[]','unchanged')",[arn]).unwrap();
    let mut send = rest("controltower", &db);
    let path = "/tags/arn%3Aaws%3Acontroltower%3Aus-east-1%3A000000000000%3Aenabledcontrol%2FAAAAAAAAAAAAAAAA";
    send("POST", path, json!({"tags":{"team":"red"}}), 204);
    assert_eq!(send("GET", path, Value::Null, 200)["tags"]["team"], "red");
    send("DELETE", &format!("{path}?tagKeys=team"), Value::Null, 204);
    assert_eq!(send("GET", path, Value::Null, 200)["tags"], json!({}));
    for i in 0..200 {
        db.execute(
            "INSERT INTO aws_ct_tags(arn,key,value) VALUES(?,?,'v')",
            rusqlite::params![arn, format!("label{i}")],
        )
        .unwrap();
    }
    send(
        "POST",
        path,
        json!({"tags":{"extra":"v","label0":"changed"}}),
        400,
    );
    let saved = send("GET", path, Value::Null, 200);
    assert_eq!(saved["tags"]["label0"], "v");
    assert_eq!(saved["tags"].as_object().unwrap().len(), 200);
    assert_eq!(
        db.query_row(
            "SELECT last_operation FROM aws_ct_enabled_controls",
            [],
            |r| r.get::<_, String>(0)
        )
        .unwrap(),
        "unchanged"
    );
}

#[cfg(any(feature = "all-services", feature = "service-nova-act"))]
#[test]
fn saved_definition_lifecycle() {
    let mut send = metadata_requests("nova-act");
    let path = "/workflow-definitions";
    let item = "/workflow-definitions/demo";
    assert_eq!(
        send(
            "PUT",
            path,
            json!({"name":"demo","description":"local"}),
            201
        ),
        json!({"status":"ACTIVE"})
    );
    let detail = send("GET", item, Value::Null, 200);
    assert_eq!(detail["description"], "local");
    assert_eq!(
        detail["arn"],
        "arn:aws:nova-act:us-east-1:000000000000:workflow-definition/demo"
    );
    let conflict = send("PUT", path, json!({"name":"demo"}), 409);
    assert_eq!(conflict["resourceId"], "demo", "{conflict}");
    assert_eq!(conflict["resourceType"], "workflowDefinition");
    assert_eq!(
        send("POST", path, json!({"sortOrder":"Ascending"}), 200)["workflowDefinitionSummaries"][0]
            ["workflowDefinitionName"],
        "demo"
    );
    assert_eq!(
        send("DELETE", item, Value::Null, 202),
        json!({"status":"DELETING"})
    );
    send("GET", item, Value::Null, 404);
}

#[cfg(any(feature = "all-services", feature = "service-workspaces-web"))]
#[test]
fn saved_portal_lifecycle() {
    let mut send = metadata_requests("workspaces-web");
    let reply = send("POST", "/portals", json!({"displayName":"Example"}), 200);
    let arn = reply["portalArn"].as_str().unwrap();
    let path = format!("/portals/{arn}");
    let tags = format!("/tags/{arn}");
    send("PUT", &path, json!({"displayName":"Sample"}), 200);
    assert_eq!(
        send("GET", &path, Value::Null, 200)["portal"]["displayName"],
        "Sample"
    );
    let labels = json!({"tags":[{"Key":"label","Value":"Sample"}]});
    send(
        "POST",
        &tags,
        json!({"tags":labels["tags"],"clientToken":"12345678-1234-1234-1234-123456789abc"}),
        200,
    );
    send(
        "POST",
        &tags,
        json!({"tags":[{"Key":"AwS:test","Value":"Test"}]}),
        400,
    );
    assert_eq!(send("GET", &tags, Value::Null, 200), labels);
    send("DELETE", &path, Value::Null, 200);
    send("GET", &path, Value::Null, 404);
    send("DELETE", &path, Value::Null, 200);
}

#[cfg(feature = "all-services")]
#[test]
fn saved_metadata_preserves_linked_records() {
    let definition = "arn:aws:nova-act:us-east-1:000000000000:workflow-definition/demo";
    let db = stored_inventory(
        "nova-act",
        &[
            (
                "workflowDefinition",
                "demo",
                "",
                json!({"arn":definition,"name":"demo","status":"ACTIVE"}),
            ),
            (
                "workflowRun",
                "child",
                "demo",
                json!({"arn":format!("{definition}/workflow-run/child")}),
            ),
        ],
    );
    let mut send = with_metadata("nova-act", db);
    let item = "/workflow-definitions/demo";
    send("DELETE", item, Value::Null, 501);
    assert_eq!(send("GET", item, Value::Null, 200)["status"], "ACTIVE");
    let portal =
        "arn:aws:workspaces-web:us-east-1:000000000000:portal/12345678-1234-1234-1234-123456789abc";
    let db = stored_inventory(
        "workspaces-web",
        &[(
            "portal",
            "12345678-1234-1234-1234-123456789abc",
            "",
            json!({"arn":portal,"portalArn":portal,"displayName":"Sample","userSettingsArn":"arn:aws:workspaces-web:us-east-1:000000000000:userSettings/12345678-1234-1234-1234-123456789abc"}),
        )],
    );
    let mut send = with_metadata("workspaces-web", db);
    let item = format!("/portals/{portal}");
    send("DELETE", &item, Value::Null, 501);
    assert_eq!(
        send("GET", &item, Value::Null, 200)["portal"]["displayName"],
        "Sample"
    );
}
#[cfg(any(feature = "all-services", feature = "service-application-autoscaling"))]
mod app_scaling;
#[cfg(any(feature = "all-services", feature = "service-iotsitewise"))]
mod sitewise;
