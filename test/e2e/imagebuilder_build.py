"""Drive EC2 Image Builder components, a recipe, a pipeline and a local image
lifecycle through boto3 and the console panel, with a restart in between.
Run by hand against dist/tenkacloud-simulator; no CI step runs it.
"""
import os
import re
import tempfile
import time
from urllib.parse import urlsplit

from botocore.exceptions import ClientError
from playwright.sync_api import expect, sync_playwright
from aws_catalog import Team

DOCUMENT = """name: demo
schemaVersion: 1.0
phases:
  - name: build
    steps:
      - name: hello
        action: ExecuteBash
        inputs:
          commands:
            - echo hello
"""


def wait_for(sdk, arn, status):
    deadline = time.monotonic() + 30
    while sdk.get_image(imageBuildVersionArn=arn)['image']['state']['status'] != status:
        assert time.monotonic() < deadline, status
        time.sleep(0.25)


def cancel_unfinished(sdk, arn, token):
    """The build follows the clock, so it may finish between the read and the cancellation."""
    if sdk.get_image(imageBuildVersionArn=arn)['image']['state']['status'] == 'AVAILABLE':
        return
    try:
        sdk.cancel_image_creation(imageBuildVersionArn=arn, clientToken=token)
    except ClientError as error:
        assert error.response['Error']['Code'] == 'InvalidRequestException', error
        assert sdk.get_image(imageBuildVersionArn=arn)['image']['state']['status'] == 'AVAILABLE', error


def main():
    with tempfile.TemporaryDirectory() as directory, sync_playwright() as pw:
        team = Team(directory)
        team.start()
        try:
            sdk = team.client('imagebuilder')
            component = sdk.create_component(name='demo-web', semanticVersion='1.0.0', platform='Linux', data=DOCUMENT)['componentBuildVersionArn']
            recipe = sdk.create_image_recipe(name='demo-recipe', semanticVersion='1.0.0', parentImage='ami-0123456789abcdef0',
                                              components=[{'componentArn': component}])['imageRecipeArn']
            infra = sdk.create_infrastructure_configuration(name='demo-infra', instanceProfileName='demo-profile')['infrastructureConfigurationArn']
            pipeline = sdk.create_image_pipeline(name='demo-pipeline', imageRecipeArn=recipe, infrastructureConfigurationArn=infra)['imagePipelineArn']
            try:
                sdk.create_image_pipeline(name='demo-scheduled', imageRecipeArn=recipe, infrastructureConfigurationArn=infra,
                                          schedule={'scheduleExpression': 'cron(0 0 * * ? *)'})
                raise AssertionError('a schedule must be refused')
            except ClientError as error:
                assert error.response['Error']['Code'] == 'InvalidRequestException'
            image = sdk.start_image_pipeline_execution(imagePipelineArn=pipeline)['imageBuildVersionArn']
            assert image.endswith('image/demo-recipe/1.0.0/1'), image
            assert sdk.get_image(imageBuildVersionArn=image)['image']['state']['status'] in ('PENDING', 'CREATING', 'BUILDING', 'TESTING', 'DISTRIBUTING', 'INTEGRATING', 'AVAILABLE')
            second = sdk.create_image(imageRecipeArn=recipe, infrastructureConfigurationArn=infra)['imageBuildVersionArn']
            team.stop()
            team.start()
            sdk = team.client('imagebuilder')
            wait_for(sdk, image, 'AVAILABLE')
            finished = sdk.get_image(imageBuildVersionArn=image)['image']
            assert 'outputResources' not in finished and 'no image was built' in finished['state']['reason']
            cancel_unfinished(sdk, second, 'e2e-cancel')
            with pw.chromium.launch(chromium_sandbox=True, executable_path=os.environ.get('CHROMIUM_EXECUTABLE')) as browser:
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
                page.get_by_role('button', name=re.compile('^Catalog service')).click()
                page.get_by_role('option', name=re.compile('^EC2 Image Builder')).click()
                page.get_by_role('button', name='Load builds', exact=True).click()
                expect(page.get_by_text('demo-recipe').first).to_be_visible()
                expect(page.get_by_text('AVAILABLE').first).to_be_visible()
                page.get_by_role('button', name=re.compile('^Image pipeline')).click()
                page.get_by_role('option', name=re.compile('^demo-pipeline')).click()
                page.get_by_role('button', name='Start build', exact=True).click()
                expect(page.get_by_text('Build started')).to_be_visible()
                assert len(sdk.list_image_build_versions(imageVersionArn=image.rsplit('/', 1)[0])['imageSummaryList']) == 3
                page.set_viewport_size({'width': 390, 'height': 844})
                assert page.locator('html').evaluate('el=>el.scrollWidth<=window.innerWidth+1')
                assert not outside and not errors, (outside, errors)
                ctx.close()
            latest = sdk.list_image_build_versions(imageVersionArn=image.rsplit('/', 1)[0])['imageSummaryList']
            for summary in latest:
                arn = summary['arn']
                if summary['state']['status'] not in ('AVAILABLE', 'CANCELLED', 'FAILED'):
                    cancel_unfinished(sdk, arn, 'e2e-' + arn[-1])
                sdk.delete_image(imageBuildVersionArn=arn)
            sdk.delete_image_pipeline(imagePipelineArn=pipeline)
            sdk.delete_image_recipe(imageRecipeArn=recipe)
            sdk.delete_component(componentBuildVersionArn=component)
            sdk.delete_infrastructure_configuration(infrastructureConfigurationArn=infra)
            assert not sdk.list_images()['imageVersionList'] and not sdk.list_components()['componentVersionList']
        finally:
            team.stop()
    print('Image Builder component, recipe, pipeline, image lifecycle across a restart, console panel and cleanup passed.')


if __name__ == '__main__':
    main()
