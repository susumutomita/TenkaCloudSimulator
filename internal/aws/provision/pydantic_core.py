"""Pure-Python stand-in for the native `pydantic_core._pydantic_core` module (subset).

The Python runtime of the AWS Emulator's Lambda cannot load native modules. Tenka puts this file into
a layer in place of the native module (docs/aws-service-routing.md). It raises NotImplementedError for
what it does not implement. test/lambda/test_pydantic_core.py compares it with the native module.

Names, behavior and error messages follow pydantic-core, which has this license:

The MIT License (MIT)

Copyright (c) 2022 Samuel Colvin

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
"""

import builtins
import collections
import collections.abc as abc
import contextlib
import copy
import dataclasses
import datetime
import decimal
import enum
import fractions
import functools
import math
import os
import pathlib
import re
import sys
import types
import unicodedata
import uuid
import warnings as _warnings
from json import JSONDecodeError, loads as _json_loads
from json.encoder import encode_basestring, encode_basestring_ascii

from typing_extensions import final

__version__ = "2.50.5"
build_profile = 'pure-python'
build_info = 'pure-python'
_recursion_limit = 255


class _Unsupported(NotImplementedError):
    """Raised for what this module does not implement. No schema turns it into a default value."""


def _unsupported(what):
    raise _Unsupported(f'pure pydantic_core does not implement {what}')


# ---------------------------------------------------------------- error messages

_TEMPLATES = dict(line.split('|', 1) for line in """\
no_such_attribute|Object has no attribute '{attribute}'
json_invalid|Invalid JSON: {error}
json_type|JSON input should be string, bytes or bytearray
needs_python_object|Cannot check `{method_name}` when validating from json, use a JsonOrPython validator instead
recursion_loop|Recursion error - cyclic reference detected
recursion_depth_exceeded|Recursion error - maximum validation depth exceeded
missing|Field required
frozen_field|Field is frozen
frozen_instance|Instance is frozen
extra_forbidden|Extra inputs are not permitted
invalid_key|Keys should be strings
get_attribute_error|Error extracting attribute: {error}
model_type|Input should be a valid dictionary or instance of {class_name}
model_attributes_type|Input should be a valid dictionary or object to extract fields from
dataclass_type|Input should be a dictionary or an instance of {class_name}
dataclass_exact_type|Input should be an instance of {class_name}
named_tuple_type|Input should be a tuple, list, dictionary or an instance of {class_name}
default_factory_not_called|The default factory uses validated data, but at least one validation error occurred
none_required|Input should be None
greater_than|Input should be greater than {gt}
greater_than_equal|Input should be greater than or equal to {ge}
less_than|Input should be less than {lt}
less_than_equal|Input should be less than or equal to {le}
multiple_of|Input should be a multiple of {multiple_of}
finite_number|Input should be a finite number
too_short|{field_type} should have at least {min_length} item{expected_plural} after validation, not {actual_length}
too_long|{field_type} should have at most {max_length} item{expected_plural} after validation, not {actual_length}
iterable_type|Input should be iterable
iteration_error|Error iterating over object, error: {error}
string_type|Input should be a valid string
string_unicode|Input should be a valid string, unable to parse raw data as a unicode string
string_too_short|String should have at least {min_length} character{expected_plural}
string_too_long|String should have at most {max_length} character{expected_plural}
string_pattern_mismatch|String should match pattern '{pattern}'
string_not_ascii|String should contain only ASCII characters
enum|Input should be {expected}
dict_type|Input should be a valid dictionary
frozen_dict_type|Input should be a valid frozendict
ordered_dict_type|Input should be a valid OrderedDict
counter_type|Input should be a valid Counter
mapping_type|Input should be a valid mapping, error: {error}
list_type|Input should be a valid list
deque_type|Input should be a valid deque
tuple_type|Input should be a valid tuple
set_type|Input should be a valid set
set_item_not_hashable|Set items should be hashable
bool_type|Input should be a valid boolean
bool_parsing|Input should be a valid boolean, unable to interpret input
int_type|Input should be a valid integer
int_parsing|Input should be a valid integer, unable to parse string as an integer
int_parsing_size|Unable to parse input string as an integer, exceeded maximum size
int_from_float|Input should be a valid integer, got a number with a fractional part
float_type|Input should be a valid number
float_parsing|Input should be a valid number, unable to parse string as a number
bytes_type|Input should be a valid bytes
bytes_too_short|Data should have at least {min_length} byte{expected_plural}
bytes_too_long|Data should have at most {max_length} byte{expected_plural}
bytes_invalid_encoding|Data should be valid {encoding}: {encoding_error}
value_error|Value error, {error}
assertion_error|Assertion failed, {error}
literal_error|Input should be {expected}
missing_sentinel_error|Input should be the 'MISSING' sentinel
ellipsis_error|Input should be the 'Ellipsis' literal
date_type|Input should be a valid date
date_parsing|Input should be a valid date in the format YYYY-MM-DD, {error}
date_from_datetime_parsing|Input should be a valid date or datetime, {error}
date_from_datetime_inexact|Datetimes provided to dates should have zero time - e.g. be exact dates
date_past|Date should be in the past
date_future|Date should be in the future
time_type|Input should be a valid time
time_parsing|Input should be in a valid time format, {error}
datetime_type|Input should be a valid datetime
datetime_parsing|Input should be a valid datetime, {error}
datetime_object_invalid|Invalid datetime object, got {error}
datetime_from_date_parsing|Input should be a valid datetime or date, {error}
datetime_past|Input should be in the past
datetime_future|Input should be in the future
timezone_naive|Input should not have timezone info
timezone_aware|Input should have timezone info
timezone_offset|Timezone offset of {tz_expected} required, got {tz_actual}
time_delta_type|Input should be a valid timedelta
time_delta_parsing|Input should be a valid timedelta, {error}
frozen_set_type|Input should be a valid frozenset
is_instance_of|Input should be an instance of {class}
is_subclass_of|Input should be a subclass of {class}
callable_type|Input should be callable
union_tag_invalid|Input tag '{tag}' found using {discriminator} does not match any of the expected tags: {expected_tags}
union_tag_not_found|Unable to extract tag using discriminator {discriminator}
arguments_type|Arguments must be a tuple, list or a dictionary
missing_argument|Missing required argument
unexpected_keyword_argument|Unexpected keyword argument
missing_keyword_only_argument|Missing required keyword only argument
unexpected_positional_argument|Unexpected positional argument
missing_positional_only_argument|Missing required positional only argument
multiple_argument_values|Got multiple values for argument
url_type|URL input should be a string or URL
url_parsing|Input should be a valid URL, {error}
url_syntax_violation|Input violated strict URL syntax rules, {error}
url_too_long|URL should have at most {max_length} character{expected_plural}
url_scheme|URL scheme should be {expected_schemes}
uuid_type|UUID input should be a string, bytes or UUID object
uuid_parsing|Input should be a valid UUID, {error}
uuid_version|UUID version {expected_version} expected
decimal_type|Decimal input should be an integer, float, string or Decimal object
decimal_parsing|Input should be a valid decimal
decimal_max_digits|Decimal input should have no more than {max_digits} digit{expected_plural} in total
decimal_max_places|Decimal input should have no more than {decimal_places} decimal place{expected_plural}
decimal_whole_digits|Decimal input should have no more than {whole_digits} digit{expected_plural} before the decimal point
fraction_type|Fraction input should be an integer, float, string or Fraction object
fraction_parsing|Input is not a valid fraction
complex_type|Input should be a valid python complex object, a number, or a valid complex string following the rules at https://docs.python.org/3/library/functions.html#complex
complex_str_parsing|Input should be a valid complex string following the rules at https://docs.python.org/3/library/functions.html#complex""".split('\n'))

_JSON_TEMPLATES = {
    'model_type': 'Input should be an object', 'model_attributes_type': 'Input should be an object',
    'dataclass_type': 'Input should be an object', 'dict_type': 'Input should be an object',
    'none_required': 'Input should be null', 'list_type': 'Input should be a valid array',
    'tuple_type': 'Input should be a valid array', 'set_type': 'Input should be a valid array',
    'frozen_set_type': 'Input should be a valid array',
}

_PLURAL_KEYS = ('min_length', 'max_length', 'max_digits', 'decimal_places', 'whole_digits')


def _format(template, context):
    for key, value in (context or {}).items():
        if isinstance(value, float) and value.is_integer() and abs(value) < 1e16:
            value = int(value)
        if value is None and key == 'actual_length':
            value = 'more'
        template = template.replace('{%s}' % key, str(value))
    if '{expected_plural}' in template:
        count = next((context[k] for k in _PLURAL_KEYS if k in (context or {})), 0)
        template = template.replace('{expected_plural}', '' if count == 1 else 's')
    return template


# ---------------------------------------------------------------- public exceptions

class SchemaError(Exception):
    def error_count(self):
        return 0

    def errors(self):
        return []


class PydanticCustomError(ValueError):
    def __init__(self, error_type, message_template, context=None):
        super().__init__(error_type, message_template, context)
        self.type, self.message_template, self.context = error_type, message_template, context

    def message(self):
        return _format(self.message_template, self.context)

    def __str__(self):
        return self.message()

    def __repr__(self):
        suffix = f', context={self.context!r}' if self.context else ''
        return f'{self.message()} [type={self.type}{suffix}]'


class PydanticKnownError(ValueError):
    def __init__(self, error_type, context=None):
        super().__init__(error_type, context)
        if error_type not in _TEMPLATES:
            raise KeyError(f"Invalid error type: '{error_type}'")
        for key in re.findall(r'\{(\w+)\}', _TEMPLATES[error_type]):
            if key != 'expected_plural' and key not in (context or {}):
                raise TypeError(f"{error_type}: '{key}' required in context")
        self.type, self.context = error_type, context
        self.message_template = _TEMPLATES[error_type]

    message = PydanticCustomError.message
    __str__ = PydanticCustomError.__str__
    __repr__ = PydanticCustomError.__repr__


class PydanticOmit(Exception):
    pass


class PydanticUseDefault(Exception):
    pass


class PydanticSerializationError(ValueError):
    pass


class PydanticSerializationUnexpectedValue(ValueError):
    def __init__(self, message=None, field_name=None, field_type=None, input_value=None, /):
        super().__init__(message, field_name, field_type, input_value)
        self.has_input = input_value is not None

    def __str__(self):
        message, field_name, field_type, value = self.args
        text = message or ''
        if field_type:
            text += f'{": " if text else ""}Expected `{field_type}`'
            if self.has_input:
                text += ' - serialized value may not be as expected'
        if self.has_input:
            where = f"field_name='{field_name}', " if field_name is not None else ''
            text += f' [{where}input_value={_short_repr(value)}, input_type={type(value).__name__}]'
        return text or 'Unexpected Value'


class _Line:
    __slots__ = ('type', 'loc', 'input', 'context', 'template', 'custom')

    def __init__(self, type_, input_, context=None, loc=(), template=None, custom=False):
        self.type, self.input, self.context, self.loc = type_, input_, context, loc
        self.template, self.custom = template, custom

    def message(self, input_type):
        template = self.template
        if template is None:
            template = (input_type == 'json' and _JSON_TEMPLATES.get(self.type)) or _TEMPLATES[self.type]
        return _format(template, self.context)


class _Fail(Exception):
    def __init__(self, lines):
        self.lines = lines


def _fail(type_, input_, context=None):
    raise _Fail([_Line(type_, input_, context)])


def _prefix(lines, *loc):
    for line in lines:
        line.loc = loc + line.loc
    return lines


def _short_repr(value):
    try:
        text = repr(value)
    except Exception:
        return f'<unprintable {type(value).__name__} object>'
    raw = text.encode('utf-8', 'surrogatepass')
    if len(raw) <= 50:
        return text
    head, tail = 25, len(raw) - 24
    while raw[head] & 0xC0 == 0x80:
        head -= 1
    while raw[tail] & 0xC0 == 0x80:
        tail += 1
    return (raw[:head] + b'...' + raw[tail:]).decode('utf-8', 'surrogatepass')


def _error_url(type_):
    version = getattr(sys.modules.get('pydantic.version'), 'version_short', None)
    return f'https://errors.pydantic.dev/{version() if version else "latest"}/v/{type_}'


class ValidationError(ValueError):
    def __init__(self, title, lines, input_type='python', hide_input=False):
        super().__init__()
        self.title, self._lines = title, lines
        self._input_type, self._hide_input = input_type, hide_input

    @classmethod
    def from_exception_data(cls, title, line_errors, input_type='python', hide_input=False):
        lines = []
        for item in line_errors:
            kind, context = item['type'], item.get('ctx')
            loc = tuple(item.get('loc', ()))
            if isinstance(kind, PydanticCustomError):
                lines.append(_Line(kind.type, item.get('input'), kind.context, loc, kind.message_template, True))
            else:
                PydanticKnownError(kind, context)
                lines.append(_Line(kind, item.get('input'), context, loc))
        return cls(title, lines, input_type, hide_input)

    def __reduce__(self):
        return ValidationError, (self.title, self._lines, self._input_type, self._hide_input)

    def error_count(self):
        return len(self._lines)

    def errors(self, *, include_url=True, include_context=True, include_input=True):
        result = []
        for line in self._lines:
            item = {'type': line.type, 'loc': line.loc, 'msg': line.message(self._input_type)}
            if include_input:
                item['input'] = line.input
            if include_context and line.context:
                item['ctx'] = dict(line.context)
            if include_url and not line.custom:
                item['url'] = _error_url(line.type)
            result.append(item)
        return result

    def json(self, *, indent=None, include_url=True, include_context=True, include_input=True):
        errors = self.errors(include_url=include_url, include_context=include_context, include_input=include_input)
        for item in errors:
            if 'input' in item:
                item['input'] = _without_cycles(item['input'], set())
        for item, line in zip(errors, self._lines):
            if include_url and line.custom:
                item['url'] = _error_url(line.type)
            if 'ctx' in item:
                item['ctx'] = {k: str(v) if isinstance(v, Exception) else v for k, v in item['ctx'].items()}
        try:
            return to_json(errors, indent=indent, serialize_unknown=True).decode()
        except PydanticSerializationError as exc:
            raise ValueError(str(exc)) from None

    def __str__(self):
        count = len(self._lines)
        out = [f'{count} validation error{"" if count == 1 else "s"} for {self.title}']
        for line in self._lines:
            if line.loc:
                out.append('.'.join(f'`{p}`' if isinstance(p, str) and '.' in p else str(p) for p in line.loc))
            text = f'  {line.message(self._input_type)} [type={line.type}'
            if not self._hide_input and line.input is not PydanticUndefined:
                text += f', input_value={_short_repr(line.input)}, input_type={type(line.input).__qualname__}'
            out.append(text + ']')
            if not line.custom and not os.environ.get('PYDANTIC_ERRORS_OMIT_URL'):
                out.append(f'    For further information visit {_error_url(line.type)}')
        return '\n'.join(out)

    __repr__ = __str__


def _without_cycles(value, seen):
    if not isinstance(value, (dict, list, tuple)):
        return value
    if id(value) in seen:
        return '...'
    seen = seen | {id(value)}
    if isinstance(value, dict):
        return {k: _without_cycles(v, seen) for k, v in value.items()}
    return [_without_cycles(v, seen) for v in value]


# ---------------------------------------------------------------- small public types

class PydanticUndefinedType:
    def __repr__(self):
        return 'PydanticUndefined'

    def __copy__(self):
        return self

    def __deepcopy__(self, memo):
        return self

    def __reduce__(self):
        return 'PydanticUndefined'


PydanticUndefined = PydanticUndefinedType()


class ArgsKwargs:
    __slots__ = 'args', 'kwargs'  # Like the native classes, these values have no `__dict__` to serialize.

    def __init__(self, args, kwargs=None):
        self.args, self.kwargs = args, kwargs or None

    def __eq__(self, other):
        if not isinstance(other, ArgsKwargs):
            return NotImplemented
        return self.args == other.args and self.kwargs == other.kwargs

    def __repr__(self):
        suffix = f', {self.kwargs!r}' if self.kwargs else ''
        return f'ArgsKwargs({self.args!r}{suffix})'


@final
class Some:
    __slots__ = __match_args__ = ('value',)

    def __init__(self, value):
        self.value = value

    def __repr__(self):
        return f'Some({self.value!r})'

    def __class_getitem__(cls, item):
        return cls


class TzInfo(datetime.tzinfo):
    __slots__ = ('_seconds',)

    def __init__(self, seconds=0.0):
        if abs(seconds) >= 86400:
            raise ValueError(f'TzInfo offset must be strictly between -86400 and 86400 (24 hours) seconds, got {int(seconds)}')
        self._seconds = int(seconds)

    def utcoffset(self, dt):
        return datetime.timedelta(seconds=self._seconds)

    def dst(self, dt):
        return None

    def tzname(self, dt):
        if not self._seconds:
            return 'UTC'
        minutes, seconds = divmod(abs(self._seconds), 60)
        sign = '-' if self._seconds < 0 else '+'
        text = f'{sign}{minutes // 60:02}:{minutes % 60:02}'
        return f'{text}:{seconds:02}' if seconds else text

    def __repr__(self):
        return f'TzInfo({self._seconds})'

    __str__ = lambda self: self.tzname(None)

    def __eq__(self, other):
        if not isinstance(other, datetime.tzinfo):
            return NotImplemented
        return other.utcoffset(None) == self.utcoffset(None)

    def __hash__(self):
        return hash(self.utcoffset(None))

    def __deepcopy__(self, memo):
        return TzInfo(self._seconds)

    def __reduce__(self):
        return TzInfo, (self._seconds,)


