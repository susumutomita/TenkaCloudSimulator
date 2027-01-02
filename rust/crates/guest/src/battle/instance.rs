//! Compile resolved CloudFormation properties without touching the VM or DB.
//! Only a trusted runtime can bind the resulting plan to a pinned image set.
#[cfg(any(target_os = "linux", target_os = "macos"))]
pub mod backend;
#[cfg(any(target_os = "linux", target_os = "macos"))]
pub mod commands;
#[cfg(any(target_os = "linux", target_os = "macos"))]
pub mod fleet;
#[cfg(any(target_os = "linux", target_os = "macos"))]
pub mod nic;
mod properties;
#[cfg(any(target_os = "linux", target_os = "macos"))]
pub mod retirement;
#[cfg(any(target_os = "linux", target_os = "macos"))]
pub mod sessions;
#[cfg(test)]
mod tests;
use anyhow::{Context as _, Result, ensure};
use base64::{Engine, engine::general_purpose::STANDARD};
use properties::{field, groups, metadata_hops, user_data, validate};
use serde::{Serialize, Serializer};
use serde_json::Value;
use sha2::{Digest, Sha256};
use std::sync::Arc;

const LEASE: &str = "guest lease requires reconciliation or has invalid authority/state";
pub fn memory_mib(kind: &str) -> Result<u32> {
    match kind {
        "t3.micro" => Ok(1024),
        "t3.small" => Ok(2048),
        "t3.medium" => Ok(4096),
        _ => {
            anyhow::bail!("a local instance supports InstanceType t3.micro, t3.small and t3.medium")
        }
    }
}

fn id(stack: &str, logical: &str) -> String {
    let hash = Sha256::digest(format!("{stack}\0{logical}"));
    format!("i-{}", &format!("{hash:x}")[..17])
}

pub struct Compiled {
    stack: String,
    logical: String,
    id: String,
    properties: Value,
}

pub fn compile(stack: &str, logical: &str, mut p: Value) -> Result<Compiled> {
    properties::interface(&mut p)?;
    validate(&p)?;
    for key in [
        "ImageId",
        "InstanceType",
        "IamInstanceProfile",
        "SubnetId",
        "UserData",
    ] {
        ensure!(
            p[key].as_str().is_some_and(|s| !s.is_empty()),
            "instance requires {key}"
        );
    }
    memory_mib(field(&p, "InstanceType")?)?;
    metadata_hops(&p)?;
    properties::tags(&p["Tags"])?;
    user_data(&p, "instance")?;
    groups(&p, "instance ")?;
    Ok(Compiled {
        stack: stack.into(),
        logical: logical.into(),
        id: id(stack, logical),
        properties: p,
    })
}
impl Compiled {
    pub fn public_dns(&self) -> String {
        format!("{}.simulator.invalid", self.id)
    }
    pub fn instance_id(&self) -> &str {
        &self.id
    }
    pub fn properties(&self) -> &Value {
        &self.properties
    }
    /// The caller supplies only native same-stack profiles and their read-back roles.
    pub fn authorize(
        &self,
        region: &str,
        deleting: bool,
        profiles: &[(&str, &str)],
        mut check: impl FnMut(&str, &str) -> Result<()>,
    ) -> Result<()> {
        let arn = |kind: &str, id: &str| format!("arn:aws:ec2:{region}:000000000000:{kind}/{id}");
        let instance = arn("instance", &self.id);
        if deleting {
            return check("ec2:TerminateInstances", &instance);
        }
        let p = &self.properties;
        let name = field(p, "IamInstanceProfile")?;
        let (_, role) = profiles
            .iter()
            .find(|(n, r)| *n == name && !r.is_empty())
            .context("local instance requires a native same-stack instance profile")?;
        check(
            "iam:PassRole",
            &format!("arn:aws:iam::000000000000:role/{role}"),
        )?;
        let suffix = &self.id[2..];
        for resource in [
            instance.clone(),
            format!("arn:aws:ec2:{region}::image/{}", field(p, "ImageId")?),
            arn("subnet", field(p, "SubnetId")?),
            arn("network-interface", &format!("eni-{suffix}")),
            arn("volume", &format!("vol-{suffix}")),
        ] {
            check("ec2:RunInstances", &resource)?;
        }
        for g in groups(p, "")? {
            check("ec2:RunInstances", &arn("security-group", &g))?
        }
        if p["Tags"].as_array().is_some_and(|tags| !tags.is_empty()) {
            check("ec2:CreateTags", &instance)?
        }
        Ok(())
    }
}

