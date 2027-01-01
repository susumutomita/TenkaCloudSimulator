use rusqlite::{Connection, params};
use serde_json::{Value, json};
use tenka_sim_catalog_compute::autoscaling::{group, launch};

const REGION: &str = "us-east-1";
/// Give the removal its own transaction, as the catalog does.
fn delete(
    db: &mut Connection,
    region: &str,
    name: &str,
    seq: i64,
    arn: &str,
) -> Result<(), group::Error> {
    let tx = db.transaction()?;
    group::delete_authorized(&tx, region, name, seq, arn)?;
    Ok(tx.commit()?)
}
fn input() -> Value {
    json!({"AutoScalingGroupName":"demo","LaunchConfigurationName":"web","MinSize":1,"MaxSize":10,"PlacementGroup":"pg","DefaultInstanceWarmup":30,"MaxInstanceLifetime":86400})
}

#[test]
fn launch_validation_and_list_bounds() {
    let launch = json!({"LaunchConfigurationName":"web","ImageId":"ami-0123456789abcdef0","InstanceType":"t3.micro"});
    launch::check_create(&launch).unwrap();
    for (key, value) in [
        ("InstanceId", json!("instance")),
        ("PlacementTenancy", json!("host")),
        ("SpotPrice", json!("1e3")),
        ("UserData", json!("invalid")),
        ("BlockDeviceMappings", json!([{"VirtualName":"disk"}])),
    ] {
        let mut v = launch.clone();
        v[key] = value;
        assert!(matches!(
            launch::check_create(&v),
            Err(launch::Error::InvalidParameterValue(_))
        ));
    }
    let mut price = launch.clone();
    price["SpotPrice"] = json!("0.0001");
    assert_eq!(
        launch::check_create(&price),
        Err(launch::Error::InvalidParameterValue(
            "SpotPrice must be a number of at least 0.001.".into()
        ))
    );
    for (kind, size, iops, ok) in [
        ("gp3", 1, 3000, true),
        ("gp3", 16384, 16001, false),
        ("io1", 4, 100, true),
        ("io1", 3, 100, false),
        ("gp2", 1, 100, false),
    ] {
        let mut v = launch.clone();
        v["BlockDeviceMappings"] =
            json!([{"DeviceName":"disk","Ebs":{"VolumeType":kind,"VolumeSize":size,"Iops":iops}}]);
        assert_eq!(launch::check_create(&v).is_ok(), ok);
    }
    let mut request = json!({});
    launch::check_describe(&mut request).unwrap();
    assert_eq!(request["MaxRecords"], 50);
    for mut invalid in [
        json!({"MaxRecords":101}),
        json!({"LaunchConfigurationNames":vec!["a";51]}),
    ] {
        assert!(launch::check_describe(&mut invalid).is_err());
    }
}

