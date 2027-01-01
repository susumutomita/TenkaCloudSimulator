//! Compares the language with the one of the Go simulator. Its answers stand in
//! the files of tests/: for an expression with the argument ARGUMENT, for a
//! source, and for a source with its history.
use super::{
    Driver, Ended, Entry, Frame, Input, Stop, build, check_json, functions, ground::Ground, json,
    limit_error, run, value::Fail,
};
use crate::moment::SECOND;
use std::cell::Cell;

const ARGUMENT: &str = r#"{"a":{"c":7},"b":[2,3]}"#;
const BEGAN: i128 = 1_767_323_045 * SECOND;

/// Waits take no time, and the clock goes on by 1 ms when the history asks it.
#[derive(Default)]
struct Fake {
    ticks: Cell<i128>,
    waits: Vec<i128>,
    /// The wait and the question at which something happens.
    fails: Option<(usize, fn() -> Stop)>,
    ends: Option<(usize, fn() -> Stop)>,
    asked: usize,
}
impl Driver for Fake {
    fn now(&self) -> i128 {
        self.ticks.set(self.ticks.get() + 1);
        BEGAN + self.ticks.get() * SECOND / 1000
    }
    fn interrupted(&mut self) -> Option<Stop> {
        self.asked += 1;
        self.ends.and_then(|(at, why)| (at == self.asked).then(why))
    }
    fn wait(&mut self, until: i128, entries: &mut [Entry], _: (&str, &str)) -> Result<i128, Stop> {
        assert!(entries.iter().any(|entry| entry.changed));
        entries.iter_mut().for_each(|entry| entry.changed = false);
        self.waits.push(until - BEGAN);
        match self.fails {
            Some((at, why)) if at == self.waits.len() => Err(why()),
            // The store keeps microseconds.
            _ => Ok(until.div_euclid(1000) * 1000 + 1000),
        }
    }
}

fn go(source: &str, argument: &str, driver: &mut Fake) -> Result<Ended, String> {
    let program = build(source)?;
    let environment = [("GOOGLE_CLOUD_LOCATION", "asia-northeast1")];
    let input = Input {
        program: &program,
        environment: environment.map(|(k, v)| (k.into(), v.into())).into(),
        seed: b"seed".into(),
        began: BEGAN,
        argument,
    };
    Ok(run(input, driver))
}
fn text(result: &Result<String, Stop>) -> String {
    match result {
        Ok(text) => text.clone(),
        Err(Stop::Raised(raised)) => raised.context(),
        Err(stop) => format!("{stop:?}"),
    }
}
fn answer(source: &str, argument: &str) -> String {
    go(source, argument, &mut Fake::default()).map_or_else(|why| why, |ended| text(&ended.result))
}

