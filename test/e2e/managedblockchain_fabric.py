"""Drive a Hyperledger Fabric network, member and node through the pinned boto3 SDK and a restart.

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
            try:
                sdk.list_proposals(NetworkId=network)
                raise AssertionError('proposals must stay unimplemented')
            except ClientError as error:
                assert code(error) == ('UnknownOperationException', 501), code(error)
            team.stop()
            team.start()
            sdk = team.client('managedblockchain')
            got = sdk.get_network(NetworkId=network)['Network']
            assert got['Status'] == 'AVAILABLE' and got['Tags'] == {'team': 'a'} and got['FrameworkAttributes']['Fabric']['Edition'] == 'STARTER', got
            assert sdk.get_member(NetworkId=network, MemberId=member)['Member']['Name'] == 'org1'
            peer = sdk.get_node(NetworkId=network, MemberId=member, NodeId=node)['Node']
            assert peer['StateDB'] == 'CouchDB' and peer['LogPublishingConfiguration']['Fabric']['PeerLogs']['Cloudwatch']['Enabled'], peer
            assert [n['Id'] for n in sdk.list_nodes(NetworkId=network, MemberId=member)['Nodes']] == [node]
            # The simulator holds no ledger: nothing in the control plane is a transaction.
            assert 'OrderingServiceEndpoint' not in got['FrameworkAttributes']['Fabric']
            other = team.client('managedblockchain', region='ap-northeast-1')
            assert other.list_networks()['Networks'] == []
            sdk.delete_node(NetworkId=network, MemberId=member, NodeId=node)
            sdk.delete_member(NetworkId=network, MemberId=member)
            assert sdk.list_networks()['Networks'] == []
            try:
                sdk.get_network(NetworkId=network)
                raise AssertionError('network must be deleted with its last member')
            except ClientError as error:
                assert code(error) == ('ResourceNotFoundException', 404), code(error)
        finally:
            if team.process:
                team.stop()
    print('Managed Blockchain Fabric network, member, node, restart, Region isolation and cleanup passed.')


if __name__ == '__main__':
    main()
