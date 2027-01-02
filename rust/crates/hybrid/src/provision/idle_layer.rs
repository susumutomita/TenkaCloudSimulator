//! Keeps files that nobody runs out of the memory of the emulator.
use super::{
    template::Template,
    value::{Fields, attribute_of, is, is_null, items, object},
};
use std::collections::BTreeMap;
use tenka_sim_rules::cfn::{Object, Value};

const LAYER: &str = "AWS::Lambda::LayerVersion";

impl Template {
    /// Takes the layers from the functions of bucket deployments. Tenka does the work of
    /// such a function, so nobody starts it. AWS CDK gives it a layer with the AWS CLI,
    /// and one more version of this layer for every deployment of the stack. The
    /// emulator keeps the files of all of them in memory, unpacked for the function. The
    /// layer versions stay, with the small code of the function as their content. A
    /// function or a layer version that something else names stays as it is.
    pub(super) fn lighten(&mut self, functions: &[String]) {
        let mut taken = BTreeMap::new();
        for function in functions {
            let layers = self.resource(function).at("Properties").at("Layers");
            if layers.array().is_some() && !self.is_named(function, true) {
                let properties = self.properties_mut(function);
                let layers = properties.and_then(|members| members.remove("Layers"));
                taken.insert(function, layers.unwrap_or(Value::Null));
            }
        }
        for (function, layers) in taken {
            self.free_layers(function, &layers);
        }
    }

    fn free_layers(&mut self, function: &str, layers: &Value) {
        let code = self.resource(function).at("Properties").at("Code");
        let place = |name: &str| code.at(name).clone();
        let mut small = object([("S3Bucket", place("S3Bucket")), ("S3Key", place("S3Key"))]);
        if let (Value::Object(small), version) = (&mut small, place("S3ObjectVersion"))
            && !is_null(&version)
        {
            small.insert("S3ObjectVersion".into(), version);
        }
        let (mut unused, mut kept) = (Vec::new(), Vec::new());
        for layer in items(layers) {
            let id = layer.at("Ref").text();
            if layer.fields().len() == 1 && self.kind(id) == LAYER && !self.is_named(id, false) {
                let content = self.resource(id).at("Properties").at("Content");
                unused.push(content.clone());
            } else {
                kept.push(layer.clone());
            }
        }
        if !kept.is_empty()
            && let Some(properties) = self.properties_mut(function)
        {
            properties.insert("Layers".into(), Value::Array(kept));
        }
        if is_null(small.at("S3Bucket")) || is_null(small.at("S3Key")) {
            return;
        }
        for (id, _) in self.selected(&[LAYER]) {
            let layer = self.resource(&id).at("Properties");
            // Somebody can use a layer version by the name that the template gives it.
            if is_null(layer.at("LayerName"))
                && unused.contains(layer.at("Content"))
                && !self.is_named(&id, false)
                && let Some(layer) = self.properties_mut(&id)
            {
                layer.insert("Content".into(), small.clone());
            }
        }
    }

    /// Whether a part of the template can use this resource. The record that Tenka adds
    /// to a deployment does not count if `recorded` is true.
    fn is_named(&self, id: &str, recorded: bool) -> bool {
        let search = Search {
            id,
            whole: &format!("${{{id}}}"),
            part: &format!("${{{id}."),
            recorded,
        };
        search.finds_in(&self.document)
    }
}

struct Search<'a> {
    id: &'a str,
    whole: &'a str,
    part: &'a str,
    recorded: bool,
}

impl Search<'_> {
    fn finds(&self, value: &Value) -> bool {
        match value {
            Value::String(text) => text.contains(self.whole) || text.contains(self.part),
            Value::Array(items) => items.iter().any(|item| self.finds(item)),
            Value::Object(call) => self.finds_in(call),
            _ => false,
        }
    }

    fn finds_in(&self, call: &Object) -> bool {
        attribute_of(call).0 == self.id
            || is(call.at("Ref"), self.id)
            || call
                .iter()
                .any(|(name, item)| (!self.recorded || name != "TenkaFunction") && self.finds(item))
    }
}