fn encode<S: Serializer>(bytes: &[u8], s: S) -> Result<S::Ok, S::Error> {
    if bytes.is_empty() {
        return s.serialize_none();
    }
    s.serialize_str(&STANDARD.encode(bytes))
}
#[derive(Clone, Serialize)]
#[serde(rename_all = "PascalCase")]
pub struct Data {
    #[serde(rename = "StackID")]
    pub stack_id: String,
    pub region: String,
    #[serde(rename = "LogicalID")]
    pub logical_id: String,
    #[serde(rename = "InstanceID")]
    pub instance_id: String,
    #[serde(rename = "SubnetID")]
    pub subnet_id: String,
    pub profile_name: String,
    #[serde(rename = "ImageID")]
    pub image_id: String,
    pub instance_type: String,
    #[serde(rename = "SecurityGroupIDs")]
    pub security_group_ids: Vec<String>,
    #[serde(serialize_with = "encode")]
    pub user_data: Vec<u8>,
    pub metadata_hops: u8,
}
#[derive(Clone)]
pub struct Plan {
    data: Data,
    canonical: String,
    owner: Arc<()>,
}
impl Plan {
    pub fn data(&self) -> &Data {
        &self.data
    }
    pub fn canonical(&self) -> &str {
        &self.canonical
    }
    pub fn belongs_to(&self, images: &Images) -> bool {
        Arc::ptr_eq(&self.owner, &images.owner)
    }
}

pub struct Images {
    aliases: Vec<String>,
    owner: Arc<()>,
}
impl Images {
    pub fn new(aliases: Vec<String>) -> Self {
        Self {
            aliases,
            owner: Arc::new(()),
        }
    }
    pub fn public_parameter(&self, name: &str) -> Option<&str> {
        name.strip_prefix("/aws/service/ami-amazon-linux-latest/")
            .filter(|s| !s.is_empty())?;
        self.aliases.first().map(String::as_str)
    }
    pub fn prepare(&self, region: &str, c: &Compiled) -> Result<Plan> {
        self.prepare_resource(region, &c.stack, &c.logical, &c.id, &c.properties)
    }
    pub fn prepare_resource(
        &self,
        region: &str,
        stack: &str,
        logical: &str,
        physical: &str,
        p: &Value,
    ) -> Result<Plan> {
        validate(p)?;
        let image_id = field(p, "ImageId")?.to_owned();
        ensure!(
            self.aliases.contains(&image_id),
            "image is not configured in pinned runtime"
        );
        let instance_type = field(p, "InstanceType")?.to_owned();
        memory_mib(&instance_type)?;
        let metadata_hops = metadata_hops(p)?;
        let subnet_id = field(p, "SubnetId")?.to_owned();
        let profile_name = field(p, "IamInstanceProfile")?.to_owned();
        let user_data = user_data(p, "EC2")?;
        let security_group_ids = groups(p, "")?;
        let instance_id = id(stack, logical);
        ensure!(physical.is_empty() || physical == instance_id, LEASE);
        let data = Data {
            stack_id: stack.into(),
            region: region.into(),
            logical_id: logical.into(),
            instance_id,
            subnet_id,
            profile_name,
            image_id,
            instance_type,
            security_group_ids,
            user_data,
            metadata_hops,
        };
        self.plan(data)
    }
    /// The plan of a machine outside every stack and VPC. It has no role of its
    /// own, and its ID names its owner too.
    pub fn standalone(&self, region: &str, id: &str, user_data: Vec<u8>) -> Result<Plan> {
        self.plan(Data {
            stack_id: id.into(),
            region: region.into(),
            logical_id: String::new(),
            instance_id: id.into(),
            subnet_id: String::new(),
            profile_name: String::new(),
            image_id: self.aliases.first().context(LEASE)?.clone(),
            instance_type: "t3.micro".into(),
            security_group_ids: Vec::new(),
            user_data,
            metadata_hops: 1,
        })
    }
    fn plan(&self, data: Data) -> Result<Plan> {
        let canonical = serde_json::to_string(&data)?
            .replace('&', "\\u0026")
            .replace('<', "\\u003c")
            .replace('>', "\\u003e")
            .replace('\u{2028}', "\\u2028")
            .replace('\u{2029}', "\\u2029");
        Ok(Plan {
            data,
            canonical,
            owner: self.owner.clone(),
        })
    }
}
