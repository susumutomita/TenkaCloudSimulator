//! The sign-out of a fixture: a signed request by redirect and a signed answer
//! by form, for a session that this fixture issued.
use super::{
    answer::signed_out,
    fixture::{Fixture, State, Trust},
    moment::Nanos,
    page,
    redirect::Signed,
    request::{self, SignOut},
    web::{Answer, LONGEST_QUERY, without_content},
};
use crate::{Request, signing::Unavailable};
use http::StatusCode;

impl Fixture {
    pub(super) fn sign_out(
        &self,
        trust: &Trust,
        state: &mut State,
        request: &Request,
        now: Nanos,
    ) -> Result<Answer, String> {
        let query = request.uri().query().unwrap_or_default();
        let readable = without_content(request) && query.len() <= LONGEST_QUERY;
        let accepted = self.asked(trust, query, now).filter(|(asked, _)| {
            let session = state.sessions.get(&asked.session);
            session.is_some_and(|s| now < s.until && s.name_id == asked.name_id)
        });
        let (Some((asked, relay)), true) = (accepted, readable && trust.current(now)) else {
            return Ok(Answer::refused(StatusCode::BAD_REQUEST));
        };
        // The session ends before its answer is signed, so that requests at the
        // same time get one answer, and a failure does not bring it back.
        state.sessions.remove(&asked.session);
        let (issuer, destination) = (&self.public.issuer, &trust.provider.logout_acs);
        match signed_out(
            issuer,
            &asked.id,
            now,
            destination,
            &self.signing,
            &self.host,
        ) {
            Ok(response) => {
                let origin = &trust.acs_origin;
                page::back(destination, &response, Some(&relay), origin, &self.host)
            }
            Err(Unavailable::Authority) => Ok(Answer::refused(StatusCode::FORBIDDEN)),
            Err(Unavailable::Failed) => Ok(Answer::refused(StatusCode::INTERNAL_SERVER_ERROR)),
        }
    }

    fn asked(&self, trust: &Trust, query: &str, now: Nanos) -> Option<(SignOut, String)> {
        let signed = Signed::read(query, true)?;
        if !trust
            .certificate
            .verifies(&signed.content, &signed.signature)
        {
            return None;
        }
        let asked = request::sign_out(&signed.document, &self.public.logout_url, now)?;
        (asked.issuer == trust.provider.entity_id).then_some((asked, signed.relay))
    }
}
