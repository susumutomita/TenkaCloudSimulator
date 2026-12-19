"""Drive Managed Blockchain proposals, votes and invitations for two teams through boto3, Scalar Send and the console.

Each team is a separate simulator process with its own SQLite file and token
authority. The script checks: separate state with the same network names, an
invitation proposal approved by the network's voting policy and a second
member created with the invitation, a removal proposal that needs two of three
votes, a participant identity with allow, explicit deny and default deny, a
token of the other team, a request whose connection closes before its announced
body ends (nothing stored) and its retry, a restart of both teams, a Scalar Send
readback of ListInvitations and ListNetworks, the console panels at 1440x960
and 390x844, and cleanup.

Run by hand against dist/tenkacloud-simulator (CI does not run this script).
Needs boto3 and the Node Playwright with a Chromium binary
(test/e2e/managedblockchain_browser.cjs; NODE_PATH must reach playwright,
CHROMIUM_EXECUTABLE optional). Screenshots go to MANAGEDBLOCKCHAIN_SCREENSHOTS
or the temporary directory.
"""
import json
import os
import secrets
import socket
import subprocess
import tempfile
from pathlib import Path
from urllib.parse import urlsplit

from botocore.exceptions import ClientError

from aws_catalog import Team

ACCOUNT = '000000000000'
HERE = Path(__file__).resolve().parent


def refused(function, code, status):
    try:
        function()
    except ClientError as error:
        got = error.response['Error']['Code'], error.response['ResponseMetadata']['HTTPStatusCode']
        assert got == (code, status), got
        return
    raise AssertionError(f'expected {code} {status}')


def as_identity(team, token):
    return team.client('managedblockchain', token=token)


def network(sdk, name, password):
    created = sdk.create_network(
        Name=name, Framework='HYPERLEDGER_FABRIC', FrameworkVersion='2.2', FrameworkConfiguration={'Fabric': {'Edition': 'STARTER'}},
        VotingPolicy={'ApprovalThresholdPolicy': {'ThresholdPercentage': 50, 'ProposalDurationInHours': 24, 'ThresholdComparator': 'GREATER_THAN'}},
        MemberConfiguration={'Name': 'org1', 'FrameworkConfiguration': {'Fabric': {'AdminUsername': 'admin', 'AdminPassword': password}}})
    return created['NetworkId'], created['MemberId']


def invite_and_join(sdk, net, voters, name, password):
    """An invitation proposal for this account, decided by the voters' YES votes, then CreateMember."""
    proposal = sdk.create_proposal(NetworkId=net, MemberId=voters[0], Actions={'Invitations': [{'Principal': ACCOUNT}]})['ProposalId']
    for voter in voters:
        if sdk.get_proposal(NetworkId=net, ProposalId=proposal)['Proposal']['Status'] != 'IN_PROGRESS':
            break
        sdk.vote_on_proposal(NetworkId=net, ProposalId=proposal, VoterMemberId=voter, Vote='YES')
    assert sdk.get_proposal(NetworkId=net, ProposalId=proposal)['Proposal']['Status'] == 'APPROVED'
    pending = [i for i in sdk.list_invitations()['Invitations'] if i['Status'] == 'PENDING' and i['NetworkSummary']['Id'] == net]
    assert len(pending) == 1, pending
    member = sdk.create_member(NetworkId=net, InvitationId=pending[0]['InvitationId'], MemberConfiguration={
        'Name': name, 'FrameworkConfiguration': {'Fabric': {'AdminUsername': 'admin', 'AdminPassword': password}}})['MemberId']
    return proposal, member


def snapshot(sdk):
    """Every network with its members, proposals (with status and votes) and every invitation."""
    state = {}
    for net in sdk.list_networks()['Networks']:
        nid = net['Id']
        proposals = {}
        for p in sdk.list_proposals(NetworkId=nid)['Proposals']:
            votes = sdk.list_proposal_votes(NetworkId=nid, ProposalId=p['ProposalId'])['ProposalVotes']
            proposals[p['ProposalId']] = (p['Status'], sorted((v['MemberId'], v['Vote']) for v in votes))
        members = sorted(m['Id'] for m in sdk.list_members(NetworkId=nid)['Members'])
        state[nid] = {'name': net['Name'], 'members': members, 'proposals': proposals}
    state['invitations'] = sorted((i['InvitationId'], i['Status']) for i in sdk.list_invitations()['Invitations'])
    return state