// Query harness snapshot after each Go operation, main f3f4e8cb.
// UUID and CreatedTime come from Go. Compare every persisted document member.
#[test]
fn go_group_transitions_across_reopen() {
    let cases: Vec<(String, i64, Value, i64)> = include_str!("autoscaling_config.jsonl")
        .lines()
        .map(|line| serde_json::from_str(line).unwrap())
        .collect();
    assert_eq!(cases.len(), 7);
    let file = tempfile::NamedTempFile::new().unwrap();
    let db = Connection::open(file.path()).unwrap();
    db.execute_batch(include_str!("../../../generated/schema/default.sql"))
        .unwrap();
    let arn = cases[0].2["AutoScalingGroupARN"].as_str().unwrap();
    let doc = group::create(&input(), arn, "2026-11-06T12:00:00.123Z").unwrap();
    assert_eq!(doc, cases[0].2);
    db.execute("INSERT INTO aws_catalog_resources VALUES('autoscaling',?,'autoScalingGroup','','id','demo',?,?,'{}',1,1)",params![REGION,arn,doc.to_string()]).unwrap();
    drop(db);
    for (index, (op, now, expected, generation)) in cases.iter().enumerate().skip(1) {
        let mut db = Connection::open(file.path()).unwrap();
        let tx = db.transaction().unwrap();
        let read = || {
            tx.query_row(
                "SELECT document,generation FROM aws_catalog_resources WHERE arn=?",
                [arn],
                |r| Ok((r.get::<_, String>(0)?, r.get::<_, i64>(1)?)),
            )
            .unwrap()
        };
        let (text, before) = read();
        let current: Value = serde_json::from_str(&text).unwrap();
        let next = match (op.as_str(), index) {
            ("DescribeAutoScalingGroups", _) => {
                let listed = group::describe(&current, true).unwrap();
                assert!(listed.get("CooldownUntil").is_none());
                assert_eq!(listed["Instances"], json!([]));
                None
            }
            ("DeleteLaunchConfiguration", _) => {
                assert_eq!(launch::check_delete(&tx,REGION,"web"),Err(launch::Error::ResourceInUseFault("Cannot delete launch configuration web because it is attached to AutoScalingGroup demo.".into())));
                launch::check_delete(&tx, "us-west-2", "web").unwrap();
                None
            }
            ("UpdateAutoScalingGroup", 3) => {
                let settings = json!({
                    "MinSize":3,"DefaultCooldown":60,"DefaultInstanceWarmup":-1,
                    "PlacementGroup":"","MaxInstanceLifetime":0
                });
                Some(group::update(&current, &settings, *now).unwrap())
            }
            ("UpdateAutoScalingGroup", 4) => {
                assert_eq!(group::update(&current,&json!({"DesiredCapacity":25}),*now),Err(group::Error::Validation("DesiredCapacity must be greater than or equal to MinSize and less than or equal to MaxSize.".into())));
                None
            }
            ("SetDesiredCapacity", 5) => {
                assert_eq!(
                    group::set_desired(&current, 4, true, *now),
                    Err(group::Error::Cooling {
                        group: "demo".into(),
                        until_ms: now + 60000
                    })
                );
                assert!(
                    group::set_desired(&current, 4, true, now + 60000)
                        .unwrap()
                        .is_some()
                );
                None
            }
            ("SetDesiredCapacity", 6) => group::set_desired(&current, 4, false, *now).unwrap(),
            _ => panic!("unexpected Go fixture operation"),
        };
        if let Some(new) = next {
            assert_eq!(tx.execute("UPDATE aws_catalog_resources SET document=?,generation=generation+1 WHERE arn=? AND generation=?",params![new.to_string(),arn,before]).unwrap(),1);
        }
        let (text, after) = read();
        assert_eq!(after, *generation);
        assert_eq!(serde_json::from_str::<Value>(&text).unwrap(), *expected);
        tx.commit().unwrap();
    }
    let mut db = Connection::open(file.path()).unwrap();
    db.execute("INSERT INTO aws_catalog_resources VALUES('autoscaling',?,'scalingPolicy','id','p','policy','local-policy','{}','{}',2,1)",[REGION]).unwrap();
    assert!(matches!(
        delete(&mut db, REGION, "demo", 99, arn),
        Err(group::Error::Validation(_))
    ));
    db.execute_batch(
        "CREATE TEMP TRIGGER hold_group BEFORE DELETE ON aws_catalog_resources
        WHEN OLD.kind='autoScalingGroup' BEGIN SELECT RAISE(IGNORE); END;",
    )
    .unwrap();
    assert_eq!(
        delete(&mut db, REGION, "demo", 1, arn),
        Err(group::Error::Conflict)
    );
    drop(db);
    let mut db = Connection::open(file.path()).unwrap();
    assert_eq!(
        db.query_row("SELECT count(*) FROM aws_catalog_resources", [], |r| r
            .get::<_, i64>(0))
            .unwrap(),
        2
    );
    delete(&mut db, REGION, "demo", 1, arn).unwrap();
    let tx = db.transaction().unwrap();
    launch::check_delete(&tx, REGION, "web").unwrap();
    tx.commit().unwrap();
    drop(db);
    let db = Connection::open(file.path()).unwrap();
    assert_eq!(
        db.query_row("SELECT count(*) FROM aws_catalog_resources", [], |r| r
            .get::<_, i64>(0))
            .unwrap(),
        0
    );
}

