"""Drive the Amazon DevOps Guru workflow against the built binary with boto3.

Run by hand: python -B test/e2e/devops_guru_workflow.py (needs dist/tenkacloud-simulator).
The insights are operator-supplied synthetic data (devops_guru.py), not DevOps
Guru analysis.
"""
import re
import tempfile

from botocore.exceptions import ClientError

from aws_catalog import Team
from devops_guru import CLOSED, ONGOING, PROACTIVE, TOKYO, insights_flags

UUID = re.compile(r'^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$')


def refused(code, status, function, **kwargs):
    try:
        function(**kwargs)
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response
        assert error.response['ResponseMetadata']['HTTPStatusCode'] == status, error.response
        return error.response
    raise AssertionError(f'{function.__name__} succeeded')


def main():
    with tempfile.TemporaryDirectory(prefix='tcsim-devopsguru-a-') as directory, insights_flags() as flags:
        team = Team(directory)
        team.start(flags)
        try:
            guru = team.client('devops-guru')
            tokyo = team.client('devops-guru', region='ap-northeast-1')
            any_reactive = {'Any': {'Type': 'REACTIVE', 'StartTimeRange': {'FromTime': '2020-01-01T00:00:00Z'}}}
            first = guru.list_insights(StatusFilter=any_reactive, MaxResults=1)
            assert [i['Id'] for i in first['ReactiveInsights']] == [ONGOING], first
            assert UUID.match(first['NextToken']), first['NextToken']
            second = guru.list_insights(StatusFilter=any_reactive, MaxResults=1, NextToken=first['NextToken'])
            assert [i['Id'] for i in second['ReactiveInsights']] == [CLOSED] and 'NextToken' not in second, second
            closed = second['ReactiveInsights'][0]
            assert closed['Status'] == 'CLOSED' and closed['InsightTimeRange']['EndTime'].year == 2025, closed
            ongoing = guru.describe_insight(Id=ONGOING)['ReactiveInsight']
            assert ongoing['Status'] == 'ONGOING' and 'EndTime' not in ongoing['InsightTimeRange'], ongoing
            proactive = guru.describe_insight(Id=PROACTIVE)['ProactiveInsight']
            assert proactive['PredictionTimeRange']['StartTime'].year == 2026, proactive
            # Region isolation of insights and of the resource collection.
            assert tokyo.describe_insight(Id=TOKYO)['ReactiveInsight']['Id'] == TOKYO
            refused('ResourceNotFoundException', 404, tokyo.describe_insight, Id=ONGOING)
            guru.update_resource_collection(Action='ADD', ResourceCollection={'Tags': [{'AppBoundaryKey': 'DevOps-Guru-App', 'TagValues': ['checkout', 'cart']}]})
            tokyo.update_resource_collection(Action='ADD', ResourceCollection={'CloudFormation': {'StackNames': ['tokyo-stack']}})
            refused('ValidationException', 400, guru.update_resource_collection, Action='ADD',
                    ResourceCollection={'Tags': [{'AppBoundaryKey': 'other-key', 'TagValues': ['x']}]})
            events = guru.list_events(Filters={'EventClass': 'DEPLOYMENT'})['Events']
            assert [e['Id'] for e in events] == ['event-1'], events
            refused('ValidationException', 400, guru.list_recommendations, InsightId=ONGOING, Locale='JA_JP')
            guru.put_feedback(InsightFeedback={'Id': ONGOING, 'Feedback': 'VALID_COLLECTION'})
            guru.put_feedback(InsightFeedback={'Id': ONGOING, 'Feedback': 'DATA_INCORRECT'})
            guru.delete_insight(Id=PROACTIVE)
            refused('ResourceNotFoundException', 404, guru.delete_insight, Id=PROACTIVE)
            team.stop()
            team.start(flags)
            guru = team.client('devops-guru')
            tokyo = team.client('devops-guru', region='ap-northeast-1')
            assert guru.describe_feedback()['InsightFeedback'] == {'Id': ONGOING, 'Feedback': 'DATA_INCORRECT'}
            refused('ResourceNotFoundException', 404, guru.describe_insight, Id=PROACTIVE)
            tags = guru.get_resource_collection(ResourceCollectionType='AWS_TAGS')['ResourceCollection']['Tags']
            assert tags == [{'AppBoundaryKey': 'DevOps-Guru-App', 'TagValues': ['checkout', 'cart']}], tags
            stacks = tokyo.get_resource_collection(ResourceCollectionType='AWS_CLOUD_FORMATION')['ResourceCollection']
            assert stacks == {'CloudFormation': {'StackNames': ['tokyo-stack']}}, stacks
            assert guru.get_resource_collection(ResourceCollectionType='AWS_CLOUD_FORMATION')['ResourceCollection'] == {'CloudFormation': {'StackNames': []}}
            refused('UnknownOperationException', 501, guru.describe_account_health)
            guru.update_resource_collection(Action='REMOVE', ResourceCollection={'Tags': [{'AppBoundaryKey': 'DevOps-Guru-App', 'TagValues': []}]})
            tokyo.update_resource_collection(Action='REMOVE', ResourceCollection={'CloudFormation': {'StackNames': ['tokyo-stack']}})
            assert guru.get_resource_collection(ResourceCollectionType='AWS_TAGS')['ResourceCollection'] == {'Tags': []}
        finally:
            if team.process is not None:
                team.stop()
    print('DevOps Guru workflow passed: insights, paging, Region isolation, feedback, deletion and restart')


if __name__ == '__main__':
    main()
