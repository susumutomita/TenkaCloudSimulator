//! Regional control planes in the catalog. Media/data endpoints do not
//! expand these lists. Elemental Inference uses every nonzero quota region.
use super::Fault;
pub(super) const ADVISOR: &[&str] = &[
    "us-east-1",
    "us-east-2",
    "us-west-2",
    "eu-west-1",
    "ap-northeast-2",
    "ap-southeast-2",
];
pub(super) fn regional(model: &str, region: &str) -> Result<(), Fault> {
    let (service, allowed): (&str, &[&str]) = match model {
        "chime-sdk-meetings" => (
            "Amazon Chime SDK meetings",
            &[
                "us-east-1",
                "us-west-2",
                "af-south-1",
                "ap-south-1",
                "ap-northeast-2",
                "ap-southeast-1",
                "ap-southeast-2",
                "ap-northeast-1",
                "ca-central-1",
                "eu-central-1",
                "eu-west-2",
                "il-central-1",
            ],
        ),
        "chime-sdk-messaging" => ("Amazon Chime SDK messaging", &["us-east-1", "eu-central-1"]),
        "continuum" if !matches!(region, "us-east-1" | "us-west-2") => {
            return Err(Fault::invalid(format!(
                "The preview of AWS Continuum for software supply chain is not available in {region}."
            )));
        }
        "wickr" => (
            "AWS Wickr",
            &[
                "us-east-1",
                "ap-southeast-1",
                "ap-southeast-2",
                "ap-northeast-1",
                "ca-central-1",
                "eu-central-1",
                "eu-west-2",
                "eu-north-1",
                "eu-central-2",
            ],
        ),
        "comprehendmedical" => (
            "Amazon Comprehend Medical",
            &[
                "us-east-1",
                "us-east-2",
                "us-west-2",
                "ap-southeast-2",
                "ca-central-1",
                "eu-west-1",
                "eu-west-2",
            ],
        ),
        "nova-act" => ("Amazon Nova Act", &["us-east-1"]),
        "connecthealth" => (
            "Amazon Connect Health",
            &["us-east-1", "us-west-2", "eu-west-2"],
        ),
        "elementalinference" => (
            "AWS Elemental Inference",
            &[
                "us-east-1",
                "us-west-2",
                "ap-southeast-2",
                "ap-south-1",
                "eu-west-1",
            ],
        ),
        "medical-imaging" => (
            "AWS HealthImaging",
            &[
                "us-east-1",
                "us-west-2",
                "ap-southeast-2",
                "eu-west-1",
                "eu-west-2",
            ],
        ),
        "devops-agent" => (
            "AWS DevOps Agent",
            &[
                "us-east-1",
                "us-east-2",
                "us-west-2",
                "ca-central-1",
                "sa-east-1",
                "ap-south-1",
                "ap-southeast-1",
                "ap-southeast-2",
                "ap-northeast-1",
                "ap-northeast-2",
                "eu-central-1",
                "eu-west-1",
                "eu-west-2",
                "eu-west-3",
                "eu-north-1",
                "us-gov-west-1",
            ],
        ),
        "workspaces-thin-client" => (
            "Amazon WorkSpaces Thin Client",
            &[
                "ap-south-1",
                "ca-central-1",
                "eu-central-1",
                "eu-west-1",
                "eu-west-2",
                "us-east-1",
                "us-west-2",
            ],
        ),
        _ => return Ok(()),
    };
    if allowed.contains(&region) {
        Ok(())
    } else {
        Err(Fault::invalid(format!(
            "{service} has no endpoint in {region}."
        )))
    }
}
