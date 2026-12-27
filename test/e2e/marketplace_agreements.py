"""Exercise two local draft SaaS products through Marketplace's buyer and seller APIs.

Run with boto3/botocore 1.45.8 and Playwright. No listing is published.
"""
from concurrent.futures import ThreadPoolExecutor
from contextlib import closing, contextmanager
from datetime import timedelta
import os
from pathlib import Path
import tempfile
from threading import Barrier

from botocore.exceptions import ClientError
from playwright.sync_api import expect

from aws_catalog import Team, refused
from devops_agent_spaces import allow, signed_in
from marketplace_catalog import CATALOG, settle
from reflow import assert_reflow
from scalar_reference import Reference

BUY, SELL = 'marketplace-agreement', 'marketplace-entitlement'
BUYER = '111122223333'
TRIAL = [{'freeTrialPricingTerm': {'type': 'FreeTrialPricingTerm', 'id': 'trial', 'duration': 'P7D',
                                   'grants': [{'dimensionKey': 'users', 'maxQuantity': 1}]}}]


@contextmanager
def started(team):
    try:
        team.start()
        with closing(team.client(BUY)) as buyer, closing(team.client(SELL)) as seller:
            yield buyer, seller
    finally:
        if team.process is not None:
            team.stop()


def products(team):
    with closing(team.client('marketplace-catalog')) as catalog:
        changes = [dict(ChangeType='CreateProduct', Entity={'Type': 'SaaSProduct@1.0'},
                        DetailsDocument={'ProductTitle': title}) for title in ('Calendar', 'Inventory')]
        batch = catalog.start_change_set(Catalog=CATALOG, ChangeSet=changes)
        result = []
        for change in settle(catalog, batch['ChangeSetId'], 'SUCCEEDED')['ChangeSet']:
            product = change['Entity']['Identifier'].split('@')[0]
            item = catalog.describe_entity(Catalog=CATALOG, EntityId=product)
            description = item['DetailsDocument']['Description']
            assert description['Visibility'] == 'Draft'
            result.append((product, description['ProductCode']))
        return result


def race(buyer, request):
    ready = Barrier(2)

    def accept():
        ready.wait(timeout=5)
        try:
            return buyer.accept_agreement_request(**request)['agreementId']
        except ClientError as error:
            assert error.response['Error']['Code'] == 'ConflictException'
            assert error.response['ResponseMetadata']['HTTPStatusCode'] == 409
            return None

    with ThreadPoolExecutor(max_workers=2) as pool:
        results = [pool.submit(accept) for _ in range(2)]
        [winner] = [key for task in results if (key := task.result())]
        return dict(agreementId=winner)


def granted(buyer, seller, product, code, agreement):
    details = buyer.describe_agreement(**agreement)
    assert details['status'] == 'ACTIVE' and details['agreementType'] == 'PurchaseAgreement'
    assert details['acceptor']['accountId'] == BUYER and details['proposer']['accountId'] == '000000000000'
    resource = {'id': product, 'type': 'SaaSProduct'}
    assert details['proposalSummary']['resources'] == [resource]
    assert details['endTime'] - details['startTime'] == timedelta(days=7)
    assert details['estimatedCharges'] == {'currencyCode': 'USD', 'agreementValue': '0.00'}
    assert buyer.get_agreement_terms(**agreement)['acceptedTerms'] == TRIAL
    [grant] = buyer.get_agreement_entitlements(**agreement)['agreementEntitlements']
    assert grant['status'] == 'PROVISIONED' and grant['resource'] == resource
    assert 'licenseArn' not in grant and 'registrationToken' not in grant
    response = seller.get_entitlements(ProductCode=code, MaxResults=1,
                                       Filter={'DIMENSION': ['users'], 'CUSTOMER_AWS_ACCOUNT_ID': [BUYER]})
    [seat] = response['Entitlements']
    assert not response.get('NextToken') and seat['ExpirationDate'] == details['endTime']
    assert seat['CustomerAWSAccountId'] == BUYER and seat['ProductCode'] == code
    assert seat['Dimension'] == 'users' and seat['Value'] == {'IntegerValue': 1}
    customer = {'CUSTOMER_IDENTIFIER': [seat['CustomerIdentifier']]}
    assert seller.get_entitlements(ProductCode=code, Filter=customer)['Entitlements'] == [seat]
    assert not seller.get_entitlements(ProductCode=code, Filter={'DIMENSION': ['other']})['Entitlements']
    refused('InvalidParameterException', lambda: seller.get_entitlements(
        ProductCode=code, Filter=dict(customer, CUSTOMER_AWS_ACCOUNT_ID=[BUYER])), 400)
    return grant


