//! The saved records in the tables that the Go simulator made.
use super::{Call, Result};
use rusqlite::{OptionalExtension, Transaction, params};
use serde::{Deserialize, Serialize, de::DeserializeOwned};
use serde_json::{Map, Value};
use tenka_sim_rules::partners::vmware_cloud::{self as rules, MAX_DELETED_SDDCS, MAX_SDDCS};

pub struct Organization {
    pub id: String,
    pub account: String,
    pub created: String,
}

pub fn organization(tx: &Transaction<'_>) -> rusqlite::Result<Organization> {
    tx.query_row(
        "SELECT id,account,created FROM vmware_cloud_organization WHERE singleton=1",
        [],
        |row| {
            Ok(Organization {
                id: row.get(0)?,
                account: row.get(1)?,
                created: row.get(2)?,
            })
        },
    )
}

/// The members of every record of the API.
#[derive(Clone, Serialize, Deserialize)]
pub struct Entity {
    pub id: String,
    pub created: String,
    pub updated: String,
    pub version: i64,
    pub user_id: String,
    pub user_name: String,
    pub updated_by_user_id: String,
    pub updated_by_user_name: String,
}

impl Entity {
    pub fn new(id: String, created: &str, owner: &str) -> Self {
        let owner = owner.to_owned();
        Self {
            id,
            created: created.into(),
            updated: created.into(),
            version: 1,
            user_id: owner.clone(),
            user_name: owner.clone(),
            updated_by_user_id: owner.clone(),
            updated_by_user_name: owner,
        }
    }
}

#[derive(Clone, Serialize, Deserialize)]
pub struct Sddc {
    #[serde(flatten)]
    pub entity: Entity,
    pub org_id: String,
    pub name: String,
    pub provider: String,
    pub sddc_state: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub sddc_type: String,
    pub account_link_state: String,
    pub resource_config: Resources,
}

#[derive(Clone, Serialize, Deserialize)]
pub struct Resources {
    pub sddc_id: String,
    pub provider: String,
    pub region: String,
    pub deployment_type: String,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub availability_zones: Vec<String>,
    pub vpc_info: VpcInfo,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub vxlan_subnet: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub skip_creating_vxlan: Option<bool>,
    pub sso_domain: String,
    pub sddc_size: Size,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub account_link_sddc_config: Vec<Link>,
    pub clusters: Vec<Cluster>,
}

#[derive(Clone, Serialize, Deserialize)]
pub struct VpcInfo {
    pub vpc_cidr: String,
}

#[derive(Clone, Serialize, Deserialize)]
pub struct Size {
    pub size: String,
}

#[derive(Clone, Serialize, Deserialize)]
pub struct Link {
    pub connected_account_id: String,
    pub customer_subnet_ids: Vec<String>,
}

#[derive(Clone, Default, Serialize, Deserialize)]
pub struct Cluster {
    pub cluster_id: String,
    pub cluster_name: String,
    pub cluster_state: String,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub availability_zones: Vec<String>,
    pub esx_host_list: Vec<Host>,
    pub esx_host_info: HostInfo,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub host_cpu_cores_count: Option<i64>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub vsan_version: String,
    #[serde(default, skip_serializing_if = "Map::is_empty")]
    pub msft_license_config: Map<String, Value>,
}

#[derive(Clone, Default, Serialize, Deserialize)]
pub struct HostInfo {
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub instance_type: String,
}

#[derive(Clone, Serialize, Deserialize)]
pub struct Host {
    pub esx_id: String,
    pub provider: String,
    pub esx_state: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub instance_type: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub availability_zone: String,
}

/// The link of an SDDC to one subnet of the AWS account.
#[derive(Clone, Serialize, Deserialize)]
pub struct Connection {
    #[serde(flatten)]
    pub entity: Entity,
    pub org_id: String,
    pub sddc_id: String,
    pub connected_account_id: String,
    pub state: String,
    pub connection_order: usize,
    pub subnet_id: String,
    pub cidr_block_subnet: String,
    pub subnet_availability_zone: String,
    pub vpc_id: String,
    pub cidr_block_vpc: String,
}