_DEFAULT_PORTS = {'http': 80, 'https': 443, 'ws': 80, 'wss': 443, 'ftp': 21}
_URL_SAFE = re.compile(r"[A-Za-z0-9\-._~:/?#\[\]@!$&()*+,;=% ]*")


def _url_error(reason):
    raise ValueError(reason)


def _parse_url(text, preserve_empty_path=False):
    """Covers plain ASCII URLs; anything needing WHATWG edge-case handling is refused."""
    text = text.strip(''.join(map(chr, range(33))))
    if not text:
        _url_error('input is empty')
    match = re.match(r'([A-Za-z][A-Za-z0-9+.\-]*):(.*)\Z', text, re.S)
    if not match:
        _url_error('relative URL without a base')
    scheme, rest = match[1].lower(), match[2]
    if scheme == 'file' or not _URL_SAFE.fullmatch(rest):
        _unsupported(f'parsing of the URL {text!r}')
    parts = dict(scheme=scheme, username=None, password=None, host=None, port=None, query=None, fragment=None)
    rest, mark, fragment = rest.partition('#')
    parts['fragment'] = fragment.replace(' ', '%20') if mark else None
    rest, mark, query = rest.partition('?')
    parts['query'] = query.replace(' ', '%20') if mark else None
    authority = None
    if scheme in _DEFAULT_PORTS:
        authority, slash, path = rest.lstrip('/').partition('/')
        path = slash + path
    elif rest.startswith('//'):
        _unsupported(f'parsing of the URL {text!r}')
    else:
        path = rest
    if authority is not None:
        userinfo, at, hostport = authority.rpartition('@')
        if at:
            user, colon, password = userinfo.partition(':')
            if not re.fullmatch(r'[A-Za-z0-9\-._~!$&()*+,%]*', user + password):
                _unsupported(f'parsing of the URL {text!r}')
            parts['username'], parts['password'] = user or None, password if colon else None
        host, colon, port = hostport.partition(':')
        if not host:
            _url_error('empty host')
        labels = host.rstrip('.').split('.')
        if not re.fullmatch(r'[A-Za-z0-9\-._]+', host) or (
            labels[-1].isdigit() and not re.fullmatch(r'((25[0-5]|2[0-4]\d|1?\d?\d)\.){3}(25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)', host)
        ) or host.lower().startswith('xn--'):
            _unsupported(f'parsing of the URL {text!r}')
        parts['host'] = host.lower()
        if port:
            if not port.isdigit() or int(port) > 65535:
                _url_error('invalid port number')
            parts['port'] = int(port)
        segments = []
        raw = path.replace(' ', '%20').split('/')[1:]
        for index, segment in enumerate(raw):
            dots = segment.lower().replace('%2e', '.')
            if dots == '..' and segments:
                segments.pop()
            if dots not in ('.', '..'):
                segments.append(segment)
            elif index == len(raw) - 1:
                segments.append('')
        path = '/' + '/'.join(segments)
    parts['path'] = path
    out = scheme + ':'
    if authority is not None:
        out += '//'
        if parts['username'] or parts['password']:
            password = f':{parts["password"]}' if parts['password'] else ''
            out += f'{parts["username"] or ""}{password}@'
        out += parts['host']
        if parts['port'] is not None and parts['port'] != _DEFAULT_PORTS[scheme]:
            out += f':{parts["port"]}'
        else:
            parts['port'] = _DEFAULT_PORTS[scheme]
        if not (preserve_empty_path and not rest.lstrip('/').count('/') and path == '/'):
            out += path
        else:
            parts['path'] = None
    else:
        out += path
    if parts['query'] is not None:
        out += '?' + parts['query']
    if parts['fragment'] is not None:
        out += '#' + parts['fragment']
    return out, parts


class Url:
    __slots__ = '_text', '_parts'

    def __init__(self, url, _preserve_empty_path=False):
        try:
            self._text, self._parts = _parse_url(url, _preserve_empty_path)
        except ValueError as exc:
            raise ValidationError('Url', [_Line('url_parsing', url, {'error': str(exc)})]) from None

    scheme = property(lambda self: self._parts['scheme'])
    username = property(lambda self: self._parts['username'])
    password = property(lambda self: self._parts['password'])
    host = property(lambda self: self._parts['host'])
    unicode_host = lambda self: self.host
    port = property(lambda self: self._parts['port'])
    path = property(lambda self: self._parts['path'] or None)
    query = property(lambda self: self._parts['query'])
    fragment = property(lambda self: self._parts['fragment'])

    def query_params(self):
        from urllib.parse import parse_qsl

        return parse_qsl(self.query or '', keep_blank_values=True)

    def unicode_string(self):
        return self._text

    __str__ = unicode_string

    def __repr__(self):
        return f'Url({self._text!r})'

    def __eq__(self, other):
        return self._text == other._text if isinstance(other, Url) else NotImplemented

    def __lt__(self, other):
        return self._text < other._text if isinstance(other, Url) else NotImplemented

    def __le__(self, other):
        return self._text <= other._text if isinstance(other, Url) else NotImplemented

    def __hash__(self):
        return hash(self._text)

    def __bool__(self):
        return True

    def __deepcopy__(self, memo):
        return self

    def __reduce__(self):
        return Url, (self._text,)

    @classmethod
    def build(cls, **kwargs):
        _unsupported('Url.build')


class MultiHostUrl:
    def __init__(self, url):
        _unsupported('MultiHostUrl')

    @classmethod
    def build(cls, **kwargs):
        _unsupported('MultiHostUrl.build')


# ---------------------------------------------------------------- JSON

_NUMBER = re.compile(rb'-?(0|[1-9][0-9]*)(\.[0-9]+)?([eE][+-]?[0-9]+)?')


class _JsonScanner:
    """Run only on input that failed to parse, to report the same message and position as the native parser."""

    def __init__(self, data, allow_inf_nan):
        self.data, self.pos, self.allow_inf_nan = data, 0, allow_inf_nan

    def error(self, message, pos=None):
        pos = self.pos if pos is None else pos
        end = min(pos + 1, len(self.data))
        line = self.data.count(b'\n', 0, end) + 1
        column = end - self.data.rfind(b'\n', 0, end) - 1
        raise ValueError(f'{message} at line {line} column {column}')

    def peek(self):
        while self.pos < len(self.data) and self.data[self.pos] in b' \t\r\n':
            self.pos += 1
        return self.data[self.pos:self.pos + 1]

    def document(self):
        self.value()
        if self.peek():
            self.error('trailing characters')

    def value(self):
        char = self.peek()
        if not char:
            self.error('EOF while parsing a value')
        if char == b'"':
            return self.string()
        if char == b'{':
            return self.container(b'}', 'an object')
        if char == b'[':
            return self.container(b']', 'a list')
        for word in (b'true', b'false', b'null') + ((b'NaN', b'Infinity', b'-Infinity') if self.allow_inf_nan else ()):
            if word[:1] == char and not (char == b'-' and self.data[self.pos + 1:self.pos + 2] != b'I'):
                return self.word(word)
        if char in b'-0123456789':
            return self.number()
        self.error('expected value')

    def word(self, word):
        for expected in word:
            if self.pos >= len(self.data):
                self.error('EOF while parsing a value')
            if self.data[self.pos] != expected:
                self.error('expected ident')
            self.pos += 1

    def number(self):
        match = _NUMBER.match(self.data, self.pos)
        end = match.end() if match else self.pos + 1
        rest = self.data[end:end + 2]
        if not match or rest[:1] in (b'.', b'e', b'E'):
            tail = end if not match else end + 1
            if match and rest[:1] in (b'e', b'E') and rest[1:2] in (b'+', b'-'):
                tail += 1
            if tail >= len(self.data):
                self.error('EOF while parsing a value', len(self.data))
            self.error('invalid number', tail)
        if match[1] == b'0' and rest[:1].isdigit():
            self.error('invalid number', end)
        self.pos = end

    def hex4(self):
        digits = self.data[self.pos:self.pos + 4]
        if len(digits) < 4:
            self.error('EOF while parsing a string', len(self.data))
        if not re.fullmatch(rb'[0-9a-fA-F]{4}', digits):
            self.error('invalid escape', self.pos + next(i for i, b in enumerate(digits) if b not in b'0123456789abcdefABCDEF'))
        self.pos += 4
        return int(digits, 16)

    def string(self):
        self.pos += 1
        start = self.pos
        while True:
            if self.pos >= len(self.data):
                self.error('EOF while parsing a string')
            char = self.data[self.pos]
            if char < 0x20:
                self.error('control character (\\u0000-\\u001F) found while parsing a string')
            self.pos += 1
            if char == 0x22:
                break
            if char == 0x5C:
                self.escape()
        try:
            self.data[start:self.pos - 1].decode()
        except UnicodeDecodeError as exc:
            self.error('invalid unicode code point', start + exc.start)

    def escape(self):
        if self.pos >= len(self.data):
            self.error('EOF while parsing a string')
        char = self.data[self.pos:self.pos + 1]
        self.pos += 1
        if char not in b'"\\/bfnrtu':
            self.error('invalid escape', self.pos - 1)
        if char != b'u':
            return
        code = self.hex4()
        if 0xDC00 <= code <= 0xDFFF:
            self.error('lone leading surrogate in hex escape', self.pos - 1)
        if 0xD800 <= code <= 0xDBFF:
            if self.data[self.pos:self.pos + 2] != b'\\u':
                self.error('unexpected end of hex escape')
            self.pos += 2
            if not 0xDC00 <= self.hex4() <= 0xDFFF:
                self.error('lone leading surrogate in hex escape', self.pos - 1)

    def container(self, close, name):
        self.pos += 1
        first = True
        while True:
            char = self.peek()
            if not char:
                self.error(f'EOF while parsing {name}' if first else 'EOF while parsing a value')
            if char == close:
                if not first:
                    self.error('trailing comma')
                break
            if close == b'}':
                if char != b'"':
                    self.error('key must be a string')
                self.string()
                if self.peek() != b':':
                    self.error('expected `:`' if self.peek() else f'EOF while parsing {name}')
                self.pos += 1
            self.value()
            char = self.peek()
            if char == close:
                break
            if not char:
                self.error(f'EOF while parsing {name}')
            if char != b',':
                self.error(f'expected `,` or `{close.decode()}`')
            self.pos += 1
            first = False
        self.pos += 1


def from_json(data, *, allow_inf_nan=True, cache_strings=True, allow_partial=False):
    if allow_partial not in (False, 'off'):
        _unsupported('allow_partial')
    return _from_json(data, None, allow_inf_nan)


def _from_json(data, collect, allow_inf_nan=True):
    if isinstance(data, str):
        raw = data.encode('utf-8', 'surrogatepass')
    elif isinstance(data, (bytes, bytearray)):
        raw = bytes(data)
    else:
        raise TypeError('input must be str, bytes or bytearray')

    def constant(name):
        if not allow_inf_nan:
            raise ValueError(name)
        return float(name)

    try:
        if b'\\ud' in raw or b'\\uD' in raw:
            _JsonScanner(raw, allow_inf_nan).document()
        if raw.startswith(b'\xef\xbb\xbf'):
            raise ValueError('BOM')
        return _json_loads(raw.decode(), parse_constant=constant, object_pairs_hook=collect)
    except (JSONDecodeError, UnicodeDecodeError, ValueError, RecursionError):
        _JsonScanner(raw, allow_inf_nan).document()
        raise


def _float_text(value, inf_nan):
    if not math.isfinite(value):
        if inf_nan == 'null':
            return 'null'
        name = 'NaN' if value != value else ('Infinity' if value > 0 else '-Infinity')
        return f'"{name}"' if inf_nan == 'strings' else name
    text = float.__repr__(value)
    if 'e' not in text:
        return text
    mantissa, _, exponent = text.partition('e')
    exponent = int(exponent)
    if exponent == -5:
        sign = '-' if mantissa.startswith('-') else ''
        return f'{sign}0.0000{mantissa.lstrip("-").replace(".", "")}'
    return f'{mantissa}e{exponent:+d}'


def _write_json(value, out, indent, level, quote, inf_nan):
    if value is None:
        out.append('null')
    elif value is True or value is False:
        out.append('true' if value else 'false')
    elif isinstance(value, str):
        out.append(quote(value))
    elif isinstance(value, int):
        out.append(int.__repr__(value))
    elif isinstance(value, float):
        out.append(_float_text(value, inf_nan))
    else:
        is_dict = isinstance(value, dict)
        out.append('{' if is_dict else '[')
        pad = '' if indent is None else '\n' + ' ' * indent * (level + 1)
        for index, item in enumerate(value.items() if is_dict else value):
            out.append((',' if index else '') + pad)
            if is_dict:
                out.append(quote(item[0]) + (':' if indent is None else ': '))
                item = item[1]
            _write_json(item, out, indent, level + 1, quote, inf_nan)
        if value and indent is not None:
            out.append('\n' + ' ' * indent * level)
        out.append('}' if is_dict else ']')


def _quote_ascii(text):
    text.encode()
    return '"%s"' % '\x7f'.join(encode_basestring_ascii(part)[1:-1] for part in text.split('\x7f'))


def _encode_json(value, indent, ensure_ascii, inf_nan):
    out = []
    try:
        _write_json(value, out, indent, 0, _quote_ascii if ensure_ascii else encode_basestring, inf_nan)
        return ''.join(out).encode()
    except UnicodeEncodeError as exc:
        position = exc.start if ensure_ascii else exc.start - exc.object.rfind('"', 0, exc.start) - 1
        raise PydanticSerializationError(
            f"Error serializing to JSON: UnicodeEncodeError: 'utf-8' codec can't encode character "
            f"{exc.object[exc.start]!r} in position {position}: {exc.reason}") from None


# ---------------------------------------------------------------- validation: state and helpers

_LAX, _STRICT, _EXACT = 0, 1, 2
_MISSING = object()


class _State:
    def __init__(self, strict=None, extra=None, from_attributes=None, context=None, self_instance=None,
                 by_alias=None, by_name=None, mode='python'):
        self.strict, self.extra, self.from_attributes = strict, extra, from_attributes
        self.context, self.self_instance, self.mode = context, self_instance, mode
        self.by_alias, self.by_name = by_alias, by_name
        self.exact, self.fields_count = None, None  # None outside of a smart union, where nobody asks
        self.data, self.field_name, self.field_error = None, None, False
        self.json = mode == 'json'  # whether the current value comes from JSON; one from a function does not
        self.json_key = False
        self.repeated = {}  # JSON objects that name a key twice: their id, the object and all entries
        self.seen = set()

    def floor(self, level):
        if self.exact is not None:
            self.exact = min(self.exact, level)

    def count_fields(self, count):
        self.fields_count = (self.fields_count or 0) + count

    def run_python(self, node, value):
        """Validates a value that a function or a default gave, also in JSON mode."""
        outer = self.json, self.json_key
        self.json = self.json_key = False
        try:
            return node.run(value, self)
        finally:
            self.json, self.json_key = outer

    @contextlib.contextmanager
    def fields_of(self, values):
        """Validators of the fields inside see the values so far, and whether an earlier field failed."""
        outer = self.data, self.field_name, self.field_error
        self.data, self.field_error = values, False
        try:
            yield
        finally:
            self.data, self.field_name, self.field_error = outer

    def is_strict(self, default):
        return default if self.strict is None else self.strict

    def entries(self, mapping):
        """The entries that the native module sees. It also validates those that a later equal key replaces."""
        return self.repeated[id(mapping)][1] if self.json and id(mapping) in self.repeated else mapping.items()

    def refuses_text(self, default):
        """Strict mode for a scalar. JSON has only text for its object keys, so a key is always converted."""
        return self.is_strict(default) and not self.json_key


class ValidationInfo:
    def __init__(self, config, state):
        self.config, self.context, self.mode = config or None, state.context, state.mode
        self.data, self.field_name = state.data, state.field_name

    def __repr__(self):
        return (f'ValidationInfo(config={self.config!r}, context={self.context!r}, '
                f'data={self.data!r}, field_name={self.field_name!r})')


class _Node:
    def __init__(self, name, run, **extra):
        self.name, self.run = name, run
        self.__dict__.update(extra)


_COMMON_KEYS = {'type', 'ref', 'metadata', 'serialization'}
_VALIDATORS = {}
_CONFIG_KEYS = {
    'title', 'strict', 'extra_fields_behavior', 'from_attributes', 'validate_by_alias', 'validate_by_name',
    'revalidate_instances', 'str_strip_whitespace', 'str_to_lower', 'str_to_upper', 'str_min_length',
    'str_max_length', 'validate_default', 'serialize_by_alias', 'ser_json_inf_nan', 'loc_by_alias',
    'cache_strings', 'hide_input_in_errors', 'use_enum_values', 'allow_inf_nan', 'regex_engine',
    'url_preserve_empty_path', 'typed_dict_total',
}
_CONFIG_DEFAULT_ONLY = {
    'ser_json_bytes': 'utf8', 'val_json_bytes': 'utf8', 'ser_json_timedelta': 'iso8601',
    'ser_json_temporal': 'iso8601', 'val_temporal_unit': 'infer', 'validation_error_cause': False,
    'coerce_numbers_to_str': False, 'polymorphic_serialization': False,
}


def _check_config(config):
    for key, value in (config or {}).items():
        if key not in _CONFIG_KEYS and (key not in _CONFIG_DEFAULT_ONLY or value != _CONFIG_DEFAULT_ONLY[key]):
            _unsupported(f'config setting {key!r}={value!r}')
    return config or {}


