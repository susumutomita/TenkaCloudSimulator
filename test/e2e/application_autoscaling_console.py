"""Observe Cloudscape and Scalar changes on the same local table through the signed SDK."""
import contextlib
import hashlib
import json
import os
from pathlib import Path
import re
import tempfile
from urllib.parse import urlsplit

from playwright.sync_api import expect, sync_playwright

from application_autoscaling_metric_fixture import future_schedule
from aws_catalog import Team
from reflow import assert_reflow


def main():
    executable = Path(os.environ['SIMULATOR_BINARY']).resolve(strict=True)
    with executable.open('rb') as stream:
        assert hashlib.file_digest(stream, 'sha256').hexdigest() == os.environ['SIMULATOR_BINARY_SHA256']
    axe = Path(os.environ['AXE_SCRIPT']).resolve(strict=True)
    assert hashlib.sha256(axe.read_bytes()).hexdigest() == json.loads((axe.parent / 'provenance.json').read_text())['bundleSha256']
    table = 'browser-scalable'
    scope = {'ServiceNamespace': 'dynamodb', 'ResourceId': 'table/' + table,
             'ScalableDimension': 'dynamodb:table:ReadCapacityUnits'}
    target = 'AnyScaleFrontendService.'
    with tempfile.TemporaryDirectory(prefix='app-scaling-browser-') as folder, contextlib.ExitStack() as cleanup:
        team = Team(folder)
        cleanup.callback(lambda: team.stop() if team.process else None)
        team.start()
        dynamo, scaling = team.client('dynamodb'), team.client('application-autoscaling')
        dynamo.create_table(TableName=table, AttributeDefinitions=[{'AttributeName':'id','AttributeType':'S'}],
                            KeySchema=[{'AttributeName':'id','KeyType':'HASH'}],
                            ProvisionedThroughput={'ReadCapacityUnits':2,'WriteCapacityUnits':7})
        cleanup.callback(dynamo.delete_table, TableName=table)
        table_id = dynamo.describe_table(TableName=table)['Table']['TableId']
        with sync_playwright() as pw, pw.chromium.launch(executable_path=os.environ['CHROMIUM_EXECUTABLE'], chromium_sandbox=True) as browser:
            context = browser.new_context(service_workers='block',viewport={'width':1440,'height':1000})
            outside, errors, native = [], [], set()

            def only_team(route):
                remote = urlsplit(route.request.url)
                if (remote.scheme, remote.netloc) == ('http', urlsplit(team.endpoint).netloc):
                    route.continue_()
                else:
                    outside.append(remote.scheme)
                    route.abort()

            def check_capacity():
                actual = dynamo.describe_table(TableName=table)['Table']
                assert actual['TableId'] == table_id
                assert actual['ProvisionedThroughput']['ReadCapacityUnits'] == 5
                assert actual['ProvisionedThroughput']['WriteCapacityUnits'] == 7

            def wire(response):
                name = response.request.headers.get('x-amz-target', '')
                if name.startswith(target):
                    assert response.url == team.endpoint+'/' and response.request.method == 'POST' and response.ok
                    native.add(name[len(target):])

            context.route('**/*',only_team)
            assert context.request.post(team.endpoint+'/_simulator/login',form={'token':team.token},max_redirects=0).status == 303
            page = context.new_page()
            page.on('pageerror',lambda error:errors.append(str(error)))
            page.on('response', wire)
            page.goto(team.endpoint+'/_simulator/console/')
            page.get_by_role('button',name='Services',exact=True).click()
            page.get_by_role('menuitem',name='Service catalog',exact=True).click()
            page.get_by_role('button',name=re.compile('^Catalog service')).click()
            page.get_by_role('option',name=re.compile('Application Auto Scaling')).click()
            page.get_by_label('DynamoDB table name',exact=True).fill(table)
            page.get_by_role('button',name='Load target',exact=True).click()
            expect(page.get_by_text('Unregistered',exact=True)).to_be_visible()
            page.get_by_label('Minimum capacity',exact=True).fill('5')
            page.get_by_label('Maximum capacity',exact=True).fill('8')
            register = page.get_by_role('button',name='Register target',exact=True)
            register.focus()
            sent = []
            registration = target + 'RegisterScalableTarget'
            def hold_registration(route):
                if route.request.headers.get('x-amz-target') == registration:
                    sent.append(route)
                    if len(sent) == 1:
                        return
                route.fallback()
            page.route('**/*', hold_registration)
            with page.expect_request(lambda r: r.headers.get('x-amz-target') == registration):
                register.press('Enter')
            selector = page.get_by_role('button', name=re.compile('^Catalog service'))
            expect(selector).to_be_disabled()
            assert len(sent) == 1
            with page.expect_response(lambda r: r.request.headers.get('x-amz-target') == registration):
                sent[0].continue_()
            # Not page.unroute: it answers requests in flight, and only_team would answer them again.
            expect(page.get_by_text('Registered',exact=True)).to_be_visible()
            expect(selector).to_be_enabled()
            check_capacity()
            assert len(sent) == 1
            page.get_by_role('tab',name='Scaling policies',exact=True).click()
            for label, value in [('Policy name','browser-policy'),('CloudWatch namespace','Workshop/Scaling'),
                                 ('Metric name','BrowserLoad'),('Target percentage','50')]:
                page.get_by_label(label,exact=True).fill(value)
            page.get_by_role('button',name='Save policy',exact=True).click()
            expect(page.get_by_role('rowheader',name='browser-policy',exact=True)).to_be_visible()
            policy = scaling.describe_scaling_policies(**scope)['ScalingPolicies']
            assert len(policy)==1 and policy[0]['TargetTrackingScalingPolicyConfiguration']['CustomizedMetricSpecification']['MetricName']=='BrowserLoad'
            page.get_by_role('tab',name='Scheduled actions',exact=True).click()
            schedule = future_schedule()
            page.get_by_label('Action name',exact=True).fill('browser-future')
            page.get_by_label('One-time UTC date and time',exact=True).fill(schedule[3:-1])
            page.get_by_role('button',name='Save scheduled action',exact=True).click()
            expect(page.get_by_role('rowheader',name='browser-future',exact=True)).to_be_visible()
            assert scaling.describe_scheduled_actions(**scope)['ScheduledActions'][0]['Schedule']==schedule
            page.get_by_role('tab',name='Scaling activities',exact=True).click()
            expect(page.get_by_text('Successful',exact=True)).to_be_visible()
            for width in (1440,390):
                page.set_viewport_size({'width':width,'height':1000})
                assert_reflow(page)
                page.evaluate(axe.read_text())
                violations=page.evaluate("async () => (await axe.run(document,{runOnly:{type:'tag',values:['wcag2a','wcag2aa','wcag21a','wcag21aa']}})).violations.map(v=>v.id)")
                assert not violations,(width,violations)
            page.set_viewport_size({'width':1440,'height':1000})

            docs=context.new_page()
            spec_url=team.endpoint+'/_simulator/docs/catalog/application-autoscaling.json'
            with docs.expect_response(lambda r:r.url==spec_url) as loaded:
                docs.goto(team.endpoint+'/_simulator/docs/catalog.html?api=application-autoscaling')
            post=loaded.value.json()['paths']['/']['post']
            wanted=target+'DescribeScalableTargets'
            sample=post['requestBody']['content']['application/x-amz-json-1.1']['examples']['DescribeScalableTargets']
            assert sample['value']=={'ServiceNamespace':'dynamodb'}
            docs.get_by_role('link',name='post /',exact=True).click()
            docs.get_by_test_id('example-picker').click()
            docs.get_by_role('option',name=sample['summary'],exact=True).click()
            docs.get_by_role('button',name='Test Request (post /)',exact=True).click()
            dialog=docs.get_by_role('dialog').filter(has=docs.get_by_role('button',name='Close Client',exact=True))
            request=dialog.get_by_role('region',name='Request: '+post['summary'],exact=True)
            request.get_by_role('tab',name='Headers',exact=True).press('Enter')
            target_row=request.get_by_role('row',name=re.compile('^Include X-Amz-Target in request'))
            target_row.get_by_role('button',name=re.compile(r'^AnyScaleFrontendService\.')).click()
            docs.get_by_role('menuitem',name=wanted,exact=True).click()
            expect(target_row.get_by_role('checkbox')).to_be_checked()
            request.get_by_role('tab',name='Body',exact=True).press('Enter')
            editor=request.locator('.cm-content')
            assert json.loads(editor.inner_text())==sample['value']
            with docs.expect_response(lambda r:r.request.headers.get('x-amz-target')==target+'DescribeScalableTargets') as sent:
                dialog.get_by_role('button',name=re.compile('^Send post request to ')).click()
            sent_response=sent.value
            assert sent_response.ok and sent_response.request.post_data_json=={'ServiceNamespace':'dynamodb'}
            via_scalar=sent_response.json()['ScalableTargets']
            via_sdk=scaling.describe_scalable_targets(ServiceNamespace='dynamodb')['ScalableTargets']
            assert len(via_scalar)==len(via_sdk)==1
            for key in ('ResourceId','ScalableDimension','ScalableTargetARN','MinCapacity','MaxCapacity'):
                assert via_scalar[0][key]==via_sdk[0][key]
            assert via_scalar[0]['ResourceId']==scope['ResourceId']
            docs.close()

            for tab, name in [('Scheduled actions','browser-future'),('Scaling policies','browser-policy')]:
                page.get_by_role('tab',name=tab,exact=True).click()
                page.get_by_role('row').filter(has=page.get_by_role('rowheader',name=name)).get_by_role('button',name='Delete').click()
                page.get_by_role('dialog').get_by_role('button',name='Confirm').click()
                expect(page.get_by_role('rowheader',name=name)).to_have_count(0)
            page.get_by_role('tab',name='Scalable target',exact=True).click()
            page.get_by_role('button',name='Deregister target',exact=True).click()
            page.get_by_role('dialog').get_by_role('button',name='Confirm').click()
            expect(page.get_by_text('Unregistered',exact=True)).to_be_visible()
            assert not scaling.describe_scalable_targets(ServiceNamespace='dynamodb')['ScalableTargets']
            check_capacity()
            assert not outside and not errors,(outside,errors)
            assert len(native) == 10, native
            context.close()
    print(json.dumps({'nativeOperations':sorted(native),'widths':[1440,390],'scalarTargetReadback':True,'cleanup':True}))


if __name__ == '__main__':
    main()
