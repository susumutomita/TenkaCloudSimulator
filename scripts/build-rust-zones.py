"""Writes the time zones of the Rust simulator from the zoneinfo.zip of Go.

The data is the tz database of IANA, which is in the public domain. Run it from
the root of the repository, with the path of lib/time/zoneinfo.zip, when Go has
a new one.

The file is one deflate stream. Each record is the names of a zone with line
ends between them, a zero, the length of its data with two bytes, and the data:
the part of the TZif file for times of 64 bits, from its counts on.
"""
import struct
import sys
import zipfile
import zlib

TARGET = 'rust/crates/gcp/src/workflows/language/zones.deflate'


def body(data):
    """The second part of a TZif file, after its magic and version."""
    assert data[:4] == b'TZif' and data[4:5] in b'23', 'not a TZif file with times of 64 bits'
    utc, standard, leap, times, zones, letters = struct.unpack('>6I', data[20:44])
    first = times * 5 + zones * 6 + letters + leap * 8 + standard + utc
    return data[44 + first + 20:]


def main(source):
    zones = {}
    with zipfile.ZipFile(source) as archive:
        for name in sorted(archive.namelist()):
            if not name.endswith('/'):
                zones.setdefault(body(archive.read(name)), []).append(name)
    records = b''.join(
        '\n'.join(names).encode() + b'\0' + struct.pack('>H', len(data)) + data
        for data, names in zones.items()
    )
    packer = zlib.compressobj(9, zlib.DEFLATED, -15)
    with open(TARGET, 'wb') as file:
        file.write(packer.compress(records) + packer.flush())


main(sys.argv[1])