#[test]
fn tags_noop_and_invalid_settings() {
    let mut v = input();
    v["Tags"] = json!([{"Key":"stage","Value":"test"}]);
    let group = group::create(&v, "arn", "time").unwrap();
    assert_eq!(
        group["Tags"][0],
        json!({"ResourceId":"demo","ResourceType":"auto-scaling-group","Key":"stage","Value":"test"})
    );
    assert_eq!(group::set_desired(&group, 1, false, 10), Ok(None));
    assert_eq!(
        group::update(&group, &json!({"MinSize":5}), 0).unwrap()["DesiredCapacity"],
        5
    );
    for change in [
        json!({"LaunchTemplate":{}}),
        json!({"MaxSize":0}),
        json!({"DefaultCooldown":-1}),
        json!({"TerminationPolicies":["Other"]}),
        json!({"MaxInstanceLifetime":123}),
    ] {
        assert!(group::update(&group, &change, 0).is_err());
    }
    v["Tags"] = json!([{"Key":"AWS:demo"}]);
    assert!(group::create(&v, "arn", "time").is_err());
    let mut broken = group;
    broken["DesiredCapacity"] = json!(20);
    assert_eq!(group::describe(&broken, false), Err(group::Error::Corrupt));
}

fn allow_list(action: &str, target: &str) -> bool {
    action == "autoscaling:DescribeAutoScalingGroups" && target == "*"
}

#[test]
fn go_filtered_page_token_survives_reopen_and_page_size_change() {
    use group::list::groups;
    let file = tempfile::NamedTempFile::new().unwrap();
    let db = Connection::open(file.path()).unwrap();
    db.execute_batch(include_str!("../../../generated/schema/default.sql"))
        .unwrap();
    let request = json!({"MaxRecords":1,"IncludeInstances":false,"Filters":[{"Name":"tag:color","Values":["green"]}]});
    assert_eq!(
        groups(&db, REGION, &request, |_, _| false),
        Err(group::Error::Denied)
    );
    assert_eq!(
        groups(&db, REGION, &request, allow_list).unwrap(),
        json!({"AutoScalingGroups":[]})
    );
    for (i, color) in ["green", "blue", "green"].iter().enumerate() {
        let name = format!("group{i}");
        let arn = format!(
            "arn:aws:autoscaling:us-east-1:000000000000:autoScalingGroup:{i}:autoScalingGroupName/{name}"
        );
        let doc=group::create(&json!({"AutoScalingGroupName":name,"LaunchConfigurationName":"web","MinSize":1,"MaxSize":10,"Tags":[{"Key":"color","Value":color}]}),&arn,"2026-11-06T12:00:00.123Z").unwrap();
        db.execute("INSERT INTO aws_catalog_resources VALUES('autoscaling',?,'autoScalingGroup','',?,?,?,?,?,?,1)",
            params![REGION,i.to_string(),name,arn,doc.to_string(),json!({"color":color}).to_string(),i as i64+2]).unwrap();
    }
    let first = groups(&db, REGION, &request, allow_list).unwrap();
    assert_eq!(
        first["AutoScalingGroups"][0]["AutoScalingGroupName"],
        "group0"
    );
    assert!(first["AutoScalingGroups"][0].get("Instances").is_none());
    // Exact NextToken from the Go Query harness. The launch configuration used seq=1.
    assert_eq!(
        first["NextToken"],
        "NDc5ZTMxYjFiZDczY2E3MzMwMDNhYzI2NjQxNGIzNmY6Mg"
    );
    drop(db);
    let db = Connection::open(file.path()).unwrap();
    let mut next = request;
    next["NextToken"] = first["NextToken"].clone();
    next["MaxRecords"] = json!(2);
    let second = groups(&db, REGION, &next, allow_list).unwrap();
    assert_eq!(second["AutoScalingGroups"].as_array().unwrap().len(), 1);
    assert_eq!(
        second["AutoScalingGroups"][0]["AutoScalingGroupName"],
        "group2"
    );
    assert!(second.get("NextToken").is_none());
    assert_eq!(
        groups(&db, "us-west-2", &next, allow_list),
        Err(group::Error::InvalidNextToken)
    );
    next["Filters"][0]["Values"] = json!(["blue"]);
    assert_eq!(
        groups(&db, REGION, &next, allow_list),
        Err(group::Error::InvalidNextToken)
    );
    let combined = json!({"AutoScalingGroupNames":["group0","group1"],"Filters":[{"Name":"tag-key","Values":["stage","color"]},{"Name":"tag-value","Values":["blue"]}]});
    let page = groups(&db, REGION, &combined, allow_list).unwrap();
    assert_eq!(page["AutoScalingGroups"].as_array().unwrap().len(), 1);
    assert_eq!(
        page["AutoScalingGroups"][0]["AutoScalingGroupName"],
        "group1"
    );
    assert_eq!(page["AutoScalingGroups"][0]["Instances"], json!([]));
    for invalid in [
        json!({"Filters":[{"Name":"tag:","Values":["demo"]}]}),
        json!({"Filters":[{"Name":"tag-value","Values":[]}]}),
        json!({"MaxRecords":1,"AutoScalingGroupNames":["group0","group1"]}),
    ] {
        assert!(matches!(
            groups(&db, REGION, &invalid, allow_list),
            Err(group::Error::Validation(_))
        ));
    }
}

