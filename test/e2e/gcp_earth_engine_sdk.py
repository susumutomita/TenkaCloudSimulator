"""Earth Engine through the real binary and the official Python client.

Needs earthengine-api==1.7.57 besides scripts/requirements-test.txt. That client
asks for google-api-python-client>=2.201.0 and the requirements pin 2.199.0, so
install it into an environment of its own. The check is not part of `make e2e`.
It fails, and does not skip, without that version. The expected values are
computed here from the pixels of the file. No Google account or network is used.

    SIMULATOR_BINARY=dist/tenkacloud-simulator python -B test/e2e/gcp_earth_engine_sdk.py
"""
import struct
import tempfile
import urllib.request

try:
    import ee
except ImportError as error:
    raise SystemExit('FAILED: earthengine-api==1.7.57 is not installed') from error
import google.auth.credentials
import httplib2

from aws_catalog import Team

VERSION = '1.7.57'
PROJECT = 'tenkacloud-local'
WIDTH, HEIGHT, NODATA = 6, 4, 0
NIR = [(7 * i * i + 3) % 200 if i % 5 else NODATA for i in range(WIDTH * HEIGHT)]
RED = [(11 * i + 40) % 150 + 1 for i in range(WIDTH * HEIGHT)]


def geotiff():
    """An uncompressed UINT16 GeoTIFF of two bands, 10 m pixels in EPSG:32654."""
    entries, extra, start = b'', b'', 8 + 2 + 11 * 12 + 4
    strip = b''.join(struct.pack('<2H', *pixel) for pixel in zip(NIR, RED))
    keys = (1, 1, 0, 2, 1024, 0, 1, 1, 3072, 0, 1, 32654)
    for tag, form, values in ((256, 'H', [WIDTH]), (257, 'H', [HEIGHT]), (258, 'H', [16, 16]), (259, 'H', [1]), (273, 'I', [start]),
                              (277, 'H', [2]), (279, 'I', [len(strip)]), (33550, 'd', [10, 10, 0]), (33922, 'd', [0, 0, 0, 500000, 4000000, 0]),
                              (34735, 'H', keys), (42113, 's', [b'0\0'])):
        data = values[0] if form == 's' else struct.pack(f'<{len(values)}{form}', *values)
        if len(data) > 4:
            data, extra = struct.pack('<I', start + len(strip) + len(extra)), extra + data
        count = len(values[0]) if form == 's' else len(values)
        entries += struct.pack('<HHI', tag, {'s': 2, 'H': 3, 'I': 4, 'd': 12}[form], count) + data.ljust(4, b'\0')
    return b'II*\0' + struct.pack('<IH', 8, 11) + entries + bytes(4) + strip + extra


def connect(team):
    class Local(httplib2.Http):
        def request(self, uri, method='GET', body=None, headers=None, **more):
            assert uri.startswith(team.endpoint + '/'), 'the client left the simulator'
            return super().request(uri, method, body, {**(headers or {}), 'X-Simulator-Token': team.token}, **more)

    ee.Reset()
    ee.Initialize(google.auth.credentials.AnonymousCredentials(), project=PROJECT, http_transport=Local(proxy_info=None),
                  url=team.endpoint + '/_simulator/providers/gcp/earthengine')


def refused(action, text):
    try:
        action()
    except ee.EEException as error:
        assert text in str(error), error
    else:
        raise AssertionError('not refused: ' + text)


def run():
    assert ee.__version__ == VERSION, f'earthengine-api {ee.__version__} is installed, {VERSION} is required'
    root = f'projects/{PROJECT}/assets/'
    with tempfile.TemporaryDirectory(prefix='tcsim-earth-engine-') as directory:
        team = Team(directory)
        team.start()
        try:
            team.control('POST', f'/_simulator/providers/gcp/storage/v1/b?project={PROJECT}', {'name': 'scenes'})
            urllib.request.urlopen(urllib.request.Request(
                f'{team.endpoint}/_simulator/providers/gcp/upload/storage/v1/b/scenes/o?uploadType=media&name=field.tif', data=geotiff(),
                method='POST', headers={'X-Simulator-Token': team.token, 'Content-Type': 'image/tiff'}), timeout=10).close()
            connect(team)
            ee.data.createFolder(root + 'farm')
            task = ee.data.startIngestion('first', {'name': root + 'farm/field', 'tilesets': [{'sources': [{'uris': ['gs://scenes/field.tif']}]}],
                                                    'bands': [{'id': 'NIR'}, {'id': 'RED', 'tilesetBandIndex': 1}]})
            assert ee.data.getOperation(task['name'])['metadata']['state'] == 'SUCCEEDED', task
            team.stop()
            team.start()  # The image is still there after a restart.
            connect(team)
            assert [a['id'] for a in ee.data.listAssets(root + 'farm')['assets']] == [root + 'farm/field']
            image = ee.Image(root + 'farm/field')
            index = image.normalizedDifference(['NIR', 'RED'])
            valid = [(n, r) for n, r in zip(NIR, RED) if n != NODATA]
            want = [(n - r) / (n + r) for n, r in valid]
            got = index.reduceRegion(ee.Reducer.mean()).getInfo()['nd']
            assert abs(got - sum(want) / len(want)) < 1e-6, got
            left = ee.Geometry.Rectangle([500000, 3999960, 500030, 4000000], 'EPSG:32654', False)
            inside = [n for i, n in enumerate(NIR) if i % WIDTH < 3 and n != NODATA]
            for name, value in (('sum', sum(inside)), ('min', min(inside)), ('max', max(inside)), ('count', len(inside))):
                got = image.select('NIR').reduceRegion(getattr(ee.Reducer, name)(), left, 10).getInfo()
                assert got == {'NIR': value}, (name, got, value)
            array = ee.data.computePixels({'expression': index, 'fileFormat': 'NPY'})
            pixels = struct.unpack(f'<{WIDTH * HEIGHT}f', array[-4 * WIDTH * HEIGHT:])
            for n, r, pixel in zip(NIR, RED, pixels):
                assert abs(pixel - (0 if n == NODATA else (n - r) / (n + r))) < 1e-6, (n, r, pixel)
            refused(lambda: ee.Image('LANDSAT/LC08/C02/T1/LC08_044034_20140318').reduceRegion(ee.Reducer.mean()).getInfo(), 'not found')
            refused(lambda: ee.data.deleteAsset(root + 'farm'), 'not empty')
            ee.data.deleteAsset(root + 'farm/field')
            ee.data.deleteAsset(root + 'farm')
            assert ee.data.listAssets(root)['assets'] == []
        finally:
            team.stop()
    print('Earth Engine: import, restart, statistics, pixels, refusals and cleanup passed with earthengine-api', VERSION)


if __name__ == '__main__':
    run()