#[test]
fn expressions_have_the_values_that_they_had() {
    for line in include_str!("tests/expressions.txt").lines() {
        let (expression, want) = line.split_once('\t').unwrap();
        let expression = json::text(&format!("${{{expression}}}"));
        let source =
            format!(r#"{{"main":{{"params":["m"],"steps":[{{"s":{{"return":{expression}}}}}]}}}}"#);
        let got = answer(&source, ARGUMENT);
        let got = got.split("\nin step").next().unwrap();
        let got = got.trim_start_matches("failed to build: error in step s: ");
        assert_eq!(got, want, "{line}");
    }
}

#[test]
fn sources_have_the_answers_that_they_had() {
    for line in include_str!("tests/sources.jsonl").lines() {
        let [source, want]: [String; 2] = serde_json::from_str(line).unwrap();
        let takes = source.contains(r#""params":["m"]"#);
        let got = answer(&source, if takes { ARGUMENT } else { "" });
        assert_eq!(got, want, "{source}");
    }
}

#[test]
fn steps_leave_the_history_that_they_left() {
    for case in include_str!("tests/steps.txt").split("#= ").skip(1) {
        let (want, rest) = case.split_once('\n').unwrap();
        let of = |line: &&str| line.starts_with("#- ");
        let history: Vec<&str> = rest.lines().take_while(of).collect();
        let source: String = rest
            .lines()
            .skip(history.len())
            .map(|l| format!("{l}\n"))
            .collect();
        let takes = source.contains("params: [args]");
        let argument = if takes { r#"{"n":"a<b"}"# } else { "" };
        let mut entries = Vec::new();
        let got = go(&source, argument, &mut Fake::default()).map_or_else(
            |why| why,
            |ended| {
                entries = ended.entries;
                text(&ended.result)
            },
        );
        assert_eq!(json::text(&got), want, "{source}");
        let dash = |text: String| if text.is_empty() { "-".into() } else { text };
        let entries = entries.into_iter().map(|e| {
            format!(
                "#- {} {} {} {}.{} {} {} {} {} {} {} {} {}",
                e.id,
                e.parent,
                e.previous,
                e.routine,
                e.step,
                e.kind.trim_start_matches("STEP_"),
                e.state.trim_start_matches("STATE_"),
                (e.created - BEGAN) / 1000,
                (e.updated - BEGAN) / 1000,
                dash(e.thread),
                dash(e.progress),
                e.number,
                json::text(&e.exception)
            )
        });
        assert_eq!(entries.collect::<Vec<_>>(), history, "{source}");
    }
}

/// A run that starts again after a stop makes the same history and the same
/// UUIDs, and waits until the same times.
#[test]
fn a_run_repeats_what_it_did() {
    let source = r#"{"main":{"steps":[{"a":{"assign":[{"id":"${uuid.generate()}"}]}},
        {"p":{"parallel":{"for":{"value":"v","in":[3,1,2],"steps":[{"s":{"call":"sys.sleep","args":{"seconds":"${v}"}}}]}}}},
        {"r":{"return":"${id + sys.now()}"}}]}}"#;
    let mut whole = Fake::default();
    let all = go(source, "", &mut whole).unwrap();
    assert_eq!(whole.waits, [1, 2, 3].map(|n| n * SECOND));
    for at in 1..=3 {
        let mut driver = Fake {
            fails: Some((at, || Stop::Halted)),
            ..Fake::default()
        };
        let half = go(source, "", &mut driver).unwrap();
        assert!(matches!(half.result, Err(Stop::Halted)));
        assert_eq!(driver.waits, whole.waits[..at]);
        for (a, b) in half.entries.iter().zip(&all.entries) {
            let of = |e: &Entry| (e.id, e.parent, e.previous, e.step.clone(), e.created);
            assert_eq!(of(a), of(b));
        }
    }
    let mut driver = Fake {
        fails: Some((2, || Stop::Broken("no disk".into()))),
        ..Fake::default()
    };
    let broken = go(source, "", &mut driver).unwrap();
    assert!(matches!(broken.result, Err(Stop::Broken(why)) if why == "no disk"));
}

/// No workflow can catch what ends its execution from outside.
#[test]
fn a_run_ends_when_it_is_interrupted() {
    let source = r#"[{"b":{"try":{"steps":[{"k":{"assign":[{"l":1}]}}]},"except":{"as":"e","steps":[{"n":{"next":"b"}}]},"next":"b"}}]"#;
    let late = || {
        let text = "The execution computed for too long".into();
        Stop::Raised(Box::new(limit_error("ResourceLimitError", text)))
    };
    let mut driver = Fake {
        ends: Some((100, late)),
        ..Fake::default()
    };
    let Err(Stop::Raised(raised)) = go(source, "", &mut driver).unwrap().result else {
        panic!("the run went on");
    };
    assert!(
        raised
            .context()
            .starts_with("The execution computed for too long")
    );
    assert_eq!(
        raised.payload_json(),
        r#"{"message":"The execution computed for too long","tags":["ResourceLimitError"]}"#
    );
    let mut driver = Fake {
        ends: Some((100, || Stop::Halted)),
        ..Fake::default()
    };
    assert!(matches!(
        go(source, "", &mut driver).unwrap().result,
        Err(Stop::Halted)
    ));
}

