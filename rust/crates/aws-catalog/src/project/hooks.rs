use super::*;

pub(super) fn unsupported(call: &Context<'_>) -> Failure {
    Fault {
        kind: "unimplemented".into(),
        message: format!(
            "The simulator does not implement {} {}.",
            call.service.definition().title,
            call.name
        ),
    }
    .into()
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum View {
    DocDb,
    LexLocale,
    Aurora,
    MedicalImaging,
    EntityWorkflows,
    RedshiftCluster,
    BeanstalkTemplates,
    Pca,
    ElastiCache,
    Fsx,
    Acm,
    AppRunnerAssociation,
    License,
    ProfilingGroup,
    CloudHsm,
    PcsEndpoints,
    MediaConvertCounts,
    DeviceFarmUrl,
    MediaPackageChannel,
}

/// Callbacks default to a refusal, never to an undecorated response.
pub trait Hooks {
    fn pcs_effective(&mut self, call: &Context<'_>, _row: &Row) -> Result<Row, Failure> {
        Err(unsupported(call))
    }
    fn project_response(
        &mut self,
        call: &Context<'_>,
        _res: &Value,
        _document: &mut Fields,
    ) -> Result<(), Failure> {
        Err(unsupported(call))
    }
    fn decorate(
        &mut self,
        _view: View,
        call: &Context<'_>,
        _res: &Value,
        _row: &Row,
        _shape: &str,
        _document: &mut Fields,
    ) -> Result<(), Failure> {
        Err(unsupported(call))
    }
    fn answer(&mut self, call: &Context<'_>, _row: &Row) -> Result<Fields, Failure> {
        Err(unsupported(call))
    }
}
impl Hooks for () {}

pub(super) fn direct(service: &str, kind: &str, shape: &str, workflows: bool) -> Option<View> {
    match (service, kind) {
        ("entityresolution", "schemaMapping") if workflows => Some(View::EntityWorkflows),
        ("lexv2-models", "botLocale") => Some(View::LexLocale),
        ("mediapackage", "channel") => Some(View::MediaPackageChannel),
        ("license-manager", "licenseConfiguration")
            if shape == "GetLicenseConfigurationResponse" =>
        {
            Some(View::License)
        }
        _ => None,
    }
}

impl Projection<'_, '_> {
    pub(super) fn views(
        &mut self,
        res: &Value,
        row: &Row,
        shape: &str,
        doc: &mut Fields,
    ) -> Result<(), Failure> {
        let service = self.call.service.definition().model.as_str();
        let kind = res["Kind"].as_str().unwrap_or_default();
        let Some(view) = view(service, kind, shape, doc.contains_key("Status")) else {
            return Ok(());
        };
        if view == View::Aurora {
            self.hooks
                .decorate(View::DocDb, self.call, res, row, shape, doc)?;
        }
        self.hooks.decorate(view, self.call, res, row, shape, doc)
    }
}

pub(crate) fn view(service: &str, kind: &str, shape: &str, status: bool) -> Option<View> {
    Some(match (service, kind) {
        ("rds", _) => View::Aurora,
        ("lexv2-models", "botLocale") => View::LexLocale,
        ("medical-imaging", "datastore") => View::MedicalImaging,
        ("entityresolution", "schemaMapping") => View::EntityWorkflows,
        ("redshift", "cluster") => View::RedshiftCluster,
        ("elasticbeanstalk", "application") => View::BeanstalkTemplates,
        ("acm-pca", _) => View::Pca,
        ("elasticache", _) => View::ElastiCache,
        ("fsx", "fileSystem" | "volume") => View::Fsx,
        ("acm", _) if status || shape == "CertificateSummary" => View::Acm,
        ("apprunner", "autoScalingConfiguration") => View::AppRunnerAssociation,
        ("license-manager", "licenseConfiguration") => View::License,
        ("codeguruprofiler", "profilingGroup") => View::ProfilingGroup,
        ("cloudhsmv2", "cluster") => View::CloudHsm,
        ("pcs", _) if shape == "Cluster" => View::PcsEndpoints,
        ("mediaconvert", "queue") => View::MediaConvertCounts,
        ("devicefarm", "upload") => View::DeviceFarmUrl,
        ("mediapackage", "channel") => View::MediaPackageChannel,
        _ => return None,
    })
}
