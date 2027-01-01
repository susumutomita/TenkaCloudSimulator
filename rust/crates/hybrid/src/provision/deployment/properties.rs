//! The properties of a deployment.
use super::{MAX_KEY, fault, refuse};
use crate::provision::{
    error::Result,
    json::{self, Json},
};
use std::collections::BTreeMap;
use tenka_sim_rules::cfn::{Object, Value};

/// Each field has the name of the property.
#[derive(Clone, Debug, Default, PartialEq)]
pub struct BucketDeployment {
    pub source_bucket_names: Vec<String>,
    pub source_object_keys: Vec<String>,
    pub source_markers: Vec<Object>,
    pub source_markers_config: Vec<MarkersConfig>,
    pub destination_bucket_name: String,
    pub destination_bucket_key_prefix: String,
    pub destination_bucket_arn: Option<Value>,
    pub extract: bool,
    pub retain_on_delete: bool,
    pub prune: bool,
    pub output_object_keys: bool,
    pub output_object_version_ids: bool,
    pub exclude: Vec<String>,
    pub include: Vec<String>,
    pub user_metadata: BTreeMap<String, String>,
    pub system_metadata: BTreeMap<String, String>,
    pub distribution_id: String,
    pub distribution_paths: Vec<String>,
    pub wait_for_distribution_invalidation: bool,
    /// The function that the template asked to do the work.
    pub tenka_function: DeploymentFunction,
}

/// Names a function and its logical ID.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct DeploymentFunction {
    pub logical_id: String,
    pub name: String,
}

/// How the markers of one source are written.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct MarkersConfig {
    pub json_escape: bool,
    pub marker_encodings: BTreeMap<String, String>,
}

/// A value that a property can have. There is none for a value of another type.
trait Property: Sized {
    fn read(json: &Json) -> Option<Self>;
}

impl Property for String {
    fn read(json: &Json) -> Option<Self> {
        match json {
            Json::Null => Some(Self::new()),
            Json::String(text) => Some(text.clone()),
            _ => None,
        }
    }
}

/// CloudFormation may send a boolean as text. The function reads "True" as true for one
/// property and as false for another, so only the text that CloudFormation writes for a
/// boolean is one.
impl Property for bool {
    fn read(json: &Json) -> Option<Self> {
        match json {
            Json::Bool(value) => Some(*value),
            Json::String(text) => text.parse().ok(),
            _ => None,
        }
    }
}

impl Property for Value {
    fn read(json: &Json) -> Option<Self> {
        Some(json.clone().into())
    }
}

/// A value of any type, or null for none.
impl Property for Option<Value> {
    fn read(json: &Json) -> Option<Self> {
        Some(Some(json.clone().into()).filter(|value| *value != Value::Null))
    }
}

impl<T: Property> Property for Vec<T> {
    fn read(json: &Json) -> Option<Self> {
        match json {
            Json::Null => Some(Self::new()),
            Json::Array(items) => items.iter().map(T::read).collect(),
            _ => None,
        }
    }
}

impl<T: Property> Property for BTreeMap<String, T> {
    fn read(json: &Json) -> Option<Self> {
        match json {
            Json::Null => Some(Self::new()),
            Json::Object(members) => members
                .iter()
                .map(|(name, value)| Some((name.clone(), T::read(value)?)))
                .collect(),
            _ => None,
        }
    }
}

impl Property for MarkersConfig {
    fn read(json: &Json) -> Option<Self> {
        is_struct(json).then_some(())?;
        let encodings = json.field("MarkerEncodings").unwrap_or(&Json::Null);
        Some(Self {
            json_escape: json.field("jsonEscape").map_or(Some(false), bool::read)?,
            marker_encodings: Property::read(encodings)?,
        })
    }
}

impl Property for DeploymentFunction {
    fn read(json: &Json) -> Option<Self> {
        Some(Self {
            logical_id: json.text_field("LogicalId")?,
            name: json.text_field("Name")?,
        })
    }
}

fn is_struct(json: &Json) -> bool {
    matches!(json, Json::Null | Json::Object(_))
}

/// The properties of a request by their exact name. The last value of a name counts.
struct Stated(BTreeMap<String, Json>);

impl Stated {
    /// Reads each property by itself, so that a failure can name it.
    fn read<T: Property>(&self, name: &'static str, default: T) -> Result<T> {
        match self.0.get(name) {
            None => Ok(default),
            Some(json) => {
                T::read(json).ok_or_else(|| fault(name, "the value has the wrong type").into())
            }
        }
    }
}