def _validator(kind, keys=''):
    def register(builder):
        _VALIDATORS[kind] = builder, _COMMON_KEYS | set(keys.split())
        return builder

    return register


class _Compiler:
    def __init__(self):
        self.definitions, self.built, self.building = {}, {}, set()

    def build(self, schema, config):
        kind = schema['type']
        if kind not in _VALIDATORS:
            _unsupported(f'validation of schema type {kind!r}')
        builder, allowed = _VALIDATORS[kind]
        unknown = schema.keys() - allowed
        if unknown:
            _unsupported(f'{sorted(unknown)} on schema type {kind!r}')
        ref = schema.get('ref')
        if ref is not None:
            self.definitions.setdefault(ref, (schema, config))
        return builder(self, schema, config)

    def resolve(self, ref):
        node = self.built.get(ref)
        if node is None:
            self.building.add(ref)
            try:
                node = self.built[ref] = self.build(*self.definitions[ref])
            finally:
                self.building.discard(ref)
        return node


def _leaf(convert):
    """A value that fails to convert leaves the exactness of the match so far alone."""
    @functools.wraps(convert)
    def run(v, st, *rest):
        exact = st.exact
        try:
            return convert(v, st, *rest)
        except _Fail:
            st.exact = exact
            raise

    return run


# ---------------------------------------------------------------- validation: scalars

@_validator('any')
def _any(c, s, config):
    def run(v, st):
        st.floor(_STRICT)
        return v

    return _Node('any', run)


@_validator('none')
def _none(c, s, config):
    def run(v, st):
        if v is not None:
            _fail('none_required', v)

    return _Node('none', run)


_INT_TEXT = re.compile(r'[+-]?[0-9]+(?:_[0-9]+)*(?:\.0+)?\Z')


def _int_from_text(text, original):
    text = text.strip()
    if len(text) > 4300:
        _fail('int_parsing_size', original)
    if not _INT_TEXT.match(text):
        _fail('int_parsing', original)
    return int(text.partition('.')[0])


def _int_from_number(number, original):
    if not math.isfinite(number):
        _fail('finite_number', original)
    if number != int(number):
        _fail('int_from_float', original)
    if isinstance(number, float) and not -2**63 <= number < 2**63:
        _fail('int_parsing_size', original)
    return int(number)


@_leaf
def _to_int(v, st, strict):
    if type(v) is int:
        return v
    if isinstance(v, int) and not isinstance(v, bool):
        st.floor(_STRICT)
        return int.__int__(v)
    if strict:
        _fail('int_type', v)
    st.floor(_LAX)
    if isinstance(v, bool):
        return int(v)
    if isinstance(v, float):
        return _int_from_number(v, v)
    if isinstance(v, str):
        return _int_from_text(v, v)
    if isinstance(v, bytes):
        try:
            return _int_from_text(v.decode(), v)
        except UnicodeDecodeError:
            _fail('int_parsing', v)
    if isinstance(v, (decimal.Decimal, fractions.Fraction)):
        if isinstance(v, decimal.Decimal) and not v.is_finite():
            _fail('finite_number', v)
        if v != int(v):
            _fail('int_from_float', v)
        return int(v)
    if isinstance(v, enum.Enum):
        # the native validator hands back a plain enum's value untouched
        return v.value
    _fail('int_type', v)


def _multiple(value, step):
    if isinstance(value, int) and isinstance(step, int):
        return value % step == 0
    if not math.isfinite(value):
        return True
    remainder = abs(math.fmod(value, step))
    tolerance = max(abs(value), abs(step)) * 1e-9
    return remainder <= tolerance or abs(remainder - abs(step)) <= tolerance


_BOUNDS = (
    ('multiple_of', 'multiple_of', _multiple),
    ('le', 'less_than_equal', lambda v, x: v <= x),
    ('lt', 'less_than', lambda v, x: v < x),
    ('ge', 'greater_than_equal', lambda v, x: v >= x),
    ('gt', 'greater_than', lambda v, x: v > x),
)


def _number(name, s, config, convert):
    cast = float if name == 'float' else (lambda x: x)
    bounds = [(key, error, test, cast(s[key])) for key, error, test in _BOUNDS if key in s]
    default_strict = s.get('strict', config.get('strict', False))
    finite = name == 'float' and not s.get('allow_inf_nan', config.get('allow_inf_nan', True))

    def run(v, st):
        out = convert(v, st, st.refuses_text(default_strict))
        if bounds and not isinstance(out, (int, float)):
            _fail('int_parsing_size', out)
        if finite and not math.isfinite(out):
            _fail('finite_number', v)
        for key, error, test, limit in bounds:
            if not test(out, limit):
                _fail(error, v, {key: limit})
        return out

    return _Node(f'constrained-{name}' if bounds else name, run)


@_validator('int', 'strict gt ge lt le multiple_of')
def _int(c, s, config):
    return _number('int', s, config, _to_int)


@_leaf
def _to_float(v, st, strict):
    if type(v) is float:
        return v
    if isinstance(v, float):
        st.floor(_STRICT)
        return float.__float__(v)
    if not isinstance(v, bool) and (hasattr(type(v), '__float__') or hasattr(type(v), '__index__')):
        st.floor(_STRICT)
        try:
            return float(v)
        except (OverflowError, ValueError, TypeError):
            _fail('float_type', v)
    if strict:
        _fail('float_type', v)
    st.floor(_LAX)
    if isinstance(v, bool):
        return float(v)
    if isinstance(v, (str, bytes)):
        try:
            text = (v if isinstance(v, str) else v.decode()).strip()
            if not text.isascii() or text[:1] == '_' or text[-1:] == '_' or '__' in text:
                raise ValueError
            return float(text.replace('_', ''))
        except ValueError:
            _fail('float_parsing', v)
    _fail('float_type', v)


@_validator('float', 'strict gt ge lt le multiple_of allow_inf_nan')
def _float(c, s, config):
    return _number('float', s, config, _to_float)


_TRUE = {'1', 'on', 't', 'true', 'y', 'yes'}
_FALSE = {'0', 'off', 'f', 'false', 'n', 'no'}


@_leaf
def _to_bool(v, st, strict):
    if type(v) is bool:
        return v
    if strict:
        _fail('bool_type', v)
    st.floor(_LAX)
    if isinstance(v, (str, bytes)):
        text = v.decode('utf-8', 'replace') if isinstance(v, bytes) else str.__str__(v)
        if text.lower() in _TRUE:
            return True
        if text.lower() in _FALSE:
            return False
        _fail('bool_parsing', v)
    if isinstance(v, (int, float, decimal.Decimal, fractions.Fraction)):
        if isinstance(v, decimal.Decimal) and not v.is_finite():
            _fail('bool_type', v)
        if v == 0 or v == 1:
            return bool(v)
        if v == v and abs(v) < 2**63 and v == int(v):
            _fail('bool_parsing', v)
    _fail('bool_type', v)


@_validator('bool', 'strict')
def _bool(c, s, config):
    default_strict = s.get('strict', config.get('strict', False))
    return _Node('bool', lambda v, st: _to_bool(v, st, st.refuses_text(default_strict)))


@_leaf
def _to_str(v, st, strict):
    if type(v) is str and not st.json:
        return v
    if isinstance(v, str):
        st.floor(_STRICT)  # JSON text may also stand for a date or a UUID, so it is not exact
        return str.__str__(v)
    if strict:
        _fail('string_type', v)
    st.floor(_LAX)
    if isinstance(v, (bytes, bytearray)):
        try:
            return v.decode()
        except UnicodeDecodeError:
            _fail('string_unicode', v)
    if isinstance(v, enum.Enum):
        return str(v.value)
    _fail('string_type', v)


_SPACES = r'\t-\r \x85\xa0\u1680\u2000-\u200a\u2028\u2029\u202f\u205f\u3000'
_ASCII_WORDS = '0-9A-Za-z_'
_POSIX_CLASSES = {
    'alnum': '0-9A-Za-z', 'alpha': 'A-Za-z', 'ascii': r'\x00-\x7f', 'blank': r'\t ', 'cntrl': r'\x00-\x1f\x7f',
    'digit': '0-9', 'graph': '!-~', 'lower': 'a-z', 'print': ' -~', 'punct': r'!-/:-@\[-`{-~', 'space': r'\t-\r ',
    'upper': 'A-Z', 'word': _ASCII_WORDS, 'xdigit': '0-9A-Fa-f',
}
_CONTROL_ESCAPES = {'a': '\a', 'f': '\f', 't': '\t', 'n': '\n', 'r': '\r', 'v': '\v'}
_DOTLESS = '\u0130\u0131'  # Python folds these two to `i`; the native engine does not.


@functools.lru_cache(None)
def _unicode_words():
    """The members of `\\w` in the native engine, which has marks and connectors but no fractions."""
    ranges, start = [], None
    for code in range(sys.maxunicode + 2):
        kind = unicodedata.category(chr(code)) if code <= sys.maxunicode else 'Cn'
        if (kind[0] in 'LM' or kind in ('Nl', 'Nd', 'Pc') or code in (0x200c, 0x200d) or 0x24b6 <= code <= 0x24e9
                or 0x1f130 <= code <= 0x1f149 or 0x1f150 <= code <= 0x1f169 or 0x1f170 <= code <= 0x1f189):
            start = code if start is None else start
        elif start is not None:
            ranges.append(f'\\U{start:08x}-\\U{code - 1:08x}')
            start = None
    return ''.join(ranges)


class _RustPattern:
    """Rewrites a pattern of the native engine for `re`. It refuses each form that it does not know, because
    the two engines disagree about many. The result only answers whether a text matches."""

    def __init__(self, pattern, words):
        self.text, self.words, self.at = pattern, words, 0
        self.source = self.alternatives(frozenset())
        if self.at < len(pattern):
            self.refuse()

    def refuse(self):
        _unsupported(f'the pattern {self.text!r} at position {self.at}')

    def peek(self, length=1):
        return self.text[self.at:self.at + length]

    def take(self, expression):
        found = re.compile(expression).match(self.text, self.at)
        if not found:
            self.refuse()
        self.at = found.end()
        return found

    def alternatives(self, flags):
        """The rest of a group. A flag that is set in it stays set for its later alternatives."""
        out = []
        while self.at < len(self.text) and self.peek() != ')':
            if self.peek() == '|':
                self.at += 1
                out.append('|')
            elif re.compile(r'\(\?[a-zA-Z-]+\)').match(self.text, self.at):
                flags = self.flags(self.take(r'\(\?([a-zA-Z-]+)\)')[1], flags)
            else:
                out.append(self.repeated(self.atom(flags)))
        return ''.join(out)

    def flags(self, names, flags):
        on, minus, off = names.partition('-')
        if not set(on + off) <= set('ims') or set(on) & set(off) or (minus and not off):
            self.refuse()
        return (flags | set(on)) - set(off)

    def repeated(self, atom):
        while self.peek() and self.peek() in '*+?{':
            if self.peek() == '{':
                found = self.take(r'\{(\d+)(,?)(\d*)\}')
                if found[3] and int(found[3]) < int(found[1]):
                    self.refuse()
                count = found[0]
            else:
                count = self.take('[*+?]')[0]
            self.take(r'\??')
            atom = f'(?:(?:{atom}){count})'
        return atom

    def atom(self, flags):
        char = self.peek()
        if char == '(':
            opening = self.take(r'\((?:\?(?:P?<[A-Za-z_][A-Za-z0-9_]*>|([a-zA-Z-]*):))?')
            inner = self.alternatives(self.flags(opening[1], flags) if opening[1] else flags)
            self.take(r'\)')
            return f'(?:{inner})'
        if char == '[':
            return self.char_class(flags)
        if char == '\\':
            return self.escape(flags)
        if char in '*+?{':
            self.refuse()
        self.at += 1
        if char == '^':
            return '(?m:^)' if 'm' in flags else r'\A'
        if char == '$':
            return '(?m:$)' if 'm' in flags else r'\Z'
        if char == '.':
            return r'[\s\S]' if 's' in flags else r'[^\n]'
        return self.members([(char, char)], [], [], False, flags)

    def escape(self, flags):
        if self.peek(2) in (r'\A', r'\z'):
            self.at += 2
            return r'\A' if self.text[self.at - 1] == 'A' else r'\Z'
        if self.peek(2) in (r'\b', r'\B') and self.peek(3)[2:] != '{':
            self.at += 2
            within, edge = f'[{self.words}]', '(?:(?<={0})(?!{0})|(?<!{0})(?={0}))'
            edge = edge.format(within)
            return edge if self.text[self.at - 1] == 'b' else f'(?!{edge})'
        ranges, inside, outside = [], [], []
        self.escaped(ranges, inside, outside)
        return self.members(ranges, inside, outside, False, flags)

    def escaped(self, ranges, inside, outside):
        """Reads an escape that stands for characters: one of them, or a class."""
        kind = self.peek(2)[1:]
        classes = {'d': r'\d', 's': _SPACES, 'w': self.words}
        if kind.lower() in classes:
            self.at += 2
            (inside if kind.islower() else outside).append(classes[kind.lower()])
            return
        ranges.append((self.one(), ) * 2)

    def one(self):
        """Reads one character, as it is or escaped."""
        if self.peek() != '\\':
            self.at += 1
            return self.text[self.at - 1]
        found = self.take(r'\\(?:([aftnrv])|x([0-9A-Fa-f]{2})|u([0-9A-Fa-f]{4})|U([0-9A-Fa-f]{8})'
                          r'|[xuU]\{([0-9A-Fa-f]{1,8})\}|([ -/:;=?@\[-`{-~]))')
        if found[1] or found[6]:
            return _CONTROL_ESCAPES[found[1]] if found[1] else found[6]
        code = int(found[2] or found[3] or found[4] or found[5], 16)
        if code > sys.maxunicode or 0xd800 <= code < 0xe000:
            self.refuse()
        return chr(code)

    def char_class(self, flags):
        negated = self.take(r'\[(\^?)')[1]
        ranges, posix, inside, outside = [], [], [], []
        while True:
            first = not (ranges or posix or inside or outside)
            if self.at >= len(self.text) or self.peek(2) in ('&&', '--', '~~'):
                self.refuse()
            if self.peek() == ']' and not first:
                self.at += 1
                return self.members(ranges, inside, outside, negated, flags, ''.join(posix))
            if self.peek() == '[':
                name = self.take(r'\[:(\^?)([a-z]+):\]')
                if name[2] not in _POSIX_CLASSES:
                    self.refuse()
                (outside if name[1] else posix).append(_POSIX_CLASSES[name[2]])
                if name[1] and 'i' in flags:
                    self.refuse()
                continue
            if self.peek() == '\\':
                known = len(ranges)
                self.escaped(ranges, inside, outside)
                if len(ranges) == known:
                    if self.peek() == '-' and self.peek(2) != '-]':
                        self.refuse()
                    continue
            else:
                char = self.one()
                ranges.append((char, char))
            if self.peek() == '-' and self.peek(2) not in ('-]', '--'):
                self.at += 1
                if self.peek() in ('', '['):
                    self.refuse()
                low, high = ranges.pop()[0], self.one()
                if low > high:
                    self.refuse()
                ranges.append((low, high))

    def members(self, ranges, inside, outside, negated, flags, posix=''):
        """One character that is in a range or a class. Only ranges and POSIX classes depend on the case."""
        parts, listed = [], posix + ''.join(f'\\U{ord(low):08x}-\\U{ord(high):08x}' for low, high in ranges)
        if listed and 'i' in flags:
            if any(low <= char <= high for char in _DOTLESS for low, high in ranges):
                self.refuse()
            parts.append(f'(?![{_DOTLESS}])(?i:[{listed}])')
        elif listed:
            parts.append(f'[{listed}]')
        parts += [f'[{chars}]' for chars in inside] + [f'[^{chars}]' for chars in outside]
        either = f'(?:{"|".join(parts)})'
        return f'(?:(?!{either})[\\s\\S])' if negated else either


class _Matcher:
    """Answers for a text as the native engine does. Most texts are ASCII and do not need the Unicode classes."""

    def __init__(self, pattern):
        self.pattern, self.unicode = pattern, None
        self.ascii = re.compile(_RustPattern(pattern, _ASCII_WORDS).source)

    def search(self, text):
        if text.isascii():
            return self.ascii.search(text)
        if self.unicode is None:
            self.unicode = re.compile(_RustPattern(self.pattern, _unicode_words()).source)
        return self.unicode.search(text)


def _compile_pattern(pattern, engine):
    if isinstance(pattern, re.Pattern):
        return pattern.pattern, pattern
    if engine == 'python-re':
        try:
            return pattern, re.compile(pattern)
        except re.error as exc:
            raise SchemaError(f'Error building "str" validator:\n  {type(exc).__name__}: {exc}') from None
    if engine != 'rust-regex':
        _unsupported(f'the regex engine {engine!r}')
    return pattern, _Matcher(pattern)


