"""Drive the AWS Marketplace Catalog SaaS product workflow with boto3.

Run by hand against dist/tenkacloud-simulator: a draft product is created and
populated through change sets that settle after the simulator's preparation
window, an open change set is cancelled, a participant without permissions is
refused before anything changes, a second team sees nothing, another Region is
refused, and every row survives a restart.
"""
import tempfile
import time

from aws_catalog import Team, refused

CATALOG = 'AWSMarketplace'
INFORMATION = {
    'ShortDescription': 'Short.', 'LongDescription': 'Longer description.',
    'LogoUrl': 'https://awsmp-logos.s3.amazonaws.com/script.png', 'Highlights': ['Local'],
    'AdditionalResources': [{'Text': 'Docs', 'Url': 'https://example.com/docs'}], 'SupportDescription': 'Email support.',
    'Categories': ['Operating Systems'], 'SearchKeywords': ['script'],
}


def settle(sdk, change_set, expected):
    deadline = time.monotonic() + 30
    while True:
        described = sdk.describe_change_set(Catalog=CATALOG, ChangeSetId=change_set)
        if described['Status'] != 'PREPARING':
            assert described['Status'] == expected, described
            return described
        assert time.monotonic() < deadline, 'change set did not settle'
        time.sleep(0.5)


def main():
    with tempfile.TemporaryDirectory() as a_dir, tempfile.TemporaryDirectory() as b_dir:
        team, other = Team(a_dir), Team(b_dir)
        team.start()
        other.start()
        try:
            sdk = team.client('marketplace-catalog')
            team.control('PUT', '/_simulator/v1/iam/principals/marketplace-nobody/policy',
                         {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': 'sts:GetCallerIdentity', 'Resource': '*'}]})
            nobody = team.client('marketplace-catalog', team.control('POST', '/_simulator/v1/access', {'Principal': 'marketplace-nobody'})['AccessToken'])
            create = [{'ChangeType': 'CreateProduct', 'Entity': {'Type': 'SaaSProduct@1.0'}, 'DetailsDocument': {'ProductTitle': 'Script SaaS'}}]
            refused('AccessDeniedException', lambda: nobody.start_change_set(Catalog=CATALOG, ChangeSet=create), 403)
            assert sdk.list_change_sets(Catalog=CATALOG)['ChangeSetSummaryList'] == []
            refused('ValidationException', lambda: team.client('marketplace-catalog', region='ap-northeast-1').list_entities(Catalog=CATALOG, EntityType='SaaSProduct'), 422)

            created = sdk.start_change_set(Catalog=CATALOG, ChangeSet=create)['ChangeSetId']
            done = settle(sdk, created, 'SUCCEEDED')
            product = done['ChangeSet'][0]['Entity']['Identifier'].split('@')[0]
            update = [{'ChangeType': 'UpdateInformation', 'Entity': {'Type': 'SaaSProduct@1.0', 'Identifier': product + '@1'}, 'DetailsDocument': INFORMATION}]
            settle(sdk, sdk.start_change_set(Catalog=CATALOG, ChangeSet=update)['ChangeSetId'], 'SUCCEEDED')
            incomplete = [{'ChangeType': 'CreateProduct', 'Entity': {'Type': 'SaaSProduct@1.0'}, 'DetailsDocument': {}}]
            fresh = settle(sdk, sdk.start_change_set(Catalog=CATALOG, ChangeSet=incomplete)['ChangeSetId'], 'SUCCEEDED')
            fresh_id = fresh['ChangeSet'][0]['Entity']['Identifier'].split('@')[0]
            partial = [{'ChangeType': 'UpdateInformation', 'Entity': {'Type': 'SaaSProduct@1.0', 'Identifier': fresh_id}, 'DetailsDocument': {'ShortDescription': 'Only this.'}}]
            failed = settle(sdk, sdk.start_change_set(Catalog=CATALOG, ChangeSet=partial)['ChangeSetId'], 'FAILED')
            assert failed['FailureCode'] == 'CLIENT_ERROR' and failed['ChangeSet'][0]['ErrorDetailList'], failed
            pending = sdk.start_change_set(Catalog=CATALOG, ChangeSet=[{'ChangeType': 'UpdateInformation',
                'Entity': {'Type': 'SaaSProduct@1.0', 'Identifier': product}, 'DetailsDocument': {'Sku': 'never'}}])['ChangeSetId']
            sdk.cancel_change_set(Catalog=CATALOG, ChangeSetId=pending)
            assert sdk.describe_change_set(Catalog=CATALOG, ChangeSetId=pending)['Status'] == 'CANCELLED'
            before = sdk.describe_entity(Catalog=CATALOG, EntityId=product)
            assert before['EntityIdentifier'] == product + '@2' and before['DetailsDocument']['Description']['ShortDescription'] == 'Short.', before
            assert other.client('marketplace-catalog').list_entities(Catalog=CATALOG, EntityType='SaaSProduct')['EntitySummaryList'] == []

            team.stop()
            team.start()
            sdk = team.client('marketplace-catalog')
            after = sdk.describe_entity(Catalog=CATALOG, EntityId=product)
            assert after['EntityIdentifier'] == before['EntityIdentifier'] and after['DetailsDocument'] == before['DetailsDocument'], after
            assert sdk.describe_change_set(Catalog=CATALOG, ChangeSetId=pending)['Status'] == 'CANCELLED'
            assert len(sdk.list_entities(Catalog=CATALOG, EntityType='SaaSProduct')['EntitySummaryList']) == 2
            print('AWS Marketplace Catalog SaaS product workflow passed')
        finally:
            for t in (team, other):
                t.stop()


if __name__ == '__main__':
    main()