def cancelled(buyer, seller, code, agreement):
    assert buyer.describe_agreement(**agreement)['status'] == 'CANCELLED'
    [grant] = buyer.get_agreement_entitlements(**agreement)['agreementEntitlements']
    assert grant['status'] == 'DEPROVISIONED'
    assert seller.get_entitlements(ProductCode=code)['Entitlements'] == []
    refused('ConflictException', lambda: buyer.cancel_agreement(**agreement), 409)


def pages(buyer, first, second):
    search = buyer.search_agreements
    original = search(catalog=CATALOG, maxResults=1)
    [row] = original['agreementViewSummaries']
    assert row['agreementId'] == first['agreementId']
    token = original['nextToken']
    remaining = search(catalog=CATALOG, maxResults=1, nextToken=token)
    [row] = remaining['agreementViewSummaries']
    assert row['agreementId'] == second['agreementId'] and not remaining.get('nextToken')
    reverse = {'sortBy': 'EndTime', 'sortOrder': 'DESCENDING'}
    assert search(sort=reverse)['agreementViewSummaries'][0]['agreementId'] == second['agreementId']
    active = [{'name': 'Status', 'values': ['ACTIVE']}]
    refused('ValidationException', lambda: search(catalog=CATALOG, maxResults=1, nextToken=token, filters=active), 400)
    refused('ValidationException', lambda: search(catalog=CATALOG, maxResults=1, nextToken=token, sort=reverse), 400)


def layout(page, name):
    if os.environ.get('AXE_SCRIPT'):
        page.evaluate(Path(os.environ['AXE_SCRIPT']).read_text())
    for width in (1440, 390):
        page.set_viewport_size({'width': width, 'height': 960})
        assert_reflow(page)
        if os.environ.get('AXE_SCRIPT'):
            violations = page.evaluate("""async () => (await axe.run(document,
                {runOnly:{type:'tag',values:['wcag2a','wcag2aa','wcag21a','wcag21aa']}})).violations.map(v=>v.id)""")
            assert not violations, (width, violations)
        if os.environ.get('SIMULATOR_REPORTS'):
            page.screenshot(path=Path(os.environ['SIMULATOR_REPORTS']) / f'marketplace-{name}-{width}.png',
                            full_page=True)


def browser(team, buyer, seller, product, code, first):
    with Reference(team) as ref:
        outside = []

        def local(route):
            if route.request.url.startswith(team.endpoint + '/'):
                route.continue_()
            else:
                outside.append(route.request.resource_type)
                route.abort()

        ref.context.route('**/*', local)
        with ref.console('AWS Marketplace Agreement Service') as page:
            panel = page.get_by_role('region', name='Trial agreements', exact=True)
            panel.get_by_label('Product code or entity ID', exact=True).fill(product)
            panel.get_by_role('button', name='Create request', exact=True).click()
            expect(panel.get_by_text('DRAFT', exact=True)).to_be_visible()
            request = panel.get_by_label('Request ID', exact=True).input_value()
            assert buyer.get_agreement_request(agreementRequestId=request)['status'] == 'DRAFT'
            panel.get_by_role('button', name='Accept trial', exact=True).click()
            expect(panel.get_by_text('PROVISIONED', exact=True)).to_be_visible()
            agreement = dict(agreementId=buyer.get_agreement_request(agreementRequestId=request)['agreementId'])
            grant = granted(buyer, seller, product, code, agreement)
            pages(buyer, first, agreement)
            layout(page, 'agreement')
            seen = ref.target(BUY, 'GetAgreementEntitlements', agreement)
            assert seen['agreementEntitlements'] == [grant]
            with ref.console('AWS Marketplace Entitlement Service') as other:
                account = other.get_by_role('region', name='Seller entitlements', exact=True)
                account.get_by_label('Product code or entity ID', exact=True).fill(code)
                view = account.get_by_role('button', name='View entitlements', exact=True)
                view.click()
                expect(account.get_by_text(BUYER, exact=True)).to_be_visible()
                layout(other, 'entitlement')
                panel.get_by_role('button', name='Cancel trial', exact=True).click()
                page.get_by_role('button', name='Confirm cancellation', exact=True).click()
                expect(panel.get_by_text('DEPROVISIONED', exact=True)).to_be_visible()
                view.click()
                expect(account.get_by_text('No active entitlements', exact=True)).to_be_visible()
            cancelled(buyer, seller, code, agreement)
        assert not outside, outside
        return agreement


