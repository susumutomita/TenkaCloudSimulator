//! SDDCs with their clusters and hosts. All of it is configuration.
use super::{Call, Result, store::*};
use serde::Deserialize;
use serde_json::{Map, Value};
use tenka_sim_rules::partners::vmware_cloud::{
    self as rules, FAILED, MAX_CLUSTERS, MAX_HOSTS, MULTI_AZ, NOTHING_RUNS, SINGLE_AZ, SINGLE_HOST,
    invalid,
    network::{self, Network},
};

#[derive(Deserialize)]
#[serde(default)]
struct Request {
    name: String,
    provider: String,
    num_hosts: usize,
    region: String,
    sddc_type: String,
    deployment_type: String,
    host_instance_type: String,
    account_link_sddc_config: Vec<Link>,
    account_link_config: LinkConfig,
    vpc_cidr: String,
    vxlan_subnet: String,
    skip_creating_vxlan: Option<bool>,
    sso_domain: String,
    size: String,
    vsan_version: String,
    msft_license_config: Map<String, Value>,
}

// What the service takes when a member is not there.
impl Default for Request {
    fn default() -> Self {
        Self {
            name: String::new(),
            provider: String::new(),
            num_hosts: 0,
            region: String::new(),
            sddc_type: String::new(),
            deployment_type: SINGLE_AZ.into(),
            host_instance_type: String::new(),
            account_link_sddc_config: Vec::new(),
            account_link_config: LinkConfig::default(),
            vpc_cidr: "10.2.0.0/16".into(),
            vxlan_subnet: String::new(),
            skip_creating_vxlan: None,
            sso_domain: "vmc.local".into(),
            size: "medium".into(),
            vsan_version: String::new(),
            msft_license_config: Map::new(),
        }
    }
}

#[derive(Default, Deserialize)]
#[serde(default)]
struct LinkConfig {
    delay_account_link: bool,
}

impl Sddc {
    fn host_count(&self, count: usize) -> Result<()> {
        Ok(rules::host_count(
            &self.sddc_type,
            &self.resource_config.deployment_type,
            count,
        )?)
    }

    /// Refuse more hosts than the management network can address.
    fn space(&self) -> Result<()> {
        let cidr = &self.resource_config.vpc_info.vpc_cidr;
        let hosts: usize = self
            .resource_config
            .clusters
            .iter()
            .map(|c| c.esx_host_list.len())
            .sum();
        let limit = Network::parse(cidr)
            .and_then(Network::hosts)
            .ok_or_else(super::Failure::internal)?;
        if hosts > limit {
            return Err(invalid(format!(
                "The management CIDR {cidr} is large enough for {limit} hosts."
            ))
            .into());
        }
        Ok(())
    }
}

impl Call<'_, '_> {
    /// Hosts alternate between the zones of their cluster.
    fn add_hosts(&self, cluster: &mut Cluster, count: usize) -> Result<()> {
        for _ in 0..count {
            let zones = &cluster.availability_zones;
            let zone = zones
                .get(cluster.esx_host_list.len() % zones.len().max(1))
                .cloned()
                .unwrap_or_default();
            cluster.esx_host_list.push(Host {
                esx_id: self.id()?,
                provider: "AWS".into(),
                esx_state: FAILED.into(),
                instance_type: cluster.esx_host_info.instance_type.clone(),
                availability_zone: zone,
            });
        }
        Ok(())
    }

    fn add_cluster(
        &self,
        record: &mut Record,
        hosts: usize,
        mut cluster: Cluster,
    ) -> Result<String> {
        record.clusters += 1;
        let id = self.id()?;
        cluster.cluster_id.clone_from(&id);
        cluster.cluster_name = format!("Cluster-{}", record.clusters);
        cluster.cluster_state = FAILED.into();
        let config = &mut record.sddc.resource_config;
        cluster
            .availability_zones
            .clone_from(&config.availability_zones);
        self.add_hosts(&mut cluster, hosts)?;
        config.clusters.push(cluster);
        Ok(id)
    }

