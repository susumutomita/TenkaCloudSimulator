"""Drive Amazon Forecast dataset groups and dataset import jobs against the built binary.

Run by hand: python3 -B test/e2e/forecast_import.py (needs dist/tenkacloud-simulator and
the pinned boto3). No CI step runs this script.
"""
import json
import tempfile

from botocore.exceptions import ClientError

from aws_catalog import Team

ROLE = 'arn:aws:iam::000000000000:role/forecast-import'
CSV = ''.join(f'item_{i % 3},2026-01-{d:02d},{(i * 7 + d) % 11}.5\n' for i in range(3) for d in range(1, 29))


def refused(call, code, **args):
    try:
        call(**args)
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response
        return
    raise AssertionError(f'{call.__name__} was not refused')


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            iam, s3, fc = team.client('iam'), team.client('s3'), team.client('forecast')
            trust = {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Principal': {'Service': 'forecast.amazonaws.com'}, 'Action': 'sts:AssumeRole'}]}
            iam.create_role(RoleName='forecast-import', AssumeRolePolicyDocument=json.dumps(trust))
            iam.put_role_policy(RoleName='forecast-import', PolicyName='read', PolicyDocument=json.dumps(
                {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': 's3:GetObject', 'Resource': 'arn:aws:s3:::forecast-data/*'}]}))
            s3.create_bucket(Bucket='forecast-data')
            s3.put_object(Bucket='forecast-data', Key='sales.csv', Body=CSV.encode())
            s3.put_object(Bucket='forecast-data', Key='broken.csv', Body=b'item_0,2026-01-01,many\n')
            schema = {'Attributes': [{'AttributeName': 'item_id', 'AttributeType': 'string'},
                                     {'AttributeName': 'timestamp', 'AttributeType': 'timestamp'},
                                     {'AttributeName': 'target_value', 'AttributeType': 'float'}]}
            dataset = fc.create_dataset(DatasetName='sales', Domain='CUSTOM', DatasetType='TARGET_TIME_SERIES', DataFrequency='D', Schema=schema)['DatasetArn']
            group = fc.create_dataset_group(DatasetGroupName='demand', Domain='CUSTOM', DatasetArns=[dataset])['DatasetGroupArn']
            assert fc.describe_dataset_group(DatasetGroupArn=group)['DatasetArns'] == [dataset]
            source = {'S3Config': {'Path': 's3://forecast-data/sales.csv', 'RoleArn': ROLE}}
            job = fc.create_dataset_import_job(DatasetImportJobName='daily', DatasetArn=dataset, DataSource=source, TimestampFormat='yyyy-MM-dd')['DatasetImportJobArn']
            described = fc.describe_dataset_import_job(DatasetImportJobArn=job)
            assert described['Status'] == 'ACTIVE', described
            stats = described['FieldStatistics']
            assert stats['item_id']['CountDistinct'] == 3 and stats['timestamp']['Count'] == 84 and stats['target_value']['Count'] == 84, stats
            values = [float(line.split(',')[2]) for line in CSV.splitlines()]
            assert stats['target_value']['Min'] == '0.5' and stats['target_value']['Max'] == '10.5', stats
            assert abs(stats['target_value']['Avg'] - sum(values) / len(values)) < 1e-9, stats
            assert described['DataSize'] == len(CSV) / 1e9, described
            broken = fc.create_dataset_import_job(DatasetImportJobName='broken', DatasetArn=dataset, TimestampFormat='yyyy-MM-dd',
                                                  DataSource={'S3Config': {'Path': 's3://forecast-data/broken.csv', 'RoleArn': ROLE}})['DatasetImportJobArn']
            failed = fc.describe_dataset_import_job(DatasetImportJobArn=broken)
            assert failed['Status'] == 'CREATE_FAILED' and 'not a finite float' in failed['Message'], failed
            assert fc.describe_dataset_import_job(DatasetImportJobArn=job)['DataSize'] == len(CSV) / 1e9
            refused(fc.create_dataset_import_job, 'InvalidInputException', DatasetImportJobName='folder', DatasetArn=dataset,
                    DataSource={'S3Config': {'Path': 's3://forecast-data/', 'RoleArn': ROLE}})
            refused(fc.create_predictor, 'UnknownOperationException', PredictorName='p', ForecastHorizon=7,
                    InputDataConfig={'DatasetGroupArn': group}, FeaturizationConfig={'ForecastFrequency': 'D'})
            listed = fc.list_dataset_import_jobs(MaxResults=1)
            assert len(listed['DatasetImportJobs']) == 1 and 'NextToken' in listed, listed
            rest = fc.list_dataset_import_jobs(MaxResults=1, NextToken=listed['NextToken'])
            assert [j['DatasetImportJobName'] for j in rest['DatasetImportJobs']] == ['broken'], rest
            other = team.client('forecast', region='ap-northeast-1')
            assert other.list_dataset_import_jobs()['DatasetImportJobs'] == []
            team.stop()
            team.start()
            fc = team.client('forecast')
            assert fc.describe_dataset_import_job(DatasetImportJobArn=job)['FieldStatistics']['item_id']['CountDistinct'] == 3
            assert fc.describe_dataset_group(DatasetGroupArn=group)['DatasetArns'] == [dataset]
            refused(fc.delete_dataset, 'ResourceInUseException', DatasetArn=dataset)
            for arn in (job, broken):
                fc.delete_dataset_import_job(DatasetImportJobArn=arn)
            fc.delete_dataset_group(DatasetGroupArn=group)
            fc.delete_dataset(DatasetArn=dataset)
            assert fc.list_datasets()['Datasets'] == [] and fc.list_dataset_import_jobs()['DatasetImportJobs'] == []
        finally:
            if team.process is not None:
                team.stop()
    print('Amazon Forecast dataset import workflow passed')


if __name__ == '__main__':
    main()