/// An SDDC as the API answers it, and what the simulator remembers besides.
#[derive(Serialize, Deserialize)]
pub struct Record {
    pub sddc: Sddc,
    /// The number of the newest cluster.
    pub clusters: u64,
    /// Go saves null for none.
    pub connections: Option<Vec<Connection>>,
}

impl Call<'_, '_> {
    fn documents<T: DeserializeOwned>(
        &self,
        sql: &str,
        args: impl rusqlite::Params,
    ) -> Result<Vec<T>> {
        let mut statement = self.tx.prepare(sql)?;
        let mut rows = statement.query(args)?;
        let mut found = Vec::new();
        while let Some(row) = rows.next()? {
            found.push(serde_json::from_str(row.get_ref(0)?.as_str()?)?);
        }
        Ok(found)
    }

    pub fn records(&self, deleted: bool) -> Result<Vec<Record>> {
        self.documents(
            "SELECT document FROM vmware_cloud_sddcs WHERE ? OR deleted IS NULL ORDER BY seq",
            [deleted],
        )
    }

    pub fn record(&self, id: &str) -> Result<Record> {
        self.document(
            "SELECT document FROM vmware_cloud_sddcs WHERE id=?",
            "SDDC",
            id,
        )
    }

    /// The SDDC of a request that changes it.
    pub fn editable(&self, id: &str) -> Result<Record> {
        let record = self.record(id)?;
        rules::editable(id, &record.sddc.sddc_state)?;
        Ok(record)
    }

    pub fn add(&self, record: &Record) -> Result<()> {
        let count: i64 = self.tx.query_row(
            "SELECT COUNT(*) FROM vmware_cloud_sddcs WHERE deleted IS NULL",
            [],
            |row| row.get(0),
        )?;
        if count >= MAX_SDDCS {
            return Err(
                rules::limit("The simulator keeps at most 10 SDDCs. Delete one first.").into(),
            );
        }
        self.tx.execute(
            "INSERT INTO vmware_cloud_sddcs(document,id) VALUES(?,?)",
            params![serde_json::to_string(record)?, record.sddc.entity.id],
        )?;
        Ok(())
    }

    /// Save a change with the next version. An SDDC that is DELETED stays
    /// readable until ten others were deleted after it.
    pub fn update(&self, record: &mut Record) -> Result<()> {
        let entity = &mut record.sddc.entity;
        entity.version += 1;
        entity.updated.clone_from(&self.now);
        entity.updated_by_user_id = self.cx.subject.into();
        entity.updated_by_user_name = self.cx.subject.into();
        let deleted = (record.sddc.sddc_state == rules::DELETED).then_some(&self.now);
        let id = &record.sddc.entity.id;
        self.tx.execute(
            "UPDATE vmware_cloud_sddcs SET document=?,deleted=? WHERE id=?",
            params![serde_json::to_string(record)?, deleted, id],
        )?;
        if deleted.is_some() {
            self.tx.execute(
                "DELETE FROM vmware_cloud_sddcs WHERE deleted IS NOT NULL AND id<>? AND id NOT IN \
                 (SELECT id FROM vmware_cloud_sddcs WHERE deleted IS NOT NULL AND id<>? ORDER BY deleted DESC,seq DESC LIMIT ?)",
                params![id, id, MAX_DELETED_SDDCS - 1],
            )?;
        }
        Ok(())
    }

    /// One saved document as it is.
    pub fn document<T: DeserializeOwned>(&self, sql: &str, kind: &str, id: &str) -> Result<T> {
        let raw: Option<String> = self.tx.query_row(sql, [id], |row| row.get(0)).optional()?;
        let raw = raw.ok_or_else(|| rules::missing(kind, id))?;
        Ok(serde_json::from_str(&raw)?)
    }

    pub fn tasks(&self) -> Result<Vec<Value>> {
        self.documents(
            "SELECT document FROM vmware_cloud_tasks ORDER BY seq DESC",
            [],
        )
    }
}
