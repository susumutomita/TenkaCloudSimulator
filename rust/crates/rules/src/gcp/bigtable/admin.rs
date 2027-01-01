//! Instances, clusters and app profiles are configuration: no node runs and
//! nothing is replicated.
use super::{Result, change, choose, is_host_id, is_short_id, missing, refusal, same};
use crate::gcp::rest::{invalid, quoted};
use alloc::{collections::BTreeMap, format, string::String, vec, vec::Vec};
use serde::{Deserialize, Serialize};

/// The simulator serves the requests to the tables of an instance, so the
/// instance and its clusters are READY.
const READY: &str = "READY";

#[derive(Clone, Debug, Default, Deserialize, Serialize)]
#[serde(default, rename_all = "camelCase")]
pub struct Instance {
    #[serde(skip_serializing_if = "String::is_empty")]
    pub name: String,
    pub display_name: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub state: String,
    #[serde(rename = "type")]
    pub kind: String,
    pub edition: String,
    #[serde(skip_serializing_if = "BTreeMap::is_empty")]
    pub labels: BTreeMap<String, String>,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub create_time: String,
}

/// Whether a character has the Unicode category Ll or Lo.
pub type LabelLetter = fn(char) -> bool;

impl Instance {
    fn accept(mut self, letter: LabelLetter) -> Result<Self> {
        if self.display_name.trim().is_empty() {
            return Err(invalid("instance.displayName is required."));
        }
        let kinds = &["PRODUCTION", "DEVELOPMENT"];
        self.kind = choose("instance.type", &self.kind, kinds)?.into();
        let editions = &["ENTERPRISE", "ENTERPRISE_PLUS"];
        self.edition = choose("instance.edition", &self.edition, editions)?.into();
        if self.labels.len() > 64 {
            return Err(invalid("An instance has at most 64 labels."));
        }
        let valid = |text: &str| {
            text.len() < 128
                && text.chars().count() <= 63
                && text
                    .chars()
                    .all(|c| letter(c) || c.is_numeric() || matches!(c, '_' | '-'))
        };
        for (key, value) in &self.labels {
            if !key.starts_with(letter) || !valid(key) || !valid(value) {
                return Err(invalid(format!(
                    "Label {} must have at most 63 lowercase letters, digits, underscores and hyphens in its key and value, less than 128 bytes in each, and a key that begins with a letter.",
                    quoted(key, 64)
                )));
            }
        }
        Ok(self)
    }

    /// A new instance with the full name path, whose ID is the last part of it.
    pub fn create(
        mut self,
        path: &str,
        clusters: usize,
        now: &str,
        letter: LabelLetter,
    ) -> Result<Self> {
        let id = path.rsplit_once("/instances/").map_or("", |(_, id)| id);
        if !is_host_id(id, 6..=33) || id.ends_with('-') {
            return Err(invalid(
                "instanceId must have 6 to 33 lowercase letters, digits and hyphens, begin with a letter and not end with a hyphen.",
            ));
        }
        if !self.state.is_empty() || !self.create_time.is_empty() {
            return Err(invalid(
                "instance.state and instance.createTime are output only.",
            ));
        }
        if clusters == 0 {
            return Err(invalid("clusters must hold at least one cluster."));
        }
        same("instance.name", &self.name, path)?;
        self.name.clear();
        self.create_time = now.into();
        self.accept(letter)
    }

    pub fn patch(mut self, mask: &str, given: &Self, letter: LabelLetter) -> Result<Self> {
        change(mask, |field| {
            match field {
                "displayName" => self.display_name.clone_from(&given.display_name),
                "labels" => self.labels.clone_from(&given.labels),
                "edition" => self.edition.clone_from(&given.edition),
                // Unspecified changes nothing.
                "type" if matches!(given.kind.as_str(), "" | "TYPE_UNSPECIFIED") => {}
                "type" => self.kind.clone_from(&given.kind),
                _ => return false,
            }
            true
        })?;
        self.accept(letter)
    }

    pub fn named(mut self, name: String) -> Self {
        self.name = name;
        self.state = READY.into();
        self
    }
}

/// A cluster has no nodes here: serveNodes and the autoscaling configuration
/// are what the caller asked for.
#[derive(Clone, Debug, Default, Deserialize, Serialize)]
#[serde(default, rename_all = "camelCase")]
pub struct Cluster {
    #[serde(skip_serializing_if = "String::is_empty")]
    pub name: String,
    pub location: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub state: String,
    #[serde(skip_serializing_if = "is_zero")]
    pub serve_nodes: i32,
    pub node_scaling_factor: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub cluster_config: Option<ClusterConfig>,
    pub default_storage_type: String,
}

fn is_zero(n: &i32) -> bool {
    *n == 0
}

#[derive(Clone, Debug, Default, Deserialize, Serialize)]
#[serde(default, rename_all = "camelCase")]
pub struct ClusterConfig {
    #[serde(skip_serializing_if = "Option::is_none")]
    pub cluster_autoscaling_config: Option<Autoscaling>,
}