#[test]
fn an_error_has_a_stack_trace() {
    let source = "main:\n  steps:\n    - a:\n        call: f\n    - c: {next: end}\nf:\n  steps:\n    - b: {return: \"${1 + null}\"}\n";
    let Err(Stop::Raised(raised)) = go(source, "", &mut Fake::default()).unwrap().result else {
        panic!("the run has no error");
    };
    let of = |f: &Frame| {
        (
            f.step.clone(),
            f.routine.clone(),
            f.line,
            f.column,
            f.length,
        )
    };
    let trace: Vec<_> = raised.trace.iter().map(of).collect();
    let want = [("b", "f", 8, 19, 11), ("a", "main", 4, 0, 0)];
    assert_eq!(
        trace,
        want.map(|(a, b, x, y, z)| (a.into(), b.into(), x, y, z))
    );
    assert_eq!(
        raised.payload_json(),
        r#"{"message":"Cannot use '+' with integer and null","tags":["TypeError"]}"#
    );
}

#[test]
fn an_argument_is_one_json_value() {
    for (text, want) in [
        (r#"{"a":[1,2.5,null]}"#, Ok(())),
        ("{", Err("The text is not valid JSON")),
        ("1 2", Err("The text is not one JSON value")),
        (
            &("[".repeat(101) + &"]".repeat(101)),
            Err("The simulator holds at most 100 lists and maps in one another"),
        ),
    ] {
        assert_eq!(check_json(text), want.map_err(String::from), "{text}");
    }
}

/// Whatever a source multiplies, a run ends soon and holds a bounded memory.
#[test]
fn a_run_is_bounded() {
    let long = "a".repeat(1000);
    let double = |expression: &str| {
        format!(
            r#"[{{"a":{{"assign":[{{"x":"{long}"}},{{"l":[1]}}]}}}},{{"b":{{"assign":[{expression}],"next":"b"}}}}]"#
        )
    };
    let many = |count, item: &str| vec![item; count].join(",");
    let names: Vec<_> = (0..8000).map(|i| format!(r#""p{i}":1"#)).collect();
    let members = format!(r#"{{"m":{{{}}}}}"#, names.join(","));
    let wide = format!(
        r#"{{"main":{{"steps":[{{"a":{{"assign":[{{"h":"{}"}},{{"h":"${{h + h + h + h}}"}},{{"p":[[1],{{"prefix":"${{h}}"}}]}}]}}}},
            {{"b":{{"assign":[{{"x":[{}]}}]}}}}]}},"f":{{"params":["p"],"steps":[{{"r":{{"return":"${{json.encode_to_string(p[0], p[1])}}"}}}}]}}}}"#,
        " ".repeat(1 << 14),
        many(8000, r#""${f(p)}""#)
    );
    let sum = format!(r#"{{"x":"${{{}}}"}}"#, vec!["bb()"; 78].join("+"));
    let calls = format!(
        r#"{{"main":{{"steps":[{{"r":{{"return":1}}}}]}},"aa":{{"steps":[{{"s":{{"assign":[{}]}}}}]}},"bb":{{"steps":[{{"s":{{"assign":[{}]}}}}]}}}}"#,
        many(50, &sum),
        many(50, &sum.replace("bb", "aa"))
    );
    for (source, want) in [
        (
            format!("#{}\n[]", "x".repeat(128 << 10)),
            "failed to build: the source is larger than",
        ),
        (
            format!(r#"[{{"r":{{"return":[{}]}}}}]"#, many(50_000, "1")),
            "failed to build: the simulator reads at most 50000 values",
        ),
        ("[".repeat(100_000), "failed to build: "),
        ("{a: ".repeat(30_000), "failed to build: "),
        ("- ".repeat(60_000), "failed to build: "),
        (
            format!("[r: {{return: '${{{}}}'}}]", "(".repeat(396)),
            "failed to build: ",
        ),
        (format!("[r: {{return: '${{{}1}}'}}]", "-".repeat(396)), "1"),
        (
            format!(
                "[a: {{assign: [x: '{}', y: '{}']}}, r: {{return: '${{text.match_regex(\"a\", x + \"a\" + y)}}'}}]",
                "(".repeat(330),
                ")?".repeat(330)
            ),
            "true",
        ),
        (
            double(r#"{"x":"${x + x}"}"#),
            "The string is larger than the limit",
        ),
        (
            double(r#"{"l":["${l}","${l}"]}"#),
            "The value is larger than the memory limit",
        ),
        (
            double(r#"{"l":"${list.concat(l, x)}"}"#),
            "The variables are larger than the memory limit",
        ),
        (
            double(r#"{"x":"${text.replace_all(x, \"\", x)}"}"#),
            "The string is larger than the limit",
        ),
        (
            double(r#"{"x":"${text.replace_all_regex(x, \"a\", x)}"}"#),
            "The string is larger than the limit",
        ),
        (
            double(r#"{"y":"${text.match_regex(x, x + \"a\")}"}"#),
            "The simulator accepts a regular expression of at most 1000 bytes",
        ),
        (
            double(r#"{"l":["${l}"]}"#),
            "The simulator holds at most 100 lists and maps in one another",
        ),
        (
            double(r#"{"l":["${l[0]}"]}"#),
            "The execution ran more than 100000 steps",
        ),
        (
            double(r#"{"y":"${text.find_all_regex(x + x, \"(a?){500}(a{0,500}){2}b\")}"}"#),
            "The execution needs more computation",
        ),
        (
            double(r#"{"y":"${text.find_all_regex(x + x, \"a*b|a\")}"}"#),
            "The execution needs more computation",
        ),
        (
            format!(
                r#"[{{"a":{{"assign":[{members}]}}}},{{"b":{{"assign":[{{"l":"${{keys(m)}}"}}],"next":"b"}}}}]"#
            ),
            "The execution needs more computation",
        ),
        (
            wide,
            "The values of the steps that run are larger than the memory limit",
        ),
        (calls, "1"),
    ] {
        let got = answer(&source, "");
        assert!(
            got.starts_with(want),
            "{source:.200}: {got:.200}, want {want}"
        );
    }
}

/// Every function answers arguments of any type with a value or with an error
/// of the workflow.
#[test]
fn functions_take_or_refuse_any_arguments() {
    let samples = r#"[null,true,-1,3,2.5,"","a","UTF-8","SHA256","2026-01-02T03:04:05Z",[],["a",1],{"a":{"b":1}}]"#;
    let Ok(super::Value::List(samples)) = json::decode(samples.as_bytes()) else {
        panic!("the samples are no list");
    };
    let samples = &samples.items;
    let names = "default double get_type if int keys len string base64.decode base64.encode hash.compute_checksum hash.compute_hmac \
        http.default_retry_predicate http.default_retry_predicate_non_idempotent json.decode json.encode json.encode_to_string list.concat list.prepend \
        map.delete map.get map.merge map.merge_nested math.abs math.floor math.max math.min retry.always retry.never sys.get_env sys.log \
        sys.now sys.sleep sys.sleep_until text.decode text.encode text.find_all text.find_all_regex text.match_regex text.replace_all text.replace_all_regex \
        text.split text.substring text.to_lower text.to_upper text.url_decode text.url_encode text.url_encode_plus time.format time.parse uuid.generate";
    for name in names.split_whitespace() {
        let function = functions::find(name).unwrap();
        let free = function.params.len().min(3);
        let mut driver = Fake::default();
        let ground = Ground::new([].into(), Vec::new(), BEGAN, &mut driver);
        for n in 0..samples.len().pow(free as u32) {
            let at = |i: usize| n / samples.len().pow(i as u32) % samples.len();
            let args: Vec<_> = (0..function.params.len())
                .map(|i| samples[if i < free { at(i) } else { 0 }].clone())
                .collect();
            if let Err(Fail::Halted | Fail::Broken(_)) = function.call(&ground, &args) {
                panic!("{name} of {args:?}");
            }
        }
    }
}
