#[path = "../src/forecast_baseline.rs"]
mod baseline;
#[path = "../src/bedrock_foundation.rs"]
mod bedrock;
#[test]
fn list_and_read_never_probe_before_iam() {
    use bedrock::*;
    let region = "us-east-1";
    let id = "local.fixture";
    let arn = "arn:aws:bedrock:us-east-1::foundation-model/local.fixture";
    let model = || Model {
        id: id.into(),
        arn: arn.into(),
    };
    let registry = || {
        [
            "global.example",
            "local.a",
            "local.bad:",
            "local.a2:2:3:4",
            "local.Case",
            id,
        ]
        .map(String::from)
        .to_vec()
    };
    assert_eq!(
        inventory(
            region,
            None,
            |a, r| a == "bedrock:ListFoundationModels" && r == "*",
            registry
        ),
        Ok(Reply::Summaries(vec![model()]))
    );
    for label in [id, arn] {
        assert_eq!(
            inventory(
                region,
                Some(label),
                |a, r| a == "bedrock:GetFoundationModel" && r == arn,
                registry
            ),
            Ok(Reply::Details(model()))
        );
    }
    for label in [None, Some("local.unknown"), Some(id)] {
        assert_eq!(
            inventory(region, label, |_, _| false, || panic!()),
            Err(Error::Denied)
        );
    }
    assert_eq!(
        inventory("us-west-2", Some(arn), |_, _| panic!(), || panic!()),
        Err(Error::InvalidArn)
    );
    assert_eq!(
        inventory(region, Some("global.example"), |_, _| true, registry),
        Err(Error::NotFound)
    );
}
#[test]
fn seasonal_samples_and_short_history() {
    use baseline::*;
    let mut values = vec![0.0; 21];
    for (i, value) in [2., 3., 101.].into_iter().enumerate() {
        values[i * 7] = value;
        values[i * 7 + 1] = 11. + i as f64;
    }
    let out = forecast(&values, "D", 9, &["0.10", ".5", "mean"], 1).unwrap();
    assert_eq!(out["mean"][..2], [106. / 3., 12.]);
    assert_eq!(out["p10"][..2], [2., 11.]);
    assert_eq!(out["p50"][..2], [3., 12.]);
    assert_eq!(out["mean"][7..], out["mean"][..2]);
    let short = forecast(&[1., 4., 10.], "W", 3, &["mean", "0.99", ".01"], 1).unwrap();
    assert_eq!(short["mean"], [5.; 3]);
    assert_eq!(short["p99"], [10.; 3]);
    assert_eq!(short["p1"], [1.; 3]);
    assert_eq!(
        forecast(&values, "7H", 2, &["mean"], 1),
        Err(Error::Frequency)
    );
    assert_eq!(
        forecast(&values, "D", 1, &["0.1", ".10"], 1),
        Err(Error::Types)
    );
    assert_eq!(
        forecast(&values, "D", 500, &["mean", ".50"], 101),
        Err(Error::Limit)
    );
    assert_eq!(forecast(&values, "D", 1, &["0.00"], 1), Err(Error::Types));
}
#[test]
fn no_empty_model_lookup() {
    assert_eq!(
        bedrock::inventory("us-east-1", Some(""), |_, _| panic!(), || panic!()),
        Err(bedrock::Error::InvalidInput)
    )
}
