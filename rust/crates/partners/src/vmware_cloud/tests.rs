use super::*;
use rusqlite::params;
use std::{cell::Cell, time::Duration};
use tenka_sim_core::Task;

#[derive(Default)]
struct Clock(Cell<u64>);

impl Host for Clock {
    fn unix_millis(&self) -> i64 {
        1_767_225_600_000
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, bytes: &mut [u8]) -> std::result::Result<(), String> {
        self.0.set(self.0.get() + 1);
        bytes[8..].copy_from_slice(&self.0.get().to_be_bytes());
        Ok(())
    }
    fn sleep(&self, _: Duration) -> Task {
        unreachable!()
    }
    fn spawn(&self, _: Task) {
        unreachable!()
    }
    fn log(&self, _: &str) {}
}

/// One simulator: a database and its provider.
struct Team {
    db: Connection,
    host: Clock,
    org: String,
}

const ORG: &str = "/vmc/api/orgs/{org}";

fn subnets(_: &Transaction<'_>, region: &str) -> Result<Vec<Subnet>> {
    let subnet = |id: &str, name: &str, cidr: &str, zone: &str| Subnet {
        id: id.into(),
        name: name.into(),
        cidr: cidr.into(),
        zone: zone.into(),
        zone_id: String::new(),
        vpc: "vpc-1".into(),
        vpc_cidr: "10.20.0.0/16".into(),
    };
    Ok(if region == "us-west-2" {
        vec![
            subnet("subnet-a", "a", "10.20.0.0/26", "us-west-2a"),
            subnet("subnet-b", "", "10.20.1.0/26", "us-west-2b"),
            subnet("subnet-small", "", "10.20.2.0/27", "us-west-2a"),
        ]
    } else {
        Vec::new()
    })
}

impl Team {
    fn new() -> Self {
        let mut db = Connection::open_in_memory().unwrap();
        db.execute_batch(include_str!(
            "../../../../generated/schema/vmware-cloud.sql"
        ))
        .unwrap();
        let host = Clock::default();
        let mut ids = Vec::new();
        // A restart keeps the organization of the first start.
        for _ in 0..2 {
            let tx = db.transaction().unwrap();
            initialize(&tx, &host).unwrap();
            tx.commit().unwrap();
            ids.push(organization(&mut db).unwrap());
        }
        assert_eq!(ids[0], ids[1]);
        Self {
            db,
            host,
            org: ids.remove(0),
        }
    }

    #[track_caller]
    fn call(&mut self, subject: &str, method: &str, path: &str, body: &str, want: u16) -> Value {
        let request = Request::builder()
            .method(method)
            .uri(path.replace("{org}", &self.org))
            .body(body.as_bytes().to_vec())
            .unwrap();
        let cx = Context {
            host: &self.host,
            owner: "owner",
            subject,
            subnets: &subnets,
        };
        let reply = handle(&mut self.db, &cx, &request);
        let text = String::from_utf8_lossy(reply.body());
        assert_eq!(reply.status(), want, "{method} {path} {body}: {text}");
        serde_json::from_str(&text).unwrap()
    }

    #[track_caller]
    fn run(&mut self, method: &str, path: &str, body: &str, want: u16) -> Value {
        self.call("owner", method, path, body, want)
    }

    #[track_caller]
    fn get(&mut self, path: &str) -> Value {
        self.run("GET", path, "", 200)
    }

    /// The body of an SDDC in one Availability Zone.
    fn lab(&mut self) -> Value {
        let account = self.get(&format!("{ORG}/account-link/connected-accounts"));
        json!({"name": "lab", "provider": "AWS", "region": "us-west-2", "num_hosts": 2,
            "host_instance_type": "i4i.metal", "sddc_template_id": "", "outpost_id": null,
            "account_link_sddc_config": [{"connected_account_id": account[0]["id"], "customer_subnet_ids": ["subnet-a"]}]})
    }