#[derive(Clone, Debug, Default, Deserialize, Serialize)]
#[serde(default, rename_all = "camelCase")]
pub struct Autoscaling {
    pub autoscaling_limits: Limits,
    pub autoscaling_targets: Targets,
}

#[derive(Clone, Debug, Default, Deserialize, Serialize)]
#[serde(default, rename_all = "camelCase")]
pub struct Limits {
    pub min_serve_nodes: i32,
    pub max_serve_nodes: i32,
}

#[derive(Clone, Debug, Default, Deserialize, Serialize)]
#[serde(default, rename_all = "camelCase")]
pub struct Targets {
    pub cpu_utilization_percent: i32,
    pub storage_utilization_gib_per_node: i32,
}

impl Cluster {
    fn is_automatic(&self) -> bool {
        let config = self.cluster_config.as_ref();
        config.is_some_and(|c| c.cluster_autoscaling_config.is_some())
    }

    /// places is the location of a zone without the zone.
    fn accept(mut self, places: &str, zones: &[String]) -> Result<Self> {
        let zone = self.location.strip_prefix(places);
        if !zone.is_some_and(|zone| zones.iter().any(|z| z == zone)) {
            return Err(invalid(format!(
                "cluster.location must be {places}ZONE with one of the zones {}.",
                zones.join(", ")
            )));
        }
        let member = "cluster.defaultStorageType";
        self.default_storage_type =
            choose(member, &self.default_storage_type, &["SSD", "HDD"])?.into();
        let factors = &["NODE_SCALING_FACTOR_1X", "NODE_SCALING_FACTOR_2X"];
        let member = "cluster.nodeScalingFactor";
        self.node_scaling_factor = choose(member, &self.node_scaling_factor, factors)?.into();
        let mut nodes = vec![self.serve_nodes];
        if !self.is_automatic() {
            self.cluster_config = None;
        }
        let config = self.cluster_config.as_mut();
        if let Some(scaling) = config.and_then(|c| c.cluster_autoscaling_config.as_mut()) {
            let (low, high) = match self.default_storage_type.as_str() {
                "HDD" => (8192, 16_384),
                _ => (2560, 5120),
            };
            let targets = &mut scaling.autoscaling_targets;
            if targets.storage_utilization_gib_per_node == 0 {
                targets.storage_utilization_gib_per_node = low;
            }
            let (min, max) = (
                scaling.autoscaling_limits.min_serve_nodes,
                scaling.autoscaling_limits.max_serve_nodes,
            );
            nodes.extend([min, max]);
            if self.serve_nodes != 0 {
                return Err(invalid(
                    "A cluster has serveNodes or clusterConfig.clusterAutoscalingConfig, not both.",
                ));
            }
            if min < 1 || max < min || i64::from(max) > 10 * i64::from(min) {
                return Err(invalid(
                    "autoscalingLimits must have minServeNodes of at least 1 and maxServeNodes from that to ten times that.",
                ));
            }
            if !(10..=80).contains(&targets.cpu_utilization_percent) {
                return Err(invalid("cpuUtilizationPercent must be from 10 to 80."));
            }
            if !(low..=high).contains(&targets.storage_utilization_gib_per_node) {
                return Err(invalid(format!(
                    "storageUtilizationGibPerNode must be from {low} to {high} for this storage type."
                )));
            }
        }
        let paired = self.node_scaling_factor == "NODE_SCALING_FACTOR_2X";
        if nodes.iter().any(|n| *n < 0 || paired && n % 2 != 0) {
            return Err(invalid(
                "Node counts cannot be negative, and must be even with NODE_SCALING_FACTOR_2X.",
            ));
        }
        Ok(self)
    }

    /// A new cluster with the full name path. others are the clusters of the
    /// instance with their full names.
    pub fn create<'a>(
        mut self,
        path: &str,
        places: &str,
        zones: &[String],
        mut others: impl Iterator<Item = (&'a str, &'a Self)>,
    ) -> Result<Self> {
        let id = path.split_once("/clusters/").map_or("", |(_, id)| id);
        if !is_host_id(id, 6..=40) {
            return Err(invalid(
                "A cluster ID must have 6 to 40 lowercase letters, digits and hyphens and begin with a letter.",
            ));
        }
        if !self.state.is_empty() {
            return Err(invalid("cluster.state is output only."));
        }
        same("cluster.name", &self.name, path)?;
        self = self.accept(places, zones)?;
        if others.any(|(name, other)| other.location == self.location && name != path) {
            return Err(invalid(format!(
                "A zone can hold one cluster of an instance; {} has one.",
                self.location
            )));
        }
        self.name.clear();
        Ok(self)
    }

    pub fn patch(
        mut self,
        mask: &str,
        given: &Self,
        places: &str,
        zones: &[String],
    ) -> Result<Self> {
        let mut counted = false;
        change(mask, |field| {
            match field {
                "serveNodes" => counted = true,
                "clusterConfig" | "clusterConfig.clusterAutoscalingConfig" => {
                    self.cluster_config.clone_from(&given.cluster_config);
                }
                _ => return false,
            }
            true
        })?;
        if self.is_automatic() {
            if counted && given.is_automatic() && given.serve_nodes != 0 {
                return Err(invalid(
                    "An update cannot set both serveNodes and clusterAutoscalingConfig.",
                ));
            }
            self.serve_nodes = 0; // The reference ignores a count while autoscaling is on.
        } else if counted {
            self.serve_nodes = given.serve_nodes;
        } else if self.serve_nodes == 0 {
            return Err(invalid(
                "Set serveNodes in the update that turns autoscaling off.",
            ));
        }
        self.accept(places, zones)
    }

    pub fn named(mut self, name: String) -> Self {
        self.name = name;
        self.state = READY.into();
        self
    }
}

