"""The standard http package. Only http.client is replaced: see client.py."""
_STANDARD = '/python/lib/python3.12/http'
__path__.append(_STANDARD)
with open(_STANDARD + '/__init__.py', encoding='utf-8') as _source:
    exec(compile(_source.read(), _source.name, 'exec'), globals())
