"""Train a Comprehend classifier and run a classification job against the built simulator: SDK, local S3, IAM, restart."""
import io
import json
import tarfile
import tempfile

from botocore.config import Config
from botocore.exceptions import ClientError

from aws_catalog import Team

S3 = Config(s3={'addressing_style': 'path'}, request_checksum_calculation='when_required', response_checksum_validation='when_required')
ROLE = 'arn:aws:iam::000000000000:role/comprehend-data'
TRUST = '{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"sts:AssumeRole","Principal":{"Service":"comprehend.amazonaws.com"}}]}'
POLICY = ('{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:ListBucket","Resource":"arn:aws:s3:::corpus"},'
          '{"Effect":"Allow","Action":"s3:GetObject","Resource":["arn:aws:s3:::corpus/train/*","arn:aws:s3:::corpus/in/*"]},'
          '{"Effect":"Allow","Action":"s3:PutObject","Resource":"arn:aws:s3:::corpus/out/*"}]}')
WORDS = {'billing': 'invoice charge refund payment', 'support': 'crash error login broken'}


def training(per_label):
    rows = []
    for i in range(per_label):
        for label, words in WORDS.items():
            rows.append(f'{label},"{words} case {i}, thanks"')
    return '\n'.join(rows) + '\n'


def fixture_values(team):
    """Prepare the corpus bucket and data access role the catalog fixture trains and classifies with."""
    s3, iam = team.client('s3', config=S3), team.client('iam')
    s3.create_bucket(Bucket='corpus')
    s3.put_object(Bucket='corpus', Key='train/tickets.csv', Body=training(50).encode())
    s3.put_object(Bucket='corpus', Key='in/batch.txt', Body=b'please refund the double charge\n')
    iam.create_role(RoleName='comprehend-data', AssumeRolePolicyDocument=TRUST)
    iam.put_role_policy(RoleName='comprehend-data', PolicyName='corpus', PolicyDocument=POLICY)
    return {}


def refused(call, code):
    try:
        call()
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response
        return error
    raise AssertionError('expected ' + code)