@_validator('str', 'strict min_length max_length pattern strip_whitespace to_lower to_upper regex_engine')
def _str(c, s, config):
    def option(key):
        return s.get(key, config.get('str_' + key))

    strip, lower, upper = option('strip_whitespace'), option('to_lower'), option('to_upper')
    low, high = option('min_length'), option('max_length')
    default_strict = s.get('strict', config.get('strict', False))
    pattern = None
    if s.get('pattern') is not None:
        pattern = _compile_pattern(s['pattern'], s.get('regex_engine', config.get('regex_engine', 'rust-regex')))

    def run(v, st):
        out = _to_str(v, st, st.is_strict(default_strict))
        if strip:
            out = out.strip()
        if low is not None and len(out) < low:
            _fail('string_too_short', v, {'min_length': low})
        if high is not None and len(out) > high:
            _fail('string_too_long', v, {'max_length': high})
        if pattern and not pattern[1].search(out):
            _fail('string_pattern_mismatch', v, {'pattern': pattern[0]})
        return out.lower() if lower else out.upper() if upper else out

    constrained = strip or lower or upper or pattern or low is not None or high is not None
    return _Node('constrained-str' if constrained else 'str', run)


def _check_int_size(v, expected):
    if isinstance(v, int) and not -2**63 <= v < 2**63 and any(isinstance(x, int) for x in expected):
        _fail('int_parsing_size', v)


def _expected(values):
    reprs = [repr(v) for v in values]
    return reprs[0] if len(reprs) == 1 else f'{", ".join(reprs[:-1])} or {reprs[-1]}'


@_validator('literal', 'expected')
def _literal(c, s, config):
    expected = list(s['expected'])
    # The native lookup asks these tables in this order and leaves the exactness of the match alone.
    exact, others, unhashable, equal = {}, {}, [], {}
    for item in expected:
        if type(item) in (bool, int, str) and not (type(item) is int and not -2**63 <= item < 2**63):
            exact[type(item), item] = equal[item] = item
            if type(item) is not bool:
                continue
        try:
            others[item] = item
        except TypeError:
            unhashable.append(item)
    message = _expected(expected)

    def run(v, st):
        if st.json_key and any(kind is bool for kind, _ in exact):
            text = v.lower()
            if text in _TRUE | _FALSE and (bool, text in _TRUE) in exact:
                return text in _TRUE
        if type(v) in (bool, int, str) and (type(v), v) in exact:
            return exact[type(v), v]
        if type(v) is int:
            _check_int_size(v, [item for kind, item in exact if kind is int])
        try:
            if v in others:
                return others[v]
        except TypeError:
            pass
        for item in unhashable:
            if item == v:
                return item
        try:
            if v in equal:
                return equal[v]
        except TypeError:
            pass
        _fail('literal_error', v, {'expected': message})

    names = ','.join(repr(v) for v in expected)
    return _Node(f'literal[{names}]', run)


@_validator('enum', 'cls members sub_type missing strict')
def _enum(c, s, config):
    cls, members, sub_type = s['cls'], s['members'], s.get('sub_type')
    default_strict = s.get('strict', config.get('strict', False))
    message = _expected([m.value for m in members])
    use_values = config.get('use_enum_values', False)

    def lookup(v, st):
        _check_int_size(v, [m.value for m in members])
        probe = v
        if sub_type == 'str' and not isinstance(v, str):
            try:
                probe = _to_str(v, st, False)
            except _Fail:
                pass
        if (sub_type == 'int' and isinstance(v, enum.Enum) and not isinstance(v, (str, int))
                and not isinstance(v.value, int)):
            _fail('int_parsing_size', v.value)
        if sub_type == 'int' and not isinstance(v, int):
            try:
                probe = _to_int(v, st, False)
            except _Fail:
                pass
        for member in members:
            if member.value == probe:
                return member
        try:
            return cls(v)
        except Exception:
            _fail('enum', v, {'expected': message})

    def run(v, st):
        if isinstance(v, cls):
            return v.value if use_values else v
        if st.is_strict(default_strict) and st.mode == 'python':
            _fail('is_instance_of', v, {'class': cls.__qualname__})
        st.floor(_LAX)
        member = lookup(v, st)
        return member.value if use_values else member

    prefix = {'str': 'str-enum', 'int': 'int-enum', 'float': 'float-enum'}.get(sub_type, 'enum')
    return _Node(f'{prefix}[{cls.__name__}]', run)


@_validator('is-instance', 'cls cls_repr')
def _is_instance(c, s, config):
    cls = s['cls']
    name = s.get('cls_repr') or getattr(cls, '__qualname__', None) or repr(cls)

    def run(v, st):
        if st.json:
            _fail('needs_python_object', v, {'method_name': 'isinstance'})
        if not isinstance(v, cls):
            _fail('is_instance_of', v, {'class': name})
        return v

    return _Node(f'is-instance[{name}]', run)


@_validator('url', 'allowed_schemes max_length preserve_empty_path strict')
def _url(c, s, config):
    schemes, limit = s.get('allowed_schemes'), s.get('max_length')
    preserve = s.get('preserve_empty_path', config.get('url_preserve_empty_path', False))
    default_strict = s.get('strict', config.get('strict', False))

    def run(v, st):
        strict = st.is_strict(default_strict)
        try:
            text = str(v) if isinstance(v, Url) else _to_str(v, st, strict)
        except _Fail:
            _fail('url_type', v)
        if limit is not None and len(text.encode()) > limit:
            _fail('url_too_long', v, {'max_length': limit})
        url = v
        if not isinstance(v, Url):
            try:
                url = Url(text, preserve)
            except ValidationError as exc:
                raise _Fail(_replace_input(exc._lines, v)) from None
            broken = _url_violation(text, url) if strict else None
            if broken:
                _fail('url_syntax_violation', v, {'error': broken})
        if schemes and url.scheme not in schemes:
            _fail('url_scheme', v, {'expected_schemes': _expected(schemes)})
        st.floor(_LAX)
        return url

    return _Node(f'url[{",".join(repr(x) for x in schemes)}]' if schemes else 'url', run)


def _url_violation(text, url):
    """The rule of the URL standard that a parsed text breaks, or None. The native parser reports the last one
    that it meets, so a text that breaks two different rules is refused."""
    inner = text.strip(''.join(map(chr, range(33))))
    rest = inner.partition(':')[2]
    broken = {
        'leading or trailing control or space character are ignored in URLs': inner != text,
        'expected //': url.scheme in _DEFAULT_PORTS and not re.match('//(?!/)', rest),
        'expected 2 hex digits after %': re.search('%(?![0-9A-Fa-f]{2})', rest),
        'non-URL code point': re.search(r"[^A-Za-z0-9!$&'()*+,\-./:;=?@_~%#]", rest) or rest.count('#') > 1,
    }
    found = [rule for rule, breaks in broken.items() if breaks]
    if len(found) > 1:
        _unsupported(f'the choice between the broken rules of the URL {text!r}')
    return found[0] if found else None


def _replace_input(lines, value):
    for line in lines:
        line.input = value
    return lines


# ---------------------------------------------------------------- validation: collections

@_leaf
def _iterate(v, st, strict, kinds, error):
    """Returns the items of a list-like input, recording how exact the container match was."""
    if isinstance(v, kinds[0]):
        return v
    if st.json:
        if type(v) is list:
            st.floor(_STRICT)
            return v
        _fail(error, v)
    if strict:
        _fail(error, v)
    st.floor(_LAX)
    if isinstance(v, (str, bytes, bytearray, abc.Mapping)) or not isinstance(v, kinds[1]):
        _fail(error, v)
    return v


_SEQUENCES = (list, tuple, set, frozenset, collections.deque, abc.Sequence, abc.Set, abc.KeysView,
              abc.ValuesView, abc.Iterator)


def _items(node, items, st, errors):
    """Validates each item, collecting errors by index and honouring PydanticOmit."""
    for index, item in enumerate(items):
        try:
            yield index, node.run(item, st)
        except _Fail as exc:
            errors.extend(_prefix(exc.lines, index))
        except PydanticOmit:
            pass


def _check_length(label, length, v, low):
    if low is not None and length < low:
        _fail('too_short', v, {'field_type': label, 'min_length': low, 'actual_length': length})


def _known_length(source):
    return len(source) if isinstance(source, (list, tuple, set, frozenset)) else None


def _sequence(c, s, config, kind, make, label, error):
    item = c.build(s.get('items_schema') or {'type': 'any'}, config)
    unchecked = make is list and item.name == 'any'  # such a list is only copied, which keeps it an exact match
    low, high, fail_fast = s.get('min_length'), s.get('max_length'), s.get('fail_fast')
    default_strict = s.get('strict', config.get('strict', False))

    def run(v, st):
        strict = st.is_strict(default_strict)
        # the native engine calls a JSON key that is not a frozen set no set
        source = _iterate(v, st, strict, (make, _SEQUENCES), 'set_type' if st.json_key and make is frozenset else error)
        length, count, exact = _known_length(source), 0, st.exact
        out, errors = make(), []
        add = out.append if make is list else None
        for index, raw in enumerate(source):
            try:
                value, failed = item.run(raw, st), False
            except _Fail as exc:
                errors.extend(_prefix(exc.lines, index))
                failed = True
            except PydanticOmit:
                continue
            count += 1
            if make is list and high is not None and count > high:
                _fail('too_long', v, {'field_type': label, 'max_length': high, 'actual_length': length})
            if failed:
                if fail_fast:
                    break
                continue
            try:
                if add:
                    add(value)
                elif make is set:
                    out.add(value)
                else:
                    out |= {value}
            except TypeError:
                errors.append(_Line('set_item_not_hashable', raw, None, (index,)))
            if make is not list and high is not None and len(out) > high:
                _fail('too_long', v, {'field_type': label, 'max_length': high, 'actual_length': None})
        if errors:
            raise _Fail(errors)
        if unchecked:
            st.exact = exact
        _check_length(label, len(out), v, low)
        return out

    return _Node(f'{kind}[{item.name}]', run)


@_validator('list', 'items_schema min_length max_length strict fail_fast')
def _list(c, s, config):
    return _sequence(c, s, config, 'list', list, 'List', 'list_type')


@_validator('set', 'items_schema min_length max_length strict fail_fast')
def _set(c, s, config):
    return _sequence(c, s, config, 'set', set, 'Set', 'set_type')


@_validator('frozenset', 'items_schema min_length max_length strict fail_fast')
def _frozenset(c, s, config):
    return _sequence(c, s, config, 'frozenset', frozenset, 'Frozenset', 'frozen_set_type')


@_validator('tuple', 'items_schema variadic_item_index min_length max_length strict fail_fast')
def _tuple(c, s, config):
    nodes = [c.build(item, config) for item in s['items_schema']]
    variadic = s.get('variadic_item_index')
    low, high = s.get('min_length'), s.get('max_length')
    default_strict = s.get('strict', config.get('strict', False))
    if s.get('fail_fast'):
        _unsupported('fail_fast on tuple')

    def positional(values, length, v, st, errors):
        out = []
        head = len(nodes) if variadic is None else variadic
        tail = 0 if variadic is None else len(nodes) - variadic - 1
        repeats = 0 if variadic is None else max(len(values) - head - tail, 0)
        plan = nodes[:head] + ([nodes[variadic]] * repeats + nodes[variadic + 1:] if variadic is not None else [])
        for index, node in enumerate(plan):
            if index >= len(values) and hasattr(node, 'default'):
                out.append(node.default(st, index))
                continue
            # the native engine numbers the items after a repeated part from the last repeated one
            loc = index - 1 if repeats and index >= head + repeats else index
            try:
                if index < len(values):
                    out.append(node.run(values[index], st))
                else:
                    errors.append(_Line('missing', v, None, (index,)))
            except _Fail as exc:
                errors.extend(_prefix(exc.lines, loc))
            except PydanticOmit:
                pass
            if index < len(values) and high is not None and len(out) > high:
                _fail('too_long', v, {'field_type': 'Tuple', 'max_length': high, 'actual_length': length})
        if variadic is None and len(values) > len(plan):
            _fail('too_long', v, {'field_type': 'Tuple', 'max_length': len(plan), 'actual_length': length})
        return out

    def run(v, st):
        source = _iterate(v, st, st.is_strict(default_strict), (tuple, _SEQUENCES), 'tuple_type')
        errors, length = [], _known_length(source)
        out = positional(list(source), length, v, st, errors)
        if low is not None and len(out) < low:
            errors.append(_Line('too_short', v, {'field_type': 'Tuple', 'min_length': low, 'actual_length': len(out)}))
        if errors:
            raise _Fail(errors)
        return tuple(out)

    names = [n.name for n in nodes]
    if variadic is not None:
        names.insert(variadic + 1, '...')
    return _Node(f'tuple[{", ".join(names)}]', run)


def _loc_key(key):
    if isinstance(key, str):
        return str.__str__(key)
    return int(key) if isinstance(key, int) else repr(key)


@_validator('dict', 'keys_schema values_schema min_length max_length strict fail_fast')
def _dict(c, s, config):
    key_node = c.build(s.get('keys_schema') or {'type': 'any'}, config)
    value_node = c.build(s.get('values_schema') or {'type': 'any'}, config)
    low, high = s.get('min_length'), s.get('max_length')
    default_strict = s.get('strict', config.get('strict', False))
    if s.get('fail_fast'):
        _unsupported('fail_fast on dict')

    def run(v, st):
        if not isinstance(v, dict):
            if st.is_strict(default_strict) or not isinstance(v, abc.Mapping):
                _fail('dict_type', v)
        out, errors = {}, []
        for key, value in st.entries(v):
            ok, new_key, new_value = True, None, None
            try:
                st.json_key = st.json
                new_key = key_node.run(key, st)
            except _Fail as exc:
                errors.extend(_prefix(exc.lines, _loc_key(key), '[key]'))
                ok = False
            except PydanticOmit:
                continue
            finally:
                st.json_key = False
            try:
                new_value = value_node.run(value, st)
            except _Fail as exc:
                errors.extend(_prefix(exc.lines, _loc_key(key)))
                ok = False
            except PydanticOmit:
                continue
            if ok:
                out[new_key] = new_value
                if high is not None and len(out) > high:
                    _fail('too_long', v, {'field_type': 'Dictionary', 'max_length': high, 'actual_length': None})
        if errors:
            raise _Fail(errors)
        _check_length('Dictionary', len(out), v, low)
        return out

    return _Node(f'dict[{key_node.name},{value_node.name}]', run)


# ---------------------------------------------------------------- validation: composition

@_validator('nullable', 'schema strict')
def _nullable(c, s, config):
    inner = c.build(s['schema'], config)
    return _Node(f'nullable[{inner.name}]', lambda v, st: None if v is None else inner.run(v, st))


@_validator('default', 'schema default default_factory default_factory_takes_data on_error validate_default strict')
def _default(c, s, config):
    inner = c.build(s['schema'], config)
    on_error = s.get('on_error', 'raise')
    check_default = s.get('validate_default', config.get('validate_default', False))
    takes_data = s.get('default_factory_takes_data', False)
    has_default = 'default' in s or 'default_factory' in s

    def raw_default(st):
        if 'default_factory' in s:
            return s['default_factory'](st.data) if takes_data else s['default_factory']()
        value = s['default']
        try:
            hash(value)
        except TypeError:
            return copy.deepcopy(value)
        return value

    def default(st, *loc):
        if takes_data and st.field_error:
            raise _Fail([_Line('default_factory_not_called', PydanticUndefined, None, loc)])
        value = raw_default(st)
        if not check_default:
            return value
        try:
            return st.run_python(inner, value)
        except (_Fail, PydanticOmit) as exc:
            if on_error == 'omit' or isinstance(exc, PydanticOmit):
                raise PydanticOmit from None
            raise _Fail(_prefix(exc.lines, *loc)) from None

    def run(v, st):
        if v is PydanticUndefined and has_default:
            return default(st)
        try:
            return inner.run(v, st)
        except _Unsupported:
            raise
        except PydanticUseDefault:
            if not has_default:
                raise
            return default(st)
        except Exception:  # as in the native module, also what a validator function raises
            if on_error == 'omit':
                raise PydanticOmit from None
            if on_error == 'default' and has_default:
                return default(st)
            raise

    return _Node(f'default[{inner.name}]', run, omits=on_error == 'omit', **({'default': default} if has_default else {}))


def _custom_error(s):
    """Returns a function raising the union's custom error, or None."""
    kind = s.get('custom_error_type')
    if kind is None:
        return None
    message, context = s.get('custom_error_message'), s.get('custom_error_context')

    def raise_it(v):
        if message is None:
            _fail(kind, v, context)
        raise _Fail([_Line(kind, v, context, template=message, custom=True)])

    return raise_it


@_validator('union', 'choices mode strict auto_collapse custom_error_type custom_error_message custom_error_context')
def _union(c, s, config):
    choices = []
    for choice in s['choices']:
        schema, label = choice if isinstance(choice, tuple) else (choice, None)
        node = c.build(schema, config)
        choices.append((label or node.name, node))
    if len(choices) == 1 and s.get('auto_collapse', True) and 'custom_error_type' not in s:
        return choices[0][1]
    left_to_right = s.get('mode', 'smart') == 'left_to_right'
    custom = _custom_error(s)

    def failed(v, errors):
        if custom:
            custom(v)
        raise _Fail(errors)

    def first(v, st):
        errors = []
        for label, node in choices:
            try:
                return node.run(v, st)
            except _Fail as exc:
                errors.extend(_prefix(exc.lines, label))
        return failed(v, errors)

    def smart(v, st):
        outer = st.exact, st.fields_count
        best, errors, omitted = None, [], False
        for label, node in choices:
            st.exact, st.fields_count = _EXACT, None
            try:
                value = node.run(v, st)
            except _Fail as exc:
                errors.extend(_prefix(exc.lines, label))
                continue
            except PydanticOmit:
                omitted = omitted or best is None
                continue
            score = st.fields_count, st.exact
            if best is None or score == (None, _EXACT) or _better(score, best[1]):
                best = value, score
            if score == (None, _EXACT):
                break
        st.exact, st.fields_count = outer
        if best is None:
            if omitted:
                raise PydanticOmit
            return failed(v, errors)
        count, exact = best[1]
        st.floor(exact)
        if count is not None:
            st.count_fields(count)
        return best[0]

    run = first if left_to_right else smart
    return _Node(f'union[{",".join(label for label, _ in choices)}]', run)


