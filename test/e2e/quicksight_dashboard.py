"""Drive the Amazon Quick Sight workflow with boto3 against the built binary.

Imports a bounded CSV dataset from the native S3 store, creates, reads,
updates and publishes a dashboard, shares it with a group, checks that the
sharing decides what SearchDashboards returns, restarts the simulator and
reads everything back. No CI step runs this script; run it by hand with the
pinned virtualenv after building dist/tenkacloud-simulator.
"""
import json
import tempfile

from botocore.exceptions import ClientError

from aws_catalog import Team

ACCOUNT = '000000000000'


def refused(code, function):
    try:
        function()
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response['Error']
        return
    raise AssertionError('expected ' + code)


def definition(dataset_arn, column):
    return {
        'DataSetIdentifierDeclarations': [{'Identifier': 'sales', 'DataSetArn': dataset_arn}],
        'Sheets': [{'SheetId': 'overview', 'Name': 'Overview', 'Visuals': [{'TableVisual': {
            'VisualId': 'table', 'ChartConfiguration': {'FieldWells': {'TableUnaggregatedFieldWells': {'Values': [
                {'FieldId': 'f1', 'Column': {'DataSetIdentifier': 'sales', 'ColumnName': column}}]}}}}}]}],
    }


def search(qs, name, value, operator='StringEquals'):
    found = qs.search_dashboards(AwsAccountId=ACCOUNT, Filters=[{'Operator': operator, 'Name': name, 'Value': value}])
    return [d['DashboardId'] for d in found['DashboardSummaryList']]


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            s3 = team.client('s3')
            qs = team.client('quicksight')
            s3.create_bucket(Bucket='qs-sales')
            s3.put_object(Bucket='qs-sales', Key='a.csv', Body=b'region,amount\neast,10\nwest,20\n')
            s3.put_object(Bucket='qs-sales', Key='b.csv', Body=b'region,amount\r\nnorth,"3,5"\r\nbroken\r\n')
            s3.put_object(Bucket='qs-sales', Key='manifest.json', Body=json.dumps({
                'fileLocations': [{'URIs': ['s3://qs-sales/a.csv', 's3://qs-sales/b.csv']}],
                'globalUploadSettings': {'format': 'CSV', 'containsHeader': 'true'}}).encode())

            source = qs.create_data_source(AwsAccountId=ACCOUNT, DataSourceId='orders', Name='Orders', Type='S3',
                DataSourceParameters={'S3Parameters': {'ManifestFileLocation': {'Bucket': 'qs-sales', 'Key': 'manifest.json'}}})
            assert source['CreationStatus'] == 'CREATION_SUCCESSFUL', source
            created = qs.create_data_set(AwsAccountId=ACCOUNT, DataSetId='sales', Name='Sales', ImportMode='SPICE',
                PhysicalTableMap={'orders': {'S3Source': {'DataSourceArn': source['Arn'], 'InputColumns': [
                    {'Name': 'region', 'Type': 'STRING'}, {'Name': 'amount', 'Type': 'STRING'}]}}})
            ingestion = qs.describe_ingestion(AwsAccountId=ACCOUNT, DataSetId='sales', IngestionId=created['IngestionId'])['Ingestion']
            assert ingestion['IngestionStatus'] == 'COMPLETED', ingestion
            assert ingestion['RowInfo'] == {'RowsIngested': 3, 'RowsDropped': 1, 'TotalRowsInDataset': 3}, ingestion

            # A refresh after the files change reads them again.
            s3.put_object(Bucket='qs-sales', Key='b.csv', Body=b'region,amount\nnorth,3\nsouth,4\n')
            qs.create_ingestion(AwsAccountId=ACCOUNT, DataSetId='sales', IngestionId='refresh-1')
            refreshed = qs.describe_ingestion(AwsAccountId=ACCOUNT, DataSetId='sales', IngestionId='refresh-1')['Ingestion']
            assert refreshed['RowInfo']['RowsIngested'] == 4 and refreshed['RequestType'] == 'FULL_REFRESH', refreshed
            refused('ResourceExistsException', lambda: qs.create_ingestion(AwsAccountId=ACCOUNT, DataSetId='sales', IngestionId='refresh-1'))

            # A missing file fails the ingestion and keeps the row count.
            s3.delete_object(Bucket='qs-sales', Key='b.csv')
            qs.create_ingestion(AwsAccountId=ACCOUNT, DataSetId='sales', IngestionId='refresh-2')
            failed = qs.describe_ingestion(AwsAccountId=ACCOUNT, DataSetId='sales', IngestionId='refresh-2')['Ingestion']
            assert failed['IngestionStatus'] == 'FAILED' and failed['ErrorInfo']['Type'] == 'S3_FILE_INACCESSIBLE', failed

            group = qs.create_group(AwsAccountId=ACCOUNT, Namespace='default', GroupName='analysts')['Group']['Arn']
            viewers = qs.create_group(AwsAccountId=ACCOUNT, Namespace='default', GroupName='viewers')['Group']['Arn']
            dataset_arn = created['Arn']
            dash = qs.create_dashboard(AwsAccountId=ACCOUNT, DashboardId='revenue', Name='Revenue',
                Definition=definition(dataset_arn, 'amount'), VersionDescription='first',
                Permissions=[{'Principal': group, 'Actions': ['quicksight:DescribeDashboard', 'quicksight:UpdateDashboardPermissions']}])
            assert dash['VersionArn'].endswith('/version/1'), dash
            refused('InvalidParameterValueException', lambda: qs.create_dashboard(AwsAccountId=ACCOUNT, DashboardId='bad', Name='Bad',
                Definition=definition(dataset_arn, 'price')))
            got = qs.describe_dashboard(AwsAccountId=ACCOUNT, DashboardId='revenue')['Dashboard']
            assert got['Version']['VersionNumber'] == 1 and got['Version']['DataSetArns'] == [dataset_arn], got

            updated = qs.update_dashboard(AwsAccountId=ACCOUNT, DashboardId='revenue', Name='Revenue by region', Definition=definition(dataset_arn, 'region'))
            assert updated['VersionArn'].endswith('/version/2'), updated
            assert qs.describe_dashboard(AwsAccountId=ACCOUNT, DashboardId='revenue')['Dashboard']['Version']['VersionNumber'] == 1
            qs.update_dashboard_published_version(AwsAccountId=ACCOUNT, DashboardId='revenue', VersionNumber=2)
            assert qs.describe_dashboard(AwsAccountId=ACCOUNT, DashboardId='revenue')['Dashboard']['Version']['VersionNumber'] == 2
            versions = qs.list_dashboard_versions(AwsAccountId=ACCOUNT, DashboardId='revenue')['DashboardVersionSummaryList']
            assert [v['VersionNumber'] for v in versions] == [1, 2], versions

            assert search(qs, 'DIRECT_QUICKSIGHT_OWNER', group) == ['revenue']
            assert search(qs, 'QUICKSIGHT_VIEWER_OR_OWNER', viewers) == []
            qs.update_dashboard_permissions(AwsAccountId=ACCOUNT, DashboardId='revenue',
                GrantPermissions=[{'Principal': viewers, 'Actions': ['quicksight:DescribeDashboard', 'quicksight:QueryDashboard']}])
            assert search(qs, 'QUICKSIGHT_VIEWER_OR_OWNER', viewers) == ['revenue']
            assert search(qs, 'DIRECT_QUICKSIGHT_SOLE_OWNER', group) == ['revenue']
            assert search(qs, 'DASHBOARD_NAME', 'by region', 'StringLike') == ['revenue']
            refused('InvalidParameterValueException', lambda: qs.update_dashboard_permissions(AwsAccountId=ACCOUNT, DashboardId='revenue',
                GrantPermissions=[{'Principal': f'arn:aws:quicksight:us-east-1:{ACCOUNT}:user/default/ana', 'Actions': ['quicksight:DescribeDashboard']}]))

            team.stop()
            team.start()
            qs = team.client('quicksight')
            perms = qs.describe_dashboard_permissions(AwsAccountId=ACCOUNT, DashboardId='revenue')['Permissions']
            assert sorted(p['Principal'] for p in perms) == sorted([group, viewers]), perms
            definition_after = qs.describe_dashboard_definition(AwsAccountId=ACCOUNT, DashboardId='revenue', VersionNumber=1)['Definition']
            assert definition_after['Sheets'][0]['Visuals'][0]['TableVisual']['ChartConfiguration']['FieldWells']['TableUnaggregatedFieldWells']['Values'][0]['Column']['ColumnName'] == 'amount'
            assert len(qs.list_ingestions(AwsAccountId=ACCOUNT, DataSetId='sales')['Ingestions']) == 3
            qs.update_dashboard_permissions(AwsAccountId=ACCOUNT, DashboardId='revenue',
                RevokePermissions=[{'Principal': viewers, 'Actions': ['quicksight:DescribeDashboard', 'quicksight:QueryDashboard']}])
            assert search(qs, 'QUICKSIGHT_VIEWER_OR_OWNER', viewers) == []

            # Cleanup.
            qs.delete_dashboard(AwsAccountId=ACCOUNT, DashboardId='revenue')
            qs.delete_data_set(AwsAccountId=ACCOUNT, DataSetId='sales')
            qs.delete_data_source(AwsAccountId=ACCOUNT, DataSourceId='orders')
            qs.delete_group(AwsAccountId=ACCOUNT, Namespace='default', GroupName='analysts')
            qs.delete_group(AwsAccountId=ACCOUNT, Namespace='default', GroupName='viewers')
            assert qs.list_dashboards(AwsAccountId=ACCOUNT)['DashboardSummaryList'] == []
            assert qs.list_data_sets(AwsAccountId=ACCOUNT)['DataSetSummaries'] == []
        finally:
            if team.process is not None:
                team.stop()
    print('quicksight dashboard workflow: ok')


if __name__ == '__main__':
    main()
