"""Drive the Trusted Advisor workflow through boto3 against the built binary, across a restart.

Run by hand against dist/tenkacloud-simulator (no CI step runs it). The checks,
recommendations and resources are operator-supplied synthetic fixture data, not
AWS findings.
"""
import tempfile

from botocore.exceptions import ClientError
from aws_catalog import Team
from trusted_advisor import PRIORITY, RESOURCE, STANDARD, data_flags


EVALUATED = ['simulator-evaluated-HCP4007jGY', 'simulator-evaluated-R365s2Qddf']


def code(call):
    try:
        call()
    except ClientError as error:
        return error.response['Error']['Code'], error.response['ResponseMetadata']['HTTPStatusCode']
    raise AssertionError('the call succeeded')


def main():
    with tempfile.TemporaryDirectory() as directory, data_flags() as flags:
        team = Team(directory)
        team.start(flags)
        try:
            sdk = team.client('trustedadvisor')
            pages = sdk.get_paginator('list_recommendations').paginate(PaginationConfig={'PageSize': 1})
            assert [r['id'] for page in pages for r in page['recommendationSummaries']] == ['fixture-standard', 'fixture-priority', *EVALUATED]
            assert sdk.get_recommendation(recommendationIdentifier=STANDARD)['recommendation']['status'] == 'error'
            failed = sdk.batch_update_recommendation_resource_exclusion(recommendationResourceExclusions=[
                {'arn': RESOURCE + 'err-1', 'isExcluded': True}])['batchUpdateRecommendationResourceExclusionErrors']
            assert failed == [], failed
            sdk.update_recommendation_lifecycle(recommendationIdentifier=PRIORITY, lifecycleStage='resolved',
                                                updateReasonCode='valid_business_case', updateReason='Resolved in the fixture')
            assert code(lambda: sdk.update_recommendation_lifecycle(recommendationIdentifier=PRIORITY, lifecycleStage='in_progress',
                                                                    updateReason='Reopen attempt text')) == ('ConflictException', 409)
            # State is global: another endpoint Region sees it, a Region without an endpoint is refused.
            west = team.client('trustedadvisor', region='us-west-2')
            assert west.get_recommendation(recommendationIdentifier=PRIORITY)['recommendation']['lifecycleStage'] == 'resolved'
            tokyo = team.client('trustedadvisor', region='ap-northeast-1')
            assert code(lambda: tokyo.list_checks()) == ('ValidationException', 400)
            team.stop()
            team.start(flags)
            sdk = team.client('trustedadvisor')
            got = sdk.get_recommendation(recommendationIdentifier=PRIORITY)['recommendation']
            assert got['lifecycleStage'] == 'resolved' and 'resolvedAt' in got, got
            standard = sdk.get_recommendation(recommendationIdentifier=STANDARD)['recommendation']
            assert standard['status'] == 'warning' and standard['resourcesAggregates']['errorCount'] == 0, standard
            excluded = sdk.list_recommendation_resources(recommendationIdentifier=STANDARD, exclusionStatus='excluded')
            assert [r['id'] for r in excluded['recommendationResourceSummaries']] == ['err-1']
            # Without the data file the stored state is kept but only the evaluated checks are shown.
            team.stop()
            team.start()
            sdk = team.client('trustedadvisor')
            assert [r['id'] for r in sdk.list_recommendations()['recommendationSummaries']] == EVALUATED
            team.stop()
            team.start(flags)
            sdk = team.client('trustedadvisor')
            assert sdk.get_recommendation(recommendationIdentifier=PRIORITY)['recommendation']['lifecycleStage'] == 'resolved'
        finally:
            if team.process:
                team.stop()
    print('Trusted Advisor workflow passed across restarts')


if __name__ == '__main__':
    main()
