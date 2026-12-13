"""Drive Amazon Detective behavior graph membership with boto3 against the built simulator.

Enables Detective, creates a local AWS Organizations account, invites it and
an unknown account, pages the member list, restarts the process, checks a
second Region and a second team, and removes everything. No AWS account or
network is used; the SDK is held to the loopback origin.
"""
import tempfile
import time

from botocore.exceptions import ClientError
from aws_catalog import Team


def refused(call, code, status=400):
    try:
        call()
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response['Error']
        assert error.response['ResponseMetadata']['HTTPStatusCode'] == status, error.response['ResponseMetadata']
        return
    raise AssertionError(f'expected {code}')


def ledger_account(org, email):
    request = org.create_account(Email=email, AccountName='Member')['CreateAccountStatus']['Id']
    expires = time.monotonic() + 15
    while True:
        status = org.describe_create_account_status(CreateAccountRequestId=request)['CreateAccountStatus']
        if status['State'] == 'SUCCEEDED':
            return status['AccountId']
        assert status['State'] == 'IN_PROGRESS' and time.monotonic() < expires, status
        time.sleep(0.1)


def main():
    with tempfile.TemporaryDirectory() as first, tempfile.TemporaryDirectory() as second:
        team, other = Team(first), Team(second)
        team.start()
        other.start()
        try:
            detective = team.client('detective')
            graph = detective.create_graph(Tags={'team': 'blue'})['GraphArn']
            assert detective.create_graph()['GraphArn'] == graph
            assert [g['Arn'] for g in detective.list_graphs()['GraphList']] == [graph]

            org = team.client('organizations')
            org.create_organization()
            known = ledger_account(org, 'member@example.test')

            accounts = [{'AccountId': known, 'EmailAddress': 'Member@Example.test'},
                        {'AccountId': '999999999999', 'EmailAddress': 'nobody@example.test'},
                        {'AccountId': '000000000000', 'EmailAddress': 'root@example.test'}]
            refused(lambda: detective.create_members(GraphArn=graph, Accounts=accounts), 'ValidationException')
            refused(lambda: detective.create_members(GraphArn=graph, Accounts=accounts, DisableEmailNotification=True, Message='hello'), 'ValidationException')
            assert detective.list_members(GraphArn=graph)['MemberDetails'] == []
            created = detective.create_members(GraphArn=graph, Accounts=accounts, DisableEmailNotification=True)
            invited, failed = created['Members']
            assert (invited['AccountId'], invited['Status'], invited['AdministratorId']) == (known, 'INVITED', '000000000000')
            assert invited['InvitedTime'] == invited['UpdatedTime'] and invited['InvitedTime'].tzinfo is not None
            assert (failed['AccountId'], failed['Status']) == ('999999999999', 'VERIFICATION_FAILED') and 'InvitedTime' not in failed
            assert [a['AccountId'] for a in created['UnprocessedAccounts']] == ['000000000000']

            page = detective.list_members(GraphArn=graph, MaxResults=1)
            assert [m['AccountId'] for m in page['MemberDetails']] == [known]

            # Another Region and another team see none of it.
            tokyo = team.client('detective', region='ap-northeast-1')
            assert tokyo.list_graphs()['GraphList'] == []
            refused(lambda: tokyo.list_members(GraphArn=graph), 'ResourceNotFoundException', 404)
            assert other.client('detective').list_graphs()['GraphList'] == []
            refused(lambda: other.client('detective').list_members(GraphArn=graph), 'ResourceNotFoundException', 404)

            refused(lambda: detective.list_invitations(), 'UnknownOperationException', 501)
            refused(lambda: detective.list_investigations(GraphArn=graph), 'UnknownOperationException', 501)

            team.stop()
            team.start()
            detective = team.client('detective')
            assert detective.create_graph()['GraphArn'] == graph
            rest = detective.list_members(GraphArn=graph, MaxResults=1, NextToken=page['NextToken'])
            assert [m['AccountId'] for m in rest['MemberDetails']] == ['999999999999'] and 'NextToken' not in rest
            details = detective.get_members(GraphArn=graph, AccountIds=[known, '123456789012'])
            assert details['MemberDetails'] == [invited], details['MemberDetails']
            assert [a['AccountId'] for a in details['UnprocessedAccounts']] == ['123456789012']

            removed = detective.delete_members(GraphArn=graph, AccountIds=['999999999999', '123456789012'])
            assert removed['AccountIds'] == ['999999999999'] and len(removed['UnprocessedAccounts']) == 1
            detective.delete_graph(GraphArn=graph)
            assert detective.list_graphs()['GraphList'] == []
            refused(lambda: detective.list_members(GraphArn=graph), 'ResourceNotFoundException', 404)
            fresh = detective.create_graph()['GraphArn']
            assert fresh != graph and detective.list_members(GraphArn=fresh)['MemberDetails'] == []
            detective.delete_graph(GraphArn=fresh)
        finally:
            for running in (team, other):
                if running.process is not None:
                    running.stop()
    print('Detective membership workflow passed')


if __name__ == '__main__':
    main()