def _better(new, old):
    if new[0] is not None and old[0] is not None and new[0] != old[0]:
        return new[0] > old[0]
    return new[1] > old[1]


def _alias_paths(alias):
    """Normalises a validation alias to a list of key paths."""
    if isinstance(alias, str):
        return [[alias]]
    if alias and isinstance(alias[0], list):
        return alias
    return [alias]


def _follow(source, path, attributes):
    value = source
    if type(attributes) is tuple:  # an object with keyword values, which come first
        value, named = attributes
        found = _follow(named, path, False)
        if found is not _MISSING:
            return found
    for step, key in enumerate(path):
        if type(value) is dict or (step == 0 and isinstance(value, dict)):
            value = value.get(key, _MISSING)
        elif attributes and isinstance(key, str) and not isinstance(value, dict):
            value = getattr(value, key, _MISSING)
        elif step == 0:
            value = value[key] if key in value else _MISSING
        elif isinstance(value, str):
            value = _MISSING
        else:
            try:
                value = value[key]
            except Exception:  # whatever the item access of a foreign class raises means that nothing is there
                value = _MISSING
        if value is _MISSING:
            break
    return value


def _attributes_only(v, st, strict, default, *error):
    """Whether the fields of a value are its attributes, or the value itself if it is an object with keyword values.
    A value that has no fields at all is refused."""
    if isinstance(v, dict) or (isinstance(v, abc.Mapping) and not strict):
        return False
    if st.json or not (default if st.from_attributes is None else st.from_attributes):
        _fail(error[0], v, *error[1:])

    def applicable(value):
        return getattr(type(value), '__module__', 'builtins') not in ('builtins', 'datetime', 'collections')

    if applicable(v):
        return True
    if type(v) is tuple and len(v) == 2 and applicable(v[0]) and isinstance(v[1], dict):
        return v
    return _fail('model_attributes_type', v)


@_validator('tagged-union', 'choices discriminator custom_error_type custom_error_message custom_error_context '
                            'strict from_attributes')
def _tagged_union(c, s, config):
    choices = {tag: c.build(schema, config) for tag, schema in s['choices'].items()}
    discriminator, custom = s['discriminator'], _custom_error(s)
    by_function = callable(discriminator)
    paths = None if by_function else _alias_paths(discriminator)
    if by_function:
        shown = f'{getattr(discriminator, "__name__", "function")}()'
    else:
        shown = ' | '.join('.'.join(repr(k) if isinstance(k, str) else str(k) for k in path) for path in paths)
    expected = ', '.join(repr(t) for t in choices)
    from_attributes = s.get('from_attributes', config.get('from_attributes', True))

    def find_tag(v, st):
        if by_function:
            return discriminator(v)
        attributes = _attributes_only(v, st, st.is_strict(False), from_attributes, 'dict_type')
        for path in paths:
            tag = _follow(v, path, attributes)
            if tag is not _MISSING:
                return tag
        return _MISSING

    def run(v, st):
        tag = find_tag(v, st)
        if tag is _MISSING or (tag is None and by_function):
            if custom:
                custom(v)
            _fail('union_tag_not_found', v, {'discriminator': shown})
        try:
            node = choices.get(tag)
        except TypeError:
            node = None
        if node is None:
            if custom:
                custom(v)
            _fail('union_tag_invalid', v, {'discriminator': shown, 'tag': str(tag), 'expected_tags': expected})
        try:
            return node.run(v, st)
        except _Fail as exc:
            if custom:
                custom(v)
            raise _Fail(_prefix(exc.lines, _loc_key(tag))) from None

    return _Node(f'tagged-union[{",".join(n.name for n in choices.values())}]', run)


@_validator('chain', 'steps')
def _chain(c, s, config):
    steps = [c.build(step, config) for step in s['steps']]

    def run(v, st):
        for node in steps:
            v = node.run(v, st)
        return v

    return _Node(f'chain[{",".join(n.name for n in steps)}]', run)


@_validator('lax-or-strict', 'lax_schema strict_schema strict')
def _lax_or_strict(c, s, config):
    lax, strict = c.build(s['lax_schema'], config), c.build(s['strict_schema'], config)
    default_strict = s.get('strict', config.get('strict', False))

    def run(v, st):
        if st.is_strict(default_strict):
            return strict.run(v, st)
        if st.exact is not None:  # a smart union prefers a choice whose strict form takes the value
            try:
                return strict.run(v, st)
            except _Unsupported:
                raise
            except Exception:
                st.floor(_LAX)
        return lax.run(v, st)

    return _Node(f'lax-or-strict[lax={lax.name},strict={strict.name}]', run)


@_validator('json-or-python', 'json_schema python_schema')
def _json_or_python(c, s, config):
    for_json, for_python = c.build(s['json_schema'], config), c.build(s['python_schema'], config)

    def run(v, st):
        return (for_json if st.mode == 'json' else for_python).run(v, st)

    return _Node(f'json-or-python[json={for_json.name},python={for_python.name}]', run)


@_validator('definitions', 'schema definitions')
def _definitions(c, s, config):
    for definition in s['definitions']:
        c.definitions.setdefault(definition['ref'], (definition, config))
    return c.build(s['schema'], config)


class _Reference:
    def __init__(self, compiler, ref):
        self.compiler, self.ref = compiler, ref

    @property
    def name(self):
        definition = self.compiler.definitions.get(self.ref, ({},))[0]
        if definition.get('type') == 'model':
            return definition['cls'].__name__
        if self.ref in self.compiler.building or self.ref not in self.compiler.definitions:
            return '...'
        return self.compiler.resolve(self.ref).name

    def run(self, v, st):
        key = id(v), self.ref
        if key in st.seen:
            _fail('recursion_loop', v)
        st.seen.add(key)
        try:
            return self.compiler.resolve(self.ref).run(v, st)
        except RecursionError:
            _fail('recursion_loop', v)
        finally:
            st.seen.discard(key)


@_validator('definition-ref', 'schema_ref')
def _definition_ref(c, s, config):
    return _Reference(c, s['schema_ref'])


# ---------------------------------------------------------------- validation: user functions

def _call_user(value, function, *args):
    try:
        return function(*args)
    except ValidationError as exc:
        raise _Fail([_Line(l.type, l.input, l.context, l.loc, l.template, l.custom) for l in exc._lines]) from None
    except PydanticCustomError as exc:
        raise _Fail([_Line(exc.type, value, exc.context, template=exc.message_template, custom=True)]) from None
    except PydanticKnownError as exc:
        raise _Fail([_Line(exc.type, value, exc.context)]) from None
    except ValueError as exc:
        _fail('value_error', value, {'error': exc})
    except AssertionError as exc:
        _fail('assertion_error', value, {'error': exc})


def _label(function):
    return getattr(function, '__name__', None) or repr(function)


def _function(mode):
    def build(c, s, config):
        spec = s['function']
        function, with_info = spec['function'], spec['type'] == 'with-info'
        field_name = spec.get('field_name')
        inner = None if mode == 'plain' else c.build(s['schema'], config)
        label = _label(function)

        def info(st):
            if not with_info:
                return ()
            made = ValidationInfo(config, st)
            if st.field_name is None:
                made.field_name = field_name
            return (made,)

        def run(v, st):
            if mode == 'before':
                return st.run_python(inner, _call_user(v, function, v, *info(st)))
            if mode == 'after':
                return _call_user(v, function, inner.run(v, st), *info(st))
            if mode == 'plain':
                return _call_user(v, function, v, *info(st))

            def handler(value, outer_location=None):
                try:
                    return st.run_python(inner, value)
                except _Fail as exc:
                    lines = exc.lines if outer_location is None else _prefix(exc.lines, outer_location)
                    raise ValidationError(inner.name, lines, st.mode) from None
                except (PydanticOmit, PydanticUseDefault) as exc:
                    raise _uncaught(exc) from None

            return _call_user(v, function, v, handler, *info(st))

        if mode == 'after':
            name = f'function-after[{label}(), {inner.name}]'
        elif mode == 'before':
            name = f'function-before[{label}(), {inner.name}]'
        else:
            name = f'function-{mode}[{label}()]'
        return _Node(name, run)

    return build


for _mode in ('before', 'after', 'wrap', 'plain'):
    keys = 'function schema json_schema_input_schema' if _mode != 'plain' else 'function json_schema_input_schema'
    _validator(f'function-{_mode}', keys)(_function(_mode))


# ---------------------------------------------------------------- validation: fields and models

_FIELD_KEYS = {'type', 'schema', 'required', 'validation_alias', 'serialization_alias', 'serialization_exclude',
               'serialization_exclude_if', 'frozen', 'metadata', 'name', 'kw_only', 'init', 'init_only'}


def _lookup_modes(st, config):
    """Whether fields are found by alias and by name."""
    by_alias = config.get('validate_by_alias', True) if st.by_alias is None else st.by_alias
    by_name = config.get('validate_by_name', False) if st.by_name is None else st.by_name
    if not by_alias and not by_name:
        raise ValueError('`validate_by_name` and `validate_by_alias` cannot both be set to `False`.')
    return by_alias, by_name


class _Field:
    def __init__(self, c, name, spec, config, required_default=True):
        unknown = spec.keys() - _FIELD_KEYS
        if unknown:
            _unsupported(f'{sorted(unknown)} on field {name!r}')
        self.name, self.node = name, c.build(spec['schema'], config)
        self.required = spec.get('required', required_default)
        if type(self.node) is _Node:
            if hasattr(self.node, 'default') and spec.get('required'):
                raise SchemaError(f"Field '{name}': a required field cannot have a default value")
            if getattr(self.node, 'omits', False) and self.required and spec.get('type') != 'model-field':
                raise SchemaError(f"Field '{name}': 'on_error = omit' cannot be set for required fields")
        self.init = spec.get('init', True)
        self.init_only = spec.get('init_only', False)
        self.kw_only = spec.get('kw_only', True)
        alias = spec.get('validation_alias')
        self.alias_paths = None if alias is None else _alias_paths(alias)

    def paths(self, st, config):
        if self.alias_paths is None:
            return [[self.name]]
        by_alias, by_name = _lookup_modes(st, config)
        paths = list(self.alias_paths) if by_alias else []
        if by_name or not by_alias:
            paths.append([self.name])
        return paths


class _FieldsRun:
    """Accumulates the outcome of validating a set of named fields."""

    def __init__(self, st, source):
        self.st, self.source = st, source
        self.values, self.init_only, self.errors, self.set, self.count = {}, [], [], set(), 0

    def store(self, field, value):
        if field.init_only:
            self.init_only.append(value)
        else:
            self.values[field.name] = value

    def present(self, field, loc, raw):
        try:
            value = field.node.run(raw, self.st)
        except _Fail as exc:
            self.st.field_error = True
            self.errors.extend(_prefix(exc.lines, *loc))
        else:
            self.store(field, value)
            self.set.add(field.name)
            self.count += 1

    def absent(self, field, loc):
        if not hasattr(field.node, 'default'):
            self.st.field_error = True
            if field.required:
                self.errors.append(_Line('missing', self.source, None, loc))
            return
        try:
            self.store(field, field.node.default(self.st, field.name))
        except PydanticOmit:
            pass
        except _Fail as exc:
            self.st.field_error = True
            self.errors.extend(exc.lines)


def _lookup(run, field, config, attributes, used):
    """Validates one field from a mapping or an object, trying each alias path in turn."""
    paths = field.paths(run.st, config)
    run.st.field_name = field.name
    for path in paths:
        try:
            raw = _follow(run.source, path, attributes)
        except Exception as exc:
            run.errors.append(_Line('get_attribute_error', run.source,
                                    {'error': f'{type(exc).__name__}: {exc}'}, (field.name,)))
            return
        if raw is not _MISSING:
            used.add(path[0])
            try:
                return run.present(field, _field_loc(field, path, config), raw)
            except PydanticOmit:
                run.st.field_error = True
                return
    run.absent(field, _field_loc(field, paths[0], config))


def _field_loc(field, path, config):
    return tuple(path) if config.get('loc_by_alias', True) else (field.name,)


def _extras(run, items, used, behavior, extras_node):
    extra = {}
    for key, value in items:
        if not isinstance(key, str):
            run.errors.append(_Line('invalid_key', key, None, (_loc_key(key),)))
        elif key in used:
            continue
        elif behavior == 'forbid':
            run.errors.append(_Line('extra_forbidden', value, None, (key,)))
        else:
            try:
                extra[key] = extras_node.run(value, run.st) if extras_node else value
                run.set.add(key)
            except _Fail as exc:
                run.errors.extend(_prefix(exc.lines, key))
    return extra


def _extra_behavior(s, config):
    return s.get('extra_behavior', config.get('extra_fields_behavior', 'ignore'))


@_validator('model-fields', 'fields model_name computed_fields strict extras_schema extras_keys_schema '
                            'extra_behavior from_attributes')
def _model_fields(c, s, config):
    fields = [_Field(c, name, spec, config) for name, spec in s['fields'].items()]
    model_name = s.get('model_name', 'Model')
    from_attributes = s.get('from_attributes', config.get('from_attributes', False))
    default_strict = s.get('strict', config.get('strict', False))
    behavior = _extra_behavior(s, config)
    extras_node = c.build(s['extras_schema'], config) if s.get('extras_schema') else None
    if s.get('extras_keys_schema'):
        _unsupported('extras_keys_schema')

    def run(v, st):
        _lookup_modes(st, config)
        attributes = _attributes_only(v, st, st.is_strict(default_strict), from_attributes,
                                      'model_type', {'class_name': model_name})
        fr, used = _FieldsRun(st, v), set()
        mode, extra = st.extra or behavior, {}
        with st.fields_of(fr.values):
            for field in fields:
                try:
                    _lookup(fr, field, config, attributes, used)
                except PydanticUseDefault:
                    fr.absent(field, _field_loc(field, field.paths(st, config)[0], config))
            if mode != 'ignore' and not attributes:
                extra = _extras(fr, v.items(), used, mode, extras_node)
        if fr.errors:
            raise _Fail(fr.errors)
        st.count_fields(fr.count)
        return fr.values, extra if mode == 'allow' else None, fr.set

    return _Node('model-fields', run)


@_validator('typed-dict', 'fields cls cls_name computed_fields strict extras_schema extras_keys_schema '
                          'extra_behavior total config')
def _typed_dict(c, s, config):
    config = _check_config(s.get('config'))  # Typed dicts, dataclasses and models ignore the outer config.
    if _DEFERRED_ANNOTATIONS and not s['fields']:
        # an empty TypedDict cannot be told apart from one whose fields were lost, so refuse both
        _unsupported(f'TypedDict {s.get("cls_name") or config.get("title")!r} without visible fields on an '
                     'interpreter that defers annotations')
    total = s.get('total', config.get('typed_dict_total', True))
    fields = [_Field(c, name, spec, config, total) for name, spec in s['fields'].items()]
    behavior = _extra_behavior(s, config)
    extras_node = c.build(s['extras_schema'], config) if s.get('extras_schema') else None
    if s.get('extras_keys_schema'):
        _unsupported('extras_keys_schema')

    def run(v, st):
        if not isinstance(v, dict):
            if st.is_strict(s.get('strict', config.get('strict', False))) or not isinstance(v, abc.Mapping):
                _fail('dict_type', v)
        _lookup_modes(st, config)
        fr, used = _FieldsRun(st, v), set()
        with st.fields_of(fr.values):
            for field in fields:
                _lookup(fr, field, config, False, used)
        st.count_fields(fr.count)
        mode = st.extra or behavior
        if mode != 'ignore':
            if mode == 'allow':
                # a key spelled like a field name never overrides that field
                used.update(field.name for field in fields)
            fr.values.update(_extras(fr, st.entries(v), used, mode, extras_node))
        if fr.errors:
            raise _Fail(fr.errors)
        return fr.values

    return _Node(s.get('cls_name') or config.get('title') or 'typed-dict', run)


@_validator('model-field', 'schema validation_alias serialization_alias serialization_exclude '
                           'serialization_exclude_if frozen')
def _model_field(c, s, config):
    return c.build(s['schema'], config)


def _set_attributes(instance, values, extra, fields_set):
    for name, value in (('__dict__', values), ('__pydantic_fields_set__', fields_set),
                        ('__pydantic_extra__', extra), ('__pydantic_private__', None)):
        object.__setattr__(instance, name, value)


def _should_revalidate(mode, v, cls):
    return mode == 'always' or (mode == 'subclass-instances' and type(v) is not cls)


@_validator('model', 'cls schema generic_origin custom_init root_model post_init revalidate_instances strict '
                     'frozen extra_behavior config')