    fn plan(&self, input: Request) -> Result<Record> {
        let region = rules::region(&input.region).ok_or_else(|| {
            invalid("The member region must be a Region such as US_WEST_2 or us-west-2.")
        })?;
        let entity = self.entity()?;
        let mut record = Record {
            clusters: 0,
            connections: None,
            sddc: Sddc {
                org_id: self.org.id.clone(),
                name: input.name,
                provider: input.provider.clone(),
                sddc_state: FAILED.into(),
                sddc_type: input.sddc_type,
                account_link_state: "UNLINKED".into(),
                resource_config: Resources {
                    sddc_id: entity.id.clone(),
                    provider: input.provider,
                    region,
                    deployment_type: input.deployment_type,
                    availability_zones: Vec::new(),
                    vpc_info: VpcInfo {
                        vpc_cidr: input.vpc_cidr,
                    },
                    vxlan_subnet: input.vxlan_subnet,
                    skip_creating_vxlan: input.skip_creating_vxlan,
                    sso_domain: input.sso_domain,
                    sddc_size: Size {
                        size: input.size.to_uppercase(),
                    },
                    account_link_sddc_config: Vec::new(),
                    clusters: Vec::new(),
                },
                entity,
            },
        };
        let single = record.sddc.sddc_type == SINGLE_HOST;
        let config = &record.sddc.resource_config;
        if single && config.deployment_type == MULTI_AZ {
            return Err(invalid("An SDDC of the type 1NODE cannot be MultiAZ.").into());
        }
        record.sddc.host_count(input.num_hosts)?;
        let management = network::management(&config.vpc_info.vpc_cidr)?;
        if !config.vxlan_subnet.is_empty()
            && network::member("vxlan_subnet", &config.vxlan_subnet)?.overlaps(management)
        {
            return Err(invalid("The networks vxlan_subnet and vpc_cidr overlap.").into());
        }
        if !input.account_link_sddc_config.is_empty() {
            self.connect(&mut record, input.account_link_sddc_config, management)?;
        } else if single && input.account_link_config.delay_account_link {
            record.sddc.account_link_state = "DELAYED".into();
        } else {
            return Err(invalid("The member account_link_sddc_config is required. Only an SDDC of the type 1NODE can wait for its AWS account, with account_link_config.delay_account_link.").into());
        }
        let primary = Cluster {
            esx_host_info: HostInfo {
                instance_type: input.host_instance_type,
            },
            vsan_version: input.vsan_version,
            msft_license_config: input.msft_license_config,
            ..Cluster::default()
        };
        self.add_cluster(&mut record, input.num_hosts, primary)?;
        record.sddc.space()?;
        Ok(record)
    }

    pub fn create(&self) -> Result<Value> {
        let record = self.plan(serde_json::from_value(self.body.clone().into())?)?;
        if self.query.get("validateOnly") == Some(&Value::Bool(true)) {
            return self.finish("SDDC-VALIDATE", "", "");
        }
        self.add(&record)?;
        self.fail("SDDC-PROVISION", &record.sddc.entity.id, "")
    }

    pub fn sddcs(&self) -> Result<Value> {
        let deleted = self.query.get("includeDeleted") == Some(&Value::Bool(true));
        let found: Vec<Sddc> = self.records(deleted)?.into_iter().map(|r| r.sddc).collect();
        Ok(serde_json::to_value(found)?)
    }

    pub fn sddc(&self) -> Result<Value> {
        Ok(serde_json::to_value(self.record(&self.names.sddc)?.sddc)?)
    }

    pub fn rename(&self) -> Result<Value> {
        let mut record = self.editable(&self.names.sddc)?;
        record.sddc.name = self.text("name").into();
        self.update(&mut record)?;
        Ok(serde_json::to_value(record.sddc)?)
    }

    pub fn delete(&self) -> Result<Value> {
        let mut record = self.editable(&self.names.sddc)?;
        if self.query.get("retain_configuration") == Some(&Value::Bool(true)) {
            return Err(invalid(format!(
                "The configuration can be kept as a template only for an SDDC that is active. {NOTHING_RUNS}"
            ))
            .into());
        }
        record.sddc.sddc_state = rules::DELETED.into();
        record.sddc.resource_config.clusters.clear();
        record.connections = None;
        self.update(&mut record)?;
        self.finish("SDDC-DELETE", &record.sddc.entity.id, "")
    }

    pub fn primary_cluster(&self) -> Result<Value> {
        let record = self.editable(&self.names.sddc)?;
        let primary = record.sddc.resource_config.clusters.first();
        Ok(serde_json::to_value(
            primary.ok_or_else(super::Failure::internal)?,
        )?)
    }

