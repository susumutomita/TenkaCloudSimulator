"""Provision an AWS Service Catalog product from a local S3 template into a local stack, across a restart."""
import json
import tempfile

from botocore.config import Config
from aws_catalog import Team, refused

TEMPLATE = {
    'Parameters': {'Name': {'Type': 'String'}},
    'Resources': {'Bucket': {'Type': 'AWS::S3::Bucket', 'Properties': {'BucketName': {'Ref': 'Name'}}}},
}


def stage_template(team, bucket='sc-fixture-templates'):
    """Store the template in a local bucket of the team and return its URL for a fixture."""
    s3 = team.client('s3', config=Config(s3={'addressing_style': 'path'}))
    s3.create_bucket(Bucket=bucket)
    s3.put_object(Bucket=bucket, Key='bucket.json', Body=json.dumps(TEMPLATE).encode())
    return {'template_url': f'https://{bucket}.s3.amazonaws.com/bucket.json'}


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            s3 = team.client('s3', config=Config(s3={'addressing_style': 'path'}))
            s3.create_bucket(Bucket='sc-templates')
            s3.put_object(Bucket='sc-templates', Key='bucket.json', Body=json.dumps(TEMPLATE).encode())
            sc = team.client('servicecatalog')
            url = 'https://sc-templates.s3.amazonaws.com/bucket.json'
            portfolio = sc.create_portfolio(DisplayName='Platform', ProviderName='IT')['PortfolioDetail']['Id']
            created = sc.create_product(Name='bucket', Owner='IT', ProductType='CLOUD_FORMATION_TEMPLATE',
                                        ProvisioningArtifactParameters={'Name': 'v1', 'Info': {'LoadTemplateFromURL': url}})
            product = created['ProductViewDetail']['ProductViewSummary']['ProductId']
            version = created['ProvisioningArtifactDetail']['Id']
            refused('ResourceNotFoundException', lambda: sc.list_launch_paths(ProductId='prod-missing00000'))
            sc.associate_product_with_portfolio(PortfolioId=portfolio, ProductId=product)
            sc.associate_principal_with_portfolio(PortfolioId=portfolio, PrincipalARN='arn:aws:iam::000000000000:role/builder', PrincipalType='IAM')
            [path] = sc.list_launch_paths(ProductId=product)['LaunchPathSummaries']
            assert path['Name'] == 'Platform', path
            record = sc.provision_product(ProductId=product, ProvisioningArtifactId=version, PathId=path['Id'], ProvisionedProductName='web',
                                          ProvisioningParameters=[{'Key': 'Name', 'Value': 'sc-provisioned-web'}])['RecordDetail']
            assert record['Status'] == 'SUCCEEDED' and record['RecordType'] == 'PROVISION_PRODUCT', record
            pp = record['ProvisionedProductId']
            s3.head_bucket(Bucket='sc-provisioned-web')
            cfn = team.client('cloudformation')
            [stack] = cfn.describe_stacks(StackName='SC-000000000000-' + pp)['Stacks']
            assert stack['StackStatus'] == 'CREATE_COMPLETE', stack
            refused('DuplicateResourceException', lambda: sc.provision_product(ProductId=product, ProvisioningArtifactId=version,
                                                                              ProvisionedProductName='web', ProvisioningParameters=[{'Key': 'Name', 'Value': 'sc-other'}]))
            team.stop()
            team.start()
            sc = team.client('servicecatalog')
            detail = sc.describe_provisioned_product(Name='web')['ProvisionedProductDetail']
            assert detail['Status'] == 'AVAILABLE' and detail['Id'] == pp, detail
            assert [p['Name'] for p in sc.scan_provisioned_products(AccessLevelFilter={'Key': 'Account', 'Value': 'self'})['ProvisionedProducts']] == ['web']
            assert sc.describe_record(Id=record['RecordId'])['RecordDetail']['Status'] == 'SUCCEEDED'
            ended = sc.terminate_provisioned_product(ProvisionedProductName='web')['RecordDetail']
            assert ended['Status'] == 'SUCCEEDED' and ended['RecordType'] == 'TERMINATE_PROVISIONED_PRODUCT', ended
            refused('ResourceNotFoundException', lambda: sc.describe_provisioned_product(Name='web'))
            s3 = team.client('s3', config=Config(s3={'addressing_style': 'path'}))
            refused('404', lambda: s3.head_bucket(Bucket='sc-provisioned-web'))
            sc.disassociate_product_from_portfolio(PortfolioId=portfolio, ProductId=product)
            sc.disassociate_principal_from_portfolio(PortfolioId=portfolio, PrincipalARN='arn:aws:iam::000000000000:role/builder')
            sc.delete_product(Id=product)
            sc.delete_portfolio(Id=portfolio)
            assert not sc.search_products_as_admin()['ProductViewDetails'] and not sc.list_portfolios()['PortfolioDetails']
            s3.delete_object(Bucket='sc-templates', Key='bucket.json')
            s3.delete_bucket(Bucket='sc-templates')
        finally:
            if team.process:
                team.stop()
    print('Service Catalog product from a local S3 template, launch path, provisioning into a local stack and bucket, restart, termination and cleanup passed.')


if __name__ == '__main__':
    main()