def _model(c, s, config):
    config = _check_config(s.get('config'))
    cls, inner = s['cls'], c.build(s['schema'], config)
    revalidate = s.get('revalidate_instances', config.get('revalidate_instances', 'never'))
    root, post_init, custom_init = s.get('root_model'), s.get('post_init'), s.get('custom_init')
    name = config.get('title') or cls.__name__

    def fill(instance, v, st, fields_set=None):
        if root:
            outer = st.field_name
            st.field_name = 'root'
            try:
                if v is PydanticUndefined and hasattr(inner, 'default'):
                    value, found = inner.default(st), set()
                else:
                    value, found = inner.run(v, st), {'root'}
            finally:
                st.field_name = outer
            object.__setattr__(instance, '__dict__', {'root': value})
            object.__setattr__(instance, '__pydantic_fields_set__', fields_set or found)
        else:
            values, extra, found = inner.run(v, st)
            _set_attributes(instance, values, extra, fields_set if fields_set is not None else found)
        if post_init:
            _call_user(v, getattr(instance, post_init), st.context)
        return instance

    def run(v, st):
        instance, st.self_instance = st.self_instance, None
        if instance is not None:
            return fill(instance, v, st)
        if isinstance(v, cls):
            if not _should_revalidate(revalidate, v, cls):
                return v
            fields_set = set(v.__pydantic_fields_set__)
            if root:
                source = v.root
            else:
                source = {**v.__dict__, **(v.__pydantic_extra__ or {})}
            return construct(source, st, fields_set)
        st.floor(_STRICT)
        return construct(v, st)

    def construct(v, st, fields_set=None):
        if custom_init and isinstance(v, dict):
            return _call_user(v, lambda: cls(**v))
        return fill(cls.__new__(cls), v, st, fields_set)

    return _Node(name, run)


@_validator('dataclass-args', 'dataclass_name fields computed_fields collect_init_only extra_behavior')
def _dataclass_args(c, s, config):
    fields = [_Field(c, spec['name'], spec, config) for spec in s['fields']]
    behavior = _extra_behavior(s, config)
    collect = s.get('collect_init_only', False)
    name = s['dataclass_name']
    names, positional = {field.name for field in fields}, sum(not field.kw_only for field in fields)

    def run(v, st):
        if isinstance(v, ArgsKwargs):
            args, kwargs = v.args, v.kwargs or {}
        elif isinstance(v, dict):
            args, kwargs = (), v
        else:
            _fail('dataclass_type', v, {'class_name': name})
        _lookup_modes(st, config)
        fr, used, mode = _FieldsRun(st, v), set(), st.extra or behavior
        with st.fields_of(fr.values):
            for index, field in enumerate(fields):
                argument(fr, index, field, args, kwargs, used)
        for index in range(positional, len(args)):
            fr.errors.append(_Line('unexpected_positional_argument', args[index], None, (index,)))
        for key, value in st.entries(kwargs) if len(kwargs) != len(used) else ():
            if not isinstance(key, str):
                fr.errors.append(_Line('invalid_key', key, None, (_loc_key(key),)))
            elif key in used:
                continue
            elif mode == 'forbid':
                fr.errors.append(_Line('unexpected_keyword_argument', value, None, (key,)))
            elif mode == 'allow' and key not in names:
                fr.values[key] = value
        st.count_fields(fr.count)
        if fr.errors:
            raise _Fail(fr.errors)
        return fr.values, tuple(fr.init_only) if collect else None

    def argument(fr, index, field, args, kwargs, used):
        st = fr.st
        if not field.init:
            found = len(fr.values) + len(fr.init_only)
            if hasattr(field.node, 'default'):
                fr.absent(field, ())
            fr.count += len(fr.values) + len(fr.init_only) - found
            return
        by_place = args[index] if not field.kw_only and index < len(args) else _MISSING
        by_key, paths = _MISSING, field.paths(st, config)
        for path in paths:
            by_key = _follow(kwargs, path, False)
            if by_key is not _MISSING:
                used.add(path[0])
                break
        st.field_name = field.name
        if by_place is not _MISSING and by_key is not _MISSING:
            fr.errors.append(_Line('multiple_argument_values', by_key, None, (field.name,)))
        elif by_place is not _MISSING:
            fr.present(field, (index,), by_place)
        elif by_key is not _MISSING:
            fr.present(field, _field_loc(field, path, config), by_key)
        else:
            fr.absent(field, _field_loc(field, paths[0], config))

    return _Node(f'dataclass-args[{name}]', run)


@_validator('dataclass', 'cls cls_name generic_origin schema fields post_init revalidate_instances strict frozen '
                         'slots config')
def _dataclass(c, s, config):
    config = _check_config(s.get('config'))
    cls, inner = s['cls'], c.build(s['schema'], config)
    revalidate = s.get('revalidate_instances', config.get('revalidate_instances', 'never'))
    default_strict = s.get('strict', config.get('strict', False))
    post_init, slots, names = s.get('post_init'), s.get('slots'), s['fields']
    args = s['schema']
    while args['type'].startswith('function-'):
        args = args['schema']
    lost = set(names) - {f['name'] for f in args.get('fields', ())}
    if _DEFERRED_ANNOTATIONS and lost:
        _unsupported(f'dataclass {cls.__name__!r}, whose fields pydantic cannot see because this interpreter defers '
                     'annotations: add `from __future__ import annotations`')
    name = s.get('cls_name') or config.get('title') or cls.__name__

    def fill(instance, v, validated):
        values, init_only = validated
        if slots:
            for key, value in values.items():
                object.__setattr__(instance, key, value)
        else:
            object.__setattr__(instance, '__dict__', values)
        if post_init:
            _call_user(v, instance.__post_init__, *(init_only or ()))
        return instance

    def run(v, st):
        instance, st.self_instance = st.self_instance, None
        if instance is not None:
            return fill(instance, v, inner.run(v, st))
        if isinstance(v, cls):
            if not _should_revalidate(revalidate, v, cls):
                return v
            return fill(cls.__new__(cls), v, inner.run({k: getattr(v, k) for k in names}, st))
        if st.is_strict(default_strict) and st.mode == 'python':
            _fail('dataclass_exact_type', v, {'class_name': name})
        validated = inner.run(v, st)
        st.floor(_STRICT)
        return fill(cls.__new__(cls), v, validated)

    return _Node(name, run)


def _uncaught(exc):
    """The error for an omitted value, or a wanted default, that nothing around the value takes."""
    if isinstance(exc, PydanticOmit):
        return SchemaError('Uncaught Omit error, please check your usage of `default` validators.')
    return SchemaError('Uncaught `PydanticUseDefault` exception: the error was raised in a field validator '
                       'and no default value is available for that field.')


class SchemaValidator:
    def __init__(self, schema, config=None, _use_prebuilt=True):
        self._schema, self._config = schema, config
        self._built = None

    def __reduce__(self):
        return SchemaValidator, (self._schema, self._config)

    def __repr__(self):
        return f'SchemaValidator(title="{self.title}")'

    def _node(self):
        if self._built is None:
            config = _check_config(self._config)
            self._built = _Compiler().build(self._schema, config)
        return self._built

    @property
    def title(self):
        return (self._config or {}).get('title') or self._node().name

    def _error(self, lines, mode):
        hide = (self._config or {}).get('hide_input_in_errors', False)
        return ValidationError(self.title, lines, mode, hide)

    def _validate(self, value, state):
        try:
            return self._node().run(value, state)
        except _Fail as exc:
            raise self._error(exc.lines, state.mode) from None
        except (PydanticOmit, PydanticUseDefault) as exc:
            raise _uncaught(exc) from None

    def validate_python(self, input, *, strict=None, extra=None, from_attributes=None, context=None,
                        self_instance=None, allow_partial=False, by_alias=None, by_name=None):
        if allow_partial not in (False, 'off'):
            _unsupported('allow_partial')
        state = _State(strict, extra, from_attributes, context, self_instance, by_alias, by_name)
        result = self._validate(input, state)
        return result

    def isinstance_python(self, input, **kwargs):
        try:
            self.validate_python(input, **kwargs)
        except ValidationError:
            return False
        return True

    def validate_json(self, input, *, strict=None, extra=None, context=None, self_instance=None,
                      allow_partial=False, by_alias=None, by_name=None):
        if allow_partial not in (False, 'off'):
            _unsupported('allow_partial')
        if not isinstance(input, (str, bytes, bytearray)):
            raise self._error([_Line('json_type', input)], 'json')
        state = _State(strict, extra, None, context, self_instance, by_alias, by_name, 'json')

        def collect(pairs):
            out = dict(pairs)
            if len(out) < len(pairs):
                state.repeated[id(out)] = out, pairs
            return out

        try:
            data = _from_json(input, collect)
        except ValueError as exc:
            raise self._error([_Line('json_invalid', input, {'error': str(exc)})], 'json') from None
        return self._validate(data, state)

    def validate_strings(self, *args, **kwargs):
        _unsupported('SchemaValidator.validate_strings')

    def validate_assignment(self, *args, **kwargs):
        _unsupported('SchemaValidator.validate_assignment')

    def get_default_value(self, *, strict=None, context=None):
        node = self._node()
        if not hasattr(node, 'default'):
            return None
        return Some(node.default(_State(strict, context=context)))


# ---------------------------------------------------------------- serialization: state and inference

class _Ser:
    def __init__(self, mode='python', by_alias=None, exclude_unset=False, exclude_defaults=False,
                 exclude_none=False, exclude_computed_fields=False, round_trip=False, context=None,
                 fallback=None, serialize_unknown=False, warn=True):
        self.mode, self.json, self.warn = mode, mode == 'json', warn
        self.by_alias, self.context = by_alias, context
        self.exclude_unset, self.exclude_defaults = exclude_unset, exclude_defaults
        self.exclude_none, self.exclude_computed = exclude_none, exclude_computed_fields
        self.round_trip, self.fallback, self.serialize_unknown = round_trip, fallback, serialize_unknown
        self.check, self.warnings, self.field_name, self.model = 0, [], None, None
        self.key = False  # True while a key of a dictionary becomes text
        self.seen, self.null_non_finite, self.writing = set(), False, False

    def for_handler(self):
        """The state of a serializer that a caller's function runs: it returns values and warns at once."""
        inner = copy.copy(self)
        inner.warnings, inner.seen, inner.writing, inner.key = list(self.warnings), set(self.seen), False, False
        return inner

    def new_object(self):
        return _Entries() if self.writing else {}

    def mismatch(self, expected, value, include=None, exclude=None):
        if value is None:
            return None
        error = PydanticSerializationUnexpectedValue(None, self.field_name, expected, value)
        if self.check:
            raise error
        self.warnings.append(str(error))
        return _infer(value, self, include, exclude)

    def container_key(self, name, value):
        """A value whose schema is a container cannot be a key. What the schema does not describe is tried anyway."""
        if value is None:
            raise TypeError(f'`{name.partition("[")[0]}` not valid as object key')
        return self.mismatch(name, value)


class SerializationInfo:
    def __init__(self, ex, include, exclude, field_name):
        self.include, self.exclude, self.context, self.mode = include, exclude, ex.context, ex.mode
        self.by_alias = bool(ex.by_alias)
        self.exclude_unset, self.exclude_defaults = ex.exclude_unset, ex.exclude_defaults
        self.exclude_none, self.exclude_computed_fields = ex.exclude_none, ex.exclude_computed
        self.round_trip, self.serialize_as_any, self.polymorphic_serialization = ex.round_trip, False, None
        if field_name is not None:
            self.field_name = field_name

    def mode_is_json(self):
        return self.mode == 'json'


def _is_all(choice):
    return choice is True or choice is Ellipsis


def _chosen(spec, key, argument):
    """What an include or exclude says about one key: `_MISSING` for nothing, else its value or `...`."""
    if isinstance(spec, dict):
        return _merged_choice(spec, key)
    try:
        found = spec.__contains__(key)
        return ... if found or spec.__contains__('__all__') else _MISSING
    except Exception:
        raise TypeError(f'`{argument}` argument must be a set or dict.') from None


def _filter(key, include, exclude):
    """Applies include/exclude to one key; returns None to drop it, else the nested (include, exclude)."""
    next_include = next_exclude = None
    if exclude is not None:
        found = _chosen(exclude, key, 'exclude')
        if _is_all(found):
            return None
        next_exclude = None if found is _MISSING else found
    if include is not None:
        found = _chosen(include, key, 'include')
        if found is _MISSING:
            return None
        next_include = None if _is_all(found) else found
    return next_include, next_exclude


def _merged_choice(spec, key):
    """The value for a key, completed by the one for `__all__`. The key's own value wins."""
    specific, every = spec.get(key, _MISSING), spec.get('__all__', _MISSING)
    if specific is _MISSING or every is _MISSING:
        return every if specific is _MISSING else specific
    if _is_all(specific) or _is_all(every):
        return specific
    return _merge_choices(_choice_dict(specific), every)


def _choice_dict(choice):
    if isinstance(choice, dict):
        return dict(choice)
    if isinstance(choice, set):
        return dict.fromkeys(choice, ...)
    raise TypeError('`include` and `exclude` must be of type `dict[str | int, <recursive> | ...] | set[str | int | ...]`')


def _merge_choices(specific, every):
    specific = dict(specific)
    if isinstance(every, set):
        return {**dict.fromkeys(every, ...), **specific}
    if not isinstance(every, dict):
        raise TypeError("'__all__' key of `include` and `exclude` must be of type "
                        '`dict[str | int, <recursive> | ...] | set[str | int | ...]`')
    for key, choice in every.items():
        if key not in specific:
            specific[key] = choice
        elif not _is_all(specific[key]):
            own = _choice_dict(specific[key])
            if not _is_all(choice):
                specific[key] = _merge_choices(own, choice)
    return specific


def _positive(spec, length):
    """Resolves the indices in an include/exclude for a sequence, as Python's modulo does."""
    def fix(key):
        try:
            return key.__mod__(length)
        except Exception:
            return key

    if isinstance(spec, dict):
        return {fix(key): choice for key, choice in spec.items()}
    return {fix(key) for key in spec} if isinstance(spec, set) else spec


def _filtered(values, include, exclude):
    """The items of a sequence that the filters keep, each with its index and its nested filters."""
    if values and (include is not None or exclude is not None):
        include, exclude = _positive(include, len(values)), _positive(exclude, len(values))
    for index, value in enumerate(values):
        nested = _filter(index, include, exclude)
        if nested is not None:
            yield index, value, nested


class _Entries(dict):
    """An object for the JSON writer, which writes two keys with the same text as two entries."""

    def __init__(self):
        super().__init__()
        self.written = []

    def __setitem__(self, key, value):
        super().__setitem__(key, value)
        self.written.append((key, value))

    def items(self):
        return self.written


def _key_text(key, ex):
    if isinstance(key, str):
        return str.__str__(key)
    if key is None:
        return 'None'
    if isinstance(key, bool):
        return 'true' if key else 'false'
    if isinstance(key, enum.Enum):
        return _key_text(key.value, ex)
    if isinstance(key, int):
        return int.__str__(key)
    if isinstance(key, float):
        return 'None' if ex.null_non_finite and not math.isfinite(key) else float.__str__(key)
    if isinstance(key, tuple):
        return ','.join(_key_text(k, ex) for k in key)
    for kind in (list, set, frozenset, dict, abc.Iterator):
        if isinstance(key, kind):
            raise TypeError(f'`{"generator" if kind is abc.Iterator else kind.__name__}` not valid as object key')
    if not isinstance(key, type) and (dataclasses.is_dataclass(key) or _serializer_of(type(key)) is not None):
        return str(key)
    outer, ex.key = ex.key, False
    try:
        return str(_infer(key, ex, None, None))
    except UnicodeDecodeError as exc:
        exc.of_key = True  # the native engine words the error of a key like Python, unlike that of a value
        raise
    finally:
        ex.key = outer


def _object_key(key, ex):
    try:
        return _key_text(key, ex)
    except (TypeError, ValueError) as exc:
        if not ex.writing:
            raise
        raise PydanticSerializationError(f'Error serializing to JSON: {type(exc).__name__}: {exc}') from None


def _guard(value, ex):
    if id(value) in ex.seen:
        raise ValueError('Circular reference detected (id repeated)')
    ex.seen.add(id(value))


def _infer_dict(value, ex, include, exclude):
    if id(value) in ex.seen and not ex.json:
        return value
    _guard(value, ex)
    out = ex.new_object()
    for key, item in value.items():
        nested = _filter(key, include, exclude)
        if nested is not None:
            out[_object_key(key, ex) if ex.json else _infer(key, ex, *nested)] = _infer(item, ex, *nested)
    ex.seen.discard(id(value))
    if not ex.json and isinstance(value, (collections.OrderedDict, collections.Counter)):
        return (collections.Counter if isinstance(value, collections.Counter) else collections.OrderedDict)(out)
    return out


def _infer_sequence(value, ex, include, exclude):
    if id(value) in ex.seen and not ex.json:
        return value
    _guard(value, ex)
    if isinstance(value, (list, tuple, collections.deque)):
        items = (_infer(item, ex, *nested) for _, item, nested in _filtered(value, include, exclude))
    else:
        items = (_infer(x, ex, None, None) for x in value)
    if ex.json or isinstance(value, list):
        out = list(items)
    elif isinstance(value, tuple):
        out = tuple(items)
    elif isinstance(value, (set, frozenset)):
        out = (frozenset if isinstance(value, frozenset) else set)(items)
    else:
        out = collections.deque(items, value.maxlen)
    ex.seen.discard(id(value))
    return out


def _duration(value):
    total = value // datetime.timedelta(microseconds=1)
    sign, total = '-' if total < 0 else '', abs(total)
    seconds, micros = divmod(total, 1_000_000)
    days, seconds = divmod(seconds, 86400)
    years, days = divmod(days, 365)
    date = (f'{years}Y' if years else '') + (f'{days}D' if days else '')
    hours, seconds = divmod(seconds, 3600)
    minutes, seconds = divmod(seconds, 60)
    time = (f'{hours}H' if hours else '') + (f'{minutes}M' if minutes else '')
    if seconds or micros:
        time += f'{seconds}' + (f'.{micros:06}'.rstrip('0') if micros else '') + 'S'
    if not date and not time:
        return 'PT0S'
    return f'{sign}P{date}' + (f'T{time}' if time else '')


