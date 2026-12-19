"""Drive an Amazon Fraud Detector rule workflow through the real SDK, with a restart."""
import tempfile

from aws_catalog import Team, refused

DETECTOR, EVENT_TYPE = 'payments', 'purchase'


def rule(rule_id, version='1'):
    return {'detectorId': DETECTOR, 'ruleId': rule_id, 'ruleVersion': version}


def predict(sdk, variables, **more):
    response = sdk.get_event_prediction(detectorId=DETECTOR, eventId='event-1', eventTypeName=EVENT_TYPE,
        eventTimestamp='2026-11-06T11:00:00Z', entities=[{'entityType': 'customer', 'entityId': 'c-1'}],
        eventVariables=variables, **more)
    assert response['modelScores'] == [] and response['externalModelOutputs'] == []
    return [(result['ruleId'], result['outcomes']) for result in response['ruleResults']]


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            sdk = team.client('frauddetector')
            sdk.create_variable(name='amount', dataType='FLOAT', dataSource='EVENT', defaultValue='0.0')
            sdk.create_variable(name='email', dataType='STRING', dataSource='EVENT', defaultValue='unknown')
            sdk.create_variable(name='seen', dataType='DATETIME', dataSource='EVENT', defaultValue='')
            sdk.put_label(name='fraud')
            sdk.put_entity_type(name='customer')
            for outcome in ('block', 'review', 'approve'):
                sdk.put_outcome(name=outcome)
            event_type = dict(name=EVENT_TYPE, eventVariables=['amount', 'email', 'seen'], labels=['fraud'], entityTypes=['customer'])
            # Events are never stored, so ingestion must be disabled explicitly.
            refused('ValidationException', lambda: sdk.put_event_type(**event_type), 400)
            sdk.put_event_type(**event_type, eventIngestion='DISABLED')
            sdk.put_detector(detectorId=DETECTOR, eventTypeName=EVENT_TYPE)
            expressions = {
                'high': ('$amount > 1000 or regex_match(".*@evil\\.example", lowercase($email))', ['block']),
                'medium': ('$amount > 100 and $amount <= 1000', ['review']),
                'first_visit': ('$seen == null', ['review']),
                'low': ('$amount <= 100', ['approve']),
            }
            for rule_id, (expression, outcomes) in expressions.items():
                created = sdk.create_rule(detectorId=DETECTOR, ruleId=rule_id, expression=expression, language='DETECTORPL', outcomes=outcomes)
                assert created['rule'] == rule(rule_id)
            # What the rule language reference does not show is refused when the rule is written.
            for expression in ('$amount > ', '$unknown > 1', '$email in @blocked', "$email == 'x'", '$amount + 1'):
                refused('ValidationException', lambda: sdk.create_rule(detectorId=DETECTOR, ruleId='refused', expression=expression,
                    language='DETECTORPL', outcomes=['block']), 400)
            rules = [rule(rule_id) for rule_id in expressions]
            first = sdk.create_detector_version(detectorId=DETECTOR, rules=rules)
            assert (first['detectorVersionId'], first['status']) == ('1', 'DRAFT')
            # Trained models do not exist: a model is metadata, and a model version cannot be created or used.
            sdk.create_model(modelId='scores', modelType='ONLINE_FRAUD_INSIGHTS', eventTypeName=EVENT_TYPE)
            refused('UnknownOperationException', lambda: sdk.create_model_version(modelId='scores', modelType='ONLINE_FRAUD_INSIGHTS',
                trainingDataSource='EXTERNAL_EVENTS', trainingDataSchema={'modelVariables': ['amount']}), 501)
            refused('ValidationException', lambda: sdk.create_detector_version(detectorId=DETECTOR, rules=rules,
                modelVersions=[{'modelId': 'scores', 'modelType': 'ONLINE_FRAUD_INSIGHTS', 'modelVersionNumber': '1.00'}]), 400)
            refused('UnknownOperationException', lambda: sdk.send_event(eventId='e', eventTypeName=EVENT_TYPE,
                eventTimestamp='2026-11-06T11:00:00Z', eventVariables={'amount': '1'}, entities=[]), 501)
            refused('ResourceNotFoundException', lambda: predict(sdk, {'amount': '5000'}), 400)
            assert predict(sdk, {'amount': '5000'}, detectorVersionId='1') == [('high', ['block'])]
            sdk.update_detector_version_status(detectorId=DETECTOR, detectorVersionId='1', status='ACTIVE')
            cases = [
                ({'amount': '5000', 'seen': '2026-11-01T00:00:00Z'}, [('high', ['block'])], [('high', ['block'])]),
                ({'amount': '150.5', 'seen': '2026-11-01T00:00:00Z'}, [('medium', ['review'])], [('medium', ['review'])]),
                ({'amount': '20', 'email': 'Mallory@Evil.Example'}, [('high', ['block'])], [('high', ['block']), ('first_visit', ['review']), ('low', ['approve'])]),
                ({'email': 'a@b.example', 'seen': '2026-11-01T00:00:00Z'}, [('low', ['approve'])], [('low', ['approve'])]),
            ]
            for variables, first_matched, _ in cases:
                assert predict(sdk, variables) == first_matched, variables
            refused('ValidationException', lambda: predict(sdk, {'amount': 'many'}), 400)
            refused('ValidationException', lambda: predict(sdk, {'undeclared': '1'}), 400)
            # A second version evaluates every rule; activating it demotes the first.
            second = sdk.create_detector_version(detectorId=DETECTOR, rules=rules, ruleExecutionMode='ALL_MATCHED')['detectorVersionId']
            sdk.update_detector_version_status(detectorId=DETECTOR, detectorVersionId=second, status='ACTIVE')
            summaries = sdk.describe_detector(detectorId=DETECTOR)['detectorVersionSummaries']
            assert [(s['detectorVersionId'], s['status']) for s in summaries] == [('1', 'INACTIVE'), ('2', 'ACTIVE')]
            refused('ConflictException', lambda: sdk.delete_rule(rule=rule('low')), 400)
            refused('ConflictException', lambda: sdk.delete_outcome(name='block'), 400)
            refused('ConflictException', lambda: sdk.delete_variable(name='amount'), 400)
            refused('ConflictException', lambda: sdk.delete_detector(detectorId=DETECTOR), 400)

            team.stop()
            team.start()
            sdk = team.client('frauddetector')
            for variables, _, all_matched in cases:
                assert predict(sdk, variables) == all_matched, variables
            stored = sdk.get_rules(detectorId=DETECTOR)['ruleDetails']
            assert {r['ruleId']: r['expression'] for r in stored} == {k: v[0] for k, v in expressions.items()}
            other = team.client('frauddetector', region='us-west-2')
            assert other.get_detectors()['detectors'] == [] and other.get_variables()['variables'] == []
            refused('ResourceNotFoundException', lambda: other.describe_detector(detectorId=DETECTOR), 400)

            for version, status in (('2', 'INACTIVE'), ):
                sdk.update_detector_version_status(detectorId=DETECTOR, detectorVersionId=version, status=status)
            for version in ('1', '2'):
                sdk.delete_detector_version(detectorId=DETECTOR, detectorVersionId=version)
            for rule_id in expressions:
                sdk.delete_rule(rule=rule(rule_id))
            sdk.delete_detector(detectorId=DETECTOR)
            sdk.delete_model(modelId='scores', modelType='ONLINE_FRAUD_INSIGHTS')
            sdk.delete_event_type(name=EVENT_TYPE)
            for name in ('amount', 'email', 'seen'):
                sdk.delete_variable(name=name)
            for outcome in ('block', 'review', 'approve'):
                sdk.delete_outcome(name=outcome)
            sdk.delete_label(name='fraud')
            sdk.delete_entity_type(name='customer')
            assert sdk.get_detectors()['detectors'] == [] and sdk.get_event_types()['eventTypes'] == [] and sdk.get_variables()['variables'] == []
        finally:
            team.stop()
    print('Fraud Detector rules, detector versions, local predictions, refusals, restart, Region isolation and cleanup passed.')


if __name__ == '__main__':
    main()
