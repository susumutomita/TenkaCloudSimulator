//! Decode the stored Go document, retaining absent vs explicit false/zero.
use super::*;

#[derive(Debug, Clone, PartialEq, Eq, Default)]
pub struct Cluster {
    pub acl_name: String,
    pub subnet_group_name: String,
    pub parameter_group_name: String,
    pub engine: String,
    pub engine_version: String,
    pub tls_enabled: bool,
    pub(super) node_type: String,
    pub(super) description: String,
    pub(super) security_groups: Vec<String>,
    pub(super) maintenance_window: String,
    pub(super) auto_minor: Option<bool>,
    pub(super) network_type: String,
    pub(super) discovery: String,
    pub(super) retention: Option<i64>,
    pub(super) shards: i64,
    pub(super) replicas: i64,
    pub(super) phase: String,
    pub(super) since: i64,
}

fn corrupt() -> Error {
    store::Error::Invalid("stored Amazon MemoryDB cluster is invalid").into()
}

pub fn of(r: &Row) -> Result<Cluster> {
    let mut c = Cluster::default();
    for (name, value) in &r.document {
        let folded: String = name
            .chars()
            .map(|v| match v {
                'K' => 'k',
                'ſ' => 's',
                v => v.to_ascii_lowercase(),
            })
            .collect();
        let string = || match value {
            Raw::String(s) => Ok(s.clone()),
            _ => Err(corrupt()),
        };
        let boolean = || match value {
            Raw::Bool(b) => Ok(*b),
            _ => Err(corrupt()),
        };
        let number = || integer(value).ok_or_else(corrupt);
        match (folded.as_str(), value) {
            ("autominorversionupgrade", Raw::Null) => c.auto_minor = None,
            ("snapshotretentionlimit", Raw::Null) => c.retention = None,
            ("securitygroupids", Raw::Null) => c.security_groups.clear(),
            (_, Raw::Null) => (),
            ("description", _) => c.description = string()?,
            ("nodetype", _) => c.node_type = string()?,
            ("engine", _) => c.engine = string()?,
            ("engineversion", _) => c.engine_version = string()?,
            ("parametergroupname", _) => c.parameter_group_name = string()?,
            ("subnetgroupname", _) => c.subnet_group_name = string()?,
            ("securitygroupids", Raw::Array(items)) => {
                c.security_groups = items
                    .iter()
                    .map(|v| match v {
                        Raw::String(s) => Ok(s.clone()),
                        Raw::Null => Ok(String::new()),
                        _ => Err(corrupt()),
                    })
                    .collect::<Result<_>>()?
            }
            ("securitygroupids", _) => return Err(corrupt()),
            ("maintenancewindow", _) => c.maintenance_window = string()?,
            ("tlsenabled", _) => c.tls_enabled = boolean()?,
            ("aclname", _) => c.acl_name = string()?,
            ("autominorversionupgrade", _) => c.auto_minor = Some(boolean()?),
            ("networktype", _) => c.network_type = string()?,
            ("ipdiscovery", _) => c.discovery = string()?,
            ("snapshotretentionlimit", _) => c.retention = Some(number()?),
            ("numshards", _) => c.shards = number()?,
            ("numreplicaspershard", _) => c.replicas = number()?,
            ("phase", _) => c.phase = string()?,
            ("since", _) => c.since = number()?,
            _ => (),
        }
    }
    if c.phase.is_empty() || c.shards < 1 || c.acl_name.is_empty() {
        return Err(corrupt());
    }
    Ok(c)
}
fn num(i: i64) -> Raw {
    Raw::Number(i.to_string())
}
impl Cluster {
    pub(super) fn nodes(&self) -> i64 {
        self.shards.wrapping_mul(self.replicas.wrapping_add(1))
    }
    pub(super) fn status(&self, ms: i64) -> &str {
        if ms.wrapping_sub(self.since) < 2000 {
            &self.phase
        } else {
            "available"
        }
    }
    fn common(&self) -> Fields {
        let mut d = Fields::from([
            ("NodeType".into(), Raw::String(self.node_type.clone())),
            ("Engine".into(), Raw::String(self.engine.clone())),
            (
                "EngineVersion".into(),
                Raw::String(self.engine_version.clone()),
            ),
            ("TLSEnabled".into(), Raw::Bool(self.tls_enabled)),
            ("ACLName".into(), Raw::String(self.acl_name.clone())),
            ("NetworkType".into(), Raw::String(self.network_type.clone())),
        ]);
        for (key, value) in [
            ("Description", &self.description),
            ("ParameterGroupName", &self.parameter_group_name),
            ("SubnetGroupName", &self.subnet_group_name),
            ("MaintenanceWindow", &self.maintenance_window),
            ("IpDiscovery", &self.discovery),
        ] {
            if !value.is_empty() {
                d.insert(key.into(), Raw::String(value.clone()));
            }
        }
        if let Some(v) = self.auto_minor {
            d.insert("AutoMinorVersionUpgrade".into(), Raw::Bool(v));
        }
        if let Some(v) = self.retention {
            d.insert("SnapshotRetentionLimit".into(), num(v));
        }
        d
    }
    pub(super) fn stored(&self) -> Fields {
        let mut d = self.common();
        d.insert("NumShards".into(), num(self.shards));
        d.insert("NumReplicasPerShard".into(), num(self.replicas));
        d.insert("Phase".into(), Raw::String(self.phase.clone()));
        d.insert("Since".into(), num(self.since));
        if !self.security_groups.is_empty() {
            d.insert(
                "SecurityGroupIds".into(),
                Raw::Array(
                    self.security_groups
                        .iter()
                        .cloned()
                        .map(Raw::String)
                        .collect(),
                ),
            );
        }
        d
    }
    pub(super) fn view(&self, q: &Call<'_, '_, '_, '_>, r: &Row, status: &str) -> Raw {
        let mut d = self.common();
        d.insert("Name".into(), Raw::String(r.name.clone()));
        d.insert("ARN".into(), Raw::String(r.arn.clone()));
        d.insert("Status".into(), Raw::String(status.into()));
        d.insert("NumberOfShards".into(), num(self.shards));
        d.insert(
            "DataTiering".into(),
            Raw::String(self.node_type.starts_with("db.r6gd.").to_string()),
        );
        if !self.security_groups.is_empty() {
            let items = self
                .security_groups
                .iter()
                .map(|s| {
                    Raw::Object(Fields::from([(
                        "SecurityGroupId".into(),
                        Raw::String(s.clone()),
                    )]))
                })
                .collect();
            d.insert("SecurityGroups".into(), Raw::Array(items));
        }
        if !matches!(status, "creating" | "deleting")
            && let Some(port) = endpoint(q, r)
        {
            d.insert(
                "ClusterEndpoint".into(),
                Raw::Object(Fields::from([
                    ("Address".into(), Raw::String("127.0.0.1".into())),
                    ("Port".into(), num(i64::from(port))),
                ])),
            );
        }
        Raw::Object(d)
    }
}