def _temporal(value):
    text = value.isoformat()
    offset = value.utcoffset() if hasattr(value, 'utcoffset') else None
    if offset is not None and not offset:
        return text.removesuffix('+00:00') + 'Z'
    return text


def _serializer_of(cls):
    found = getattr(cls, '__pydantic_serializer__', None)
    if found is None or isinstance(found, SchemaSerializer):
        return found
    return found.rebuild()


def _to_text(value):
    if isinstance(value, (bytes, bytearray)):
        try:
            return bytes(value).decode()
        except UnicodeDecodeError as exc:
            raise UnicodeDecodeError(exc.encoding, exc.object, exc.start, exc.end, 'invalid utf-8') from None
    if isinstance(value, (datetime.date, datetime.time)):
        return _temporal(value)
    if isinstance(value, datetime.timedelta):
        return _duration(value)
    if isinstance(value, (decimal.Decimal, fractions.Fraction, uuid.UUID, pathlib.Path, Url, complex)):
        text = str(value)
        return text.strip('()') if isinstance(value, complex) else text
    if isinstance(value, re.Pattern):
        return value.pattern
    ipaddress = sys.modules.get('ipaddress')
    if ipaddress and isinstance(value, (ipaddress._BaseAddress, ipaddress._BaseNetwork)):
        return str(value)
    return None


def _infer(value, ex, include=None, exclude=None):
    if ex.key:
        return _key_text(value, ex)
    kind = type(value)
    if value is None or kind in (str, int, bool):
        return value
    if kind is float:
        return None if ex.null_non_finite and not math.isfinite(value) else value
    if kind is dict:
        return _infer_dict(value, ex, include, exclude)
    if kind in (list, tuple):
        return _infer_sequence(value, ex, include, exclude)
    model = _serializer_of(kind)
    if model is not None:
        return model._nested(value, ex, include, exclude)
    if isinstance(value, enum.Enum):
        return _infer(value.value, ex, include, exclude) if ex.json else value
    for base in (str, int, float):
        if isinstance(value, base):
            return base.__add__(value, base()) if ex.json else value
    if dataclasses.is_dataclass(value) and not isinstance(value, type):
        fields = {f.name: getattr(value, f.name) for f in dataclasses.fields(value)}
        return _infer_dict(fields, ex, include, exclude)
    if isinstance(value, dict):
        return _infer_dict(value, ex, include, exclude)
    if isinstance(value, (list, tuple, set, frozenset, collections.deque)):
        return _infer_sequence(value, ex, include, exclude)
    if isinstance(value, (bytes, bytearray)) and not ex.json:
        return value
    text = _to_text(value)
    if text is not None:
        return text if ex.json or isinstance(value, fractions.Fraction) else value
    if isinstance(value, abc.Iterator):
        if not ex.json:
            _unsupported('python-mode serialization of iterators')
        return [_infer(x, ex) for x in value]
    if ex.fallback is not None:
        return _infer(ex.fallback(value), ex, include, exclude)
    if not ex.json:
        return value
    if ex.serialize_unknown:
        if kind is types.MappingProxyType:
            return str(dict(value))
        try:
            return str(value)
        except Exception:
            return f'<Unserializable {kind.__name__} object>'
    raise PydanticSerializationError(f'Unable to serialize unknown type: {kind}')


# ---------------------------------------------------------------- serialization: schema driven

class _Out:
    """`retry` tells whether a union tries a second, lax pass after the strict one."""

    def __init__(self, name, ser, retry=lambda: False):
        self.name, self.ser, self.retry = name, ser, retry


_ANY = _Out('any', _infer)


def _scalar(name, accepts, lax, convert=None):
    def ser(v, ex, include=None, exclude=None):
        if accepts(v):
            return v
        if lax(v):
            return convert(v, ex) if convert else v
        return ex.mismatch(name, v, include, exclude)

    return _Out(name, ser)


def _used(when, value, ex):
    """Whether a serializer with `when_used` takes this value."""
    return (ex.json or not when.startswith('json')) and not (value is None and when.endswith('unless-none'))


class _SerCompiler:
    def __init__(self):
        self.definitions, self.built = {}, {}

    def resolve(self, ref):
        out = self.built.get(ref)
        if out is None:
            out = self.built[ref] = self.build(*self.definitions[ref])
        return out

    def build(self, schema, config):
        ref = schema.get('ref')
        if ref is not None:
            self.definitions.setdefault(ref, (schema, config))
        override = schema.get('serialization')
        if override is None:
            return self.plain(schema, config)
        kind = override['type']
        if kind in ('function-plain', 'function-wrap'):
            return self.function(schema, override, config)
        if kind == 'to-string':
            return self.to_string(override)
        if kind == 'model':
            return self.plain(override, config)
        return self.build(override, config)

    def plain(self, s, config):
        kind = s['type']
        handler = getattr(self, 'of_' + kind.replace('-', '_'), None)
        if handler is None:
            _unsupported(f'serialization of schema type {kind!r}')
        return handler(s, config)

    def child(self, s, key, config):
        return self.build(s[key], config) if s.get(key) else _ANY

    def of_any(self, s, config):
        return _ANY

    of_is_instance = of_function_plain = of_any

    def of_none(self, s, config):
        return _scalar('none', lambda v: v is None, lambda v: False)

    def of_bool(self, s, config):
        return _scalar('bool', lambda v: type(v) is bool, lambda v: False)

    def of_int(self, s, config):
        def ser(v, ex, include=None, exclude=None):
            if type(v) is int:
                return v
            if not isinstance(v, int):
                return ex.mismatch('int', v, include, exclude)
            if ex.key:
                return str(v)
            if ex.check == 1:
                raise PydanticSerializationUnexpectedValue()
            return int.__int__(v) if ex.json else v

        return _Out('int', ser, lambda: True)

    def of_str(self, s, config):
        return _scalar('str', lambda v: type(v) is str, lambda v: isinstance(v, str),
                       lambda v, ex: str.__str__(v) if ex.json else v)

    def of_float(self, s, config):
        nulls = config.get('ser_json_inf_nan', 'null') == 'null'

        def ser(v, ex, include=None, exclude=None):
            if ex.key and isinstance(v, (int, float)):
                return str(v)
            if not (type(v) is float or (ex.check != 1 and isinstance(v, (int, float)))):
                if ex.check and isinstance(v, (int, float)):
                    raise PydanticSerializationUnexpectedValue()
                return ex.mismatch('float', v, include, exclude)
            if not ex.json:
                return v
            return None if ex.writing and nulls and not math.isfinite(v) else float(v)

        return _Out('float', ser)

    def of_literal(self, s, config):
        expected = list(s['expected'])
        texts = [x for x in expected if type(x) is str]
        numbers = [x for x in expected if type(x) is int]
        others = [x for x in expected if type(x) not in (str, int)]

        def ser(v, ex, include=None, exclude=None):
            if not ex.check:
                return _infer(v, ex, include, exclude)
            if isinstance(v, int) and type(v) is not bool and v in numbers:
                return int.__int__(v) if ex.json else v
            if isinstance(v, str) and str.__str__(v) in texts:
                return str.__str__(v) if ex.json else v
            return _infer(v, ex) if v in others else ex.mismatch(name, v)

        name = f'literal[{",".join(repr(x) for x in expected)}]'
        return _Out(name, ser)

    def of_enum(self, s, config):
        cls, kind = s['cls'], s.get('sub_type')
        value = self.plain({'type': kind}, config) if kind else _ANY

        def ser(v, ex, include=None, exclude=None):
            if type(v) is not cls:
                return ex.mismatch('enum', v, include, exclude)
            return value.ser(v.value, ex, include, exclude) if ex.json else v

        return _Out('enum', ser, value.retry)

    def of_url(self, s, config):
        return _scalar('url', lambda v: False, lambda v: isinstance(v, Url), lambda v, ex: str(v) if ex.json else v)

    def sequence(self, s, config, kind, label):
        item = self.child(s, 'items_schema', config)
        name = f'{label}[{item.name}]'

        def ser(v, ex, include=None, exclude=None):
            if ex.key:
                return ex.container_key(name, v)
            if not isinstance(v, kind):
                return ex.mismatch(name, v, include, exclude)
            _guard(v, ex)
            if kind is list:
                out = [item.ser(x, ex, *nested) for _, x, nested in _filtered(v, include, exclude)]
            else:
                items = [item.ser(x, ex, None, None) for x in v]
                out = items if ex.json else kind(items)
            ex.seen.discard(id(v))
            return out

        return _Out(name, ser, lambda: kind is list and item.retry())

    def of_list(self, s, config):
        return self.sequence(s, config, list, 'list')

    def of_set(self, s, config):
        return self.sequence(s, config, set, 'set')

    def of_frozenset(self, s, config):
        return self.sequence(s, config, frozenset, 'frozenset')

    def of_tuple(self, s, config):
        items = [self.build(x, config) for x in s['items_schema']]
        variadic = s.get('variadic_item_index')
        names = [x.name for x in items]
        if variadic is not None:
            names.insert(variadic + 1, '...')
        name = f'tuple[{", ".join(names)}]'

        def ser(v, ex, include=None, exclude=None):
            if not isinstance(v, tuple):
                return ex.mismatch(name, v, include, exclude)
            chosen, length = items, len(v)
            if variadic is not None:
                repeated = max(0, length + 1 - len(items))
                chosen = items[:variadic] + [items[variadic]] * repeated + items[variadic + 1:]
            elif ex.check == 1 and length != len(items):
                raise PydanticSerializationUnexpectedValue(f'Expected {len(items)} items, but got {length}')
            out = []
            for index, value, nested in _filtered(v, include, exclude):
                out.append((chosen[index] if index < len(chosen) else _ANY).ser(value, ex, *nested))
            if variadic is None and length != len(items):
                which = 'too few items' if length < len(items) else 'extra items'
                ex.warnings.append(f'Unexpected {which} present in tuple')
            if ex.key:
                return ','.join(_key_text(x, ex) for x in out)
            return out if ex.json else tuple(out)

        return _Out(name, ser, lambda: True)

    def of_dict(self, s, config):
        key_out, value_out = self.child(s, 'keys_schema', config), self.child(s, 'values_schema', config)
        name = f'dict[{key_out.name}, {value_out.name}]'

        def ser(v, ex, include=None, exclude=None):
            if ex.key:
                return ex.container_key(name, v)
            if not isinstance(v, dict):
                return ex.mismatch(name, v, include, exclude)
            _guard(v, ex)
            out = ex.new_object()
            for key, value in v.items():
                nested = _filter(key, include, exclude)
                if nested is None:
                    continue
                ex.key = ex.json
                try:
                    new_key = key_out.ser(key, ex, None, None)
                    if ex.json:
                        new_key = _key_text(new_key, ex)
                finally:
                    ex.key = False
                out[new_key] = value_out.ser(value, ex, *nested)
            ex.seen.discard(id(v))
            return out

        return _Out(name, ser)

    def of_nullable(self, s, config):
        inner = self.build(s['schema'], config)

        def ser(v, ex, include=None, exclude=None):
            return None if v is None else inner.ser(v, ex, include, exclude)

        return _Out('nullable', ser, inner.retry)

    def of_default(self, s, config):
        inner = self.build(s['schema'], config)
        return _Out('default', inner.ser, inner.retry)

    def of_function_before(self, s, config):
        return self.build(s['schema'], config)

    of_function_after = of_function_wrap = of_model_field = of_function_before

    def of_chain(self, s, config):
        return self.build(s['steps'][-1], config)

    def of_lax_or_strict(self, s, config):
        return self.build(s['strict_schema'], config)

    def of_json_or_python(self, s, config):
        text, python = self.build(s['json_schema'], config), self.build(s['python_schema'], config)

        def ser(v, ex, include=None, exclude=None):
            # `to_python` keeps to the Python side in JSON mode too, except for the keys of a dictionary
            return (text if ex.writing or ex.key else python).ser(v, ex, include, exclude)

        return _Out(f'json-or-python[json={text.name}, python={python.name}]', ser)

    def of_definitions(self, s, config):
        for definition in s['definitions']:
            self.definitions.setdefault(definition['ref'], (definition, config))
        return self.build(s['schema'], config)

    def of_definition_ref(self, s, config):
        ref, compiler = s['schema_ref'], self

        asked = []

        def ser(v, ex, include=None, exclude=None):
            return compiler.resolve(ref).ser(v, ex, include, exclude)

        def retry():
            if not asked:
                asked.append(False)  # The answer while a recursive definition asks about itself.
                asked[0] = compiler.resolve(ref).retry()
            return asked[0]

        if s.get('serialization') is not None:
            _unsupported('serialization on definition-ref')
        return _Out('definition-ref', ser, retry)

    def union(self, name, choices, choose=None):
        """`choose` finds the choice for a value of a tagged union, or None."""
        def retry():
            return any(choice.retry() for choice in choices)

        def attempt(choice, level, v, ex, include, exclude):
            """One choice, checked and without writing: its result may turn out not to be the one."""
            outer, seen = (ex.check, ex.writing, ex.field_name, ex.model), set(ex.seen)
            ex.check, ex.writing = level, False
            try:
                return choice.ser(v, ex, include, exclude)
            except Exception:
                ex.seen = seen
                raise
            finally:
                ex.check, ex.writing, ex.field_name, ex.model = outer

        def first(candidates, level, v, ex, include, exclude, errors):
            for choice in candidates:
                try:
                    return [attempt(choice, level, v, ex, include, exclude)]
                except (NotImplementedError, RecursionError):
                    raise
                except Exception as exc:
                    errors.append(exc)
            return None

        def ser(v, ex, include=None, exclude=None):
            chosen = choose(v) if choose else None
            candidates, errors = [chosen] if chosen else choices, []
            if ex.check:
                found = first(candidates, ex.check, v, ex, include, exclude, errors)
                if not found:
                    raise errors[0] if chosen else PydanticSerializationUnexpectedValue(
                        '\n'.join(f'{type(exc).__name__}: {exc}' for exc in errors))
                return found[0]
            if choose and not chosen:
                message = PydanticSerializationUnexpectedValue(
                    'Defaulting to left to right union serialization - failed to get discriminator value '
                    'for tagged union serialization', None, None, v)
                message.has_input = True
                ex.warnings.append(str(message))
            found = first(candidates, 1, v, ex, include, exclude, errors)
            if not found and retry():
                found = first(candidates, 2, v, ex, include, exclude, [])
            if found:
                return _infer(found[0], ex) if ex.writing else found[0]
            for exc in errors:
                ex.warnings.append(str(exc) if isinstance(exc, PydanticSerializationUnexpectedValue)
                                   else f'{type(exc).__name__}: {exc}')
            return _infer(v, ex, include, exclude)

        return _Out(name, ser, retry)

    def of_union(self, s, config):
        choices = [self.build(x[0] if isinstance(x, tuple) else x, config) for x in s['choices']]
        if len(choices) == 1:
            return choices[0]
        return self.union(f'Union[{", ".join(c.name for c in choices)}]', choices)

    def of_tagged_union(self, s, config):
        tags = {tag: self.build(x, config) for tag, x in s['choices'].items()}
        choices, discriminator = list(tags.values()), s['discriminator']
        if len(choices) == 1:
            return choices[0]
        paths = None if callable(discriminator) else _alias_paths(discriminator)

        def tag_of(v):
            if paths is None:
                return discriminator(v)
            for path in paths:
                tag = _follow(v, path, True)
                if tag is not _MISSING:
                    return tag
            return None

        def choose(v):
            try:
                tag = tag_of(v)
            except Exception:
                return None
            return tags.get(tag)

        return self.union(f'TaggedUnion[{", ".join(c.name for c in choices)}]', choices, choose)

    def function(self, schema, spec, config):
        function, wrap = spec['function'], spec['type'] == 'function-wrap'
        label = _label(function)
        when = spec.get('when_used', 'always')
        inner = spec.get('schema') if wrap else None
        if not inner:
            inner = {k: v for k, v in schema.items() if k not in ('serialization', 'ref')}
        # what the function wraps, and what serializes the values that it is not used for
        handled = self.build(inner, config) if wrap or when != 'always' else _ANY
        returns = self.child(spec, 'return_schema', config)
        is_field, info_arg = spec.get('is_field_serializer', False), spec.get('info_arg', False)

        def ser(v, ex, include=None, exclude=None):
            if not _used(when, v, ex):
                return handled.ser(v, ex, include, exclude)
            args = [ex.model, v] if is_field else [v]
            if wrap:
                def handler(value, index_key=None):
                    nested = include, exclude
                    if index_key is not None:
                        nested = _filter(index_key, include, exclude)
                        if nested is None:
                            raise PydanticOmit
                    state = ex.for_handler()
                    result = handled.ser(value, state, *nested)
                    _finish(state, ex.warn)
                    return result

                args.append(handler)
            if info_arg:
                args.append(SerializationInfo(ex, include, exclude, ex.field_name if is_field else None))
            try:
                if is_field and ex.model is None:
                    raise RuntimeError(f'Function {"wrap" if wrap else "plain"} serializer expected to be run inside the '
                                       'context of a model field but no model was found')
                result = function(*args)
            except PydanticSerializationUnexpectedValue as exc:
                if ex.check:
                    raise
                ex.warnings.append(str(exc))
                return _infer(v, ex, include, exclude)
            except _Unsupported:
                raise
            except Exception as exc:
                text = str(exc)
                if not isinstance(exc, PydanticSerializationError):
                    reason = 'RecursionError' if isinstance(exc, RecursionError) else f'{type(exc).__name__}: {exc}'
                    text = f'Error calling function `{label}`: {reason}'
                outer = 'Error serializing to JSON: PydanticSerializationError: ' if ex.writing else ''
                raise PydanticSerializationError(outer + text) from exc
            return returns.ser(result, ex, None, None)

        name = f'wrap_function[{label}, {handled.name}]' if wrap else f'plain_function[{label}]'
        return _Out(name, ser, lambda: handled.retry() or returns.retry())

    def to_string(self, spec):
        when = spec.get('when_used', 'json-unless-none')

        def ser(v, ex, include=None, exclude=None):
            return str(v) if _used(when, v, ex) else v

        return _Out('to-string', ser)

    def fields(self, specs, computed, config, total=True):
        fields = {}
        for name, spec in specs:
            default = None
            inner = spec['schema']
            while inner['type'].startswith('function-') and 'schema' in inner and 'serialization' not in inner:
                inner = inner['schema']
            if inner['type'] == 'default' and 'serialization' not in inner:
                if 'default' in inner:
                    default = lambda d=inner['default']: d
                elif 'default_factory' in inner and not inner.get('default_factory_takes_data'):
                    default = inner['default_factory']
            fields[name] = (self.build(spec['schema'], config), spec.get('serialization_alias'),
                            spec.get('serialization_exclude', False), spec.get('serialization_exclude_if'), default)
        computed = [(c['property_name'], c.get('alias'), self.child(c, 'return_schema', config),
                     c.get('serialization_exclude_if')) for c in computed or ()]
        required = {name for name, spec in specs if spec.get('required', total)}
        return _Fields(fields, computed, required, config.get('serialize_by_alias', False))

    def of_model_fields(self, s, config):
        table = self.fields(s['fields'].items(), s.get('computed_fields'), config)

        def ser(v, ex, include=None, exclude=None):
            if not isinstance(v, dict):
                return ex.mismatch('general-fields', v, include, exclude)
            return table.emit(v, v, ex, include, exclude)

        return _Out('general-fields', ser)

    def of_typed_dict(self, s, config):
        total = s.get('total', config.get('typed_dict_total', True))
        table = self.fields(s['fields'].items(), s.get('computed_fields'), config, total)
        if _extra_behavior(s, config) == 'allow':
            table.extras = self.child(s, 'extras_schema', config)

        def ser(v, ex, include=None, exclude=None):
            if ex.key:
                return ex.container_key('typed-dict', v)
            if not isinstance(v, dict):
                return ex.mismatch('general-fields', v, include, exclude)
            _guard(v, ex)
            outer, ex.model = ex.model, v
            out = table.emit(v, v, ex, include, exclude)
            ex.model = outer
            ex.seen.discard(id(v))
            return out

        return _Out('typed-dict', ser)

    def record(self, cls, body, accepts):
        """A model or a dataclass. `accepts` decides outside a union, where a similar object is good enough."""
        name = cls.__name__

        def ser(v, ex, include=None, exclude=None):
            if not (type(v) is cls if ex.check == 1 else isinstance(v, cls) if ex.check else accepts(v)):
                return ex.mismatch(name, v, include, exclude)
            if ex.key:
                return _key_text(v, ex)
            _guard(v, ex)
            outer, ex.model = ex.model, v
            out = body(v, ex, include, exclude)
            ex.model = outer
            ex.seen.discard(id(v))
            return out

        return _Out(name, ser, lambda: True)

    def of_model(self, s, config):
        config = s.get('config') or {}
        cls, inner = s['cls'], s['schema']
        if s.get('root_model'):
            root = self.build(inner, config)

            def body(v, ex, include, exclude):
                outer, ex.field_name = ex.field_name, 'root'
                out = root.ser(v.root, ex, include, exclude)
                ex.field_name = outer
                return out

            return self.record(cls, body, lambda v: isinstance(v, cls))
        allow = _extra_behavior(s, config) == 'allow'
        fields = inner
        while fields['type'] in ('function-before', 'function-after', 'function-wrap'):
            fields = fields['schema']
        if fields['type'] != 'model-fields' or fields.get('serialization'):
            _unsupported(f'serialization of a model of schema type {fields["type"]!r}')
        table = self.fields(fields['fields'].items(), fields.get('computed_fields'), config)
        extras = self.child(fields, 'extras_schema', config)

        def body(v, ex, include, exclude):
            values = v.__dict__
            if ex.exclude_unset:
                values = {k: x if k in v.__pydantic_fields_set__ else _MISSING for k, x in values.items()}
            extra = v.__pydantic_extra__ if allow else None
            return table.emit(v, values, ex, include, exclude, extra, extras)

        return self.record(cls, body, lambda v: hasattr(v, '__dict__'))

    def of_dataclass(self, s, config):
        config = s.get('config') or {}
        args = s['schema']
        while args['type'] in ('function-before', 'function-after', 'function-wrap'):
            args = args['schema']
        table = self.fields([(f['name'], f) for f in args['fields'] if not f.get('init_only')],
                            args.get('computed_fields'), config)

        def body(v, ex, include, exclude):
            return table.emit(v, {name: getattr(v, name) for name in s['fields']}, ex, include, exclude)

        return self.record(s['cls'], body, lambda v: hasattr(v, '__dataclass_fields__'))


