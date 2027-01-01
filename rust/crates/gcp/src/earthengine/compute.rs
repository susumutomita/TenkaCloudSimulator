//! Computations over stored images. No lock of the state is held while one
//! works, and only one works at a time.
use super::{
    Answer, Call, assets,
    document::quote,
    expression::{Computation, Graph},
    image::{self, Budget, timed_out},
    pixels::{PixelRequest, read_value},
    value::Value,
};
use crate::front::{Result, fault, wrong};
use serde_json::json;
use std::{
    sync::{
        Arc, Mutex, TryLockError,
        atomic::{AtomicBool, Ordering},
    },
    time::Duration,
};

const LIMIT: Duration = Duration::from_secs(10);
const STEP: Duration = Duration::from_millis(5);
/// Held by the one computation that runs.
static TURN: Mutex<()> = Mutex::new(());

fn compute<T>(
    call: &Call<'_>,
    graph: &Graph,
    work: impl FnOnce(&mut Computation<'_>) -> Result<T>,
) -> Result<T> {
    let start = call.host.elapsed();
    let gone = call.request.extensions().get::<Arc<AtomicBool>>();
    let stopped = || {
        call.host.elapsed().saturating_sub(start) >= LIMIT
            || gone.is_some_and(|gone| gone.load(Ordering::Acquire))
    };
    let _turn = loop {
        match TURN.try_lock() {
            Ok(turn) => break turn,
            Err(TryLockError::Poisoned(broken)) => break broken.into_inner(),
            Err(TryLockError::WouldBlock) if stopped() => {
                return Err(fault(
                    503,
                    "UNAVAILABLE",
                    "The simulator runs one computation at a time, and another one took too long.",
                ));
            }
            Err(TryLockError::WouldBlock) => call.host.blocking_sleep(STEP)?,
        }
    };
    let load = |path: &str, budget: &mut Budget<'_>| {
        let (asset, pixels) = call.transact(|tx| {
            let asset = assets::load(tx, path)?;
            if asset.kind != assets::IMAGE {
                return Err(wrong(format!("The asset {} is not an image.", quote(path))));
            }
            budget.spend(asset.size)?;
            let pixels = assets::pixels(tx, &asset)?;
            Ok((asset, pixels))
        })?;
        image::stored(&asset.document, pixels).ok_or_else(|| "the stored image is damaged".into())
    };
    let answer = work(&mut Computation::new(graph, &load, Budget::new(&stopped)));
    if stopped() {
        return Err(timed_out());
    }
    answer
}

pub fn value(call: &Call<'_>) -> Result<Answer> {
    let graph = read_value(call.body)?;
    let value = compute(call, &graph, |c| c.result()?.reply())?;
    Ok(Answer::Json(json!({"result": value})))
}

pub fn computed_pixels(call: &Call<'_>) -> Result<Answer> {
    let given = PixelRequest::read(call.body, "ComputePixelsRequest")?;
    let graph = given
        .graph
        .as_ref()
        .ok_or_else(|| wrong("expression is required."))?;
    given.check_format()?;
    let pixels = compute(call, graph, |c| {
        let Value::Image(bands) = c.result()? else {
            return Err(wrong(
                "The result of the expression is not an image. Use value:compute.",
            ));
        };
        given.render(&mut c.budget, &bands)
    })?;
    Ok(Answer::Array(pixels))
}

pub fn stored_pixels(call: &Call<'_>) -> Result<Answer> {
    let given = PixelRequest::read(call.body, "GetPixelsRequest")?;
    if given.graph.is_some() {
        return Err(wrong("GetPixelsRequest has no member expression."));
    }
    given.check_format()?;
    let pixels = compute(call, &Graph::default(), |c| {
        let bands = c.image(&call.path)?;
        given.render(&mut c.budget, &bands)
    })?;
    Ok(Answer::Array(pixels))
}
