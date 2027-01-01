use super::{
    ARN, CREATE, Connection, Fault, Value, call, counts, json, milestone, params, run, seed,
};
const LENS: &str =
    "arn:aws:wellarchitected:us-east-1:000000000000:lens/abcdefabcdefabcdefabcdefabcdefab";
const ATTACH: &str = "AssociateLenses";
const DETACH: &str = "DisassociateLenses";
fn initialize(db: &Connection) {
    seed(db);
    let spec = json!({"schemaVersion":"2021-11-01","name":"Local","description":"Settings","pillars":[{
        "id":"local","name":"Local","questions":[{
            "id":"question","title":"Schedule","description":"Routine",
            "choices":[{"id":"weekly","title":"Weekly"},{"id":"daily","title":"Daily"},{"id":"none","title":"None"}],
            "riskRules":[{"condition":"weekly && daily","risk":"NO_RISK"},{"condition":"(weekly || daily) && !none","risk":"MEDIUM_RISK"},{"condition":"default","risk":"HIGH_RISK"}]
        }]
    }]});
    db.execute_batch("DELETE FROM aws_wa_reviews; UPDATE aws_catalog_resources SET document=json_set(document,'$.Lenses',json('[]'));").unwrap();
    db.execute(
        "UPDATE aws_wa_lenses SET arn=?,spec=?",
        params![LENS, spec.to_string()],
    )
    .unwrap();
}
fn aliases() -> Value {
    json!({"LensAliases":[LENS]})
}
fn current(db: &mut Connection) -> Value {
    call(db, "GetWorkload", json!({})).unwrap()["Workload"].clone()
}
fn review(db: &Connection) -> (String, String) {
    db.query_row(
        "SELECT answers,updated FROM aws_wa_reviews WHERE workload=? AND lens=?",
        params![ARN, LENS],
        |r| Ok((r.get(0)?, r.get(1)?)),
    )
    .unwrap()
}
#[test]
fn answers_survive_detach_and_reopen_without_rewriting_history() {
    let file = tempfile::NamedTempFile::new().unwrap();
    let mut db = Connection::open(file.path()).unwrap();
    initialize(&db);
    call(&mut db, ATTACH, aliases()).unwrap();
    assert_eq!(current(&mut db)["RiskCounts"], json!({"UNANSWERED":1}));
    call(&mut db, CREATE, milestone("baseline")).unwrap();
    for (choices, applicable, risk) in [
        (json!(["weekly"]), true, "MEDIUM"),
        (json!(["weekly", "daily"]), true, "NONE"),
        (json!(["weekly", "none"]), true, "HIGH"),
        (json!([]), false, "NOT_APPLICABLE"),
    ] {
        let answers = json!({"question":{"Selected":choices,"Applicable":applicable,"Notes":"latest","Reason":""}});
        db.execute(
            "UPDATE aws_wa_reviews SET answers=?,updated='changed'",
            [answers.to_string()],
        )
        .unwrap();
        let before = review(&db);
        call(&mut db, DETACH, aliases()).unwrap();
        assert!(current(&mut db).get("RiskCounts").is_none());
        drop(db);
        db = Connection::open(file.path()).unwrap();
        db.execute_batch("PRAGMA foreign_keys=ON").unwrap();
        call(&mut db, ATTACH, aliases()).unwrap();
        assert_eq!(review(&db), before);
        assert_eq!(current(&mut db)["RiskCounts"], json!({(risk):1}));
    }
    let old = call(&mut db, "GetMilestone", json!({"MilestoneNumber":1})).unwrap();
    assert_eq!(
        old["Milestone"]["Workload"]["RiskCounts"],
        json!({"UNANSWERED":1})
    );
}
#[test]
fn invalid_batch_or_incomplete_transfer_preserves_current_review() {
    let mut db = Connection::open_in_memory().unwrap();
    initialize(&db);
    db.execute("UPDATE aws_wa_lenses SET version=''", [])
        .unwrap();
    assert_eq!(call(&mut db, ATTACH, aliases()), Err(Fault::Conflict));
    db.execute("UPDATE aws_wa_lenses SET version='1'", [])
        .unwrap();
    assert_eq!(
        run(&mut db, ATTACH, aliases(), "denied", 100),
        Err(Fault::Denied)
    );
    call(&mut db, ATTACH, aliases()).unwrap();
    let before = review(&db);
    assert_eq!(
        run(&mut db, DETACH, aliases(), "denied", 100),
        Err(Fault::Denied)
    );
    assert_eq!(
        call(&mut db, DETACH, json!({"LensAliases":[LENS,LENS]})),
        Err(Fault::Invalid)
    );
    assert_eq!(
        call(&mut db, DETACH, json!({"LensAliases":[LENS,"missing"]})),
        Err(Fault::Missing)
    );
    db.execute_batch("CREATE TEMP TRIGGER lost AFTER UPDATE ON aws_catalog_resources BEGIN DELETE FROM aws_wa_detached_reviews; END;").unwrap();
    assert_eq!(call(&mut db, DETACH, aliases()), Err(Fault::Storage));
    assert_eq!(counts(&db), (2, 0, 0));
    assert_eq!(review(&db), before);
    db.execute_batch("DROP TRIGGER lost").unwrap();
    call(&mut db, DETACH, aliases()).unwrap();
    db.execute_batch("CREATE TEMP TRIGGER lost AFTER INSERT ON aws_wa_reviews BEGIN DELETE FROM aws_wa_reviews; END;").unwrap();
    assert_eq!(call(&mut db, ATTACH, aliases()), Err(Fault::Storage));
    assert_eq!(counts(&db), (3, 0, 0));
    db.execute_batch("DROP TRIGGER lost").unwrap();
    call(&mut db, ATTACH, aliases()).unwrap();
    assert_eq!(review(&db), before);
}

