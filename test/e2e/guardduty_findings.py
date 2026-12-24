"""Drive GuardDuty findings, suppression, members and a restart with stock boto3."""
import json
import tempfile

from botocore.config import Config
from botocore.exceptions import ClientError
from aws_catalog import Team

HIGH = 'Policy:S3/BucketPublicAccessGranted'
MEDIUM = 'UnauthorizedAccess:IAMUser/ConsoleLoginSuccess.B'
LOW = 'Stealth:S3/ServerAccessLoggingDisabled'
BLOCK = dict.fromkeys(['BlockPublicAcls', 'IgnorePublicAcls', 'BlockPublicPolicy', 'RestrictPublicBuckets'], False)


def refused(call, code, status, **args):
    try:
        call(**args)
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response
        assert error.response['ResponseMetadata']['HTTPStatusCode'] == status, error.response
        return
    raise AssertionError(f'{call.__name__} was not refused')


def every_page(call, key, **args):
    items, pages = [], 0
    while True:
        page = call(**args)
        items += page[key]
        pages += 1
        if not page.get('NextToken'):
            return items, pages
        args['NextToken'] = page['NextToken']


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            sdk = team.client('guardduty')
            detector = sdk.create_detector(Enable=True)['DetectorId']
            sdk.create_filter(DetectorId=detector, Name='suppress-high', Action='ARCHIVE',
                              FindingCriteria={'Criterion': {'severity': {'GreaterThanOrEqual': 7}}})
            sdk.create_sample_findings(DetectorId=detector, FindingTypes=[HIGH, MEDIUM, LOW])
            ids, pages = every_page(sdk.list_findings, 'FindingIds', DetectorId=detector, MaxResults=2,
                                    SortCriteria={'AttributeName': 'severity', 'OrderBy': 'DESC'})
            assert len(ids) == 3 and pages == 2, (ids, pages)
            findings = {f['Id']: f for f in sdk.get_findings(DetectorId=detector, FindingIds=ids)['Findings']}
            assert [findings[i]['Type'] for i in ids] == [HIGH, MEDIUM, LOW]
            high = findings[ids[0]]
            assert high['Service']['Archived'] is True and high['Severity'] == 8.0
            assert high['Service']['AdditionalInfo']['Value'] == '{"sample":true}'
            assert high['Arn'].endswith(f'detector/{detector}/finding/{high["Id"]}')
            low = sdk.list_findings(DetectorId=detector, FindingCriteria={'Criterion': {'severity': {'Eq': ['1', '2', '3']}}})['FindingIds']
            assert low == [ids[2]], low
            sdk.update_findings_feedback(DetectorId=detector, FindingIds=[ids[1]], Feedback='USEFUL')
            sdk.archive_findings(DetectorId=detector, FindingIds=[ids[1], ids[2]])
            refused(sdk.unarchive_findings, 'BadRequestException', 400, DetectorId=detector, FindingIds=[ids[2], '0' * 32])
            refused(sdk.create_sample_findings, 'BadRequestException', 400, DetectorId=detector, FindingTypes=[])
            refused(sdk.get_findings_statistics, 'UnknownOperationException', 501, DetectorId=detector, GroupBy='SEVERITY')
            created = sdk.create_members(DetectorId=detector, AccountDetails=[
                {'AccountId': '111111111111', 'Email': 'member@example.com'},
                {'AccountId': '000000000000', 'Email': 'self@example.com'}])
            assert [u['AccountId'] for u in created['UnprocessedAccounts']] == ['000000000000']
            assert sdk.list_members(DetectorId=detector)['Members'] == []
            other = team.client('guardduty', region='ap-northeast-1')
            assert other.list_detectors()['DetectorIds'] == []
            refused(other.list_findings, 'BadRequestException', 400, DetectorId=detector)

            team.stop()
            team.start()
            sdk = team.client('guardduty')
            archived = sdk.list_findings(DetectorId=detector, FindingCriteria={'Criterion': {'service.archived': {'Eq': ['true']}}})['FindingIds']
            assert sorted(archived) == sorted(ids), archived
            medium = sdk.get_findings(DetectorId=detector, FindingIds=[ids[1]])['Findings'][0]
            assert medium['Service']['UserFeedback'] == 'USEFUL'
            [member] = sdk.list_members(DetectorId=detector, OnlyAssociated='false')['Members']
            assert member['RelationshipStatus'] == 'Created' and member['Email'] == 'member@example.com'
            assert sdk.delete_members(DetectorId=detector, AccountIds=['111111111111'])['UnprocessedAccounts'] == []

            # Two recorded changes become findings that name their CloudTrail event.
            trail = team.client('cloudtrail')
            trail.create_trail(Name='audit', S3BucketName='logs')
            trail.stop_logging(Name='audit')
            storage = team.client('s3', config=Config(s3={'addressing_style': 'path'}, request_checksum_calculation='when_required',
                                                      response_checksum_validation='when_required'))
            storage.create_bucket(Bucket='practice')
            storage.put_public_access_block(Bucket='practice', PublicAccessBlockConfiguration=BLOCK)
            events = {event['EventName']: event['EventId'] for event in trail.lookup_events()['Events']}
            detected = sdk.list_findings(DetectorId=detector)['FindingIds'][len(ids):]
            sources = {f['Type']: json.loads(f['Service']['AdditionalInfo']['Value'])['cloudTrailEvent']['eventID']
                       for f in sdk.get_findings(DetectorId=detector, FindingIds=detected)['Findings']}
            assert sources == {'Stealth:IAMUser/CloudTrailLoggingDisabled': events['StopLogging'],
                               'Policy:S3/BucketBlockPublicAccessDisabled': events['PutBucketPublicAccessBlock']}, sources
            sdk.delete_detector(DetectorId=detector)
            assert sdk.list_detectors()['DetectorIds'] == []
        finally:
            team.stop()
    print('GuardDuty suppression, sample findings, criteria, pages, feedback, archive, members, Region isolation, restart, findings from recorded events and cleanup passed.')


if __name__ == '__main__':
    main()
