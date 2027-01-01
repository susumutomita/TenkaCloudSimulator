//! The way of functions to the directory of a local Entra.
use super::{
    client::CONTENT,
    hosts::{NoAnswer, Way},
};
use crate::{
    Input, Reply,
    browser::{
        entra::Directory,
        site::{Unread, collect, full},
    },
    clock::Ctx,
    start::Start,
};
use tokio::runtime::Handle;

pub struct ToEntra {
    directory: Directory,
    runtime: Handle,
}

impl ToEntra {
    pub fn new(start: &Start, directory: Directory) -> Self {
        Self {
            directory,
            runtime: start.emulator.runtime().clone(),
        }
    }

    async fn exchange(&self, request: Input) -> Result<Reply, NoAnswer> {
        let reply = self.directory.send(request.map(full)).await;
        let reply = reply.map_err(|error| NoAnswer::Unreachable(error.to_string()))?;
        let (head, body) = reply.into_parts();
        match collect(body, CONTENT).await {
            Ok(content) => Ok(Reply::from_parts(head, content)),
            Err(Unread::Large) => Err(NoAnswer::Large),
            Err(Unread::Broken) => Err(NoAnswer::Broken),
        }
    }
}

impl Way for ToEntra {
    fn send(&self, ctx: &Ctx, request: Input) -> Result<Reply, NoAnswer> {
        self.runtime.block_on(async {
            tokio::select! {
                reply = self.exchange(request) => reply,
                ended = ctx.end() => Err(NoAnswer::Unreachable(ended.to_string())),
            }
        })
    }
}