#[test]
fn public_aliases_count_toward_limit_and_prevent_partial_totals() {
    let mut db = Connection::open_in_memory().unwrap();
    initialize(&db);
    let aliases20: Vec<_> = (0..20).map(|i| format!("alias-{i}")).collect();
    db.execute(
        "UPDATE aws_catalog_resources SET document=json_set(document,'$.Lenses',json(?))",
        [json!(aliases20).to_string()],
    )
    .unwrap();
    assert_eq!(call(&mut db, ATTACH, aliases()), Err(Fault::Limit));
    assert_eq!(counts(&db), (1, 0, 0));
    db.execute("UPDATE aws_catalog_resources SET document=json_set(document,'$.Lenses',json_array('wellarchitected'))",[]).unwrap();
    call(&mut db, ATTACH, aliases()).unwrap();
    let doc = current(&mut db);
    assert_eq!(doc["Lenses"], json!(["wellarchitected", LENS]));
    assert!(doc.get("RiskCounts").is_none());
    call(&mut db, DETACH, aliases()).unwrap();
    assert_eq!(current(&mut db)["Lenses"], json!(["wellarchitected"]));
}

#[test]
fn answer_uses_the_selected_review_even_after_lens_deletion() {
    let mut db = Connection::open_in_memory().unwrap();
    initialize(&db);
    call(&mut db, ATTACH, aliases()).unwrap();
    let op = "GetAnswer";
    let live = json!({"LensAlias":LENS,"QuestionId":"question"});
    let past = json!({"LensAlias":LENS,"QuestionId":"question","MilestoneNumber":1});
    let unanswered = call(&mut db, op, live.clone()).unwrap();
    assert_eq!(unanswered["Answer"]["Risk"], "UNANSWERED");
    assert_eq!(unanswered["Answer"]["SelectedChoices"], json!([]));
    assert_eq!(unanswered["Answer"]["IsApplicable"], true);
    assert!(unanswered["Answer"].get("Notes").is_none());
    assert!(unanswered.get("MilestoneNumber").is_none());
    let answers =
        json!({"question":{"Selected":["weekly"],"Applicable":true,"Notes":"before","Reason":""}});
    db.execute("UPDATE aws_wa_reviews SET answers=?", [answers.to_string()])
        .unwrap();
    call(&mut db, CREATE, milestone("first")).unwrap();
    let changed = json!({"question":{"Selected":[],"Applicable":false,"Notes":"after","Reason":"OUT_OF_SCOPE"}});
    db.execute("UPDATE aws_wa_reviews SET answers=?", [changed.to_string()])
        .unwrap();
    let latest = call(&mut db, op, live.clone()).unwrap();
    assert_eq!(latest["Answer"]["Risk"], "NOT_APPLICABLE");
    assert_eq!(latest["Answer"]["Reason"], "OUT_OF_SCOPE");
    let baseline = call(&mut db, op, past.clone()).unwrap();
    assert_eq!(baseline["MilestoneNumber"], 1);
    assert_eq!(baseline["Answer"]["Notes"], "before");
    assert_eq!(baseline["Answer"]["Risk"], "MEDIUM");
    assert_eq!(baseline["Answer"]["SelectedChoices"], json!(["weekly"]));
    assert!(baseline["Answer"].get("Reason").is_none());
    assert_eq!(
        run(&mut db, op, past.clone(), "denied", 100),
        Err(Fault::Denied)
    );
    assert_eq!(
        call(
            &mut db,
            op,
            json!({"LensAlias":LENS,"QuestionId":"question","MilestoneNumber":0})
        ),
        Err(Fault::Invalid)
    );
    assert_eq!(
        call(
            &mut db,
            op,
            json!({"LensAlias":LENS,"QuestionId":"missing"})
        ),
        Err(Fault::Missing)
    );
    call(&mut db, DETACH, aliases()).unwrap();
    db.execute("DELETE FROM aws_wa_lenses WHERE arn=?", [LENS])
        .unwrap();
    assert_eq!(call(&mut db, op, live), Err(Fault::Missing));
    assert_eq!(call(&mut db, op, past).unwrap(), baseline);
    assert_eq!(counts(&db), (3, 1, 1));
}