class _Fields:
    """The named fields of a model, a dataclass or a typed dict. `extras` serializes other keys, if they are kept."""

    def __init__(self, fields, computed, required, by_alias):
        self.fields, self.computed, self.required = fields, computed, required
        self.by_alias, self.extras = by_alias, None

    def emit(self, model, values, ex, include, exclude, extra=None, extras=_ANY):
        out, outer, found = ex.new_object(), ex.field_name, 0
        by_alias = self.by_alias if ex.by_alias is None else ex.by_alias
        for name, value in values.items():
            if not isinstance(name, str):
                shown = "'None'" if name is None else f"'{type(name).__name__}' object"
                raise TypeError(f"{shown} is not an instance of 'str'")
            if name not in self.fields:
                if self.extras:
                    ex.field_name = name
                    self.emit_extra(out, name, value, self.extras, ex, include, exclude)
                    ex.field_name = outer
                elif ex.check == 1:
                    raise PydanticSerializationUnexpectedValue(
                        f'Unexpected field `{name}`', name, type(model).__name__)
                continue
            found += name in self.required
            serializer, alias, excluded, exclude_if, default = self.fields[name]
            nested = None if excluded else _filter(name, include, exclude)
            if (nested is None or value is _MISSING or (ex.exclude_none and value is None)
                    or (exclude_if is not None and exclude_if(value))
                    or (ex.exclude_defaults and default is not None and value == default())):
                continue
            ex.field_name = name
            try:
                out[alias if by_alias and alias else name] = serializer.ser(value, ex, *nested)
            except PydanticOmit:
                pass
            ex.field_name = outer
        if ex.check and found < len(self.required):
            raise PydanticSerializationUnexpectedValue(
                f'Expected {len(self.required)} fields but got {found}', outer, type(model).__name__, model)
        for name, value in (extra or {}).items():
            self.emit_extra(out, name, value, extras, ex, include, exclude)
        if not (ex.exclude_computed or ex.round_trip):
            self.emit_computed(out, model, by_alias, ex, include, exclude)
        return out

    def emit_extra(self, out, name, value, serializer, ex, include, exclude):
        nested = _filter(name, include, exclude)
        if nested is not None and not (ex.exclude_none and value is None):
            out[name] = serializer.ser(value, ex, *nested)

    def emit_computed(self, out, model, by_alias, ex, include, exclude):
        outer = ex.field_name
        for name, alias, serializer, exclude_if in self.computed:
            nested = _filter(name, include, exclude)
            if nested is None:
                continue
            value = getattr(model, name)
            if (ex.exclude_none and value is None) or (exclude_if is not None and exclude_if(value)):
                continue
            ex.field_name = name
            out[alias if by_alias and alias else name] = serializer.ser(value, ex, *nested)
        ex.field_name = outer


def _finish(ex, mode):
    if not ex.warnings or mode in (False, 'none'):
        return
    lines = ''.join(f'\n  PydanticSerializationUnexpectedValue({w})' for w in ex.warnings)
    message = f'Pydantic serializer warnings:{lines}'
    if mode == 'error':
        raise PydanticSerializationError(message)
    _warnings.warn(message, UserWarning, stacklevel=3)


def _run_serializer(function, to_json_wanted):
    try:
        return function()
    except RecursionError:
        raise ValueError('Circular reference detected (depth exceeded)') from None
    except (PydanticSerializationError, _Unsupported):
        raise
    except Exception as exc:
        if not to_json_wanted:
            raise
        if isinstance(exc, UnicodeDecodeError) and not hasattr(exc, 'of_key'):
            text = f'invalid utf-8 sequence of {exc.end - exc.start} bytes from index {exc.start}'
        else:
            text = f'{type(exc).__name__}: {exc}'
        raise PydanticSerializationError(f'Error serializing to JSON: {text}') from None


def _refuse(serialize_as_any, polymorphic_serialization=None):
    if serialize_as_any:
        _unsupported('serialize_as_any')
    if polymorphic_serialization:
        _unsupported('polymorphic_serialization')


class SchemaSerializer:
    def __init__(self, schema, config=None, _use_prebuilt=True):
        self._schema, self._config = schema, config
        self._built = None

    def __reduce__(self):
        return SchemaSerializer, (self._schema, self._config)

    def __repr__(self):
        return f'SchemaSerializer(serializer={self._node().name})'

    def _node(self):
        if self._built is None:
            config = _check_config(self._config)
            self._built = _SerCompiler().build(self._schema, config)
        return self._built

    def _inf_nan(self):
        return (self._config or self._schema.get('config') or {}).get('ser_json_inf_nan', 'null')

    def _nested(self, value, ex, include, exclude):
        return self._node().ser(value, ex, include, exclude)

    def to_python(self, value, *, mode=None, include=None, exclude=None, by_alias=None, exclude_unset=False,
                  exclude_defaults=False, exclude_none=False, exclude_computed_fields=False, round_trip=False,
                  warnings=True, fallback=None, serialize_as_any=False, polymorphic_serialization=None,
                  context=None):
        _refuse(serialize_as_any, polymorphic_serialization)
        ex = _Ser(mode or 'python', by_alias, exclude_unset, exclude_defaults, exclude_none,
                  exclude_computed_fields, round_trip, context, fallback, warn=warnings)
        ex.null_non_finite = ex.json and self._inf_nan() == 'null'
        result = _run_serializer(lambda: self._node().ser(value, ex, include, exclude), False)
        _finish(ex, warnings)
        return result

    def to_json(self, value, *, indent=None, ensure_ascii=False, include=None, exclude=None, by_alias=None,
                exclude_unset=False, exclude_defaults=False, exclude_none=False, exclude_computed_fields=False,
                round_trip=False, warnings=True, fallback=None, serialize_as_any=False,
                polymorphic_serialization=None, context=None):
        _refuse(serialize_as_any, polymorphic_serialization)
        ex = _Ser('json', by_alias, exclude_unset, exclude_defaults, exclude_none, exclude_computed_fields,
                  round_trip, context, fallback, warn=warnings)
        inf_nan = self._inf_nan()
        ex.null_non_finite, ex.writing = inf_nan == 'null', True
        result = _run_serializer(
            lambda: _encode_json(self._node().ser(value, ex, include, exclude), indent, ensure_ascii, inf_nan), True)
        _finish(ex, warnings)
        return result


def to_jsonable_python(value, *, indent=None, include=None, exclude=None, by_alias=True,
                       exclude_computed_fields=False, exclude_none=False, round_trip=False,
                       timedelta_mode='iso8601', temporal_mode='iso8601', bytes_mode='utf8',
                       inf_nan_mode='constants', serialize_unknown=False, fallback=None, serialize_as_any=False,
                       polymorphic_serialization=None, context=None):
    _refuse(serialize_as_any, polymorphic_serialization)
    if (timedelta_mode, temporal_mode, bytes_mode) != ('iso8601', 'iso8601', 'utf8'):
        _unsupported('non-default timedelta_mode, temporal_mode or bytes_mode')
    ex = _Ser('json', by_alias, exclude_none=exclude_none, exclude_computed_fields=exclude_computed_fields,
              round_trip=round_trip, context=context, fallback=fallback, serialize_unknown=serialize_unknown)
    result = _infer(value, ex, include, exclude)
    if inf_nan_mode != 'constants':
        result = _replace_non_finite(result, inf_nan_mode)
    _finish(ex, True)
    return result


def _replace_non_finite(value, mode):
    if isinstance(value, float) and not math.isfinite(value):
        if mode == 'null':
            return None
        return 'NaN' if value != value else 'Infinity' if value > 0 else '-Infinity'
    if isinstance(value, dict):
        return {k: _replace_non_finite(v, mode) for k, v in value.items()}
    if isinstance(value, list):
        return [_replace_non_finite(v, mode) for v in value]
    return value


def to_json(value, *, indent=None, ensure_ascii=False, include=None, exclude=None, by_alias=True,
            exclude_computed_fields=False, exclude_none=False, round_trip=False, timedelta_mode='iso8601',
            temporal_mode='iso8601', bytes_mode='utf8', inf_nan_mode='constants', serialize_unknown=False,
            fallback=None, serialize_as_any=False, polymorphic_serialization=None, context=None):
    _refuse(serialize_as_any, polymorphic_serialization)
    if (timedelta_mode, temporal_mode, bytes_mode) != ('iso8601', 'iso8601', 'utf8'):
        _unsupported('non-default timedelta_mode, temporal_mode or bytes_mode')
    ex = _Ser('json', by_alias, exclude_none=exclude_none, exclude_computed_fields=exclude_computed_fields,
              round_trip=round_trip, context=context, fallback=fallback, serialize_unknown=serialize_unknown)
    ex.writing = True
    result = _run_serializer(
        lambda: _encode_json(_infer(value, ex, include, exclude), indent, ensure_ascii, inf_nan_mode), True)
    _finish(ex, True)
    return result


def list_all_errors():
    _unsupported('list_all_errors')


# ---------------------------------------------------------------- schema gathering (used by pydantic itself)

class MissingDefinitionError(LookupError):
    def __init__(self, schema_reference):
        super().__init__(schema_reference)
        self.schema_reference = schema_reference


_CHILD_KEYS = ('schema', 'items_schema', 'keys_schema', 'values_schema', 'extras_schema', 'extras_keys_schema',
               'choices', 'steps', 'fields', 'computed_fields', 'json_schema', 'python_schema', 'lax_schema',
               'strict_schema', 'arguments_schema', 'arguments', 'return_schema', 'serialization', 'var_args_schema',
               'var_kwargs_schema', 'json_schema_input_schema')


def _child_schemas(value):
    if isinstance(value, dict):
        if isinstance(value.get('type'), str):
            yield value
        elif 'schema' in value:
            yield from _child_schemas(value['schema'])
        else:
            for item in value.values():
                yield from _child_schemas(item)
    elif isinstance(value, (list, tuple)):
        for item in value:
            yield from _child_schemas(item)


def _gather_schemas_for_cleaning(schema, definitions):
    references, deferred = {}, []

    def visit(s):
        if s['type'] == 'definition-ref':
            ref = s['schema_ref']
            if ref in references:
                references[ref] = None
            else:
                if ref not in definitions:
                    raise MissingDefinitionError(ref)
                references[ref] = s
                visit(definitions[ref])
        else:
            for key in _CHILD_KEYS:
                if key in s:
                    for child in _child_schemas(s[key]):
                        visit(child)
        if 'pydantic_internal_union_discriminator' in (s.get('metadata') or {}):
            deferred.append(s)

    visit(schema)
    return references, deferred


_schema_gather = types.SimpleNamespace(
    MissingDefinitionError=MissingDefinitionError,
    gather_schemas_for_cleaning=_gather_schemas_for_cleaning,
)


# ---------------------------------------------------------------- interpreter compatibility
# Some interpreters report Python 3.13 but defer class annotations as 3.14 does. pydantic reads
# `__annotations__` from the class namespace on 3.13, so there it would see models without fields.

def _annotations_are_deferred():
    class Probe:
        field: int

    return sys.version_info < (3, 14) and '__annotations__' not in Probe.__dict__


class _ModelNamespace(dict):
    def __setitem__(self, key, value):
        super().__setitem__(key, value)
        if key in ('__annotate_func__', '__annotate__') and '__annotations__' not in self:
            super().__setitem__('__annotations__', value(1))


def _restore_model_annotations():
    """Gives pydantic's model metaclass a namespace that records annotations eagerly. The class-building hook
    removes itself as soon as that metaclass exists, so no extra frame disturbs pydantic's namespace lookup."""
    build_class = builtins.__build_class__

    def __build_class__(body, name, *bases, **keywords):
        cls = build_class(body, name, *bases, **keywords)
        if name == 'ModelMetaclass' and cls.__module__ == 'pydantic._internal._model_construction':
            cls.__prepare__ = classmethod(lambda *args, **kwargs: _ModelNamespace())
            builtins.__build_class__ = build_class
        return cls

    builtins.__build_class__ = __build_class__


_DEFERRED_ANNOTATIONS = _annotations_are_deferred()
if _DEFERRED_ANNOTATIONS:
    _restore_model_annotations()
