//! Dataset reads against a synthetic project snapshot.
use serde_json::json;
use tenka_sim_gcp::bigquery::{Names, parse, read_datasets};
use tenka_sim_rules::gcp::bigquery::{Collection, Error, Record};

const PROJECT: &str = "local-project";

fn dataset(id: &str, seq: i64) -> Record {
    let empty = Collection {
        project: PROJECT,
        dataset: None,
        records: &[],
    };
    let input = json!({
        "datasetReference": {"projectId": PROJECT, "datasetId": id},
        "location": "eu", "friendlyName": "Sample", "description": "Synthetic data",
        "labels": {"team": "demo"}
    });
    let (name, changes) = parse(&empty, None, &input).unwrap();
    empty.insert(name, changes, &[], seq, 1234, &Names).unwrap()
}

#[test]
fn list_pages_only_contain_summary_fields() {
    let records = [dataset("z", 1), dataset("_hidden", 2), dataset("a", 3)];
    let list = |query: &str| read_datasets(PROJECT, &records, None, query).unwrap();
    let first = list("maxResults=1");
    assert_eq!(
        first,
        json!({
            "kind": "bigquery#datasetList",
            "datasets": [{
                "kind": "bigquery#dataset", "id": "local-project:a",
                "datasetReference": {"projectId": PROJECT, "datasetId": "a"},
                "location": "EU", "friendlyName": "Sample", "labels": {"team": "demo"}
            }],
            "nextPageToken": "ZGF0YXNldHMKYQ"
        })
    );
    let next = list(&format!(
        "pageToken={}",
        first["nextPageToken"].as_str().unwrap()
    ));
    assert_eq!(next["datasets"].as_array().unwrap().len(), 1);
    assert_eq!(next["datasets"][0]["id"], "local-project:z");
    assert!(next.get("nextPageToken").is_none());
    assert_eq!(
        list("all=True&fields=datasets")["datasets"][0]["id"],
        "local-project:_hidden"
    );
    assert_eq!(list("maxResults=0"), json!({"kind":"bigquery#datasetList"}));
}

#[test]
fn get_reads_detail_and_projects_top_level_fields() {
    let records = [dataset("sample", 1)];
    let get = |id, query| read_datasets(PROJECT, &records, Some(id), query);
    let full = get("sample", "fields=*&alt=json").unwrap();
    assert_eq!(full["type"], "DEFAULT");
    assert_eq!(full["creationTime"], "1234");
    assert_eq!(full["lastModifiedTime"], "1234");
    assert_eq!(
        get("sample", "fields=description%2Cetag").unwrap(),
        json!({"description":"Synthetic data","etag":"MS4x"})
    );
    assert_eq!(
        get("absent", ""),
        Err(Error::new(
            404,
            "notFound",
            "Not found: Dataset local-project:absent"
        ))
    );
}

#[test]
fn read_parameters_are_specific_to_the_method() {
    for (id, query, message) in [
        (
            Some("sample"),
            "all=true",
            r#"Query parameter "all" is not supported by this method of the simulator."#,
        ),
        (
            None,
            "all=1",
            "Invalid value for all: it must be true or false.",
        ),
        (None, "maxResults=-1", "Invalid value for maxResults."),
        (
            None,
            "pageToken=dGFibGVzL2EKYg&maxResults=-1",
            "Invalid page token for this list.",
        ),
        (
            None,
            "fields=id&fields=kind",
            "Query parameter fields must appear once.",
        ),
        (
            None,
            "fields=datasets.id",
            "The simulator accepts only the names of top-level members in fields.",
        ),
        (None, "fields=%", "Malformed query parameters."),
    ] {
        assert_eq!(
            read_datasets(PROJECT, &[], id, query),
            Err(Error::invalid(message)),
            "{query}"
        );
    }
}
