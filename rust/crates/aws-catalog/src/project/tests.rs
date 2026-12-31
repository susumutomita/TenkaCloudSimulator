use super::*;

fn fields(raw: &str) -> Fields {
    crate::raw::json_object(raw.as_bytes()).unwrap()
}

fn check(model: &str, name: &str, test: impl FnOnce(&mut Projection<'_, '_>, &Value)) {
    let service = crate::load(model).unwrap();
    let crate::Route::Declared { spec, .. } = service.route(name) else {
        panic!("operation is not declared")
    };
    let resource = service
        .definition()
        .resources
        .iter()
        .find(|v| v["Kind"] == spec["Resource"])
        .unwrap_or(&Value::Null);
    let call = Context {
        service: &service,
        name,
        spec,
        request: &http::Request::new(vec![]),
        principal: "caller",
        endpoint: "region",
        region: "region".into(),
        caller_region: "region".into(),
        request_id: "id",
    };
    test(
        &mut Projection {
            call: &call,
            hooks: &mut (),
        },
        resource,
    );
}

#[test]
fn official_members_and_summary_replace_stale_tags_without_changing_storage() {
    let row = Row {
        kind: "flow".into(),
        document: fields(
            r#"{"flowName":"one","flowStatusMessage":"ok","tags":{"old":"old"},"other":42}"#,
        ),
        tags: [("team".into(), "a".into())].into(),
        ..Row::default()
    };
    let saved = row.clone();
    check("appflow", "DescribeFlow", |p, _| {
        assert_eq!(
            p.output(&row).unwrap(),
            fields(r#"{"flowName":"one","flowStatusMessage":"ok","tags":{"team":"a"}}"#)
        );
    });
    check("appflow", "ListFlows", |p, res| {
        assert_eq!(
            p.list_output(res, std::slice::from_ref(&row), "nextToken", "cursor")
                .unwrap(),
            fields(r#"{"flows":[{"flowName":"one","tags":{"team":"a"}}],"nextToken":"cursor"}"#)
        );
        assert_eq!(
            p.list_output(res, &[], "nextToken", "").unwrap(),
            fields(r#"{"flows":[]}"#)
        );
    });
    assert_eq!(row, saved);
}

#[test]
fn group_query_and_distinct_lists() {
    let row = Row {
        name: "my-group".into(),
        kind: "group".into(),
        document: fields(
            r#"{"GroupName":"my-group","Name":"my-group","ApplicationTag":{"key":"value"},"ResourceQuery":{"Type":"TAG_FILTERS_1_0"}}"#,
        ),
        ..Row::default()
    };
    check("resource-groups", "ListGroups", |p, res| {
        assert_eq!(
            p.list_output(res, std::slice::from_ref(&row), "NextToken", "")
                .unwrap(),
            fields(
                r#"{"GroupIdentifiers":[{"GroupName":"my-group"}],"Groups":[{"Name":"my-group"}]}"#
            )
        );
    });
    check("resource-groups", "UpdateGroupQuery", |p, _| {
        assert_eq!(
            p.output(&row).unwrap(),
            fields(
                r#"{"GroupQuery":{"GroupName":"my-group","ResourceQuery":{"Type":"TAG_FILTERS_1_0"}}}"#
            )
        );
    });
}

#[test]
fn string_list_skips_missing_and_non_string_fields() {
    check("firehose", "ListDeliveryStreams", |p, res| {
        let page = [
            r#"{"DeliveryStreamName":"stream"}"#,
            "{}",
            r#"{"DeliveryStreamName":3}"#,
        ]
        .map(|s| Row {
            document: fields(s),
            ..Row::default()
        });
        assert_eq!(
            p.list_output(res, &page, "", "").unwrap(),
            fields(r#"{"DeliveryStreamNames":["stream"]}"#)
        );
    });
}

#[test]
fn ec2_nested_wire_names_preserve_logical_container() {
    let row = Row {
        kind: "prefixList".into(),
        document: fields(r#"{"PrefixListId":"pl-1","MaxEntries":10}"#),
        tags: [("team".into(), "a".into())].into(),
        ..Row::default()
    };
    check("ec2", "DeleteManagedPrefixList", |p, _| {
        assert_eq!(
            p.output(&row).unwrap(),
            fields(
                r#"{"PrefixList":{"prefixListId":"pl-1","maxEntries":10,"tagSet":[{"key":"team","value":"a"}]}}"#
            )
        );
    });
}

#[test]
fn list_tags_validates_extras_and_orders_pairs() {
    let row = Row {
        tags: [("b".into(), "2".into()), ("a".into(), "1".into())].into(),
        ..Row::default()
    };
    check("athena", "ListTagsForResource", |p, _| {
        assert_eq!(
            p.list_tags(&row, &fields(r#"{"ResourceARN":"arn"}"#))
                .unwrap(),
            fields(r#"{"Tags":[{"Key":"a","Value":"1"},{"Key":"b","Value":"2"}]}"#)
        );
        let err = p
            .list_tags(&row, &fields(r#"{"NextToken":"other"}"#))
            .unwrap_err();
        assert_eq!(err.fault.kind, "unsupported");
        assert_eq!(
            err.fault.message,
            "Member NextToken of ListTagsForResource is not supported by the simulator."
        );
    });
    check("appflow", "ListTagsForResource", |p, _| {
        assert_eq!(
            p.list_tags(&row, &Fields::new()).unwrap(),
            fields(r#"{"tags":{"a":"1","b":"2"}}"#)
        );
    });
}

#[test]
fn redshift_uses_intersection_of_key_and_value_filters() {
    check("redshift", "DescribeTags", |p, _| {
        let mut row = Row {
            kind: "clusterSubnetGroup".into(),
            arn: "arn".into(),
            tags: [
                ("a".into(), "1".into()),
                ("b".into(), "2".into()),
                ("c".into(), "2".into()),
            ]
            .into(),
            ..Row::default()
        };
        let input = fields(r#"{"TagKeys":["a","b"],"TagValues":["2"]}"#);
        assert_eq!(
            p.list_tags(&row, &input).unwrap(),
            fields(
                r#"{"TaggedResources":[{"ResourceName":"arn","ResourceType":"subnetgroup","Tag":{"Key":"b","Value":"2"}}]}"#
            )
        );
        row.kind = "other".into();
        assert_eq!(
            p.list_tags(&row, &input).unwrap_err().fault.kind,
            "notfound"
        );
    });
}

#[test]
fn absent_projection_callbacks_refuse_instead_of_leaking_stored_members() {
    check("qbusiness", "ListApplications", |p, res| {
        let row = Row {
            document: fields(r#"{"displayName":"stored"}"#),
            ..Row::default()
        };
        assert_eq!(
            p.list_output(res, std::slice::from_ref(&row), "", "")
                .unwrap_err()
                .fault
                .kind,
            "unimplemented"
        );
        struct Override;
        impl Hooks for Override {
            fn project_response(
                &mut self,
                _: &Context<'_>,
                _: &Value,
                doc: &mut Fields,
            ) -> Result<(), Failure> {
                doc.insert("displayName".into(), Raw::String("projected".into()));
                Ok(())
            }
        }
        let mut project = Projection {
            call: p.call,
            hooks: &mut Override,
        };
        assert_eq!(
            project.list_output(res, &[row], "", "").unwrap(),
            fields(r#"{"applications":[{"displayName":"projected"}]}"#)
        );
    });
    check(
        "ec2",
        "GetTransitGatewayRouteTableAssociations",
        |p, res| {
            assert_eq!(
                p.list_output(res, &[Row::default()], "", "")
                    .unwrap_err()
                    .fault
                    .kind,
                "unimplemented"
            );
        },
    );
}