    fn text(&self, name: &str) -> &str {
        self.body
            .get(name)
            .and_then(Value::as_str)
            .unwrap_or_default()
    }

    fn hosts(&self) -> usize {
        let count = self.body.get("num_hosts").and_then(Value::as_u64);
        count.and_then(|n| n.try_into().ok()).unwrap_or(0)
    }

    pub fn create_cluster(&self) -> Result<Value> {
        let mut record = self.editable(&self.names.sddc)?;
        if record.sddc.sddc_type == SINGLE_HOST {
            return Err(invalid("An SDDC of the type 1NODE has one cluster.").into());
        }
        if record.sddc.resource_config.clusters.len() >= MAX_CLUSTERS {
            return Err(rules::limit("An SDDC has at most 20 clusters.").into());
        }
        record.sddc.host_count(self.hosts())?;
        let cluster = Cluster {
            esx_host_info: HostInfo {
                instance_type: self.text("host_instance_type").into(),
            },
            host_cpu_cores_count: self
                .body
                .get("host_cpu_cores_count")
                .and_then(Value::as_i64)
                .filter(|n| *n != 0),
            msft_license_config: self
                .body
                .get("msft_license_config")
                .and_then(Value::as_object)
                .cloned()
                .unwrap_or_default(),
            ..Cluster::default()
        };
        let id = self.add_cluster(&mut record, self.hosts(), cluster)?;
        record.sddc.space()?;
        self.update(&mut record)?;
        self.fail("CLUSTER-PROVISION", &record.sddc.entity.id, &id)
    }

    pub fn delete_cluster(&self) -> Result<Value> {
        let mut record = self.editable(&self.names.sddc)?;
        let id = &self.names.cluster;
        let at = position(&record, id)?;
        if at == 0 {
            return Err(invalid("The primary cluster goes only with its SDDC.").into());
        }
        record.sddc.resource_config.clusters.remove(at);
        self.update(&mut record)?;
        self.finish("CLUSTER-DELETE", &record.sddc.entity.id, id)
    }

    pub fn change_hosts(&self) -> Result<Value> {
        let mut record = self.editable(&self.names.sddc)?;
        let count = self.hosts();
        let at = match self.text("cluster_id") {
            "" => 0,
            id => position(&record, id)?,
        };
        let cluster = record
            .sddc
            .resource_config
            .clusters
            .get_mut(at)
            .ok_or_else(super::Failure::internal)?;
        let named: Vec<&str> = self
            .body
            .get("esxs")
            .and_then(Value::as_array)
            .into_iter()
            .flatten()
            .filter_map(Value::as_str)
            .collect();
        if count == 0 {
            return Err(invalid("The member num_hosts must be at least 1.").into());
        }
        let remove = match self.query.get("action").and_then(Value::as_str) {
            None | Some("add") => false,
            Some("remove") => true,
            _ => return Err(invalid("The simulator serves the actions add and remove. The others are privileged or change disks.").into()),
        };
        if remove {
            let hosts: Vec<_> = cluster
                .esx_host_list
                .iter()
                .map(|h| (h.esx_id.as_str(), h.availability_zone.as_str()))
                .collect();
            cluster.esx_host_list = rules::remaining(
                &cluster.cluster_id,
                &cluster.availability_zones,
                &hosts,
                count,
                &named,
            )?
            .into_iter()
            .map(|i| cluster.esx_host_list[i].clone())
            .collect();
        } else if !named.is_empty() {
            return Err(invalid("The member esxs names hosts to remove.").into());
        } else if count > MAX_HOSTS {
            return Err(invalid(format!("A cluster has at most {MAX_HOSTS} hosts.")).into());
        } else {
            self.add_hosts(cluster, count)?;
        }
        let (id, hosts) = (cluster.cluster_id.clone(), cluster.esx_host_list.len());
        record.sddc.host_count(hosts)?;
        record.sddc.space()?;
        self.update(&mut record)?;
        let sddc = &record.sddc.entity.id;
        if remove {
            self.finish("ESX-DELETE", sddc, &id)
        } else {
            self.fail("ESX-PROVISION", sddc, &id)
        }
    }
}

fn position(record: &Record, id: &str) -> Result<usize> {
    let clusters = &record.sddc.resource_config.clusters;
    Ok(clusters
        .iter()
        .position(|c| c.cluster_id == id)
        .ok_or_else(|| rules::missing("cluster", id))?)
}