#[test]
fn launch_reference_follows_the_current_transaction_and_region() {
    let mut db = Connection::open_in_memory().unwrap();
    db.execute_batch(include_str!("../../../generated/schema/default.sql"))
        .unwrap();
    let tx = db.transaction().unwrap();
    tx.execute("INSERT INTO aws_catalog_resources VALUES('autoscaling',?,'launchConfiguration','','id','web','local-launch','{}','{}',1,1)",[REGION]).unwrap();
    group::require_launch(&tx, REGION, "web").unwrap();
    assert!(matches!(
        group::require_launch(&tx, "us-west-2", "web"),
        Err(group::Error::Validation(_))
    ));
    tx.rollback().unwrap();
    let tx = db.transaction().unwrap();
    assert_eq!(group::require_launch(&tx,REGION,"web"),Err(group::Error::Validation("Launch configuration name not found - no launch configuration named web exists in this Region.".into())));
    let bad = json!({"InstanceId":"i-local","LaunchTemplate":{}});
    assert_eq!(
        group::create(&bad, "arn", "time"),
        Err(group::Error::Validation(
            "LaunchTemplate is not supported by CreateAutoScalingGroup in the simulator.".into()
        ))
    );
}

// Go Query lifecycle on asgFixture: switch launch configuration, lower the
// maximum, wait one cooldown, repeat the desired size, then delete the group.
// Only the shared launch writer and generation-guarded catalog writer are
// represented by fixture SQL. Every step opens the database again.
#[test]
fn go_launch_switch_capacity_and_delete() {
    use group::{AuthorizedGroup, Change, Error};
    let mut lines = include_str!("autoscaling_lifecycle.jsonl").lines();
    let file = tempfile::NamedTempFile::new().unwrap();
    let db = Connection::open(file.path()).unwrap();
    db.execute_batch(include_str!("../../../generated/schema/default.sql"))
        .unwrap();
    for seq in 1..=2 {
        let doc: Value = serde_json::from_str(lines.next().unwrap()).unwrap();
        let name = doc["LaunchConfigurationName"].as_str().unwrap();
        let mut request = json!({"LaunchConfigurationName":name,"ImageId":doc["ImageId"],"InstanceType":doc["InstanceType"]});
        if name == "green" {
            for key in [
                "InstanceMonitoring",
                "SecurityGroups",
                "SpotPrice",
                "BlockDeviceMappings",
            ] {
                request[key] = doc[key].clone();
            }
        }
        launch::check_create(&request).unwrap();
        db.execute("INSERT INTO aws_catalog_resources VALUES('autoscaling',?,'launchConfiguration','',?,?,?,?,? ,?,1)",
            params![REGION,name,name,doc["LaunchConfigurationARN"].as_str().unwrap(),doc.to_string(),"{}",seq]).unwrap();
    }
    drop(db);
    let cases: Vec<(i64, String, u16, String, Value, i64)> = lines
        .map(|line| serde_json::from_str(line).unwrap())
        .collect();
    assert_eq!(cases.len(), 8);
    let arn = cases[0].4["AutoScalingGroupARN"].as_str().unwrap();
    let target = AuthorizedGroup {
        region: REGION,
        name: "demo",
        seq: 3,
        arn,
    };
    for (index, (now, op, status, code, expected, generation)) in cases.iter().enumerate() {
        let mut db = Connection::open(file.path()).unwrap();
        let mut result = (200, "");
        if op == "DeleteAutoScalingGroup" {
            delete(&mut db, REGION, "demo", 3, arn).unwrap();
        } else {
            let tx = db.transaction().unwrap();
            let persist = |tx: &rusqlite::Transaction<'_>, before: i64, new: Value| {
                let rows = tx.execute(
                    "UPDATE aws_catalog_resources SET document=?,generation=generation+1
                     WHERE arn=? AND seq=3 AND generation=?",
                    params![new.to_string(), arn, before],
                )?;
                if rows != 1 {
                    return Err(Error::Conflict);
                }
                Ok(())
            };
            match op.as_str() {
                "CreateAutoScalingGroup" => {
                    let input = json!({"AutoScalingGroupName":"demo","LaunchConfigurationName":"web","MinSize":1,"MaxSize":10,"DesiredCapacity":6,"DefaultCooldown":60});
                    group::require_launch(&tx, REGION, "web").unwrap();
                    let doc = group::create(&input, arn, "2026-11-06T12:00:00.123Z").unwrap();
                    tx.execute("INSERT INTO aws_catalog_resources VALUES('autoscaling',?,'autoScalingGroup','','local','demo',?,?,'{}',3,1)",params![REGION,arn,doc.to_string()]).unwrap();
                }
                "UpdateAutoScalingGroup" => {
                    let bad = json!({"LaunchConfigurationName":"absent","MaxSize":4});
                    assert!(matches!(
                        target.change(&tx, Change::Settings(&bad), *now, persist),
                        Err(Error::Validation(_))
                    ));
                    let change = json!({"LaunchConfigurationName":"green","MaxSize":4});
                    target
                        .change(&tx, Change::Settings(&change), *now, persist)
                        .unwrap();
                }
                "SetDesiredCapacity" => {
                    let change = Change::Desired {
                        capacity: 3,
                        honor_cooldown: index == 4,
                    };
                    target.change(&tx, change, *now, persist).unwrap();
                }
                "DeleteLaunchConfiguration" => {
                    let name = if index == 2 { "web" } else { "green" };
                    match launch::check_delete(&tx,REGION,name){
                        Ok(())=>assert_eq!(tx.execute("DELETE FROM aws_catalog_resources WHERE kind='launchConfiguration' AND name=?",[name]).unwrap(),1),
                        Err(launch::Error::ResourceInUseFault(_))=>result=(400,"ResourceInUse"),
                        Err(e)=>panic!("{e:?}"),
                    }
                }
                _ => panic!("unexpected step"),
            }
            tx.commit().unwrap();
        }
        assert_eq!(result, (*status, code.as_str()));
        drop(db);
        let db = Connection::open(file.path()).unwrap();
        let row = db.query_row(
            "SELECT document,generation FROM aws_catalog_resources WHERE arn=?",
            [arn],
            |r| Ok((r.get::<_, String>(0)?, r.get::<_, i64>(1)?)),
        );
        if expected.is_null() {
            assert!(matches!(row, Err(rusqlite::Error::QueryReturnedNoRows)));
        } else {
            let (doc, version) = row.unwrap();
            assert_eq!(serde_json::from_str::<Value>(&doc).unwrap(), *expected);
            assert_eq!(version, *generation);
        }
    }
    let db = Connection::open(file.path()).unwrap();
    assert_eq!(
        db.query_row("SELECT count(*) FROM aws_catalog_resources", [], |r| r
            .get::<_, i64>(0))
            .unwrap(),
        0
    );
}