/// Reads the properties of a custom resource request.
pub fn parse_bucket_deployment(properties: &[u8]) -> Result<BucketDeployment> {
    let stated = match json::parse(properties).map(|text| text.json) {
        Some(Json::Null) => Stated(BTreeMap::new()),
        Some(Json::Object(members)) => Stated(members.into_iter().collect()),
        _ => return refuse("ResourceProperties", "not an object"),
    };
    let mut d = BucketDeployment {
        source_bucket_names: stated.read("SourceBucketNames", Vec::new())?,
        source_object_keys: stated.read("SourceObjectKeys", Vec::new())?,
        source_markers: stated.read("SourceMarkers", Vec::new())?,
        source_markers_config: stated.read("SourceMarkersConfig", Vec::new())?,
        destination_bucket_name: stated.read("DestinationBucketName", String::new())?,
        destination_bucket_key_prefix: stated.read("DestinationBucketKeyPrefix", String::new())?,
        destination_bucket_arn: stated.read("DestinationBucketArn", None)?,
        extract: stated.read("Extract", true)?,
        retain_on_delete: stated.read("RetainOnDelete", true)?,
        prune: stated.read("Prune", true)?,
        output_object_keys: stated.read("OutputObjectKeys", true)?,
        output_object_version_ids: stated.read("OutputObjectVersionIds", false)?,
        exclude: stated.read("Exclude", Vec::new())?,
        include: stated.read("Include", Vec::new())?,
        user_metadata: stated.read("UserMetadata", BTreeMap::new())?,
        system_metadata: stated.read("SystemMetadata", BTreeMap::new())?,
        distribution_id: stated.read("DistributionId", String::new())?,
        distribution_paths: stated.read("DistributionPaths", Vec::new())?,
        wait_for_distribution_invalidation: stated.read("WaitForDistributionInvalidation", true)?,
        tenka_function: stated.read("TenkaFunction", DeploymentFunction::default())?,
    };
    d.check()?;
    // The function reads one slash as no prefix. Any other slash is a part of the keys.
    if d.destination_bucket_key_prefix == "/" {
        d.destination_bucket_key_prefix.clear();
    }
    if !stated.0.contains_key("DistributionPaths") {
        let prefix = d.prefix();
        let prefix = prefix.strip_prefix('/').unwrap_or(&prefix);
        d.distribution_paths = vec![format!("/{prefix}*")];
    }
    if !d.distribution_id.is_empty() && d.distribution_paths.is_empty() {
        return refuse(
            "DistributionPaths",
            "the list is empty, and an invalidation needs a path",
        );
    }
    Ok(d)
}

/// Reads where the files were before an update. No other old property matters: in a
/// rollback, they are the ones that failed. The function does not read an old slash as no
/// prefix.
pub fn parse_old_destination(properties: &[u8]) -> Result<BucketDeployment> {
    let old = json::parse(properties).and_then(|text| {
        Some(BucketDeployment {
            destination_bucket_name: text.json.text_field("DestinationBucketName")?,
            destination_bucket_key_prefix: text.json.text_field("DestinationBucketKeyPrefix")?,
            ..BucketDeployment::default()
        })
    });
    match old.filter(|old| !old.destination_bucket_name.is_empty()) {
        Some(old) => Ok(old),
        None => refuse("OldResourceProperties", "no valid destination"),
    }
}

impl BucketDeployment {
    fn check(&self) -> Result {
        let sources = self.source_bucket_names.len();
        if self.destination_bucket_name.is_empty() {
            return refuse("DestinationBucketName", "missing");
        } else if sources == 0 {
            return refuse("SourceBucketNames", "missing");
        } else if sources != self.source_object_keys.len() {
            return refuse(
                "SourceObjectKeys",
                "each source needs one bucket and one key",
            );
        } else if self.source_markers.len() > sources {
            return refuse("SourceMarkers", "more markers than sources");
        }
        for key in &self.source_object_keys {
            if key.is_empty() {
                return refuse("SourceObjectKeys", "a key is empty");
            } else if key.len() > MAX_KEY {
                return refuse("SourceObjectKeys", "a key is longer than 1024 bytes");
            } else if key.ends_with('/') && (!self.extract || self.output_object_version_ids) {
                return refuse(
                    "SourceObjectKeys",
                    "a key that ends with a slash has no file name, which Extract and OutputObjectVersionIds need",
                );
            }
        }
        Ok(())
    }

    /// The JSON text of the ARN that the template gives its bucket.
    pub fn bucket_arn(&self) -> Option<String> {
        let arn = self.destination_bucket_arn.as_ref()?;
        Some(json::text(arn, json::Html::Keep))
    }

    /// Ends with a slash unless it is empty.
    pub fn prefix(&self) -> String {
        let prefix = &self.destination_bucket_key_prefix;
        if prefix.is_empty() || prefix.ends_with('/') {
            prefix.clone()
        } else {
            format!("{prefix}/")
        }
    }

    /// Names the bucket and the prefix. The name of a bucket has no slash, so one of two
    /// places holds the other if its text begins the other one.
    pub fn place(&self) -> String {
        format!("{}/{}", self.destination_bucket_name, self.prefix())
    }
}
