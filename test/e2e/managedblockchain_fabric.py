"""Drive a Hyperledger Fabric network, members, nodes, proposals, votes and invitations through boto3 and a restart.

Run by hand against dist/tenkacloud-simulator (no CI step runs it):
  python3 -B test/e2e/managedblockchain_fabric.py
"""
import secrets
import tempfile

from botocore.exceptions import ClientError

from aws_catalog import Team


def code(error):
    return error.response['Error']['Code'], error.response['ResponseMetadata']['HTTPStatusCode']


def main():
    password = 'Aa1' + secrets.token_hex(6)  # generated per run, never a stored credential
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            sdk = team.client('managedblockchain')
            created = sdk.create_network(
                Name='fabric', Framework='HYPERLEDGER_FABRIC', FrameworkVersion='2.2',
                FrameworkConfiguration={'Fabric': {'Edition': 'STARTER'}},
                VotingPolicy={'ApprovalThresholdPolicy': {'ThresholdPercentage': 50, 'ProposalDurationInHours': 24,
                                                         'ThresholdComparator': 'GREATER_THAN'}},
                MemberConfiguration={'Name': 'org1', 'FrameworkConfiguration': {'Fabric': {'AdminUsername': 'admin', 'AdminPassword': password}}},
                Tags={'team': 'a'})
            network, member = created['NetworkId'], created['MemberId']
            node = sdk.create_node(NetworkId=network, MemberId=member, NodeConfiguration={'InstanceType': 'bc.t3.small'})['NodeId']
            sdk.update_node(NetworkId=network, MemberId=member, NodeId=node, LogPublishingConfiguration={
                'Fabric': {'PeerLogs': {'Cloudwatch': {'Enabled': True}}}})
            try:
                sdk.list_networks(Framework='ETHEREUM', Status='AVAILABLE')
            except ClientError:
                raise AssertionError('ListNetworks with filters must succeed')
            # An invitation proposal for this account, approved by the only member's vote.
            proposal = sdk.create_proposal(NetworkId=network, MemberId=member, Actions={'Invitations': [{'Principal': '000000000000'}]},
                                           Description='invite org2')['ProposalId']
            assert sdk.get_proposal(NetworkId=network, ProposalId=proposal)['Proposal']['Status'] == 'IN_PROGRESS'
            sdk.vote_on_proposal(NetworkId=network, ProposalId=proposal, VoterMemberId=member, Vote='YES')
            got = sdk.get_proposal(NetworkId=network, ProposalId=proposal)['Proposal']
            assert got['Status'] == 'APPROVED' and got['YesVoteCount'] == 1 and got['OutstandingVoteCount'] == 0, got
            try:
                sdk.vote_on_proposal(NetworkId=network, ProposalId=proposal, VoterMemberId=member, Vote='NO')
                raise AssertionError('a vote cannot be changed')
            except ClientError as error:
                assert code(error) == ('IllegalActionException', 400), code(error)
            invitation = sdk.list_invitations()['Invitations'][0]
            assert invitation['Status'] == 'PENDING' and invitation['NetworkSummary']['Id'] == network, invitation
            second = sdk.create_member(NetworkId=network, InvitationId=invitation['InvitationId'], MemberConfiguration={
                'Name': 'org2', 'FrameworkConfiguration': {'Fabric': {'AdminUsername': 'admin', 'AdminPassword': password}}})['MemberId']
            assert sdk.list_invitations()['Invitations'][0]['Status'] == 'ACCEPTED'
            # A removal proposal now has two voters at 50 percent, GREATER_THAN: one YES is not enough.
            removal = sdk.create_proposal(NetworkId=network, MemberId=member, Actions={'Removals': [{'MemberId': second}]})['ProposalId']
            sdk.vote_on_proposal(NetworkId=network, ProposalId=removal, VoterMemberId=member, Vote='YES')
            assert sdk.get_proposal(NetworkId=network, ProposalId=removal)['Proposal']['Status'] == 'IN_PROGRESS'
            team.stop()
            team.start()
            sdk = team.client('managedblockchain')
            got = sdk.get_network(NetworkId=network)['Network']
            assert got['Status'] == 'AVAILABLE' and got['Tags'] == {'team': 'a'} and got['FrameworkAttributes']['Fabric']['Edition'] == 'STARTER', got
            assert sdk.get_member(NetworkId=network, MemberId=member)['Member']['Name'] == 'org1'
            peer = sdk.get_node(NetworkId=network, MemberId=member, NodeId=node)['Node']
            assert peer['StateDB'] == 'CouchDB' and peer['LogPublishingConfiguration']['Fabric']['PeerLogs']['Cloudwatch']['Enabled'], peer
            assert [n['Id'] for n in sdk.list_nodes(NetworkId=network, MemberId=member)['Nodes']] == [node]
            # Proposals, votes and invitations survive the restart; the second YES approves the removal.
            assert {p['ProposalId']: p['Status'] for p in sdk.list_proposals(NetworkId=network)['Proposals']} == {proposal: 'APPROVED', removal: 'IN_PROGRESS'}
            assert [v['MemberId'] for v in sdk.list_proposal_votes(NetworkId=network, ProposalId=removal)['ProposalVotes']] == [member]
            sdk.vote_on_proposal(NetworkId=network, ProposalId=removal, VoterMemberId=second, Vote='YES')
            assert sdk.get_proposal(NetworkId=network, ProposalId=removal)['Proposal']['Status'] == 'APPROVED'
            assert [m['Id'] for m in sdk.list_members(NetworkId=network)['Members']] == [member]
            # The simulator holds no ledger: nothing in the control plane is a transaction.
            assert 'OrderingServiceEndpoint' not in got['FrameworkAttributes']['Fabric']
            other = team.client('managedblockchain', region='ap-northeast-1')
            assert other.list_networks()['Networks'] == [] and other.list_invitations()['Invitations'] == []
            sdk.delete_node(NetworkId=network, MemberId=member, NodeId=node)
            sdk.delete_member(NetworkId=network, MemberId=member)
            assert sdk.list_networks()['Networks'] == []
            try:
                sdk.get_network(NetworkId=network)
                raise AssertionError('network must be deleted with its last member')
            except ClientError as error:
                assert code(error) == ('ResourceNotFoundException', 404), code(error)
            assert sdk.list_invitations()['Invitations'] == []
        finally:
            if team.process:
                team.stop()
    print('Managed Blockchain Fabric network, members, node, proposals, votes, invitation, restart, Region isolation and cleanup passed.')


if __name__ == '__main__':
    main()