def run(team, peer):
    with started(team) as (buyer, seller), started(peer) as (other, vendor):
        (product, code), (next_product, next_code) = products(team)
        create = dict(intent='NEW', agreementProposalIdentifier='ap-' + code,
                      requestedTerms=[{'id': 'trial'}], clientToken='local-trial')
        make = buyer.create_agreement_request
        refused('ValidationException', lambda: make(**dict(create, requestedTerms=[{'id': 'paid'}])), 400)
        refused('ResourceNotFoundException', lambda: other.create_agreement_request(**create), 404)
        with closing(team.client(BUY, region='us-west-2')) as west:
            refused('ValidationException', lambda: west.create_agreement_request(**create), 400)
        permission = allow('aws-marketplace:CreateAgreementRequest')
        with closing(signed_in(team, BUY, 'requester', permission)) as requester:
            quote = requester.create_agreement_request(**create)
            request = dict(agreementRequestId=quote['agreementRequestId'])
            refused('AccessDeniedException', lambda: requester.accept_agreement_request(**request), 403)
            team.control('PUT', '/_simulator/v1/iam/principals/requester/policy', {
                'Version': '2012-10-17', 'Statement': [allow('aws-marketplace:GetAgreementRequest')]})
            assert requester.get_agreement_request(**request)['status'] == 'DRAFT'
            refused('AccessDeniedException', lambda: requester.create_agreement_request(**create), 403)
        assert quote['status'] == 'DRAFT' and quote['approvalRequirement'] == 'NOT_REQUIRED'
        assert make(**create)['agreementRequestId'] == request['agreementRequestId']
        refused('ConflictException', lambda: make(**dict(create, agreementProposalIdentifier='ap-' + next_code)), 409)
        refused('ConflictException', lambda: make(**dict(create, clientToken='different')), 409)
        refused('UnknownOperationException', lambda: buyer.cancel_agreement_request(**request), 501)
        refused('ValidationException', lambda: buyer.accept_agreement_request(
            **request, purchaseOrders=[{'chargeId': 'unsupported'}]), 400)
        assert buyer.get_agreement_request_terms(**request)['terms'] == TRIAL
        assert buyer.search_agreements()['agreementViewSummaries'] == []
        assert seller.get_entitlements(ProductCode=code)['Entitlements'] == []
        first = race(buyer, request)
        accepted = buyer.get_agreement_request(**request)
        assert accepted['status'] == 'ACCEPTED' and accepted['agreementId'] == first['agreementId']
        with closing(signed_in(team, SELL, 'observer', permission)) as denied:
            refused('AccessDeniedException', lambda: denied.get_entitlements(ProductCode=code), 403)
        with closing(signed_in(team, SELL, 'seller', allow('aws-marketplace:GetEntitlements'))) as limited:
            granted(buyer, limited, product, code, first)
        refused('ResourceNotFoundException', lambda: other.describe_agreement(**first), 404)
        assert other.search_agreements()['agreementViewSummaries'] == []
        assert vendor.get_entitlements(ProductCode=code)['Entitlements'] == []
        with closing(peer.client(BUY, token=team.token)) as wrong_team:
            try:
                wrong_team.search_agreements()
            except ClientError as error:
                assert error.response['ResponseMetadata']['HTTPStatusCode'] == 401
            else:
                raise AssertionError('cross-team token accepted')
        second = browser(team, buyer, seller, next_product, next_code, first)

    with started(team) as (buyer, seller):
        replay = buyer.create_agreement_request(**create)
        assert replay['agreementRequestId'] == request['agreementRequestId'] and replay['status'] == 'DRAFT'
        assert replay['createdAt'] == quote['createdAt']
        assert buyer.get_agreement_request(**request)['agreementId'] == first['agreementId']
        cancelled(buyer, seller, next_code, second)
        granted(buyer, seller, product, code, first)
        active = [{'name': 'Status', 'values': ['ACTIVE']}]
        [row] = buyer.search_agreements(filters=active)['agreementViewSummaries']
        assert row['agreementId'] == first['agreementId']
        buyer.cancel_agreement(**first)
        cancelled(buyer, seller, code, first)
        refused('ConflictException', lambda: buyer.create_agreement_request(**dict(create, clientToken='again')), 409)
        assert not buyer.search_agreements(filters=active)['agreementViewSummaries']
        with closing(team.client('marketplace-catalog')) as catalog:
            info = catalog.describe_entity(Catalog=CATALOG, EntityId=product)
            assert info['EntityIdentifier'] == product + '@1'
            assert info['DetailsDocument']['Description']['Visibility'] == 'Draft'


if __name__ == '__main__':
    with tempfile.TemporaryDirectory() as a_dir, tempfile.TemporaryDirectory() as b_dir:
        run(Team(a_dir), Team(b_dir))
    print('Marketplace trial agreements passed SDK, IAM, concurrent acceptance, browser, Scalar, isolation and restart.')
