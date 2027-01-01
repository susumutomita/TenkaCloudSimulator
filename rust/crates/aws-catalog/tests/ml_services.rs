#[path = "../src/forecast_baseline.rs"]
mod baseline;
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