#[test]
fn scaling_policies_across_reopen() {
    use group::policy;
    const ACCOUNT: &str = "000000000000";
    let file = tempfile::NamedTempFile::new().unwrap();
    let open = || Connection::open(file.path()).unwrap();
    let owner = group::AuthorizedGroup {
        region: REGION,
        name: "demo",
        seq: 1,
        arn: "local-group",
    };
    {
        let db = open();
        db.execute_batch(include_str!("../../../generated/schema/default.sql"))
            .unwrap();
        let mut settings = input();
        settings["DesiredCapacity"] = 5.into();
        let doc = group::create(&settings, owner.arn, "2026-11-06T12:00:00.123Z").unwrap();
        db.execute("INSERT INTO aws_catalog_resources VALUES('autoscaling',?,'autoScalingGroup','','id','demo',?,?,'{}',1,1)",params![REGION,owner.arn,doc.to_string()]).unwrap();
    }
    let put = |v: Value, id: &str, seq: i64| {
        let mut db = open();
        let tx = db.transaction().unwrap();
        let out=policy::check_put(&v).unwrap().apply(&tx,&owner,ACCOUNT,||id.to_owned(),|tx,w|{
            let rows=if let Some(g)=w.generation{
                tx.execute("UPDATE aws_catalog_resources SET document=?,generation=generation+1 WHERE arn=? AND generation=?",params![w.document.to_string(),w.arn,g])?
            }else{
                tx.execute("INSERT INTO aws_catalog_resources VALUES('autoscaling',?,'scalingPolicy',?,?,?,?,?,'{}',?,1)",params![REGION,w.parent,w.id,w.document["PolicyName"].as_str().unwrap(),w.arn,w.document.to_string(),seq])?
            };
            assert_eq!(rows,1);
            Ok(())
        }).unwrap();
        tx.commit().unwrap();
        out["PolicyARN"].clone()
    };
    let execute = |v: Value, now: i64| -> Result<(), group::Error> {
        let mut db = open();
        let op = policy::authorize_execute(&db, REGION, ACCOUNT, &v, |arn| arn == owner.arn)?;
        let tx = db.transaction()?;
        op.apply(&tx,now,|tx,arn,g,doc|{
            assert_eq!(tx.execute("UPDATE aws_catalog_resources SET document=?,generation=generation+1 WHERE arn=? AND generation=?",params![doc.to_string(),arn,g])?,1);
            Ok(())
        })?;
        tx.commit()?;
        Ok(())
    };
    let snapshot = || {
        open().query_row("SELECT generation,json_extract(document,'$.DesiredCapacity'),json_extract(document,'$.CooldownUntil') FROM aws_catalog_resources WHERE arn='local-group'",[],|r|Ok((r.get::<_,i64>(0)?,r.get::<_,i64>(1)?,r.get::<_,i64>(2)?))).unwrap()
    };
    let simple = json!({"AutoScalingGroupName":"demo","PolicyName":"grow","AdjustmentType":"PercentChangeInCapacity","MinAdjustmentMagnitude":2,"ScalingAdjustment":10,"Cooldown":30});
    let arn = put(simple.clone(), "p", 2);
    assert_eq!(
        arn,
        "arn:aws:autoscaling:us-east-1:000000000000:scalingPolicy:p:autoScalingGroupName/demo:policyName/grow"
    );
    let step = json!({"AutoScalingGroupName":"demo","PolicyName":"steps","PolicyType":"StepScaling","AdjustmentType":"ChangeInCapacity","StepAdjustments":[{"MetricIntervalLowerBound":10,"ScalingAdjustment":4},{"MetricIntervalLowerBound":0,"MetricIntervalUpperBound":10,"ScalingAdjustment":1}]});
    let mut gap = step.clone();
    gap["StepAdjustments"][0]["MetricIntervalLowerBound"] = 11.into();
    assert!(matches!(
        policy::check_put(&gap),
        Err(group::Error::Validation(_))
    ));
    put(step, "s", 3);
    let first = policy::describe(&open(), REGION, &json!({"MaxRecords":1}), |a, r| {
        a == "autoscaling:DescribePolicies" && r == "*"
    })
    .unwrap();
    assert_eq!(first["ScalingPolicies"][0]["PolicyARN"], arn);
    let page = json!({"NextToken":first["NextToken"]});
    let second = policy::describe(&open(), REGION, &page, |_, _| true).unwrap();
    assert_eq!(
        second["ScalingPolicies"][0]["MetricAggregationType"],
        "Average"
    );
    assert_eq!(
        policy::describe(&open(), "us-west-1", &page, |_, _| true),
        Err(group::Error::InvalidNextToken)
    );
    execute(json!({"PolicyName":arn}), 1000).unwrap();
    assert_eq!(snapshot(), (2, 7, 31000));
    assert!(matches!(
        execute(json!({"PolicyName":"grow","HonorCooldown":true}), 30999),
        Err(group::Error::Cooling { .. })
    ));
    let run = json!({"PolicyName":"steps","MetricValue":15,"BreachThreshold":5});
    execute(run.clone(), 2000).unwrap();
    execute(run, 3000).unwrap();
    assert_eq!(snapshot(), (3, 10, 302000));
    let arg = json!({"PolicyName":"grow"});
    let stale =
        policy::authorize_delete(&open(), REGION, ACCOUNT, &arg, |a| a == owner.arn).unwrap();
    assert_eq!(
        put(
            json!({"AutoScalingGroupName":"demo","PolicyName":"grow","AdjustmentType":"ExactCapacity","ScalingAdjustment":4,"Enabled":false}),
            "unused",
            4
        ),
        arn
    );
    assert!(matches!(
        execute(arg.clone(), 4000),
        Err(group::Error::Validation(_))
    ));
    assert_eq!(snapshot(), (3, 10, 302000));
    let mut db = open();
    let tx = db.transaction().unwrap();
    policy::authorize_delete(&tx, REGION, ACCOUNT, &arg, |a| a == owner.arn)
        .unwrap()
        .apply(&tx)
        .unwrap();
    tx.commit().unwrap();
    assert!(matches!(
        policy::authorize_delete(&open(), REGION, ACCOUNT, &arg, |_| false),
        Err(group::Error::Denied)
    ));
    put(simple, "p", 5);
    let tx = db.transaction().unwrap();
    assert!(matches!(stale.apply(&tx), Err(group::Error::Validation(_))));
    tx.rollback().unwrap();
    assert_eq!(
        policy::describe(&open(), REGION, &json!({}), |_, _| true).unwrap()["ScalingPolicies"]
            .as_array()
            .unwrap()
            .len(),
        2
    );
    delete(&mut db, REGION, "demo", 1, owner.arn).unwrap();
    assert_eq!(
        policy::describe(&open(), REGION, &json!({}), |_, _| true).unwrap()["ScalingPolicies"],
        json!([])
    );
}

