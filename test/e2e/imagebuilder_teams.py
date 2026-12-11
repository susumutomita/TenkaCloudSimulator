"""Run EC2 Image Builder for two teams in separate processes, databases and
tokens, drop a client connection in the middle of CreateImage, and read an
image back through the Scalar "Send" button of the embedded API reference.
Run by hand against dist/tenkacloud-simulator; no CI step runs it.
"""
import os
import re
import socket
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
TERMINAL = ('AVAILABLE', 'CANCELLED', 'FAILED')


class Captured(Exception):
    pass


def build_chain(sdk):
    component = sdk.create_component(name='shared-web', semanticVersion='1.0.0', platform='Linux', data=DOCUMENT)['componentBuildVersionArn']
    recipe = sdk.create_image_recipe(name='shared-recipe', semanticVersion='1.0.0', parentImage='ami-0123456789abcdef0',
                                     components=[{'componentArn': component}])['imageRecipeArn']
    infra = sdk.create_infrastructure_configuration(name='shared-infra', instanceProfileName='demo-profile')['infrastructureConfigurationArn']
    pipeline = sdk.create_image_pipeline(name='shared-pipeline', imageRecipeArn=recipe, infrastructureConfigurationArn=infra)['imagePipelineArn']
    return component, recipe, infra, pipeline


def builds(sdk, recipe):
    version = recipe.replace(':image-recipe/', ':image/')
    return sorted(s['arn'] for s in sdk.list_image_build_versions(imageVersionArn=version)['imageSummaryList'])


def status(sdk, arn):
    return sdk.get_image(imageBuildVersionArn=arn)['image']['state']['status']


def wait_for(sdk, arn, wanted):
    deadline = time.monotonic() + 30
    while status(sdk, arn) != wanted:
        assert time.monotonic() < deadline, wanted
        time.sleep(0.25)


def disconnect_during_create(team, sdk, recipe, infra, token):
    """Send a signed CreateImage on a raw socket and close it before any answer is read."""
    captured = {}

    def grab(request, **kwargs):
        captured['request'] = request
        raise Captured()
    sdk.meta.events.register_first('before-send.imagebuilder.CreateImage', grab)
    try:
        sdk.create_image(imageRecipeArn=recipe, infrastructureConfigurationArn=infra, clientToken=token)
        raise AssertionError('the request must be captured before it is sent')
    except Captured:
        pass
    finally:
        sdk.meta.events.unregister('before-send.imagebuilder.CreateImage', grab)
    request = captured['request']
    target = urlsplit(request.url)
    body = request.body if isinstance(request.body, bytes) else (request.body or '').encode()
    head = [f'{request.method} {target.path}{"?" + target.query if target.query else ""} HTTP/1.1', f'Host: {target.netloc}']
    head += [f'{k}: {v.decode() if isinstance(v, bytes) else v}' for k, v in request.headers.items() if k.lower() != 'host']
    if not any(k.lower() == 'content-length' for k in request.headers):
        head.append(f'Content-Length: {len(body)}')
    with socket.create_connection((target.hostname, target.port), timeout=5) as raw:
        raw.sendall(('\r\n'.join(head) + '\r\n\r\n').encode() + body)
        raw.setsockopt(socket.SOL_SOCKET, socket.SO_LINGER, b'\x01\x00\x00\x00\x00\x00\x00\x00')
    # The server finishes or drops the request on its own; nothing is half written either way.
    time.sleep(0.5)


