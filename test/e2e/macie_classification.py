"""Run an Amazon Macie classification job over local S3 objects with boto3, across a restart."""
import re
import tempfile

from botocore.config import Config
from botocore.exceptions import ClientError

from aws_catalog import Team
from aws_catalog_console import expect_record
from scalar_reference import Reference

ROSTER = 'staff roster\nemployee id EMP-10001\ncontractor EMP-20002 and employee id EMP-10003\n'


def code(call, **arguments):
    try:
        call(**arguments)
    except ClientError as error:
        return error.response['Error']['Code'], error.response['ResponseMetadata']['HTTPStatusCode']
    raise AssertionError('the call unexpectedly succeeded')


def main():
    with tempfile.TemporaryDirectory() as first, tempfile.TemporaryDirectory() as second:
        team, peer = Team(first), Team(second)
        team.start()
        peer.start()
        try:
            checksums = Config(request_checksum_calculation='when_required', response_checksum_validation='when_required')
            s3 = team.client('s3', config=checksums)
            macie = team.client('macie2')
            s3.create_bucket(Bucket='macie-e2e-reports')
            s3.put_object(Bucket='macie-e2e-reports', Key='hr/roster.txt', Body=ROSTER)
            s3.put_object(Bucket='macie-e2e-reports', Key='hr/clean.txt', Body='nothing sensitive')
            s3.put_object(Bucket='macie-e2e-reports', Key='export.csv', Body='employee id,EMP-30004')
            s3.put_object(Bucket='macie-e2e-reports', Key='image.bin', Body=b'\x00\x01EMP-40005')

            criteria = dict(regex=r'EMP-\d{5}', keywords=['employee id'], maximumMatchDistance=20)
            assert macie.test_custom_data_identifier(sampleText=ROSTER, **criteria)['matchCount'] == 2
            identifier = macie.create_custom_data_identifier(name='employee id', severityLevels=[
                {'occurrencesThreshold': 1, 'severity': 'LOW'}, {'occurrencesThreshold': 2, 'severity': 'HIGH'}], **criteria)['customDataIdentifierId']

            job = dict(clientToken='e2e-1', jobType='ONE_TIME', name='roster scan', managedDataIdentifierSelector='NONE',
                       customDataIdentifierIds=[identifier],
                       s3JobDefinition={'bucketDefinitions': [{'accountId': '000000000000', 'buckets': ['macie-e2e-reports']}]})
            assert code(macie.create_classification_job, **{**job, 'managedDataIdentifierSelector': 'ALL'}) == ('ValidationException', 400)
            assert code(macie.create_classification_job, **{**job, 'jobType': 'SCHEDULED', 'scheduleFrequency': {'dailySchedule': {}}}) == ('ValidationException', 400)
            assert macie.list_classification_jobs()['items'] == [], 'a refused job was stored'
            created = macie.create_classification_job(**job)
            assert macie.create_classification_job(**job)['jobId'] == created['jobId'], 'a client token must replay its job'

            def check(client):
                described = client.describe_classification_job(jobId=created['jobId'])
                assert described['jobStatus'] == 'COMPLETE' and described['jobArn'] == created['jobArn'], described
                assert described['createdAt'].tzinfo is not None, 'createdAt must decode as a timestamp'
                [summary] = client.list_classification_jobs()['items']
                assert summary['jobId'] == created['jobId'] and summary['name'] == 'roster scan', summary
                [finding_id] = client.list_findings(findingCriteria={'criterion': {'classificationDetails.jobId': {'eq': [created['jobId']]}}})['findingIds']
                [finding] = client.get_findings(findingIds=[finding_id])['findings']
                assert finding['type'] == 'SensitiveData:S3Object/CustomIdentifier' and finding['severity'] == {'description': 'High', 'score': 3}, finding
                assert finding['resourcesAffected']['s3Object']['path'] == 'macie-e2e-reports/hr/roster.txt', finding
                result = finding['classificationDetails']['result']['customDataIdentifiers']
                [detection] = result['detections']
                assert result['totalCount'] == 2 and detection['name'] == 'employee id' and detection['count'] == 2, result
                assert detection['occurrences']['lineRanges'] == [{'start': 2, 'end': 2, 'startColumn': 13}, {'start': 3, 'end': 3, 'startColumn': 38}], detection
                [bucket] = client.describe_buckets()['buckets']
                assert (bucket['objectCount'], bucket['classifiableObjectCount'], bucket['unclassifiableObjectCount']['total']) == (4, 2, 2), bucket
                assert bucket['jobDetails']['lastJobId'] == created['jobId'], bucket
                return finding_id

            finding_id = check(macie)
            with Reference(team) as reference:
                [seen] = reference.rest('macie2', 'GetFindings', 'POST', '/findings/describe', body={'findingIds': [finding_id]})['findings']
                assert seen['id'] == finding_id and seen['severity']['description'] == 'High', seen
                assert seen['resourcesAffected']['s3Object']['path'] == 'macie-e2e-reports/hr/roster.txt', seen
                with reference.console('Amazon Macie') as page:
                    expect_record(page, {'Job ID': created['jobId'], 'Name': 'roster scan', 'Status': 'COMPLETE', 'Buckets': 'macie-e2e-reports'})
                    expect_record(page, {'Bucket': 'macie-e2e-reports', 'Objects': '4', 'Classifiable': '2', 'Last job': created['jobId']})
                    page.get_by_role('row', name=re.compile('roster scan')).get_by_role('radio').click()
                    expect_record(page, {'Object': 'macie-e2e-reports/hr/roster.txt', 'Severity': 'High', 'Occurrences': '2'})
            other = peer.client('macie2')
            assert other.list_classification_jobs()['items'] == [] and other.list_findings()['findingIds'] == [] and other.describe_buckets()['buckets'] == []
            assert code(other.describe_classification_job, jobId=created['jobId']) == ('ResourceNotFoundException', 404)
            assert team.client('macie2', region='ap-northeast-1').list_findings()['findingIds'] == [], 'findings are regional'
            assert code(macie.update_classification_job, jobId=created['jobId'], jobStatus='CANCELLED') == ('UnknownOperationException', 501)

            team.stop()
            team.start()
            assert check(team.client('macie2')) == finding_id, 'the finding must survive a restart'
        finally:
            team.stop()
            peer.stop()
    print('Amazon Macie classified local S3 objects and kept its findings across a restart.')


if __name__ == '__main__':
    main()