#[test]
fn group_quota_and_tagged_listing_after_reopen() {
    use group::{Error, create_authorized, list::groups};
    let file = tempfile::NamedTempFile::new().unwrap();
    let mut db = Connection::open(file.path()).unwrap();
    db.execute_batch(include_str!("../../../generated/schema/default.sql"))
        .unwrap();
    let tx = db.transaction().unwrap();
    let other = "ap-northeast-1";
    for region in [REGION, other] {
        tx.execute("INSERT INTO aws_catalog_resources VALUES('autoscaling',?,'launchConfiguration','','web','web',?,'{}','{}',1,1)",params![region,format!("launch-{region}")]).unwrap();
    }
    let insert = |tx: &rusqlite::Transaction<'_>,
                  region: &str,
                  name: &str,
                  seq: i64,
                  launch: &str| {
        let mut v = input();
        v["AutoScalingGroupName"] = name.into();
        v["LaunchConfigurationName"] = launch.into();
        v["Tags"] =
            json!([{"Key":"color","Value":"green","PropagateAtLaunch":true},{"Key":"stage"}]);
        let arn = format!("group-{region}-{name}");
        create_authorized(
            tx,
            region,
            &v,
            &arn,
            "2026-11-06T12:00:00.123Z",
            |tx, doc, tags| {
                assert_eq!(tags, json!({"color":"green","stage":""}));
                tx.execute("INSERT INTO aws_catalog_resources VALUES('autoscaling',?,'autoScalingGroup','',?,?,?,?,?,?,1)",
                       params![region,name,name,arn,doc.to_string(),tags.to_string(),seq])?;
                Ok(())
            },
        )
    };
    for i in 0..500 {
        insert(&tx, REGION, &format!("g{i:03}"), i + 2, "web").unwrap();
    }
    assert!(matches!(
        insert(&tx, REGION, "g001", 502, "missing"),
        Err(Error::Validation(_))
    ));
    assert!(matches!(
        insert(&tx, REGION, "g001", 502, "web"),
        Err(Error::AlreadyExists(_))
    ));
    assert!(matches!(
        insert(&tx, REGION, "over", 502, "web"),
        Err(Error::GroupLimit(_))
    ));
    insert(&tx, other, "over", 502, "web").unwrap();
    tx.commit().unwrap();
    delete(&mut db, REGION, "g000", 2, "group-us-east-1-g000").unwrap();
    let tx = db.transaction().unwrap();
    insert(&tx, REGION, "over", 503, "web").unwrap();
    tx.commit().unwrap();
    drop(db);
    let db = Connection::open(file.path()).unwrap();
    let mut request = json!({"Filters":[{"Name":"tag:color","Values":["green"]}]});
    let first = groups(&db, REGION, &request, allow_list).unwrap();
    assert_eq!(first["AutoScalingGroups"].as_array().unwrap().len(), 50);
    assert!(first["NextToken"].is_string());
    assert_eq!(
        first["AutoScalingGroups"][0]["Tags"][0]["PropagateAtLaunch"],
        true
    );
    request["MaxRecords"] = 100.into();
    for page in 0..5 {
        let out = groups(&db, REGION, &request, allow_list).unwrap();
        let rows = out["AutoScalingGroups"].as_array().unwrap();
        assert_eq!(rows.len(), 100);
        for (i, row) in rows.iter().enumerate() {
            let n = page * 100 + i + 1;
            let expected = if n == 500 {
                "over".to_owned()
            } else {
                format!("g{n:03}")
            };
            assert_eq!(row["AutoScalingGroupName"], expected);
        }
        if page == 4 {
            assert!(out.get("NextToken").is_none());
        } else {
            request["NextToken"] = out["NextToken"].clone();
        }
    }
    let local = groups(&db, other, &json!({}), allow_list).unwrap();
    assert_eq!(local["AutoScalingGroups"].as_array().unwrap().len(), 1);
    assert_eq!(
        local["AutoScalingGroups"][0]["AutoScalingGroupName"],
        "over"
    );
}