def main():
    with tempfile.TemporaryDirectory() as first, tempfile.TemporaryDirectory() as second, sync_playwright() as pw:
        red, blue = Team(first), Team(second)
        red.start()
        blue.start()
        try:
            assert red.token != blue.token and red.database != blue.database and red.process.pid != blue.process.pid
            sdk_red, sdk_blue = red.client('imagebuilder'), blue.client('imagebuilder')
            chain_red, chain_blue = build_chain(sdk_red), build_chain(sdk_blue)
            assert chain_red == chain_blue, 'both teams use the same names and account, so the ARNs are equal'
            _, recipe, infra, pipeline = chain_red

            # Each team starts its own build; red also cancels it, blue lets it finish.
            red_image = sdk_red.start_image_pipeline_execution(imagePipelineArn=pipeline)['imageBuildVersionArn']
            blue_image = sdk_blue.start_image_pipeline_execution(imagePipelineArn=pipeline)['imageBuildVersionArn']
            assert red_image == blue_image and red_image.endswith('image/shared-recipe/1.0.0/1')
            sdk_red.cancel_image_creation(imageBuildVersionArn=red_image, clientToken='red-cancel')
            assert status(sdk_red, red_image) == 'CANCELLED' and status(sdk_blue, blue_image) != 'CANCELLED'

            # A token belongs to one team: red's token is refused by blue's process and changes nothing there.
            crossed = blue.client('imagebuilder', token=red.token)
            try:
                crossed.create_image(imageRecipeArn=recipe, infrastructureConfigurationArn=infra)
                raise AssertionError("red's token must be refused by blue")
            except ClientError as error:
                assert error.response['ResponseMetadata']['HTTPStatusCode'] in (401, 403), error.response
            assert builds(sdk_blue, recipe) == [blue_image]

            # A client that disconnects during CreateImage leaves at most the one image of its token;
            # the retry with the same token answers that image or creates it once.
            before = builds(sdk_red, recipe)
            disconnect_during_create(red, sdk_red, recipe, infra, 'red-dropped')
            after = builds(sdk_red, recipe)
            assert len(after) - len(before) in (0, 1), (before, after)
            retried = sdk_red.create_image(imageRecipeArn=recipe, infrastructureConfigurationArn=infra, clientToken='red-dropped')['imageBuildVersionArn']
            assert builds(sdk_red, recipe) == sorted(set(before) | {retried}), (before, retried)
            assert retried.endswith('/2') and builds(sdk_blue, recipe) == [blue_image]

            # Both processes restart on their own databases and keep their own states.
            red.stop()
            blue.stop()
            red.start()
            blue.start()
            sdk_red, sdk_blue = red.client('imagebuilder'), blue.client('imagebuilder')
            assert status(sdk_red, red_image) == 'CANCELLED'
            wait_for(sdk_blue, blue_image, 'AVAILABLE')
            assert len(builds(sdk_red, recipe)) == 2 and builds(sdk_blue, recipe) == [blue_image]

            # The embedded API reference of blue reads the same stored image through Scalar "Send".
            image = sdk_blue.get_image(imageBuildVersionArn=blue_image)['image']
            with pw.chromium.launch(chromium_sandbox=True, executable_path=os.environ.get('CHROMIUM_EXECUTABLE')) as browser:
                ctx = browser.new_context(service_workers='block', viewport={'width': 1440, 'height': 960})
                outside, errors = [], []

                def guard(route):
                    parts = urlsplit(route.request.url)
                    if parts.scheme == 'http' and parts.netloc == urlsplit(blue.endpoint).netloc:
                        route.continue_()
                    else:
                        outside.append(parts.hostname)
                        route.abort()
                ctx.route('**/*', guard)
                assert ctx.request.post(blue.endpoint + '/_simulator/login', form={'token': blue.token}, max_redirects=0).status == 303
                reference = ctx.new_page()
                reference.on('pageerror', lambda error: errors.append(str(error)))
                reference.goto(blue.endpoint + '/_simulator/docs/catalog.html?api=imagebuilder')
                reference.get_by_text('GetImage', exact=True).first.click()
                reference.get_by_role('button', name='Test Request (get /GetImage)', exact=True).click()
                dialog = reference.get_by_role('dialog', name='API Client')
                expect(dialog.get_by_text('X-Simulator-Service').first).to_be_visible()
                # The reference documents the routing header; include it the way a reader does.
                service = dialog.get_by_role('row', name=re.compile('^Include X-Simulator-Service in request')).get_by_role('checkbox')
                if not service.is_checked():
                    service.check()
                expect(service).to_be_checked()
                row = dialog.get_by_role('row', name=re.compile('^Include imageBuildVersionArn in request'))
                row.get_by_role('combobox', name='Value').click()
                reference.keyboard.insert_text(blue_image)
                expect(row.get_by_role('checkbox')).to_be_checked()
                reference.wait_for_timeout(500)
                with reference.expect_response(lambda r: urlsplit(r.url).path.endswith('/GetImage') and r.request.method == 'GET') as response:
                    dialog.get_by_role('button', name=re.compile('^Send get request to ')).click()
                sent = response.value
                assert sent.status == 200, (sent.status, sent.text())
                assert sent.request.header_value('x-simulator-service') == 'imagebuilder'
                via_scalar = sent.json()['image']
                for key in ('arn', 'name', 'version', 'state', 'buildType'):
                    assert via_scalar[key] == image[key], (key, via_scalar.get(key), image[key])
                assert via_scalar['state']['status'] == 'AVAILABLE' and 'outputResources' not in via_scalar
                assert not outside and not errors, (outside, errors)
                ctx.close()

            # Cleanup in both teams.
            for sdk, team_chain in ((sdk_red, chain_red), (sdk_blue, chain_blue)):
                component, recipe, infra, pipeline = team_chain
                for arn in builds(sdk, recipe):
                    if status(sdk, arn) not in TERMINAL:
                        sdk.cancel_image_creation(imageBuildVersionArn=arn, clientToken='cleanup-' + arn[-1])
                    sdk.delete_image(imageBuildVersionArn=arn)
                sdk.delete_image_pipeline(imagePipelineArn=pipeline)
                sdk.delete_image_recipe(imageRecipeArn=recipe)
                sdk.delete_component(componentBuildVersionArn=component)
                sdk.delete_infrastructure_configuration(infrastructureConfigurationArn=infra)
                assert not sdk.list_images()['imageVersionList'] and not sdk.list_components()['componentVersionList']
        finally:
            for team in (red, blue):
                if team.process is not None:
                    team.stop()
    print('Image Builder two-team isolation, client disconnect with idempotent retry, restart, Scalar Send readback and cleanup passed.')


if __name__ == '__main__':
    main()
