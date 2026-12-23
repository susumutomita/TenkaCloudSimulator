"""Drive the Security Hub CSPM workflow with boto3 against the built simulator.

Enables the hub in two Regions, enables a standard and disables a control,
records a member, then imports, queries and updates custom findings and checks
the documented provider and customer rules across a process restart. No AWS
account or network is used; the SDK is held to the loopback origin.
"""
import tempfile

from botocore.exceptions import ClientError
from aws_catalog import Team
from aws_catalog_console import expect_record
from scalar_reference import Reference

ACCOUNT = '000000000000'


def refused(call, code, status):
    try:
        call()
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response['Error']
        assert error.response['ResponseMetadata']['HTTPStatusCode'] == status, error.response['ResponseMetadata']
        return
    raise AssertionError(f'expected {code}')


def finding(region, identifier, **changes):
    base = {
        'SchemaVersion': '2018-10-08', 'Id': identifier, 'GeneratorId': 'e2e-scanner', 'AwsAccountId': ACCOUNT,
        'ProductArn': f'arn:aws:securityhub:{region}:{ACCOUNT}:product/{ACCOUNT}/default',
        'Types': ['Software and Configuration Checks/Vulnerabilities/CVE'],
        'CreatedAt': '2026-11-01T00:00:00Z', 'UpdatedAt': '2026-11-01T00:00:00Z',
        'Severity': {'Label': 'HIGH'}, 'Title': f'Finding {identifier}', 'Description': 'Found by the e2e scanner',
        'Resources': [{'Type': 'AwsS3Bucket', 'Id': f'arn:aws:s3:::{identifier}', 'Tags': {'env': 'prod'}}],
    }
    base.update(changes)
    return base


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            hub = team.client('securityhub')
            tokyo = team.client('securityhub', region='ap-northeast-1')
            product = f'arn:aws:securityhub:us-east-1:{ACCOUNT}:product/{ACCOUNT}/default'
            refused(lambda: hub.get_findings(), 'InvalidAccessException', 401)
            hub.enable_security_hub(EnableDefaultStandards=False, Tags={'team': 'blue'})
            tokyo.enable_security_hub()
            refused(lambda: hub.enable_security_hub(), 'ResourceConflictException', 409)
            assert hub.describe_hub()['HubArn'] == f'arn:aws:securityhub:us-east-1:{ACCOUNT}:hub/default'

            # Standards and controls: enable PCI DSS, page its controls, disable one.
            standards = {s['Name']: s['StandardsArn'] for s in hub.describe_standards()['Standards']}
            assert sorted(standards) == ['AWS Foundational Security Best Practices v1.0.0', 'CIS AWS Foundations Benchmark v1.2.0', 'PCI DSS v3.2.1']
            subscription = hub.batch_enable_standards(StandardsSubscriptionRequests=[{'StandardsArn': standards['PCI DSS v3.2.1']}])['StandardsSubscriptions'][0]
            assert subscription['StandardsStatus'] == 'READY'
            arn = subscription['StandardsSubscriptionArn']
            controls = [c for page in hub.get_paginator('describe_standards_controls').paginate(
                StandardsSubscriptionArn=arn, PaginationConfig={'PageSize': 10}) for c in page['Controls']]
            assert len(controls) == 44 and len({c['ControlId'] for c in controls}) == 44
            target = next(c for c in controls if c['ControlId'] == 'PCI.AutoScaling.1')
            refused(lambda: hub.update_standards_control(StandardsControlArn=target['StandardsControlArn'], ControlStatus='DISABLED'), 'InvalidInputException', 400)
            hub.update_standards_control(StandardsControlArn=target['StandardsControlArn'], ControlStatus='DISABLED', DisabledReason='No Auto Scaling groups')
            assert len(tokyo.get_enabled_standards()['StandardsSubscriptions']) == 2
            refused(lambda: tokyo.describe_standards_controls(StandardsSubscriptionArn=arn), 'ResourceNotFoundException', 404)

            # Members are records: none is invited, so none is associated.
            assert hub.create_members(AccountDetails=[{'AccountId': '111111111111', 'Email': 'security@example.com'}, {'AccountId': ACCOUNT}])['UnprocessedAccounts'][0]['AccountId'] == ACCOUNT
            assert hub.list_members()['Members'] == []
            assert [m['MemberStatus'] for m in hub.list_members(OnlyAssociated=False)['Members']] == ['Created']
            refused(lambda: hub.invite_members(AccountIds=['111111111111']), 'UnknownOperationException', 501)

            # Findings: import, reject, query, update as a customer, update as the provider.
            imported = hub.batch_import_findings(Findings=[
                finding('us-east-1', 'bucket-a', Confidence=40), finding('us-east-1', 'bucket-b', Severity={'Normalized': 10}),
                finding('us-east-1', 'bucket-c', RecordState='ARCHIVED'), finding('us-east-1', 'other-account', AwsAccountId='111111111111'),
                finding('us-east-1', 'no-severity', Severity={'Original': 'unknown'})])
            assert (imported['SuccessCount'], imported['FailedCount']) == (3, 2)
            assert {f['Id']: f['ErrorCode'] for f in imported['FailedFindings']} == {'other-account': 'InvalidAccess', 'no-severity': 'InvalidInput'}
            tokyo.batch_import_findings(Findings=[finding('ap-northeast-1', 'tokyo-only')])

            def ids(**arguments):
                return [f['Id'] for page in hub.get_paginator('get_findings').paginate(**arguments) for f in page['Findings']]

            assert ids(PaginationConfig={'PageSize': 2}) == ['bucket-a', 'bucket-b', 'bucket-c']
            assert ids(Filters={'RecordState': [{'Value': 'ACTIVE', 'Comparison': 'EQUALS'}], 'SeverityLabel': [{'Value': 'LOW', 'Comparison': 'EQUALS'}]}) == ['bucket-b']
            assert ids(Filters={'ResourceTags': [{'Key': 'env', 'Value': 'prod', 'Comparison': 'EQUALS'}], 'Id': [{'Value': 'bucket-', 'Comparison': 'PREFIX'}, {'Value': 'bucket-c', 'Comparison': 'NOT_EQUALS'}]},
                       SortCriteria=[{'Field': 'Id', 'SortOrder': 'desc'}]) == ['bucket-b', 'bucket-a']
            refused(lambda: hub.get_findings(Filters={'Title': [{'Value': 'Finding', 'Comparison': 'CONTAINS'}]}), 'InvalidInputException', 400)
            updated = hub.batch_update_findings(
                FindingIdentifiers=[{'Id': 'bucket-a', 'ProductArn': product}, {'Id': 'tokyo-only', 'ProductArn': product}],
                Workflow={'Status': 'NOTIFIED'}, Confidence=95, Note={'Text': 'Owner asked to close the bucket', 'UpdatedBy': 'e2e'})
            assert [f['Id'] for f in updated['ProcessedFindings']] == ['bucket-a']
            assert updated['UnprocessedFindings'][0]['ErrorCode'] == 'FindingNotFound'
            # An older report is ignored; a newer one updates the provider's fields only.
            hub.batch_import_findings(Findings=[finding('us-east-1', 'bucket-a', Title='ignored', UpdatedAt='2026-10-31T00:00:00Z')])
            hub.batch_import_findings(Findings=[finding('us-east-1', 'bucket-a', Title='Bucket a, second report', Confidence=50, UpdatedAt='2026-11-02T00:00:00Z',
                                                        Workflow={'Status': 'RESOLVED'})])

            def check():
                bucket = hub.get_findings(Filters={'Id': [{'Value': 'bucket-a', 'Comparison': 'EQUALS'}]})['Findings'][0]
                assert bucket['Title'] == 'Bucket a, second report' and bucket['UpdatedAt'] == '2026-11-02T00:00:00Z'
                assert (bucket['Confidence'], bucket['FindingProviderFields']['Confidence']) == (95, 50)
                assert bucket['Workflow'] == {'Status': 'NOTIFIED'} and bucket['Note']['Text'] == 'Owner asked to close the bucket'
                assert bucket['Region'] == 'us-east-1' and bucket['Severity'] == {'Label': 'HIGH', 'Normalized': 70}
                disabled = next(c for page in hub.get_paginator('describe_standards_controls').paginate(StandardsSubscriptionArn=arn)
                                for c in page['Controls'] if c['ControlId'] == 'PCI.AutoScaling.1')
                assert (disabled['ControlStatus'], disabled['DisabledReason']) == ('DISABLED', 'No Auto Scaling groups')
                assert hub.list_tags_for_resource(ResourceArn=hub.describe_hub()['HubArn'])['Tags'] == {'team': 'blue'}
                assert [m['AccountId'] for m in hub.list_members(OnlyAssociated=False)['Members']] == ['111111111111']
                assert [f['Id'] for f in tokyo.get_findings()['Findings']] == ['tokyo-only']

            check()
            # The API reference and the console read the same findings.
            with Reference(team) as reference:
                [seen] = reference.rest('securityhub', 'GetFindings', 'POST', '/findings',
                                        body={'Filters': {'Id': [{'Value': 'bucket-a', 'Comparison': 'EQUALS'}]}})['Findings']
                assert (seen['Id'], seen['Title'], seen['Workflow']['Status'], seen['Confidence']) == ('bucket-a', 'Bucket a, second report', 'NOTIFIED', 95), seen
                with reference.console('AWS Security Hub') as page:
                    expect_record(page, {'Finding ID': 'bucket-a', 'Title': 'Bucket a, second report', 'Severity': 'HIGH', 'Workflow': 'NOTIFIED'})
                    expect_record(page, {'Finding ID': 'bucket-c', 'Record state': 'ARCHIVED'})
                    expect_record(page, {'Account ID': '111111111111', 'Status': 'Created', 'Email': 'security@example.com'})
            team.stop()
            team.start()
            hub = team.client('securityhub')
            tokyo = team.client('securityhub', region='ap-northeast-1')
            check()

            # Disabling removes standards and members; the findings come back
            # when the hub is enabled again within the documented time.
            hub.disable_security_hub()
            refused(lambda: hub.get_findings(), 'InvalidAccessException', 401)
            assert hub.batch_import_findings(Findings=[finding('us-east-1', 'while-disabled')])['FailedFindings'][0]['ErrorCode'] == 'InvalidAccess'
            hub.enable_security_hub(EnableDefaultStandards=False)
            assert hub.get_enabled_standards()['StandardsSubscriptions'] == []
            assert hub.list_members(OnlyAssociated=False)['Members'] == []
            assert sorted(f['Id'] for f in hub.get_findings()['Findings']) == ['bucket-a', 'bucket-b', 'bucket-c']
            hub.disable_security_hub()
            tokyo.disable_security_hub()
        finally:
            team.stop()
    print('Security Hub findings e2e passed')


if __name__ == '__main__':
    main()
