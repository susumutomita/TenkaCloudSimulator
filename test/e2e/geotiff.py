"""A small GeoTIFF for the Earth Engine checks, with pixels whose statistics they compute themselves."""
import struct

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