/// An app profile decides which data requests are allowed.
#[derive(Clone, Debug, Default, Deserialize, Serialize)]
#[serde(default, rename_all = "camelCase")]
pub struct AppProfile {
    #[serde(skip_serializing_if = "String::is_empty")]
    pub name: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub etag: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub description: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub single_cluster_routing: Option<SingleCluster>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub multi_cluster_routing_use_any: Option<MultiCluster>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub standard_isolation: Option<Isolation>,
}

#[derive(Clone, Debug, Default, Deserialize, Serialize)]
#[serde(default, rename_all = "camelCase")]
pub struct SingleCluster {
    pub cluster_id: String,
    pub allow_transactional_writes: bool,
}

#[derive(Clone, Debug, Default, Deserialize, Serialize)]
#[serde(default, rename_all = "camelCase")]
pub struct MultiCluster {
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub cluster_ids: Vec<String>,
}

#[derive(Clone, Debug, Default, Deserialize, Serialize)]
#[serde(default)]
pub struct Isolation {
    pub priority: String,
}

impl AppProfile {
    /// The rule of the reference for the profile that Bigtable creates with an
    /// instance.
    pub fn first(clusters: &[&str]) -> Self {
        let mut profile = Self::default();
        match clusters {
            [one] => {
                profile.single_cluster_routing = Some(SingleCluster {
                    cluster_id: (*one).into(),
                    allow_transactional_writes: true,
                });
            }
            _ => profile.multi_cluster_routing_use_any = Some(MultiCluster::default()),
        }
        profile
    }

    /// The clusters that the profile names.
    fn clusters(&self) -> &[String] {
        match (
            &self.single_cluster_routing,
            &self.multi_cluster_routing_use_any,
        ) {
            (Some(single), _) => core::slice::from_ref(&single.cluster_id),
            (None, Some(multi)) => &multi.cluster_ids,
            (None, None) => &[],
        }
    }

    pub fn routes_to(&self, cluster: &str) -> bool {
        self.clusters().iter().any(|id| id == cluster)
    }

    pub fn is_transactional(&self) -> bool {
        let single = self.single_cluster_routing.as_ref();
        single.is_some_and(|s| s.allow_transactional_writes)
    }

    /// Checks a profile of the instance with that full name, which has these
    /// clusters, and gives the profile a new etag.
    pub fn accept(mut self, instance: &str, clusters: &[&str], etag: String) -> Result<Self> {
        if self.single_cluster_routing.is_some() == self.multi_cluster_routing_use_any.is_some() {
            return Err(invalid(
                "An app profile must have either singleClusterRouting or multiClusterRoutingUseAny.",
            ));
        }
        if let Some(id) = self
            .clusters()
            .iter()
            .find(|id| !clusters.contains(&id.as_str()))
        {
            return Err(missing(&format!("{instance}/clusters/{id}")));
        }
        self.name.clear();
        self.etag = etag;
        let isolation = self.standard_isolation.get_or_insert_default();
        let priorities = &["PRIORITY_HIGH", "PRIORITY_MEDIUM", "PRIORITY_LOW"];
        let member = "standardIsolation.priority";
        isolation.priority = choose(member, &isolation.priority, priorities)?.into();
        Ok(self)
    }

    pub fn check_id(id: &str) -> Result<()> {
        if is_short_id(id) {
            return Ok(());
        }
        Err(invalid(
            "appProfileId must have 1 to 50 letters, digits, underscores, hyphens and dots and begin with a letter, digit or underscore.",
        ))
    }

    pub fn patch(mut self, mask: &str, given: &Self) -> Result<Self> {
        if !given.etag.is_empty() && given.etag != self.etag {
            return Err(refusal(
                409,
                "ABORTED",
                "The etag is not the current one: the app profile has changed.",
            ));
        }
        // Without a mask every field is replaced.
        let all = "description,standardIsolation,singleClusterRouting";
        change(if mask.is_empty() { all } else { mask }, |field| {
            match field {
                "description" => self.description.clone_from(&given.description),
                "etag" => {}
                "singleClusterRouting" | "multiClusterRoutingUseAny" => {
                    self.single_cluster_routing
                        .clone_from(&given.single_cluster_routing);
                    self.multi_cluster_routing_use_any
                        .clone_from(&given.multi_cluster_routing_use_any);
                }
                "standardIsolation" => self
                    .standard_isolation
                    .clone_from(&given.standard_isolation),
                _ => return false,
            }
            true
        })?;
        Ok(self)
    }

    pub fn named(mut self, name: String) -> Self {
        self.name = name;
        self
    }
}