    #[track_caller]
    fn create(&mut self, body: &Value) -> String {
        let made = self.run("POST", &format!("{ORG}/sddcs"), &body.to_string(), 201);
        assert_eq!(made["status"], "FAILED");
        assert!(
            made["error_message"]
                .as_str()
                .unwrap()
                .contains("no ESXi host")
        );
        format!("{ORG}/sddcs/{}", made["resource_id"].as_str().unwrap())
    }

    fn count(&mut self, path: &str) -> usize {
        self.get(path).as_array().unwrap().len()
    }
}

#[test]
fn an_sddc_is_configuration() {
    let mut team = Team::new();
    let lab = team.lab();
    let sddc = team.create(&lab);
    let got = team.get(&sddc);
    let first = &got["resource_config"]["clusters"][0];
    assert_eq!(got["sddc_state"], "FAILED");
    assert_eq!(got["created"], "2026-01-01T00:00:00.000Z");
    assert_eq!(got["resource_config"]["region"], "US_WEST_2");
    assert_eq!(got["resource_config"]["vc_url"], Value::Null);
    assert_eq!(first["cluster_state"], "FAILED");
    assert_eq!(first["esx_host_list"].as_array().unwrap().len(), 2);
    let links = team.get(&format!("{ORG}/account-link/sddc-connections"));
    assert_eq!(links[0]["state"], "BROKEN");
    assert_eq!(links[0]["subnet_id"], "subnet-a");
    let renamed = team.run("PATCH", &sddc, r#"{"name":"renamed"}"#, 200);
    assert_eq!(renamed["name"], "renamed");
    assert_eq!(renamed["version"], 2);

    let added = team.run(
        "POST",
        &format!("{sddc}/clusters"),
        r#"{"num_hosts":3,"host_cpu_cores_count":16,"msft_license_config":{"windows_licensing":"ENABLED"}}"#,
        201,
    );
    let cluster = added["params"]["clusterId"].as_str().unwrap();
    let hosts = |count: u8| json!({"num_hosts": count, "cluster_id": cluster}).to_string();
    let esxs = format!("{sddc}/esxs");
    let remove = format!("{esxs}?action=remove");
    team.run("POST", &esxs, &hosts(2), 201);
    team.run("POST", &remove, &hosts(4), 400);
    assert_eq!(
        team.run("POST", &remove, &hosts(1), 201)["status"],
        "FINISHED"
    );
    let clusters = team.get(&sddc)["resource_config"]["clusters"].clone();
    assert_eq!(clusters[1]["esx_host_list"].as_array().unwrap().len(), 4);
    assert_eq!(clusters[1]["host_cpu_cores_count"], 16);
    let primary = first["cluster_id"].as_str().unwrap();
    team.run("DELETE", &format!("{sddc}/clusters/{primary}"), "", 400);
    team.run("DELETE", &format!("{sddc}/clusters/{cluster}"), "", 200);

    team.run(
        "DELETE",
        &format!("{sddc}?retain_configuration=true"),
        "",
        400,
    );
    let gone = team.run(
        "DELETE",
        &format!("{sddc}?retain_configuration=false&template_name=&force=false"),
        "",
        200,
    );
    assert_eq!(gone["status"], "FINISHED");
    assert_eq!(team.count(&format!("{ORG}/sddcs")), 0);
    assert_eq!(team.count(&format!("{ORG}/sddcs?includeDeleted=true")), 1);
    assert_eq!(team.get(&sddc)["sddc_state"], "DELETED");
    team.run("DELETE", &sddc, "", 400);
    team.run("GET", &format!("{sddc}/primarycluster"), "", 400);
    let tasks = team.get(&format!("{ORG}/tasks"));
    assert_eq!(tasks.as_array().unwrap().len(), 6);
    let task = format!("{ORG}/tasks/{}", tasks[5]["id"].as_str().unwrap());
    assert_eq!(team.get(&task)["status"], "FAILED");
    team.run("POST", &format!("{task}?action=cancel"), "", 400);
}

#[test]
fn a_multi_az_sddc_keeps_its_hosts_in_two_zones() {
    let mut team = Team::new();
    let mut lab = team.lab();
    let account = lab["account_link_sddc_config"][0]["connected_account_id"].clone();
    let found = team.get(&format!(
        "{ORG}/account-link/compatible-subnets?region=US_WEST_2&linkedAccountId={}",
        account.as_str().unwrap()
    ));
    let subnets = &found["vpc_map"]["vpc-1"]["subnets"];
    assert_eq!(subnets[0]["compatible"], true);
    assert_eq!(subnets[2]["compatible"], false);
    assert!(subnets[2]["note"].as_str().unwrap().contains("/26"));
    assert_eq!(
        found["customer_available_zones"],
        json!(["us-west-2a", "us-west-2b"])
    );

    lab["deployment_type"] = json!("MultiAZ");
    lab["account_link_sddc_config"][0]["customer_subnet_ids"] = json!(["subnet-a", "subnet-b"]);
    let sddc = team.create(&lab);
    let primary = format!("{sddc}/primarycluster");
    let hosts = team.get(&primary)["esx_host_list"].clone();
    assert_ne!(hosts[0]["availability_zone"], hosts[1]["availability_zone"]);
    let esxs = format!("{sddc}/esxs");
    team.run("POST", &esxs, r#"{"num_hosts":1}"#, 400);
    team.run("POST", &esxs, r#"{"num_hosts":2}"#, 201);
    // Removing two hosts of one zone would leave the cluster uneven.
    let hosts = team.get(&primary)["esx_host_list"].clone();
    for (other, want) in [(2, 400), (1, 201)] {
        let body = json!({"num_hosts": 2, "esxs": [hosts[0]["esx_id"], hosts[other]["esx_id"]]});
        let path = format!("{esxs}?action=remove");
        team.run("POST", &path, &body.to_string(), want);
    }

    let single = json!({"name": "one", "provider": "AWS", "region": "US_WEST_2", "num_hosts": 1,
        "sddc_type": "1NODE", "account_link_config": {"delay_account_link": true}});
    let single = team.create(&single);
    assert_eq!(team.get(&single)["account_link_state"], "DELAYED");
    team.run("POST", &format!("{single}/esxs"), r#"{"num_hosts":1}"#, 400);
    let clusters = format!("{single}/clusters");
    team.run("POST", &clusters, r#"{"num_hosts":2}"#, 400);
}

#[test]
fn refusals_have_the_error_of_the_service() {
    let mut team = Team::new();
    let lab = team.lab();
    let path = format!("{ORG}/sddcs");
    for (name, value, want) in [
        ("surprise", json!(1), 400),
        ("name", json!(""), 400),
        ("num_hosts", json!(17), 400),
        ("num_hosts", json!(2.0), 400),
        ("region", json!("eu-west-1"), 400),
        ("vpc_cidr", json!("10.0.0.0/16"), 400),
        ("vpc_cidr", json!("10.2.0.0/24"), 400),
        ("vpc_cidr", json!("8.8.0.0/16"), 400),
        ("vpc_cidr", json!("10.20.0.0/16"), 400),
        ("vxlan_subnet", json!("10.2.1.0/24"), 400),
        ("size", json!("huge"), 400),
        ("deployment_type", json!("MultiAZ"), 400),
        ("sddc_type", json!("1NODE"), 400),
        ("account_link_config", json!({"later": true}), 400),
        ("storage_capacity", json!(15000), 501),
    ] {
        let mut body = lab.clone();
        body[name] = value;
        team.run("POST", &path, &body.to_string(), want);
    }
    let text = lab.to_string();
    let small = text.replace("subnet-a", "subnet-small");
    team.run("POST", &path, &small, 400);
    let twice = text.replacen('{', r#"{"num_hosts":2,"#, 1);
    team.run("POST", &path, &twice, 400);
    for wrong in [
        "",
        "[]",
        "{} {}",
        r#"{"name":{"a":{"a":{"a":{"a":{"a":{"a":{"a":{"a":1}}}}}}}}}"#,
    ] {
        team.run("POST", &path, wrong, 400);
    }
    let large = format!("{{\"name\":\"{}\"}}", "x".repeat(64 << 10));
    team.run("POST", &path, &large, 413);

    let checked = team.run("POST", &format!("{path}?validateOnly=true"), &text, 201);
    assert_eq!(checked["status"], "FINISHED");
    assert_eq!(team.count(&path), 0);
    let sddc = team.create(&lab);
    for _ in 1..rules::MAX_SDDCS {
        team.create(&lab);
    }
    let full = team.run("POST", &path, &text, 400);
    assert_eq!(full["error_code"], "LIMIT_EXCEEDED");
    let refused = team.run("PUT", &format!("{sddc}/dns/private"), "", 501);
    assert_eq!(refused["error_code"], "NOT_SUPPORTED");
    assert_eq!(refused["status"], 501);
    assert_eq!(refused["retryable"], false);
    team.run("GET", &format!("{ORG}/subscriptions/products"), "", 501);
    team.run("PUT", &sddc, "", 405);
    team.run("GET", &format!("{ORG}/nothing"), "", 404);
    team.run("GET", &format!("{path}?unknown=1"), "", 400);
    team.run("GET", &format!("{path}?includeDeleted=%2"), "", 400);
    team.run("GET", &format!("{path}/unknown"), "", 404);
    team.run("GET", "/vmc/api/orgs/other", "", 404);
    team.run("GET", "/vmc/api/orgs/other/sddcs", "", 403);

    // Only the owner belongs to the organization.
    assert_eq!(
        team.call("other", "GET", "/vmc/api/orgs", "", 200),
        json!([])
    );
    team.call("other", "GET", &sddc, "", 403);
    team.call("other", "DELETE", &format!("{sddc}/nothing"), "", 403);
    team.call("", "GET", "/vmc/api/orgs", "", 401);
}

#[test]
fn a_failed_change_leaves_no_trace() {
    let mut team = Team::new();
    let lab = team.lab();
    let sddc = team.create(&lab);
    let before = team.get(&sddc);
    team.db
        .execute_batch("CREATE TRIGGER full BEFORE INSERT ON vmware_cloud_tasks BEGIN SELECT RAISE(FAIL,'full'); END")
        .unwrap();
    team.run("DELETE", &sddc, "", 500);
    assert_eq!(team.get(&sddc), before);
}

#[test]
fn ten_deleted_sddcs_and_five_hundred_tasks_are_kept() {
    let mut team = Team::new();
    for seq in 1..=500 {
        let id = seq.to_string();
        team.db
            .execute(
                "INSERT INTO vmware_cloud_tasks(id,document) VALUES(?,?)",
                params![id, json!({"id": id}).to_string()],
            )
            .unwrap();
    }
    let lab = team.lab();
    let mut made = Vec::new();
    for _ in 0..11 {
        let sddc = team.create(&lab);
        team.run("DELETE", &sddc, "", 200);
        made.push(sddc);
    }
    let tasks = team.get(&format!("{ORG}/tasks"));
    assert_eq!(tasks.as_array().unwrap().len(), 500);
    assert_eq!(tasks[499]["id"], "23");
    assert_eq!(team.count(&format!("{ORG}/sddcs?includeDeleted=true")), 10);
    team.run("GET", &made[0], "", 404);
    team.run("GET", &made[1], "", 200);
}

#[test]
fn every_operation_is_described_once() {
    for operation in spec::OPERATIONS {
        let path = format!("{}{}", spec::ROOT, operation.path);
        let segments: Vec<String> = path.split('/').skip(1).map(String::from).collect();
        let found = spec::find(operation.method, &segments);
        assert_eq!(found.ok().unwrap().0.name, operation.name);
    }
    // Each action of the console has an operation.
    let about = capabilities("organization");
    for resource in about["resources"].as_array().unwrap() {
        for action in resource["actions"].as_array().unwrap() {
            let path = action["path"].as_str().unwrap().split('?').next().unwrap();
            let segments: Vec<String> = path.split('/').skip(1).map(String::from).collect();
            assert!(spec::find(action["method"].as_str().unwrap(), &segments).is_ok());
        }
    }
}