def predictions(s3, uri):
    bucket, key = uri.removeprefix('s3://').split('/', 1)
    body = s3.get_object(Bucket=bucket, Key=key)['Body'].read()
    with tarfile.open(fileobj=io.BytesIO(body), mode='r:gz') as archive:
        [member] = archive.getmembers()
        assert member.name == 'predictions.jsonl', member.name
        return [json.loads(line) for line in archive.extractfile(member).read().decode().splitlines()]


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            comprehend, s3, iam = team.client('comprehend'), team.client('s3', config=S3), team.client('iam')
            s3.create_bucket(Bucket='corpus')
            s3.put_object(Bucket='corpus', Key='train/tickets.csv', Body=training(50).encode())
            s3.put_object(Bucket='corpus', Key='in/batch.txt', Body=b'please refund the double charge\nthe app shows an error at login\n')
            iam.create_role(RoleName='comprehend-data', AssumeRolePolicyDocument=TRUST)
            iam.put_role_policy(RoleName='comprehend-data', PolicyName='corpus', PolicyDocument=POLICY)

            arn = comprehend.create_document_classifier(DocumentClassifierName='tickets', DataAccessRoleArn=ROLE, LanguageCode='en',
                InputDataConfig={'S3Uri': 's3://corpus/train/'}, Tags=[{'Key': 'team', 'Value': 'a'}])['DocumentClassifierArn']
            assert arn == 'arn:aws:comprehend:us-east-1:000000000000:document-classifier/tickets', arn
            props = comprehend.describe_document_classifier(DocumentClassifierArn=arn)['DocumentClassifierProperties']
            assert props['Status'] == 'TRAINED' and props['ClassifierMetadata'] == {'NumberOfLabels': 2, 'NumberOfTrainedDocuments': 100}, props
            assert hasattr(props['SubmitTime'], 'tzinfo') and props['TrainingEndTime'] >= props['SubmitTime'], props

            job = comprehend.start_document_classification_job(JobName='batch', DocumentClassifierArn=arn, DataAccessRoleArn=ROLE,
                InputDataConfig={'S3Uri': 's3://corpus/in/', 'InputFormat': 'ONE_DOC_PER_LINE'}, OutputDataConfig={'S3Uri': 's3://corpus/out/'})
            assert job['JobStatus'] == 'COMPLETED', job
            described = comprehend.describe_document_classification_job(JobId=job['JobId'])['DocumentClassificationJobProperties']
            output = described['OutputDataConfig']['S3Uri']
            assert output == f's3://corpus/out/000000000000-CLN-{job["JobId"]}/output/output.tar.gz', described
            lines = predictions(s3, output)
            assert [(l['File'], l['Line'], l['Classes'][0]['Name']) for l in lines] == [('batch.txt', '0', 'billing'), ('batch.txt', '1', 'support')], lines

            # Refusals: unsupported language and members, too little data, a role that may not read.
            refused(lambda: comprehend.create_document_classifier(DocumentClassifierName='ja', DataAccessRoleArn=ROLE, LanguageCode='ja',
                InputDataConfig={'S3Uri': 's3://corpus/train/'}), 'UnsupportedLanguageException')
            refused(lambda: comprehend.create_document_classifier(DocumentClassifierName='multi', DataAccessRoleArn=ROLE, LanguageCode='en',
                Mode='MULTI_LABEL', InputDataConfig={'S3Uri': 's3://corpus/train/'}), 'InvalidRequestException')
            refused(lambda: comprehend.create_document_classifier(DocumentClassifierName='tickets', DataAccessRoleArn=ROLE, LanguageCode='en',
                InputDataConfig={'S3Uri': 's3://corpus/train/'}), 'ResourceInUseException')
            s3.put_object(Bucket='corpus', Key='train/small/tickets.csv', Body=training(49).encode())
            small = comprehend.create_document_classifier(DocumentClassifierName='small', DataAccessRoleArn=ROLE, LanguageCode='en',
                InputDataConfig={'S3Uri': 's3://corpus/train/small/'})['DocumentClassifierArn']
            props = comprehend.describe_document_classifier(DocumentClassifierArn=small)['DocumentClassifierProperties']
            assert props['Status'] == 'IN_ERROR' and 'at least 50' in props['Message'], props
            refused(lambda: comprehend.start_document_classification_job(DocumentClassifierArn=small, DataAccessRoleArn=ROLE,
                InputDataConfig={'S3Uri': 's3://corpus/in/'}, OutputDataConfig={'S3Uri': 's3://corpus/out/'}), 'ResourceUnavailableException')
            refused(lambda: comprehend.stop_training_document_classifier(DocumentClassifierArn=arn), 'UnknownOperationException')
            # Output outside the role's write grant: the job fails and writes nothing.
            failed = comprehend.start_document_classification_job(DocumentClassifierArn=arn, DataAccessRoleArn=ROLE,
                InputDataConfig={'S3Uri': 's3://corpus/in/'}, OutputDataConfig={'S3Uri': 's3://corpus/elsewhere/'})
            failed = comprehend.describe_document_classification_job(JobId=failed['JobId'])['DocumentClassificationJobProperties']
            assert failed['JobStatus'] == 'FAILED' and 'Access denied' in failed['Message'], failed
            assert 'Contents' not in s3.list_objects_v2(Bucket='corpus', Prefix='elsewhere/'), 'a failed job wrote output'

            # State survives a restart; the job list pages and the other Region sees nothing.
            team.stop()
            team.start()
            comprehend = team.client('comprehend')
            page = comprehend.list_document_classification_jobs(MaxResults=1)
            assert [j['JobName'] for j in page['DocumentClassificationJobPropertiesList']] == ['batch'] and page['NextToken'], page
            rest = comprehend.list_document_classification_jobs(MaxResults=1, NextToken=page['NextToken'])
            assert len(rest['DocumentClassificationJobPropertiesList']) == 1 and 'NextToken' not in rest, rest
            assert comprehend.list_tags_for_resource(ResourceArn=arn)['Tags'] == [{'Key': 'team', 'Value': 'a'}]
            tokyo = team.client('comprehend', region='ap-northeast-1')
            assert tokyo.list_document_classifiers()['DocumentClassifierPropertiesList'] == []
            refused(lambda: tokyo.describe_document_classifier(DocumentClassifierArn=arn), 'ResourceNotFoundException')
            summaries = comprehend.list_document_classifier_summaries()['DocumentClassifierSummariesList']
            assert [s['DocumentClassifierName'] for s in summaries] == ['tickets', 'small'], summaries

            comprehend.delete_document_classifier(DocumentClassifierArn=arn)
            refused(lambda: comprehend.describe_document_classifier(DocumentClassifierArn=arn), 'ResourceNotFoundException')
            assert comprehend.describe_document_classification_job(JobId=job['JobId'])['DocumentClassificationJobProperties']['JobStatus'] == 'COMPLETED'
            print('comprehend classification e2e passed')
        finally:
            team.stop()


if __name__ == '__main__':
    main()
