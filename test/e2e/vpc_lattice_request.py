"""Resolve, authorize and route one local request to a VPC Lattice service through boto3 and the built binary, across a restart."""
import json
import tempfile
import urllib.error
import urllib.request

from aws_catalog import Team, call, refused

VPC = 'vpc-0123456789abcdef0'


def policy(*statements):
    return json.dumps({'Version': '2012-10-17', 'Statement': list(statements)}, separators=(',', ':'))


def send(team, token, vpc, domain, port, path, method='GET'):
    """One data-plane request; returns the status code and the response headers."""
    request = urllib.request.Request(f'{team.endpoint}/_vpc-lattice/us-east-1/{vpc}/{domain}/{port}{path}', method=method,
                                     headers={'X-Simulator-Token': token, 'X-Simulator-Service': 'vpc-lattice'})
    try:
        with urllib.request.urlopen(request, timeout=5) as response:
            return response.status, response.headers, response.read()
    except urllib.error.HTTPError as error:
        return error.code, error.headers, error.read()


def participant(team, name, document=None):
    if document is not None:
        team.control('PUT', f'/_simulator/v1/iam/principals/{name}/policy', document)
    return team.control('POST', '/_simulator/v1/access', {'Principal': name})['AccessToken']


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            lattice = team.client('vpc-lattice')
            network = call(lattice, 'create_service_network', name='shop-net')
            service = call(lattice, 'create_service', name='shop')
            domain = service['dnsEntry']['domainName']
            assert domain == f"shop-{service['id'][4:]}.vpc-lattice-svcs.us-east-1.simulator.invalid" and 'hostedZoneId' not in service['dnsEntry']
            listener = call(lattice, 'create_listener', serviceIdentifier=service['id'], name='http', protocol='HTTP',
                            defaultAction={'fixedResponse': {'statusCode': 404}})
            errors = call(lattice, 'create_listener', serviceIdentifier=service['id'], name='errors', protocol='HTTP', port=8080,
                          defaultAction={'fixedResponse': {'statusCode': 500}})

            # Resolve: nothing answers until the VPC and the service are both associated.
            status, headers, _ = send(team, team.token, VPC, domain, 80, '/orders')
            assert status == 404 and 'VPC has no service network association' in headers['X-Simulator-Lattice-Reason']
            client = call(lattice, 'create_service_network_vpc_association', serviceNetworkIdentifier=network['id'], vpcIdentifier=VPC,
                          securityGroupIds=['sg-0123456789abcdef0'])
            status, headers, _ = send(team, team.token, VPC, domain, 80, '/orders')
            assert status == 404 and 'not associated' in headers['X-Simulator-Lattice-Reason'] and 'X-Simulator-Lattice-Listener' not in headers
            association = call(lattice, 'create_service_network_service_association', serviceNetworkIdentifier=network['arn'],
                               serviceIdentifier=service['arn'], clientToken='e2e-1', tags={'team': 'shop'})
            assert association['status'] == 'ACTIVE' and association['dnsEntry']['domainName'] == domain
            again = call(lattice, 'create_service_network_service_association', serviceNetworkIdentifier=network['arn'],
                         serviceIdentifier=service['arn'], clientToken='e2e-1', tags={'team': 'shop'})
            assert again['id'] == association['id']
            refused('ConflictException', lambda: lattice.create_service_network_service_association(
                serviceNetworkIdentifier=network['id'], serviceIdentifier=service['id']), 409)
            detail = call(lattice, 'get_service_network_service_association', serviceNetworkServiceAssociationIdentifier=association['id'])
            assert detail['serviceName'] == 'shop' and detail['serviceNetworkName'] == 'shop-net' and detail['createdAt'].year >= 2026
            pages = lattice.get_paginator('list_service_network_service_associations').paginate(
                serviceNetworkIdentifier=network['id'], PaginationConfig={'PageSize': 1})
            assert [item['id'] for page in pages for item in page['items']] == [association['id']]
            counted = call(lattice, 'get_service_network', serviceNetworkIdentifier=network['id'])
            assert (counted['numberOfAssociatedServices'], counted['numberOfAssociatedVPCs']) == (1, 1)

            # Route: the listener of the port answers with its fixed response.
            status, headers, body = send(team, team.token, VPC, domain, 80, '/orders?page=2')
            assert status == 404 and body == b'' and headers['X-Simulator-Lattice-Listener'] == listener['id']
            assert headers['X-Simulator-Lattice-Service'] == service['id'] and headers['X-Simulator-Lattice-Service-Network'] == network['id']
            status, headers, _ = send(team, team.token, VPC, domain, 8080, '/', 'POST')
            assert status == 500 and headers['X-Simulator-Lattice-Listener'] == errors['id']
            status, headers, _ = send(team, team.token, VPC, domain, 9090, '/')
            assert status == 404 and 'no listener' in headers['X-Simulator-Lattice-Reason']
            status, headers, _ = send(team, team.token, 'vpc-0fedcba9876543210', domain, 80, '/')
            assert status == 404 and 'VPC has no' in headers['X-Simulator-Lattice-Reason']

            # Authorize: identity policy, then the service network, then the service.
            invoke = {'Effect': 'Allow', 'Action': 'vpc-lattice-svcs:Invoke', 'Resource': '*'}
            buyer = participant(team, 'buyer', {'Version': '2012-10-17', 'Statement': [invoke]})
            auditor = participant(team, 'auditor', {'Version': '2012-10-17', 'Statement': [
                invoke, {'Effect': 'Allow', 'Action': 'vpc-lattice:GetAuthPolicy', 'Resource': '*'}]})
            visitor = participant(team, 'visitor', {'Version': '2012-10-17', 'Statement': [
                {'Effect': 'Allow', 'Action': 'vpc-lattice:List*', 'Resource': '*'}]})
            assert send(team, visitor, VPC, domain, 80, '/orders')[0] == 404  # authType NONE: no IAM decision
            call(lattice, 'update_service', serviceIdentifier=service['id'], authType='AWS_IAM')
            status, headers, _ = send(team, buyer, VPC, domain, 80, '/orders')
            assert status == 403 and headers['X-Simulator-Lattice-Auth-Denied-Reason'] == 'Service'
            refused('ValidationException', lambda: lattice.put_auth_policy(resourceIdentifier=service['id'], policy=policy(
                {**invoke, 'Principal': '*', 'Condition': {'StringEquals': {'vpc-lattice-svcs:RequestMethod': 'GET'}}})), 400)
            refused('ResourceNotFoundException', lambda: lattice.get_auth_policy(resourceIdentifier=service['id']), 404)
            document = policy({'Effect': 'Allow', 'Principal': {'AWS': 'arn:aws:iam::000000000000:role/buyer'},
                               'Action': 'vpc-lattice-svcs:Invoke', 'Resource': service['arn'] + '/orders*'},
                              {'Effect': 'Allow', 'Principal': {'AWS': '000000000000'},
                               'Action': 'vpc-lattice-svcs:Invoke', 'Resource': '*/health'})
            assert call(lattice, 'put_auth_policy', resourceIdentifier=service['id'], policy=document)['state'] == 'Active'

            def decisions():
                for token, path, want in ((buyer, '/orders/7', (404, None)), (buyer, '/admin', (403, 'Service')),
                                          (auditor, '/orders', (403, 'Service')), (auditor, '/health', (404, None)),
                                          (visitor, '/health', (403, 'Identity'))):
                    status, headers, _ = send(team, token, VPC, domain, 80, path)
                    assert (status, headers.get('X-Simulator-Lattice-Auth-Denied-Reason')) == want, (path, status, dict(headers))
                    assert (status == 404) == (headers.get('X-Simulator-Lattice-Listener') == listener['id'])

            decisions()
            stored = call(team.client('vpc-lattice', auditor), 'get_auth_policy', resourceIdentifier=service['arn'])
            assert stored['policy'] == document and stored['state'] == 'Active' and stored['createdAt'] == stored['lastUpdatedAt']
            refused('AccessDeniedException', lambda: team.client('vpc-lattice', visitor).put_auth_policy(
                resourceIdentifier=service['id'], policy=policy({**invoke, 'Principal': '*'})), 403)

            team.stop()
            team.start()
            lattice = team.client('vpc-lattice')
            buyer, auditor, visitor = participant(team, 'buyer'), participant(team, 'auditor'), participant(team, 'visitor')
            decisions()
            assert call(lattice, 'get_auth_policy', resourceIdentifier=service['id'])['policy'] == document
            assert call(lattice, 'list_service_network_vpc_associations', vpcIdentifier=VPC)['items'][0]['id'] == client['id']

            # The service network's own policy is evaluated before the service's.
            call(lattice, 'update_service_network', serviceNetworkIdentifier=network['id'], authType='AWS_IAM')
            status, headers, _ = send(team, buyer, VPC, domain, 80, '/orders')
            assert status == 403 and headers['X-Simulator-Lattice-Auth-Denied-Reason'] == 'Network'
            call(lattice, 'put_auth_policy', resourceIdentifier=network['id'], policy=policy(
                {**invoke, 'Principal': '*'}, {'Effect': 'Deny', 'Principal': {'AWS': 'arn:aws:iam::000000000000:role/auditor'},
                                              'Action': 'vpc-lattice-svcs:Invoke', 'Resource': '*'}))
            assert send(team, buyer, VPC, domain, 80, '/orders')[0] == 404
            status, headers, _ = send(team, auditor, VPC, domain, 80, '/health')
            assert status == 403 and headers['X-Simulator-Lattice-Auth-Denied-Reason'] == 'Network'

            # Cleanup: associations first, then the resources they named.
            refused('ConflictException', lambda: lattice.delete_service(serviceIdentifier=service['id']), 409)
            refused('ConflictException', lambda: lattice.delete_service_network(serviceNetworkIdentifier=network['id']), 409)
            call(lattice, 'delete_auth_policy', resourceIdentifier=service['id'])
            assert send(team, buyer, VPC, domain, 80, '/orders')[1]['X-Simulator-Lattice-Auth-Denied-Reason'] == 'Service'
            assert call(lattice, 'delete_service_network_service_association',
                        serviceNetworkServiceAssociationIdentifier=association['id'])['status'] == 'DELETE_IN_PROGRESS'
            assert 'not associated' in send(team, buyer, VPC, domain, 80, '/orders')[1]['X-Simulator-Lattice-Reason']
            call(lattice, 'delete_service_network_vpc_association', serviceNetworkVpcAssociationIdentifier=client['id'])
            call(lattice, 'delete_service', serviceIdentifier=service['id'])
            call(lattice, 'delete_service_network', serviceNetworkIdentifier=network['id'])
            assert not call(lattice, 'list_services')['items'] and not call(lattice, 'list_service_networks')['items']
            refused('UnknownOperationException', lambda: lattice.list_rules(
                serviceIdentifier=service['id'], listenerIdentifier=listener['id']), 501)
        finally:
            if team.process is not None:
                team.stop()
    print('VPC Lattice associations, auth policies, resolved, authorized and routed local requests, restart and cleanup passed.')


if __name__ == '__main__':
    main()
