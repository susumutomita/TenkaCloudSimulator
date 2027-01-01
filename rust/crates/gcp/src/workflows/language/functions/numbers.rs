//! Numbers and conversions.
use super::{
    super::{
        Value,
        expression::{Order, ordered, written},
        number,
        value::{R, quoted, type_error, value_error},
    },
    Defined,
    Run::Plain,
};

pub const ALL: &[Defined] = &[
    (
        "double",
        "x",
        Plain(|_, a| match (&a[0], a[0].double()) {
            (_, Some(f)) => Ok(Value::Double(f)),
            (Value::Text(text), _) => {
                // 400 characters are more than the longest double needs.
                let f = Some(text).filter(|t| t.len() <= 400);
                match f.and_then(|text| number::double(text)) {
                    Some(f) => Ok(Value::Double(f)),
                    None => {
                        value_error(format!("The string is not a double: {}", quoted(text, 40)))
                    }
                }
            }
            (v, _) => type_error(format!(
                "The argument of 'double' must be a number or a string; got: {}",
                v.kind()
            )),
        }),
    ),
    (
        "int",
        "x",
        Plain(|_, a| match &a[0] {
            Value::Int(n) => Ok(Value::Int(*n)),
            Value::Double(f) => whole(f.trunc()),
            Value::Text(text) => {
                let n = Some(text).filter(|t| t.len() <= 32);
                match n.and_then(|text| number::integer(text)) {
                    Some(n) => Ok(Value::Int(n)),
                    None => value_error(format!(
                        "The string is not an integer: {}",
                        quoted(text, 40)
                    )),
                }
            }
            v => type_error(format!(
                "The argument of 'int' must be a number or a string; got: {}",
                v.kind()
            )),
        }),
    ),
    (
        "string",
        "x",
        Plain(|_, a| match written(&a[0]) {
            Some(text) => Ok(Value::text(&text)),
            None => type_error(format!(
                "The argument of 'string' must be a number, a boolean or a string; got: {}",
                a[0].kind()
            )),
        }),
    ),
    (
        "math.abs",
        "x",
        Plain(|_, a| match &a[0] {
            Value::Int(n) => match n.checked_abs() {
                Some(n) => Ok(Value::Int(n)),
                None => value_error("The integer has no absolute value of 64 bits"),
            },
            Value::Double(f) => Ok(Value::Double(f.abs())),
            v => no_number(v),
        }),
    ),
    (
        "math.floor",
        "x",
        Plain(|_, a| match &a[0] {
            Value::Int(n) => Ok(Value::Int(*n)),
            Value::Double(f) => whole(f.floor()),
            v => no_number(v),
        }),
    ),
    ("math.max", "x y", Plain(|_, a| extreme(Order::More, a))),
    ("math.min", "x y", Plain(|_, a| extreme(Order::Less, a))),
];

fn no_number(v: &Value) -> R<Value> {
    let kind = v.kind();
    type_error(format!("The argument must be a number; got: {kind}"))
}

fn whole(f: f64) -> R<Value> {
    const LIMIT: f64 = (1u64 << 63) as f64;
    if !(-LIMIT..LIMIT).contains(&f) {
        return value_error("The number does not fit into an integer of 64 bits");
    }
    Ok(Value::Int(f as i64))
}

fn extreme(order: Order, a: &[Value]) -> R<Value> {
    let v = &a[usize::from(!ordered(order, &a[0], &a[1])?)];
    let both = matches!((&a[0], &a[1]), (Value::Int(_), Value::Int(_)));
    Ok(match v.double() {
        Some(f) if !both => Value::Double(f),
        _ => v.clone(),
    })
}
