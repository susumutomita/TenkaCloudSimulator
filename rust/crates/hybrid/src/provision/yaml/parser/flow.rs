//! Lists and objects in brackets.
use super::{Event, Found, Parser, Properties, State, empty};
use crate::provision::yaml::{
    Res,
    scanner::{Kind, Style},
};

impl Parser<'_> {
    fn flow_node(&mut self, then: State) -> Res<Found> {
        self.states.push(then);
        self.node(false, false)
    }

    pub(super) fn flow_entry(&mut self, first: bool) -> Res<Found> {
        let mut token = self.enter(first)?;
        if token.kind != Kind::FlowSequenceEnd && !first {
            if token.kind != Kind::FlowEntry {
                return self.fail_inside("did not find expected ',' or ']'", token.start);
            }
            token = self.next_token()?;
        }
        match token.kind {
            Kind::FlowSequenceEnd => self.close(&token, true),
            Kind::Key => {
                self.state = State::FlowPairKey;
                self.scanner.skip_token();
                let event = Event::Mapping(Properties::default(), Style::Flow);
                Ok((event, token.start.line))
            }
            _ => self.flow_node(State::FlowEntry { first: false }),
        }
    }

    pub(super) fn flow_pair_key(&mut self) -> Res<Found> {
        let token = self.peek()?;
        if !matches!(
            token.kind,
            Kind::Value | Kind::FlowEntry | Kind::FlowSequenceEnd
        ) {
            return self.flow_node(State::FlowPairValue);
        }
        // Go drops this token, so a colon without a key is no value either.
        self.scanner.skip_token();
        self.state = State::FlowPairValue;
        Ok(empty(token.end))
    }

    pub(super) fn flow_pair_value(&mut self) -> Res<Found> {
        let token = self.peek()?;
        if token.kind == Kind::Value
            && !matches!(
                self.next_token()?.kind,
                Kind::FlowEntry | Kind::FlowSequenceEnd
            )
        {
            return self.flow_node(State::FlowPairEnd);
        }
        self.state = State::FlowPairEnd;
        Ok(empty(token.start))
    }

    pub(super) fn flow_key(&mut self, first: bool) -> Res<Found> {
        let mut token = self.enter(first)?;
        if token.kind != Kind::FlowMappingEnd && !first {
            if token.kind != Kind::FlowEntry {
                return self.fail_inside("did not find expected ',' or '}'", token.start);
            }
            token = self.next_token()?;
        }
        match token.kind {
            Kind::FlowMappingEnd => self.close(&token, true),
            Kind::Key => {
                let next = self.next_token()?;
                let then = State::FlowValue { empty: false };
                if matches!(
                    next.kind,
                    Kind::Value | Kind::FlowEntry | Kind::FlowMappingEnd
                ) {
                    self.state = then;
                    return Ok(empty(next.start));
                }
                self.flow_node(then)
            }
            _ => self.flow_node(State::FlowValue { empty: true }),
        }
    }

    pub(super) fn flow_value(&mut self, is_empty: bool) -> Res<Found> {
        let mut token = self.peek()?;
        let then = State::FlowKey { first: false };
        if !is_empty && token.kind == Kind::Value {
            token = self.next_token()?;
            if !matches!(token.kind, Kind::FlowEntry | Kind::FlowMappingEnd) {
                return self.flow_node(then);
            }
        }
        self.state = then;
        Ok(empty(token.start))
    }
}
