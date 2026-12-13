"""Drive the Savings Plans workflow through boto3 and the real console, across a restart.

Run by hand against dist/tenkacloud-simulator (no CI step runs it). Offerings are
operator-supplied synthetic fixture data, not AWS prices.
"""
import os
import re
import tempfile
from urllib.parse import urlsplit

from playwright.sync_api import expect, sync_playwright
from aws_catalog import Team
from savings_plans import ALL_UPFRONT, offerings_flags


def choose(page, label, option):
    page.get_by_role('button', name=re.compile('^' + re.escape(label))).click()
    page.get_by_role('option', name=re.compile('^' + re.escape(option))).click()


def main():
    with tempfile.TemporaryDirectory() as directory, offerings_flags() as flags, sync_playwright() as pw:
        team = Team(directory)
        team.start(flags)
        try:
            sdk = team.client('savingsplans')
            plan = sdk.create_savings_plan(savingsPlanOfferingId=ALL_UPFRONT, commitment='1')['savingsPlanId']
            with pw.chromium.launch(chromium_sandbox=os.environ.get('CHROMIUM_NO_SANDBOX') != '1', executable_path=os.environ.get('CHROMIUM_EXECUTABLE')) as browser:
                ctx = browser.new_context(service_workers='block', viewport={'width': 1440, 'height': 960})
                outside, errors = [], []

                def guard(route):
                    parts = urlsplit(route.request.url)
                    if parts.scheme == 'http' and parts.netloc == urlsplit(team.endpoint).netloc:
                        route.continue_()
                    else:
                        outside.append(parts.hostname)
                        route.abort()
                ctx.route('**/*', guard)
                assert ctx.request.post(team.endpoint + '/_simulator/login', form={'token': team.token}, max_redirects=0).status == 303
                page = ctx.new_page()
                page.on('pageerror', lambda error: errors.append(str(error)))
                page.goto(team.endpoint + '/_simulator/console/#/catalog')
                choose(page, 'Catalog service', 'AWS Savings Plans')
                expect(page.get_by_text(plan, exact=True)).to_be_visible()
                expect(page.get_by_text('active', exact=True).first).to_be_visible()
                # Record a purchase in the console and see it through the SDK.
                choose(page, 'Offering', 'Synthetic fixture plan (No Upfront, 1y)')
                page.get_by_label('Hourly commitment').fill('3')
                page.get_by_role('button', name='Record purchase', exact=True).click()
                expect(page.get_by_text('Purchase recorded: ').first).to_be_visible()
                states = sorted(p['state'] for p in sdk.describe_savings_plans()['savingsPlans'])
                assert states == ['active', 'active'], states
                page.get_by_role('row').filter(has_text=plan).get_by_role('button', name='Return', exact=True).click()
                page.get_by_role('dialog').get_by_role('button', name='Return', exact=True).click()
                expect(page.get_by_text('Plan returned.')).to_be_visible()
                assert sdk.describe_savings_plans(savingsPlanIds=[plan])['savingsPlans'][0]['state'] == 'returned'
                page.set_viewport_size({'width': 390, 'height': 844})
                assert page.locator('html').evaluate('el=>el.scrollWidth<=window.innerWidth+1')
                assert not errors and not outside, (errors, outside)
            team.stop()
            team.start(flags)
            sdk = team.client('savingsplans')
            assert sdk.describe_savings_plans(savingsPlanIds=[plan])['savingsPlans'][0]['state'] == 'returned'
            assert len(sdk.describe_savings_plans()['savingsPlans']) == 2
        finally:
            if team.process is not None:
                team.stop()
    print('Savings Plans workflow passed')


if __name__ == '__main__':
    main()
