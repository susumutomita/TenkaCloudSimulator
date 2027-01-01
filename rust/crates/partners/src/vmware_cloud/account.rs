//! The organization, its connected AWS account and the tasks.
use super::{Call, Result, Subnet, store::*};
use rusqlite::params;
use serde::Serialize;
use serde_json::{Value, json};
use std::collections::BTreeMap;
use tenka_sim_rules::partners::vmware_cloud::{
    self as rules, MAX_TASKS, MULTI_AZ, NOTHING_RUNS, invalid,
    network::{self, Network},
};

const AWS_ACCOUNT: &str = "000000000000";
const TOO_SMALL: &str = "The CIDR block of the subnet must be /26 or larger.";

#[derive(Serialize)]
struct Task<'a> {
    #[serde(flatten)]
    entity: Entity,
    org_id: &'a str,
    task_type: &'a str,
    status: &'a str,
    progress_percent: u8,
    start_time: &'a str,
    end_time: &'a str,
    resource_type: &'a str,
    #[serde(skip_serializing_if = "str::is_empty")]
    resource_id: &'a str,
    #[serde(skip_serializing_if = "String::is_empty")]
    error_message: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    params: Option<Value>,
}

impl Call<'_, '_> {
    pub fn organization(&self) -> Result<Value> {
        #[derive(Serialize)]
        struct Answer<'a> {
            #[serde(flatten)]
            entity: Entity,
            name: &'a str,
            display_name: &'a str,
            project_state: &'a str,
        }
        Ok(serde_json::to_value(Answer {
            entity: Entity::new(self.org.id.clone(), &self.org.created, self.cx.owner),
            name: "tenkacloud-simulator",
            display_name: "TenkaCloud Simulator",
            project_state: "CREATED",
        })?)
    }

    pub fn accounts(&self) -> Result<Value> {
        if self
            .query
            .get("provider")
            .is_some_and(|provider| provider != "AWS")
        {
            return Ok(json!([]));
        }
        let mut account = serde_json::to_value(Entity::new(
            self.org.account.clone(),
            &self.org.created,
            self.cx.owner,
        ))?;
        account["org_id"] = json!(self.org.id);
        account["account_number"] = json!(AWS_ACCOUNT);
        account["state"] = json!("ACTIVE");
        Ok(json!([account]))
    }

    fn known_account(&self, id: &str) -> Result<()> {
        if id != self.org.account {
            return Err(invalid(format!("There is no connected AWS account {id}.")).into());
        }
        Ok(())
    }

    fn subnets(&self, region: &str) -> Result<Vec<Subnet>> {
        (self.cx.subnets)(self.tx, &region.to_lowercase().replace('_', "-"))
    }

    pub fn compatible_subnets(&self) -> Result<Value> {
        let text = |name: &str| self.query.get(name).and_then(Value::as_str);
        self.known_account(text("linkedAccountId").unwrap_or_default())?;
        let named = match text("sddc") {
            Some(id) => self.editable(id)?.sddc.resource_config.region,
            None => text("region").unwrap_or_default().to_owned(),
        };
        let region = rules::region(&named).ok_or_else(|| {
            invalid("The query parameter region must be a Region such as US_WEST_2 or us-west-2.")
        })?;
        let mut zones = Vec::new();
        let mut vpcs = BTreeMap::new();
        for subnet in self.subnets(&region)? {
            let compatible = network::fits(&subnet.cidr);
            let mut item = json!({
                "subnet_id": subnet.id, "subnet_cidr_block": subnet.cidr, "availability_zone": subnet.zone,
                "vpc_id": subnet.vpc, "vpc_cidr_block": subnet.vpc_cidr, "region_name": region,
                "connected_account_id": self.org.account, "compatible": compatible
            });
            for (name, value) in [
                ("name", subnet.name.as_str()),
                ("availability_zone_id", &subnet.zone_id),
                ("note", if compatible { "" } else { TOO_SMALL }),
            ] {
                if !value.is_empty() {
                    item[name] = json!(value);
                }
            }
            let vpc = vpcs.entry(subnet.vpc.clone()).or_insert_with(
                || json!({"vpc_id": subnet.vpc, "cidr_block": subnet.vpc_cidr, "subnets": []}),
            );
            if let Some(subnets) = vpc["subnets"].as_array_mut() {
                subnets.push(item);
            }
            zones.push(subnet.zone);
        }
        zones.sort();
        zones.dedup();
        Ok(json!({"customer_available_zones": zones, "vpc_map": vpcs}))
    }

    /// Check the subnets of a request and record the connections. Without a
    /// running SDDC they are BROKEN.
    pub fn connect(
        &self,
        record: &mut Record,
        links: Vec<Link>,
        management: Network,
    ) -> Result<()> {
        let config = &mut record.sddc.resource_config;
        let want = if config.deployment_type == MULTI_AZ {
            2
        } else {
            1
        };
        let [link] = links.as_slice() else {
            return Err(wrong_links(&config.deployment_type, want).into());
        };
        if link.customer_subnet_ids.len() != want {
            return Err(wrong_links(&config.deployment_type, want).into());
        }
        self.known_account(&link.connected_account_id)?;
        let found = self.subnets(&config.region)?;
        let mut connections: Vec<Connection> = Vec::new();
        for (i, id) in link.customer_subnet_ids.iter().enumerate() {
            let subnet = found.iter().find(|s| s.id == *id).ok_or_else(|| {
                invalid(format!(
                    "The connected AWS account has no subnet {id} in {}.",
                    config.region
                ))
            })?;
            let vpc = Network::parse(&subnet.vpc_cidr).ok_or_else(super::Failure::internal)?;
            let refusal = if !network::fits(&subnet.cidr) {
                format!("The subnet {id} is not compatible. {TOO_SMALL}")
            } else if config.availability_zones.contains(&subnet.zone) {
                "The subnets of a MultiAZ SDDC must be in different Availability Zones.".into()
            } else if connections.first().is_some_and(|c| c.vpc_id != subnet.vpc) {
                "The subnets of an SDDC must be in one VPC.".into()
            } else if vpc.overlaps(management) {
                format!(
                    "The network {} of the VPC and vpc_cidr overlap.",
                    subnet.vpc_cidr
                )
            } else {
                config.availability_zones.push(subnet.zone.clone());
                connections.push(Connection {
                    entity: self.entity()?,
                    org_id: self.org.id.clone(),
                    sddc_id: config.sddc_id.clone(),
                    connected_account_id: link.connected_account_id.clone(),
                    state: "BROKEN".into(),
                    connection_order: i + 1,
                    subnet_id: subnet.id.clone(),
                    cidr_block_subnet: subnet.cidr.clone(),
                    subnet_availability_zone: subnet.zone.clone(),
                    vpc_id: subnet.vpc.clone(),
                    cidr_block_vpc: subnet.vpc_cidr.clone(),
                });
                continue;
            };
            return Err(invalid(refusal).into());
        }
        config.account_link_sddc_config = links;
        record.connections = Some(connections);
        Ok(())
    }

    pub fn connections(&self) -> Result<Value> {
        let named = self.query.get("sddc").and_then(Value::as_str);
        let found: Vec<Connection> = self
            .records(false)?
            .into_iter()
            .filter(|r| named.is_none_or(|id| id == r.sddc.entity.id))
            .flat_map(|r| r.connections.unwrap_or_default())
            .collect();
        Ok(serde_json::to_value(found)?)
    }

    /// Record a task whose whole work was a change of configuration.
    pub fn finish(&self, kind: &str, sddc: &str, cluster: &str) -> Result<Value> {
        self.save_task(kind, "FINISHED", 100, String::new(), [sddc, cluster])
    }

    /// Record a task that would have to provision hosts.
    pub fn fail(&self, kind: &str, sddc: &str, cluster: &str) -> Result<Value> {
        let why =
            format!("The configuration is saved, but nothing was provisioned. {NOTHING_RUNS}");
        self.save_task(kind, "FAILED", 0, why, [sddc, cluster])
    }

    fn save_task(
        &self,
        kind: &str,
        status: &str,
        progress_percent: u8,
        error_message: String,
        [sddc, cluster]: [&str; 2],
    ) -> Result<Value> {
        let task = Task {
            entity: self.entity()?,
            org_id: &self.org.id,
            task_type: kind,
            status,
            progress_percent,
            start_time: &self.now,
            end_time: &self.now,
            resource_type: "SDDC",
            resource_id: sddc,
            error_message,
            params: (!cluster.is_empty()).then(|| json!({"clusterId": cluster})),
        };
        self.tx.execute(
            "INSERT INTO vmware_cloud_tasks(document,id) VALUES(?,?)",
            params![serde_json::to_string(&task)?, task.entity.id],
        )?;
        self.tx.execute(
            "DELETE FROM vmware_cloud_tasks WHERE seq<=(SELECT MAX(seq) FROM vmware_cloud_tasks)-?",
            [MAX_TASKS],
        )?;
        Ok(serde_json::to_value(task)?)
    }

    pub fn task(&self) -> Result<Value> {
        self.document(
            "SELECT document FROM vmware_cloud_tasks WHERE id=?",
            "task",
            &self.names.task,
        )
    }

    pub fn cancel(&self) -> Result<Value> {
        self.task()?;
        Err(invalid("The task has already ended, so it cannot be cancelled.").into())
    }
}

fn wrong_links(deployment: &str, want: usize) -> rules::Fault {
    invalid(format!(
        "A {deployment} SDDC needs one account link with {want} subnets, each in its own Availability Zone."
    ))
}
