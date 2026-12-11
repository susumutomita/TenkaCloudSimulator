"""AWS Config through the real binary and boto3: record, evaluate, restart.

One team records the changes of its own ACM certificates and Athena work
groups, evaluates the managed rule REQUIRED_TAGS on the recorded items,
restarts its process and reads the same state again. A second team and a
participant without permissions see none of it. Run by hand:

    python3 -B test/e2e/config_recording.py

It needs dist/tenkacloud-simulator and the pinned boto3. No AWS account,
credentials or network.
"""
import json
import tempfile

from aws_catalog import Team, refused

ROLE = 'arn:aws:iam::000000000000:role/config-recorder'
WORK_GROUP = 'AWS::Athena::WorkGroup'
CERTIFICATE = 'AWS::ACM::Certificate'


def statuses(config, resource_type, resource_id, **more):
    items = config.get_resource_config_history(resourceType=resource_type, resourceId=resource_id, **more)['configurationItems']
    return [item['configurationItemStatus'] for item in items], items


def compliance(config, rule):
    results = config.get_compliance_details_by_config_rule(ConfigRuleName=rule)['EvaluationResults']
    return {r['EvaluationResultIdentifier']['EvaluationResultQualifier']['ResourceId']: r['ComplianceType'] for r in results}


def main():
    with tempfile.TemporaryDirectory(prefix='tcsim-config-a-') as a_dir, tempfile.TemporaryDirectory(prefix='tcsim-config-b-') as b_dir:
        team, other = Team(a_dir), Team(b_dir)
        team.start()
        other.start()
        try:
            config, athena, acm = team.client('config'), team.client('athena'), team.client('acm')

            # Resources that exist before recording starts.
            athena.create_work_group(Name='reports', Tags=[{'Key': 'env', 'Value': 'prod'}])
            tagged = acm.request_certificate(DomainName='tagged.example.com', Tags=[{'Key': 'CostCenter', 'Value': '42'}])['CertificateArn']
            bare = acm.request_certificate(DomainName='bare.example.com')['CertificateArn']

            config.put_configuration_recorder(ConfigurationRecorder={'roleARN': ROLE})
            refused('NoAvailableDeliveryChannelException', lambda: config.start_configuration_recorder(ConfigurationRecorderName='default'))
            config.put_delivery_channel(DeliveryChannel={'s3BucketName': 'config-history'})
            refused('ResourceNotDiscoveredException', lambda: config.get_resource_config_history(resourceType=WORK_GROUP, resourceId='reports'))
            config.start_configuration_recorder(ConfigurationRecorderName='default')
            status = config.describe_configuration_recorder_status()['ConfigurationRecordersStatus'][0]
            assert status['recording'] is True and status['lastStatus'] == 'Success', status

            # Discovery, then one item per real change of the resource.
            assert statuses(config, WORK_GROUP, 'reports')[0] == ['ResourceDiscovered']
            athena.update_work_group(WorkGroup='reports', Description='quarterly')
            athena.tag_resource(ResourceARN='arn:aws:athena:us-east-1:000000000000:workgroup/reports', Tags=[{'Key': 'owner', 'Value': 'data'}])
            names, items = statuses(config, WORK_GROUP, 'reports')
            assert names == ['OK', 'ResourceDiscovered'], names
            assert items[0]['tags'] == {'env': 'prod', 'owner': 'data'} and items[1]['tags'] == {'env': 'prod'}, items
            assert json.loads(items[0]['configuration'])['Description'] == 'quarterly'
            assert 'Description' not in json.loads(items[1]['configuration'])
            assert items[0]['configurationItemCaptureTime'] >= items[1]['configurationItemCaptureTime']
            assert int(items[0]['configurationStateId']) > int(items[1]['configurationStateId'])
            athena.delete_work_group(WorkGroup='reports')
            assert statuses(config, WORK_GROUP, 'reports')[0] == ['ResourceDeleted', 'OK', 'ResourceDiscovered']
            assert config.list_discovered_resources(resourceType=WORK_GROUP)['resourceIdentifiers'] == []
            deleted = config.list_discovered_resources(resourceType=WORK_GROUP, includeDeletedResources=True)['resourceIdentifiers']
            assert len(deleted) == 1 and 'resourceDeletionTime' in deleted[0], deleted

            # The managed rule is evaluated on the recorded tags.
            config.put_config_rule(ConfigRule={'ConfigRuleName': 'cost-centers', 'InputParameters': json.dumps({'tag1Key': 'CostCenter'}),
                                               'Source': {'Owner': 'AWS', 'SourceIdentifier': 'REQUIRED_TAGS'}})
            assert compliance(config, 'cost-centers') == {tagged: 'COMPLIANT', bare: 'NON_COMPLIANT'}
            summary = config.describe_compliance_by_config_rule(ConfigRuleNames=['cost-centers'])['ComplianceByConfigRules'][0]['Compliance']
            assert summary['ComplianceType'] == 'NON_COMPLIANT' and summary['ComplianceContributorCount']['CappedCount'] == 1, summary
            acm.add_tags_to_certificate(CertificateArn=bare, Tags=[{'Key': 'CostCenter', 'Value': '7'}])
            assert compliance(config, 'cost-centers') == {tagged: 'COMPLIANT', bare: 'COMPLIANT'}
            config.put_config_rule(ConfigRule={'ConfigRuleName': 'cost-centers', 'InputParameters': json.dumps({'tag1Key': 'CostCenter', 'tag1Value': '42'}),
                                               'Source': {'Owner': 'AWS', 'SourceIdentifier': 'REQUIRED_TAGS'}})
            assert compliance(config, 'cost-centers') == {tagged: 'COMPLIANT', bare: 'NON_COMPLIANT'}
            refused('InvalidParameterValueException', lambda: config.start_config_rules_evaluation())
            config.start_config_rules_evaluation(ConfigRuleNames=['cost-centers'])
            refused('LimitExceededException', lambda: config.start_config_rules_evaluation(ConfigRuleNames=['cost-centers']))
            refused('InvalidParameterValueException', lambda: config.put_config_rule(
                ConfigRule={'ConfigRuleName': 'lambda', 'Source': {'Owner': 'CUSTOM_LAMBDA', 'SourceIdentifier': 'arn:aws:lambda:us-east-1:000000000000:function:f'}}))
            refused('UnknownOperationException', lambda: config.select_resource_config(Expression='SELECT resourceId'), 501)

            # A participant without AWS Config permissions learns nothing and changes nothing.
            team.control('PUT', '/_simulator/v1/iam/principals/config-nobody/policy',
                         {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': 'sts:GetCallerIdentity', 'Resource': '*'}]})
            nobody = team.client('config', team.control('POST', '/_simulator/v1/access', {'Principal': 'config-nobody'})['AccessToken'])
            for denied in (lambda: nobody.describe_configuration_recorders(), lambda: nobody.stop_configuration_recorder(ConfigurationRecorderName='default'),
                           lambda: nobody.get_resource_config_history(resourceType=CERTIFICATE, resourceId=bare),
                           lambda: nobody.delete_config_rule(ConfigRuleName='cost-centers'),
                           lambda: nobody.put_configuration_recorder(ConfigurationRecorder={'roleARN': ROLE})):
                refused('AccessDeniedException', denied, 403)
            # A participant allowed AWS Config but not iam:PassRole cannot change the recorder's role.
            team.control('PUT', '/_simulator/v1/iam/principals/config-operator/policy',
                         {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': 'config:*', 'Resource': '*'}]})
            operator = team.client('config', team.control('POST', '/_simulator/v1/access', {'Principal': 'config-operator'})['AccessToken'])
            assert operator.describe_configuration_recorders()['ConfigurationRecorders'][0]['roleARN'] == ROLE
            refused('AccessDeniedException', lambda: operator.put_configuration_recorder(ConfigurationRecorder={'roleARN': ROLE + '-other'}), 403)
            assert config.describe_configuration_recorders()['ConfigurationRecorders'][0]['roleARN'] == ROLE

            # The other team's process has its own database: nothing is shared.
            foreign = other.client('config')
            assert foreign.describe_configuration_recorders()['ConfigurationRecorders'] == []
            assert foreign.describe_config_rules()['ConfigRules'] == []
            refused('ResourceNotDiscoveredException', lambda: foreign.get_resource_config_history(resourceType=CERTIFICATE, resourceId=bare))
            # So is another Region of the same team.
            tokyo = team.client('config', region='ap-northeast-1')
            assert tokyo.describe_configuration_recorders()['ConfigurationRecorders'] == []
            refused('ResourceNotDiscoveredException', lambda: tokyo.get_resource_config_history(resourceType=CERTIFICATE, resourceId=bare))

            before = statuses(config, CERTIFICATE, bare, chronologicalOrder='Forward')[1]
            team.stop()
            team.start()
            config, acm = team.client('config'), team.client('acm')
            after = statuses(config, CERTIFICATE, bare, chronologicalOrder='Forward')[1]
            assert after == before and [i['configurationItemStatus'] for i in after] == ['ResourceDiscovered', 'OK'], after
            assert statuses(config, WORK_GROUP, 'reports')[0] == ['ResourceDeleted', 'OK', 'ResourceDiscovered']
            assert compliance(config, 'cost-centers') == {tagged: 'COMPLIANT', bare: 'NON_COMPLIANT'}
            assert config.describe_configuration_recorder_status()['ConfigurationRecordersStatus'][0]['recording'] is True
            # Recording continues after the restart.
            acm.delete_certificate(CertificateArn=bare)
            assert compliance(config, 'cost-centers') == {tagged: 'COMPLIANT'}
            assert statuses(config, CERTIFICATE, bare)[0][0] == 'ResourceDeleted'

            # Cleanup: rule, recorder and channel go; the recorded history stays readable.
            config.delete_config_rule(ConfigRuleName='cost-centers')
            refused('LastDeliveryChannelDeleteFailedException', lambda: config.delete_delivery_channel(DeliveryChannelName='default'))
            config.stop_configuration_recorder(ConfigurationRecorderName='default')
            config.delete_delivery_channel(DeliveryChannelName='default')
            config.delete_configuration_recorder(ConfigurationRecorderName='default')
            acm.delete_certificate(CertificateArn=tagged)
            assert config.describe_configuration_recorders()['ConfigurationRecorders'] == []
            assert config.describe_delivery_channels()['DeliveryChannels'] == []
            assert config.describe_config_rules()['ConfigRules'] == []
            assert statuses(config, CERTIFICATE, bare)[0][0] == 'ResourceDeleted'
        finally:
            for process in (team, other):
                if process.process is not None:
                    process.stop()
    print('AWS Config recording and evaluation passed through boto3, including a restart')


if __name__ == '__main__':
    main()