#[test]
fn answer_and_workload_commit_together_without_changing_the_snapshot() {
    let mut db = Connection::open_in_memory().unwrap();
    initialize(&db);
    call(&mut db, ATTACH, aliases()).unwrap();
    let op = "UpdateAnswer";
    let first = json!({"LensAlias":LENS,"QuestionId":"question","SelectedChoices":["weekly"]});
    call(&mut db, op, first.clone()).unwrap();
    call(&mut db, CREATE, milestone("weekly")).unwrap();
    let second = json!({
        "LensAlias":LENS,"QuestionId":"question","SelectedChoices":["daily","weekly"]
    });
    let before = (review(&db), counts(&db), current(&mut db));
    db.execute_batch(
        "CREATE TEMP TRIGGER discard_answer AFTER UPDATE ON aws_catalog_resources
         BEGIN DELETE FROM aws_wa_reviews; END;",
    )
    .unwrap();
    assert_eq!(call(&mut db, op, second.clone()), Err(Fault::Storage));
    assert_eq!((review(&db), counts(&db), current(&mut db)), before);
    db.execute_batch("DROP TRIGGER discard_answer").unwrap();
    call(&mut db, op, second).unwrap();
    let historical = json!({"LensAlias":LENS,"MilestoneNumber":1});
    let past = call(&mut db, "GetLensReview", historical.clone()).unwrap();
    assert_eq!(past["LensReview"]["RiskCounts"], json!({"MEDIUM":1}));
    let answers = call(&mut db, "ListAnswers", historical).unwrap();
    assert_eq!(answers["AnswerSummaries"][0]["Risk"], "MEDIUM");
    let live = call(&mut db, "ListLensReviews", json!({})).unwrap();
    let totals = &live["LensReviewSummaries"][0]["RiskCounts"];
    assert_eq!(totals, &json!({"NONE":1}));
    assert_eq!(&current(&mut db)["RiskCounts"], totals);
    let mut invalid = first;
    invalid["SelectedChoices"] = json!(["weekly", "weekly"]);
    assert_eq!(call(&mut db, op, invalid), Err(Fault::Invalid));
    assert_eq!(counts(&db), (4, 1, 1));
}