def interrupted_create(team, net, member, body):
    """Send a complete CreateProposal body, announce 20 bytes more than it holds, then close the connection."""
    parts = urlsplit(team.endpoint)
    head = (f'POST /networks/{net}/proposals HTTP/1.1\r\nHost: {parts.netloc}\r\n'
            f'X-Simulator-Token: {team.token}\r\nX-Simulator-Service: managedblockchain\r\nX-Simulator-Region: us-east-1\r\n'
            f'Content-Type: application/json\r\nContent-Length: {len(body) + 20}\r\nConnection: close\r\n\r\n')
    with socket.create_connection((parts.hostname, parts.port), timeout=5) as connection:
        connection.sendall(head.encode() + body)
        connection.shutdown(socket.SHUT_WR)
        reply = b''
        while chunk := connection.recv(65536):
            reply += chunk
    return reply.split(b'\r\n', 1)[0]


def denial(team, net, open_proposal, other_proposal, voter):
    """A participant identity gets exactly what its policy allows."""
    admin = team.client('managedblockchain')
    proposals = 'arn:aws:managedblockchain:us-east-1::proposals/'
    team.control('PUT', '/_simulator/v1/iam/principals/voter/policy', {'Version': '2012-10-17', 'Statement': [
        {'Effect': 'Allow', 'Action': ['managedblockchain:GetProposal', 'managedblockchain:ListProposals',
                                       'managedblockchain:VoteOnProposal', 'managedblockchain:ListInvitations'], 'Resource': '*'},
        {'Effect': 'Deny', 'Action': 'managedblockchain:VoteOnProposal', 'Resource': proposals + other_proposal}]})
    token = team.control('POST', '/_simulator/v1/access', {'Principal': 'voter'})['AccessToken']
    limited = as_identity(team, token)
    before = snapshot(admin)
    # Explicit deny on one proposal, default deny on CreateProposal and RejectInvitation, allow elsewhere.
    refused(lambda: limited.vote_on_proposal(NetworkId=net, ProposalId=other_proposal, VoterMemberId=voter, Vote='YES'), 'AccessDeniedException', 403)
    refused(lambda: limited.create_proposal(NetworkId=net, MemberId=voter, Actions={'Invitations': [{'Principal': ACCOUNT}]}), 'AccessDeniedException', 403)
    refused(lambda: limited.reject_invitation(InvitationId='in-MISSING'), 'AccessDeniedException', 403)
    assert snapshot(admin) == before
    assert limited.get_proposal(NetworkId=net, ProposalId=open_proposal)['Proposal']['Status'] == 'IN_PROGRESS'
    limited.vote_on_proposal(NetworkId=net, ProposalId=open_proposal, VoterMemberId=voter, Vote='NO')
    after = snapshot(admin)
    assert after[net]['proposals'][open_proposal][1] == sorted(before[net]['proposals'][open_proposal][1] + [(voter, 'NO')]), after


def browser(team, net, proposal):
    shots = os.environ.get('MANAGEDBLOCKCHAIN_SCREENSHOTS', tempfile.gettempdir())
    run = subprocess.run(['node', str(HERE / 'managedblockchain_browser.cjs'), team.endpoint, team.token, net, proposal, shots],
                         capture_output=True, text=True, timeout=180, check=False)
    assert run.returncode == 0, run.stderr
    return json.loads(run.stdout)


def main():
    password = 'Aa1' + secrets.token_hex(6)  # generated per run, never a stored credential
    with tempfile.TemporaryDirectory() as directory:
        teams = {}
        for key in ('a', 'b'):
            (Path(directory) / key).mkdir()
            teams[key] = Team(Path(directory) / key)
        try:
            for team in teams.values():
                team.start()
            assert teams['a'].token != teams['b'].token and teams['a'].database != teams['b'].database
            a, b = teams['a'].client('managedblockchain'), teams['b'].client('managedblockchain')
            # The same network name in both teams; each team sees only its own.
            net_a, org1 = network(a, 'shared', password)
            net_b, b1 = network(b, 'shared', password)
            assert [n['Id'] for n in a.list_networks()['Networks']] == [net_a] and [n['Id'] for n in b.list_networks()['Networks']] == [net_b]
            refused(lambda: b.get_network(NetworkId=net_a), 'ResourceNotFoundException', 404)

            # Team A grows to three members through two invitation proposals.
            first, org2 = invite_and_join(a, net_a, [org1], 'org2', password)
            _, org3 = invite_and_join(a, net_a, [org1, org2], 'org3', password)
            assert len(a.list_members(NetworkId=net_a)['Members']) == 3
            assert b.list_invitations()['Invitations'] == [] and len(b.list_members(NetworkId=net_b)['Members']) == 1
            # Team B's invitation proposal stays undecided: its policy needs more than half of one voter.
            open_b = b.create_proposal(NetworkId=net_b, MemberId=b1, Actions={'Invitations': [{'Principal': ACCOUNT}]})['ProposalId']

            # A token of team A is not accepted by team B's process.
            try:
                teams['b'].client('managedblockchain', token=teams['a'].token).list_networks()
                raise AssertionError('team B accepted the token of team A')
            except ClientError as error:
                assert error.response['ResponseMetadata']['HTTPStatusCode'] == 401, error.response

            # A removal proposal with three voters: one YES leaves it open.
            removal = a.create_proposal(NetworkId=net_a, MemberId=org1, Actions={'Removals': [{'MemberId': org3}]})['ProposalId']
            a.vote_on_proposal(NetworkId=net_a, ProposalId=removal, VoterMemberId=org1, Vote='YES')
            spare = a.create_proposal(NetworkId=net_a, MemberId=org2, Actions={'Invitations': [{'Principal': '111111111111'}]})['ProposalId']
            denial(teams['a'], net_a, removal, spare, org2)
            # org1 YES, org2 NO: org3 decides; its YES approves (2 of 3 > 50%) and removes itself.
            a.vote_on_proposal(NetworkId=net_a, ProposalId=removal, VoterMemberId=org3, Vote='YES')
            got = a.get_proposal(NetworkId=net_a, ProposalId=removal)['Proposal']
            assert got['Status'] == 'APPROVED' and got['YesVoteCount'] == 2 and got['NoVoteCount'] == 1 and got['OutstandingVoteCount'] == 0, got
            assert sorted(m['Id'] for m in a.list_members(NetworkId=net_a)['Members']) == sorted([org1, org2])

            # A connection that closes before the announced body ends stores no proposal; the same body is accepted once.
            body = json.dumps({'ClientRequestToken': 'cut-1', 'MemberId': org1, 'Actions': {'Invitations': [{'Principal': '222222222222'}]}}).encode()
            before = snapshot(a)
            status = interrupted_create(teams['a'], net_a, org1, body)
            assert status.startswith(b'HTTP/1.1 400'), status
            assert snapshot(a) == before
            retried = a.create_proposal(NetworkId=net_a, MemberId=org1, ClientRequestToken='cut-1', Actions={'Invitations': [{'Principal': '222222222222'}]})
            again = a.create_proposal(NetworkId=net_a, MemberId=org1, ClientRequestToken='cut-1', Actions={'Invitations': [{'Principal': '222222222222'}]})
            assert retried['ProposalId'] == again['ProposalId']
            assert len(snapshot(a)[net_a]['proposals']) == len(before[net_a]['proposals']) + 1

            states = {key: snapshot(team.client('managedblockchain')) for key, team in teams.items()}
            for team in teams.values():
                team.stop()
                team.start()
            assert {key: snapshot(team.client('managedblockchain')) for key, team in teams.items()} == states
            a, b = teams['a'].client('managedblockchain'), teams['b'].client('managedblockchain')

            seen = browser(teams['a'], net_a, removal)
            assert not seen['outside'] and not seen['errors'], seen
            for operation, sdk_view in (('ListInvitations', a.list_invitations()['Invitations']), ('ListNetworks', a.list_networks()['Networks'])):
                sent = seen['scalar'][operation]
                assert sent['status'] == 200 and sent['service'] == 'managedblockchain' and sent['cookie'] and not sent['token'], sent
                key = 'Invitations' if operation == 'ListInvitations' else 'Networks'
                ident = 'InvitationId' if key == 'Invitations' else 'Id'
                assert sorted((i[ident], i.get('Status')) for i in sent['body'][key]) == sorted((i[ident], i.get('Status')) for i in sdk_view), (sent, sdk_view)
            console = seen['console']
            assert console['members'] == 2 and 'APPROVED' in console['proposalRow'] and console['invitations'] == 2, console
            assert console['counts'].startswith('YES 2 / NO 1 / outstanding 0'), console
            assert console['narrowFits'], console

            # Cleanup: team A's last member takes the network, proposals and invitations; team B is untouched.
            for member in (org2, org1):
                a.delete_member(NetworkId=net_a, MemberId=member)
            assert a.list_networks()['Networks'] == [] and a.list_invitations()['Invitations'] == []
            assert snapshot(b) == states['b'] and b.get_proposal(NetworkId=net_b, ProposalId=open_b)['Proposal']['Status'] == 'IN_PROGRESS'
            b.delete_member(NetworkId=net_b, MemberId=b1)
            assert b.list_networks()['Networks'] == []
        finally:
            for team in teams.values():
                if team.process:
                    team.stop()
    print('Managed Blockchain two teams, invitation and removal proposals, voting policy, identity allow/deny, interrupted create and retry, '
          'restart, Scalar Send, console 1440x960 and 390x844, and cleanup passed.')


if __name__ == '__main__':
    main()
