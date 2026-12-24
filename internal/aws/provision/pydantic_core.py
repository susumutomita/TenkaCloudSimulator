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
import operator
import os
import pathlib
import re
import struct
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


_MISSING = object()


class _Unsupported(NotImplementedError):
    """Raised for what this module does not implement. No schema turns it into a default value."""


def _unsupported(what):
    raise _Unsupported(f'pure pydantic_core does not implement {what}')


def _not_too_deep(exc):
    """Starts each handler that takes any error for an answer about a value or a schema. A refusal is no answer, and
    neither is the end of the stack: this module needs frames of it and the native module does not, so it cannot tell
    whose frames filled it."""
    if isinstance(exc, _Unsupported):
        raise exc
    if isinstance(exc, RecursionError):
        _unsupported(_DEEPER)


_DEEPER = 'a value or a schema that nests deeper than this interpreter allows'


def _guarded(function):
    """The way into each part of this module that calls itself or many others. It refuses what needs more frames than
    there are, also when a function of the caller raises the RecursionError."""
    @functools.wraps(function)
    def run(*args, **kwargs):
        try:
            return function(*args, **kwargs)
        except RecursionError:
            _unsupported(_DEEPER)

    return run


def _instance(value, kind):
    """The type check of the native module on an argument or an option of a schema. It reads the characters of a text,
    and not what `str` of a subclass returns."""
    if not isinstance(value, kind):
        shown = "'None'" if value is None else f"'{type(value).__name__}' object"
        raise TypeError(f"{shown} is not an instance of '{kind.__name__}'")
    if kind is str:
        value = str.__str__(value)
        if not value.isascii():
            value.encode()  # it reads a text as UTF-8
    return value


def _own_text(value):
    """A text that keeps its type, because a result or a function gets the object itself."""
    _instance(value, str)
    return value


def _kept_text(value):
    """A text that the native module keeps without reading it."""
    with contextlib.suppress(UnicodeEncodeError):
        _instance(value, str)
    return value


def _name_of(s, cls, default=None):
    """The name of a class: its `cls_name` unless that is no text, or else what the class says."""
    try:
        return _instance(s['cls_name'], str)
    except (KeyError, TypeError, ValueError):
        return _instance(cls.__name__, str) if isinstance(cls, type) else default


def _option(s, key, kind, default=None, config=None, config_key=None):
    """An option from a schema, or else from the configuration, with the type that it must have."""
    if key in s:
        return _instance(s[key], kind)
    config_key = config_key or key
    return _instance(config[config_key], kind) if config and config_key in config else default


def _length(s, key, config=None, config_key=None):
    """An option that is a length or an index: not negative, and of a type that Python takes for an index."""
    source, name = (s, key) if key in s else (config or {}, config_key)
    if name not in source:
        return None
    value = operator.index(source[name])
    if not 0 <= value < 2**64:
        raise OverflowError("can't convert negative int to unsigned" if value < 0 else 'int too big to convert')
    return value


def _strict(s, config):
    return _option(s, 'strict', bool, False, config)


def _flags(*values):
    for value in values:
        if value is not None:
            _instance(value, bool)


def _not_partial(mode):
    message = "Invalid partial mode, should be `'off'`, `'on'`, `'trailing-strings'` or a `bool`"
    if not isinstance(mode, (bool, str)):
        raise TypeError(message)
    if mode in (True, 'on', 'trailing-strings'):
        _unsupported(f'allow_partial={mode!r}')
    if mode not in (False, 'off'):
        raise ValueError(message)


def _check_cache_mode(mode):
    """The mode only changes the speed, so it needs no more than the check."""
    message = "Invalid string cache mode, should be `'all'`, '`keys`', `'none`' or a `bool`"
    if not isinstance(mode, (bool, str)) or (isinstance(mode, str) and not _encodable(mode)):
        raise TypeError(message)
    if mode not in (True, False, 'all', 'keys', 'none'):
        raise ValueError(message)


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
    **dict.fromkeys(('model_type', 'model_attributes_type', 'dataclass_type', 'dict_type', 'frozen_dict_type',
                     'ordered_dict_type', 'counter_type'), 'Input should be an object'),
    **dict.fromkeys(('list_type', 'deque_type', 'tuple_type', 'iterable_type', 'set_type', 'frozen_set_type'),
                    'Input should be a valid array'),
    'none_required': 'Input should be null', 'named_tuple_type': 'Input should be an array or an object',
    'time_delta_type': 'Input should be a valid duration',
    'time_delta_parsing': 'Input should be a valid duration, {error}',
    'arguments_type': 'Arguments must be an array or an object',
}
_COUNTED = ('min_length', 'max_length', 'max_digits', 'decimal_places', 'whole_digits')
_CONTEXT_KEYS = {kind: [key for key in re.findall(r'\{(\w+)\}', template) if key != 'expected_plural']
                 for kind, template in _TEMPLATES.items()}
_CONTEXT_KEYS['union_tag_invalid'] = ['discriminator', 'tag', 'expected_tags']
_CONTEXT_KINDS = {
    **dict.fromkeys(('gt', 'ge', 'lt', 'le', 'multiple_of'), 'Number'),
    **dict.fromkeys(('min_length', 'max_length', 'actual_length', 'expected_version'), 'usize'),
    **dict.fromkeys(('max_digits', 'decimal_places', 'whole_digits'), 'u64'),
    'tz_expected': 'i32', 'tz_actual': 'i32',
}


# It has room for every digit and exponent of a float, whatever context the caller uses.
_DECIMALS = decimal.Context(prec=1100, Emax=decimal.MAX_EMAX, traps=[])


def _shortest(value):
    """The shortest digits that read back as the float. Where two are as near to it, Rust takes the one further from
    zero and `repr` the one with the even digit."""
    with decimal.localcontext(_DECIMALS):
        chosen = decimal.Decimal(repr(value)).normalize()
        other = chosen + decimal.Decimal(1).scaleb(chosen.as_tuple().exponent).copy_sign(chosen)
        halfway = decimal.Decimal(value) * 2 == chosen + other
    return other if halfway and float(other) == value else chosen


def _rust_float(value):
    """A float as Rust writes it: the shortest digits, and never an exponent."""
    if value != value:
        return 'NaN'
    if value in (float('inf'), float('-inf')):
        return 'inf' if value > 0 else '-inf'
    whole = int(value)
    if value == whole and abs(whole) < 2**53:
        return f'-{abs(whole)}' if math.copysign(1, value) < 0 else str(whole)
    return format(_shortest(value), 'f')


def _shown(value):
    try:
        return _lossy(str(value))
    except Exception as exc:
        _not_too_deep(exc)
        return f'<unprintable {type(value).__name__} object>'


def _format(kind, template, context):
    """The message of a known error."""
    keys = _CONTEXT_KEYS[kind]
    plural = '{expected_plural}' in template  # a text of the context may hold the marker too
    for key in keys:
        value = context[key]
        shown = (_shown(value) if key == 'error' else _rust_float(value) if isinstance(value, float) else
                 'more' if value is None and key == 'actual_length' else str(value))
        template = template.replace('{%s}' % key, shown)
    if plural:
        count = next(context[key] for key in keys if key in _COUNTED)
        template = template.replace('{expected_plural}', '' if count == 1 else 's')
    return template


def _format_custom(template, context):
    for key, value in (context or {}).items():
        if isinstance(value, str):
            value = _encoded(value)
        elif isinstance(value, int):
            value = int(value)  # True counts as 1
        template = template.replace('{%s}' % _instance(key, str), _shown(value))
    return template


def _context_value(kind, context, key):
    """A value of the context that a caller gives to a known error, in the type that the message needs."""
    name = ''.join(part.title() for part in kind.split('_'))
    if context is None or key not in context:
        raise TypeError(f"{name}: '{key}' required in context")
    value, wanted = context[key], _CONTEXT_KINDS.get(key, 'String')
    if key == 'error' and kind in ('value_error', 'assertion_error'):
        return value
    if kind == 'too_long' and key == 'actual_length':
        wanted = 'Option<usize>'
        if value is None:
            return None
    try:
        if wanted == 'String':
            return _encoded(value)
        if wanted == 'Number':
            if isinstance(value, str):
                return _encoded(value)
            if isinstance(value, int) and _is_word(value):
                return int(value)
            if (number := _as_float(value)) is not None:
                return number
        number, bits = operator.index(value), 31 if wanted == 'i32' else 64
        if (-2**31 if wanted == 'i32' else 0) <= number < 2**bits:
            return number
    except Exception as exc:
        _not_too_deep(exc)
    raise TypeError(f"{name}: '{key}' context value must be a {wanted}") from None


def _encoded(value):
    str.encode(value)
    return str.__str__(value)


# ---------------------------------------------------------------- public exceptions

def _debug(text):
    """A text as Rust shows it in a debug message."""
    out = []
    for char in text:
        if char in '"\\':
            out.append('\\' + char)
        elif char in '\n\r\t\0':
            out.append({'\n': '\\n', '\r': '\\r', '\t': '\\t', '\0': '\\0'}[char])
        elif not char.isprintable() or unicodedata.category(char) in ('Mn', 'Me'):
            out.append('\\u{%x}' % ord(char))
        else:
            out.append(char)
    return f'"{"".join(out)}"'


class SchemaError(Exception):
    __slots__ = '_message',

    def __new__(cls, message):
        self = super().__new__(cls, message)
        self._message = _instance(message, str)
        return self

    def error_count(self):
        return 0

    def errors(self):
        return []

    def __str__(self):
        return self._message

    def __repr__(self):
        return f'SchemaError({_debug(self._message)})'


class PydanticCustomError(ValueError):
    __slots__ = '_type', '_template', '_context'

    def __new__(cls, error_type, message_template, context=None, /):
        self = super().__new__(cls, error_type, message_template, context)
        self._type, self._template = _instance(error_type, str), _instance(message_template, str)
        self._context = context if context is None else _instance(context, dict)
        return self

    type = property(lambda self: self._type)
    message_template = property(lambda self: self._template)
    context = property(lambda self: self._context)

    @_guarded
    def message(self):
        return _format_custom(self._template, self._context)

    def __str__(self):
        return self.message()

    def __repr__(self):
        return f'{self.message()} [type={self.type}, context={_shown(self.context)}]'


class PydanticKnownError(ValueError):
    __slots__ = '_type', '_context', '_shown'

    @_guarded
    def __new__(cls, error_type, context=None, /):
        known = _instance(error_type, str)
        if known not in _TEMPLATES:
            raise KeyError(f"Invalid error type: '{known}'")
        if context is not None:
            _instance(context, dict)
        self = super().__new__(cls, error_type, context)
        self._type = known
        self._shown = {key: _context_value(error_type, context, key) for key in _CONTEXT_KEYS[error_type]}
        self._context = context if context is None else {**self._shown, **context}
        return self

    type = property(lambda self: self._type)
    message_template = property(lambda self: _TEMPLATES[self._type])
    context = property(lambda self: self._context if self._context is None else dict(self._context))

    @_guarded
    def message(self):
        return _format(self._type, _TEMPLATES[self._type], self._shown)

    __str__ = PydanticCustomError.__str__
    __repr__ = PydanticCustomError.__repr__


class PydanticOmit(Exception):
    def __new__(cls):
        return super().__new__(cls)

    def __str__(self):
        return 'PydanticOmit()'

    __repr__ = __str__


class PydanticUseDefault(Exception):
    def __new__(cls):
        return super().__new__(cls)

    def __str__(self):
        return 'PydanticUseDefault()'

    __repr__ = __str__


class PydanticSerializationError(ValueError):
    __slots__ = '_message',

    def __new__(cls, message):
        self = super().__new__(cls, message)
        self._message = _instance(message, str)
        return self

    def __str__(self):
        return self._message

    def __repr__(self):
        return f'PydanticSerializationError({self._message})'


class PydanticSerializationUnexpectedValue(ValueError):
    __slots__ = '_message', '_field_name', '_field_type', '_input'

    def __new__(cls, message=None, field_name=None, field_type=None, input_value=None, /):
        given = message, field_name, field_type, input_value
        self = super().__new__(cls, *given)
        texts = [text if text is None else _instance(text, str) for text in given[:3]]
        self._message, self._field_name, self._field_type, self._input = texts[0], field_name, texts[2], input_value
        return self

    def __str__(self):
        text = '\n'.join(map(_shown_error, self._message)) if isinstance(self._message, tuple) else self._message or ''
        if self._field_type is not None:
            text += f'{": " if text else ""}Expected `{self._field_type}`'
            if self._input is not None:
                text += ' - serialized value may not be as expected'
        if self._input is not None:
            where = f"field_name='{_shown(self._field_name)}', " if self._field_name is not None else ''
            text += f' [{where}input_value={_short_repr(self._input)}, input_type={type(self._input).__name__}]'
        return text or 'Unexpected Value'

    def __repr__(self):
        return f'PydanticSerializationUnexpectedValue({PydanticSerializationUnexpectedValue.__str__(self)})'


def _union_error(errors):
    """The error for a value that no choice of a union takes. Its text can be long, so it is made only when needed."""
    error = PydanticSerializationUnexpectedValue()
    error._message = tuple(errors)
    return error


def _shown_error(error):
    """An exception as Rust shows it."""
    try:
        text = _lossy(str(error))
    except Exception as exc:
        _not_too_deep(exc)
        text = '<exception str() failed>'
    return f'{type(error).__qualname__}: {text}'


def _error_text(exc):
    """An exception as an error of the validation shows it: without a colon when it has no text."""
    shown, name = _shown_error(exc), type(exc).__qualname__
    return name if shown == f'{name}: ' else shown


class _Line:
    """One error: its type, its place, the input and the context. `template` is set for a custom error, and `shown`
    has the values for the message when they are not those of the context."""
    __slots__ = ('type', 'loc', 'input', 'context', 'template', 'shown')

    def __init__(self, type_, input_, context=None, loc=(), template=None, shown=None):
        self.type, self.input, self.context, self.loc = type_, input_, context, loc
        self.template, self.shown = template, shown

    def copy(self):
        return _Line(self.type, self.input, self.context, self.loc, self.template, self.shown)

    @property
    def custom(self):
        return self.template is not None

    def message(self, input_type):
        if self.template is not None:
            return _format_custom(self.template, self.context)
        template = (input_type != 'python' and _JSON_TEMPLATES.get(self.type)) or _TEMPLATES[self.type]
        return _format(self.type, template, self.context if self.shown is None else self.shown)


def _line_of(error, value, loc=()):
    """The line for a PydanticCustomError or a PydanticKnownError about a value."""
    if isinstance(error, PydanticCustomError):
        return _Line(error.type, value, error.context, loc, error.message_template)
    return _Line(error.type, value, error.context, loc, None, error._shown)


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
        raw = text.encode()
    except Exception as exc:
        _not_too_deep(exc)
        text = f'<unprintable {type(value).__qualname__} object>'
        raw = text.encode()
    if len(raw) <= 50:
        return text
    head, tail = 25, len(raw) - 24
    while raw[head] & 0xC0 == 0x80:
        head -= 1
    while raw[tail] & 0xC0 == 0x80:
        tail += 1
    return (raw[:head] + b'...' + raw[tail:]).decode()


@functools.cache
def _error_url_prefix():
    try:
        import pydantic

        version = '.'.join(_instance(pydantic.__version__, str).split('.')[:2])
    except Exception as exc:
        _not_too_deep(exc)
        version = 'latest'
    return f'https://errors.pydantic.dev/{version}/v/'


@functools.cache
def _shows_urls():
    old = os.environ.get('PYDANTIC_ERRORS_OMIT_URL')
    if old is None:
        return os.environ.get('PYDANTIC_ERRORS_INCLUDE_URL', '1').lower() in ('1', 'true')
    try:
        _warnings.warn('PYDANTIC_ERRORS_OMIT_URL is deprecated, use PYDANTIC_ERRORS_INCLUDE_URL instead', DeprecationWarning, 2)
    except Exception:  # a filter that turns warnings into errors
        pass
    return not old


def _loc_key(key):
    if isinstance(key, str):
        return _lossy(key)
    if isinstance(key, int) and _is_word(key):
        return int(key)
    try:
        return _lossy(repr(key))
    except Exception as exc:
        _not_too_deep(exc)
        return f'<unprintable {type(key).__qualname__} object>'


class ValidationError(ValueError):
    __slots__ = '_title', '_lines', '_input_type', '_hide_input'

    def __new__(cls, title, line_errors, input_type='python', hide_input=False):
        self = super().__new__(cls, title, line_errors, input_type, hide_input)
        for line in line_errors:
            _instance(line, _Line)
        if _instance(input_type, str) not in ('python', 'json', 'string'):
            raise ValueError(f'Invalid error mode: {input_type}')
        self._title, self._lines, self._input_type = title, list(line_errors), input_type
        self._hide_input = _instance(hide_input, bool)
        return self

    @classmethod
    def _raised(cls, title, lines, input_type, hide_input):
        """An error of a validator. The native ones have no `args`."""
        self = cls(title, lines, input_type, hide_input)
        self.args = ()
        return self

    title = property(lambda self: self._title)

    @classmethod
    def from_exception_data(cls, title, line_errors, input_type='python', hide_input=False):
        lines = []
        _instance(line_errors, list), _instance(input_type, str), _instance(hide_input, bool)
        for item in line_errors:
            kind = _instance(item, dict)['type']
            if isinstance(kind, str):
                kind = PydanticKnownError(kind, _instance(item['ctx'], dict) if 'ctx' in item else None)
            elif not isinstance(kind, PydanticCustomError):
                raise TypeError('`type` should be a `str` or `PydanticCustomError`')
            loc = item.get('loc', ())
            if not isinstance(loc, (tuple, list)):
                raise TypeError('Location must be a list or tuple of strings and ints')
            lines.append(_line_of(kind, item.get('input'), tuple(map(_loc_key, loc))))
        return cls(title, lines, input_type, hide_input)

    def __reduce__(self):
        errors = self.errors(include_url=_shows_urls())
        for line, item in zip(self._lines, errors):
            if line.custom:
                item['type'] = PydanticCustomError(line.type, line.template, line.context)
        return self.from_exception_data, (self._title, errors, self._input_type, self._hide_input)

    def error_count(self):
        return len(self._lines)

    def _details(self, include_url, include_context, include_input):
        for flag in (include_url, include_context, include_input):
            _instance(flag, bool)
        for line in self._lines:
            item = {'type': line.type, 'loc': line.loc, 'msg': line.message(self._input_type)}
            if include_input:
                item['input'] = line.input
            if include_context and line.context is not None:
                item['ctx'] = dict(line.context)
            yield line, item

    @_guarded
    def errors(self, *, include_url=True, include_context=True, include_input=True):
        result = []
        for line, item in self._details(include_url, include_context, include_input):
            if include_url and not line.custom:
                item['url'] = _error_url_prefix() + line.type
            result.append(item)
        return result

    @_guarded
    def json(self, *, indent=None, include_url=True, include_context=True, include_input=True):
        ex, errors = _Ser('json', inf_nan='constants', serialize_unknown=True), []
        ex.write(_indent(indent), False)
        try:
            for line, item in self._details(include_url, include_context, include_input):
                if include_url:
                    item['url'] = _error_url_prefix() + line.type
                out = _Object(ex)
                for key, value in item.items():
                    out.add(key, _infer(value, ex))
                errors.append(out.done())
            return _array(errors, ex)
        except Exception as exc:
            _not_too_deep(exc)
            raise ValueError(f'Error serializing ValidationError to JSON: {_written_error(exc)}') from None

    @_guarded
    def __str__(self):
        count = len(self._lines)
        if not isinstance(self._title, str) or not _encodable(self._title):
            _unsupported(f'the text of a ValidationError with the title {self._title!r}')
        out = [f'{count} validation error{"" if count == 1 else "s"} for {str.__str__(self._title)}']
        for line in self._lines:
            if line.loc:
                parts = [str.__str__(part) if isinstance(part, str) else str(part) for part in line.loc]
                out.append('.'.join(f'`{part}`' if '.' in part else part for part in parts))
            try:
                message = line.message(self._input_type)
            except Exception as exc:
                _not_too_deep(exc)
                message = f'(error rendering message: {_shown_error(exc)})'
            text = f'  {message} [type={line.type}'
            if not self._hide_input and line.type != 'default_factory_not_called':
                text += f', input_value={_short_repr(line.input)}, input_type={type(line.input).__qualname__}'
            out.append(text + ']')
            if not line.custom and _shows_urls():
                out.append(f'    For further information visit {_error_url_prefix()}{line.type}')
        return '\n'.join(out) if self._lines else out[0] + '\n'

    __repr__ = __str__


# ---------------------------------------------------------------- small public types

class PydanticUndefinedType:
    __slots__ = ()

    def __new__(cls):
        raise NotImplementedError('Creating instances of "UndefinedType" is not supported')

    @staticmethod
    def new():
        return PydanticUndefined

    def __repr__(self):
        return 'PydanticUndefined'

    def __copy__(self):
        return self

    def __deepcopy__(self, memo, /):
        return self

    def __reduce__(self):
        return 'PydanticUndefined'


PydanticUndefined = object.__new__(PydanticUndefinedType)


class ArgsKwargs:
    __slots__ = '_args', '_kwargs'  # Like the native classes, these values have no `__dict__` to serialize.

    def __new__(cls, args, kwargs=None):
        self = super().__new__(cls)
        self._args = _instance(args, tuple)
        self._kwargs = (kwargs if kwargs is None else _instance(kwargs, dict)) or None
        return self

    args = property(lambda self: self._args)
    kwargs = property(lambda self: self._kwargs)

    def __eq__(self, other):
        if not isinstance(other, ArgsKwargs):
            return NotImplemented
        return self._args == other._args and self._kwargs == other._kwargs

    __hash__ = None

    def __repr__(self):
        suffix = f', {self._kwargs!r}' if self._kwargs else ''
        return f'ArgsKwargs({self._args!r}{suffix})'


@final
class Some:
    __slots__ = '_value',
    __match_args__ = 'value',

    def __new__(cls, value):
        self = super().__new__(cls)
        self._value = value
        return self

    value = property(lambda self: self._value)

    def __repr__(self):
        return f'Some({self._value!r})'

    def __class_getitem__(cls, item):
        return cls


class TzInfo(datetime.tzinfo):
    __slots__ = ('_seconds',)

    def __new__(cls, seconds=0.0):
        if not hasattr(type(seconds), '__float__') and not hasattr(type(seconds), '__index__'):
            raise TypeError(f'must be real number, not {type(seconds).__name__}')
        number = float(seconds)
        if number != number:
            number = 0.0
        # the native argument is a 32-bit float, which it then cuts to a 32-bit integer
        number = struct.unpack('f', struct.pack('f', max(-1e10, min(1e10, number))))[0]
        return _tz_info(max(-2**31, min(2**31 - 1, int(number))))

    def utcoffset(self, dt):
        return datetime.timedelta(seconds=self._seconds)

    def dst(self, dt):
        return None

    def tzname(self, dt):
        return str(self)

    def fromutc(self, dt):
        return dt + self.utcoffset(None)

    def __str__(self):
        if not self._seconds:
            return 'UTC'
        minutes, seconds = divmod(abs(self._seconds), 60)
        text = f'{"-" if self._seconds < 0 else "+"}{minutes // 60:02}:{minutes % 60:02}'
        return f'{text}:{seconds:02}' if seconds else text

    def __repr__(self):
        return f'TzInfo({self._seconds})'

    def _compare(compare):
        def method(self, other):
            offset = other.utcoffset(None) if isinstance(other, datetime.tzinfo) else None
            if offset is None:
                return NotImplemented
            seconds = offset.total_seconds()
            return compare(self._seconds, int(math.copysign(math.floor(abs(seconds) + .5), seconds)))
        return method

    __eq__, __ne__, __lt__, __le__, __gt__, __ge__ = map(_compare, (
        operator.eq, operator.ne, operator.lt, operator.le, operator.gt, operator.ge))
    del _compare

    def __hash__(self):
        return hash(self._seconds)

    def __deepcopy__(self, memo):
        return _tz_info(self._seconds)

    def __reduce__(self):
        return TzInfo, (self._seconds,)


def _tz_info(seconds):
    if seconds == 0:
        return _UTC
    if abs(seconds) >= 86400:
        raise ValueError(f'TzInfo offset must be strictly between -86400 and 86400 (24 hours) seconds, got {seconds}')
    zone = datetime.tzinfo.__new__(TzInfo)
    zone._seconds = seconds
    return zone


_UTC = datetime.tzinfo.__new__(TzInfo)
_UTC._seconds = 0


# ---------------------------------------------------------------- URLs

_DEFAULT_PORTS = {'http': 80, 'https': 443, 'ws': 80, 'wss': 443, 'ftp': 21}


def _escapes(special):
    # Controls, everything after ASCII, and the special characters. The class
    # names the others: a range up to U+10FFFF costs half a second in the emulator.
    return re.compile('[^%s]' % ''.join(re.escape(chr(code)) for code in range(0x20, 0x7f) if chr(code) not in special))


_FRAGMENT_ESCAPES = _escapes(' "<>`')
_PATH_ESCAPES = _escapes(' "<>`#?{}')
_USER_ESCAPES = _escapes(' "<>`#?{}/:;=@[\\]^|')
_QUERY_ESCAPES = _escapes(' "#<>')
_SPECIAL_QUERY_ESCAPES = _escapes(' "#<>\'')
_OPAQUE_ESCAPES = _escapes('')
_BAD_POINTS = re.compile(r'%(?![0-9A-Fa-f]{2})|[\x00-\x20"#<>\[\\\]^`{|}\x7f-\x9f\ufdd0-\ufdef\U000e0000-\U000e0fff'
                         + ''.join(chr(plane << 16 | last) for plane in range(17) for last in (0xfffe, 0xffff)) + ']')


def _unescaped(text):
    return re.sub(rb'%([0-9A-Fa-f]{2})', lambda found: bytes([int(found[1], 16)]), text.encode())


def _escaped(text, escapes):
    return escapes.sub(lambda found: ''.join(f'%{byte:02X}' for byte in found[0].encode()), text)


def _url_error(reason):
    raise ValueError(reason)


class _ParsedUrl:
    """The parts of a URL as the native parser finds them. `file:` URLs, IPv6 addresses and hosts that need the
    rules of internationalized names are refused."""

    def __init__(self, text):
        self.broken = None  # the last rule of the URL standard that the text breaks without being invalid
        inner = text.strip(''.join(map(chr, range(33))))
        if inner != text:
            self.broken = 'leading or trailing control or space character are ignored in URLs'
        rest = re.sub('[\t\n\r]', '', inner)
        if rest != inner:
            self.broken = 'tabs or newlines are ignored in URLs'
        match = re.match(r'([A-Za-z][A-Za-z0-9+.\-]*):(.*)\Z', rest, re.S)
        if not match:
            _url_error('relative URL without a base')
        self.scheme, rest = match[1].lower(), match[2]
        self.special = self.scheme in _DEFAULT_PORTS
        if self.scheme == 'file':
            _unsupported(f'the URL scheme {self.scheme!r}')
        self.username = self.password = self.host = self.port = self.query = self.fragment = None
        self.authority = self.special or rest.startswith('//')
        end = '/?#\\\\' if self.special else '/?#'
        if self.authority:
            slashes = re.match(r'[/\\]*' if self.special else '//', rest)[0]
            if slashes != '//':
                self.broken = 'expected //'
            authority = re.match(f'[^{end}]*', rest[len(slashes):])[0]
            rest = self.read_authority(authority, rest[len(slashes) + len(authority):])
        path, rest = re.match('([^?#]*)(.*)', rest, re.S).groups()
        self.path = self.read_path(path)
        rest, mark, fragment = rest.partition('#')
        if rest:
            self.check(rest[1:])
            self.query = _escaped(rest[1:], _SPECIAL_QUERY_ESCAPES if self.special else _QUERY_ESCAPES)
        if mark:
            self.check(fragment, '\0', 'NULL characters are ignored in URL fragment identifiers')
            self.fragment = _escaped(fragment, _FRAGMENT_ESCAPES)

    def check(self, text, named='', rule=None):
        """Notes the last character that a URL should not have. One of them can have its own rule."""
        found = _BAD_POINTS.findall(text)
        if found:
            self.broken = ('expected 2 hex digits after %' if found[-1] == '%' else rule if found[-1] == named
                           else 'non-URL code point')

    def read_authority(self, authority, rest):
        user, at, hostport = authority.rpartition('@')
        if '@' in user:
            self.broken = 'unencoded @ sign in username or password'
        if at and not user and not hostport and rest:
            _url_error('empty host')
        self.check(user)
        name, _, password = user.partition(':')
        self.username, self.password = (_escaped(part, _USER_ESCAPES) or None for part in (name, password))
        if hostport.startswith('['):
            _unsupported('IPv6 addresses in URLs')
        host, colon, port = hostport.partition(':')
        if not host and (self.special or colon):
            _url_error('empty host')
        self.host = (self.read_host(host) if self.special else self.read_opaque_host(host)) or None
        if colon and not self.special:
            port, backslash, more = port.partition('\\')
            rest = backslash + more + rest
        if not re.fullmatch('0*[0-9]{0,5}', port) or int(port[-5:] or 0) > 65535:
            _url_error('invalid port number')
        if port and int(port[-5:]) != _DEFAULT_PORTS.get(self.scheme):
            self.port = int(port[-5:])
        if self.host is None and (self.username or self.password):
            _url_error('empty host')
        return rest

    @staticmethod
    def read_opaque_host(host):
        if re.search(r'[\0 #/:<>?@\[\\\]^|]', host):
            _url_error('invalid domain character')
        return _escaped(host, _OPAQUE_ESCAPES)

    @staticmethod
    def read_host(host):
        name = _unescaped(host).lower()
        if not name.isascii() or name.startswith(b'xn--') or b'.xn--' in name:
            _unsupported(f'the internationalized host name {host!r} in a URL')
        name = name.decode()
        if re.search(r'[\x00-\x20\x7f%#/:<>?@\[\\\]^|]', name):
            _url_error('invalid international domain name')
        if not name:
            _url_error('empty host')
        labels = name.removesuffix('.').split('.')
        if not re.fullmatch('[0-9]+|0x[0-9a-f]*', labels[-1]):
            return name
        numbers = []
        for label in labels:
            if not re.fullmatch('0x[0-9a-f]*|0[0-7]*|[1-9][0-9]*', label) or len(label.removeprefix('0x').lstrip('0')) > 11:
                _url_error('invalid IPv4 address')
            numbers.append(int(label[2:] or '0', 16) if label.startswith('0x') else int(label, 8 if label.startswith('0') else 10))
        *high, last = numbers
        if len(numbers) > 4 or last >= 256 ** (4 - len(high)) or any(number > 255 for number in high):
            _url_error('invalid IPv4 address')
        address = last + sum(number << 8 * (3 - place) for place, number in enumerate(high))
        return '.'.join(str(address >> shift & 255) for shift in (24, 16, 8, 0))

    def read_path(self, text):
        self.check(text, *(('\\', 'backslash') if self.special else ()))
        if not self.authority and not text.startswith('/'):
            return _escaped(text, _OPAQUE_ESCAPES)
        if self.authority and not self.special and not text:
            return ''
        segments = re.split(r'[/\\]' if self.special else '/', text)
        if not segments[0] and len(segments) > 1:
            del segments[0]
        path = '/'
        for index, segment in enumerate(segments):
            segment = _escaped(segment, _PATH_ESCAPES)
            slash = '/' if index < len(segments) - 1 else ''
            dots = segment.lower().replace('%2e', '.')
            if dots == '..':
                before = path[:-1].rfind('/')
                # what looks like a drive letter stays, whatever the scheme is
                if before >= 0 and not re.match(r'/[A-Za-z][:|][/\\]', path[before:]):
                    path = path[:before + 1]
            elif dots != '.':
                path += segment + slash
        return path

    def __str__(self):
        out = f'{self.scheme}:'
        if self.authority:
            user = (self.username or '') + (f':{self.password}' if self.password else '')
            out += f'//{user}{"@" if user else ""}{self.host or ""}' + (f':{self.port}' if self.port is not None else '')
        elif self.path.startswith('//'):
            out += '/.'
        return (out + self.path + (f'?{self.query}' if self.query is not None else '')
                + (f'#{self.fragment}' if self.fragment is not None else ''))


class Url:
    __slots__ = '_text', '_parts', '_empty_path'

    @_guarded
    def __new__(cls, url, *, preserve_empty_path=False):
        try:
            return cls._of(url, _instance(preserve_empty_path, bool), False)
        except _Fail as exc:
            raise ValidationError._raised('url', exc.lines, 'python', False) from None

    @classmethod
    def _of(cls, value, preserve_empty_path, strict, st=None, max_length=None):
        """The URL for a value. Its errors are those of the `url` schema."""
        try:
            text = str(value) if isinstance(value, Url) else _to_str(value, st or _State(), strict)
        except _Fail:
            _fail('url_type', value)
        if max_length is not None and len(text.encode()) > max_length:
            _fail('url_too_long', value, {'max_length': max_length})
        if isinstance(value, Url) and st:
            return value
        self = object.__new__(cls)
        if isinstance(value, Url):
            self._text, self._parts, self._empty_path = value._text, value._parts, value._empty_path
            return self
        if not text:
            _fail('url_parsing', value, {'error': 'input is empty'})
        try:
            self._parts = parts = _ParsedUrl(text)
        except _Unsupported:
            raise
        except ValueError as exc:
            _fail('url_parsing', value, {'error': str(exc)})
        if strict and parts.broken:
            _fail('url_syntax_violation', value, {'error': parts.broken})
        self._empty_path = (preserve_empty_path and parts.special and parts.path == '/'
                            and not re.match('[^/?#]*/', text.partition(':')[2].lstrip('/')))
        self._text = str(parts)
        if self._empty_path:
            parts.path = ''
            self._text = str(parts)
        return self

    scheme = property(lambda self: self._parts.scheme)
    username = property(lambda self: self._parts.username)
    password = property(lambda self: self._parts.password)
    host = property(lambda self: self._parts.host)
    port = property(lambda self: _DEFAULT_PORTS.get(self.scheme) if self._parts.port is None else self._parts.port)
    path = property(lambda self: self._parts.path or None)
    query = property(lambda self: self._parts.query)
    fragment = property(lambda self: self._parts.fragment)

    def unicode_host(self):
        return self.host

    def query_params(self):
        pairs = [part.replace('+', ' ').partition('=') for part in (self.query or '').split('&') if part]
        return [(_unescaped(key).decode('utf-8', 'replace'), _unescaped(value).decode('utf-8', 'replace'))
                for key, _, value in pairs]

    def unicode_string(self):
        return self._text

    def __str__(self):
        return self._text

    def __repr__(self):
        return f"Url('{self._text}')"

    def _compare(compare):
        return lambda self, other: (compare(self._text.encode(), other._text.encode()) if isinstance(other, Url)
                                    else NotImplemented)

    __eq__, __ne__, __lt__, __le__, __gt__, __ge__ = map(_compare, (
        operator.eq, operator.ne, operator.lt, operator.le, operator.gt, operator.ge))
    del _compare

    def __hash__(self):
        return hash(self._text)

    def __bool__(self):
        return True

    def __deepcopy__(self, memo, /):
        return self

    def __getnewargs__(self):
        return self._text,

    def __getstate__(self):
        return None

    @classmethod
    def build(cls, *, scheme, host, username=None, password=None, port=None, path=None, query=None, fragment=None):
        # The URL is written from what was checked, not from what `str` of an argument gives.
        scheme, host = _instance(scheme, str), _instance(host, str)
        username, password, path, query, fragment = (
            None if text is None else _instance(text, str) for text in (username, password, path, query, fragment))
        if port is not None:
            port = operator.index(port)
            if not _is_word(port):
                raise OverflowError('Python int too large to convert to C long')
            if not 0 <= port < 65536:
                raise OverflowError(f'number too {"small" if port < 0 else "large"} to fit in target type')
            port = int.__int__(port)
        user = '' if username is None and password is None else (username or '') + ('' if password is None else f':{password}') + '@'
        return cls(f'{scheme}://{user}{host}' + ''.join(
            mark + str(part) for mark, part in ((':', port), ('/', path), ('?', query), ('#', fragment)) if part is not None))


class MultiHostUrl:
    def __init__(self, url, *, preserve_empty_path=False):
        _unsupported('MultiHostUrl')

    @classmethod
    def build(cls, **kwargs):
        _unsupported('MultiHostUrl.build')


# ---------------------------------------------------------------- JSON

_NUMBER = re.compile(rb'-?(0|[1-9][0-9]*)(\.[0-9]+)?([eE][+-]?[0-9]+)?')
_JSON_DEPTH, _JSON_DIGITS = 200, 4300
_JSON_BRACKETS = re.compile(rb'"[^"\\]*(?:\\.[^"\\]*)*"|([\[{])|[\]}]', re.S)


def _may_exceed_limits(raw):
    """Whether a JSON text nests or counts so far that the native parser may refuse it. Python's parser does not."""
    if len(raw) > _JSON_DIGITS and re.search(rb'[0-9]{%d}' % (_JSON_DIGITS + 1), raw):
        return True
    if raw.count(b'[') + raw.count(b'{') <= _JSON_DEPTH:
        return False
    depth = 0
    for token in _JSON_BRACKETS.finditer(raw):
        if token[1]:
            depth += 1
            if depth > _JSON_DEPTH:
                return True
        elif token[0] in (b']', b'}'):
            depth -= 1
    return False


class _JsonScanner:
    """Run only on input that failed to parse or may exceed a limit, to report the same message and position as the
    native parser."""

    def __init__(self, data, allow_inf_nan):
        self.data, self.pos, self.allow_inf_nan, self.depth = data, 0, allow_inf_nan, 0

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
        if match and len(match[1]) > _JSON_DIGITS:
            self.error('number out of range', match.start(1) + _JSON_DIGITS + 1)
        end = match.end() if match else self.pos + 1
        rest = self.data[end:end + 2]
        # a fraction may follow whole digits, and an exponent may follow both
        if not match or (rest[:1] == b'.' and match.lastindex == 1) or (rest[:1] in (b'e', b'E') and not match[3]):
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
            # The native parser counts the column in the text without its escapes.
            prefix = _json_loads(f'"{self.data[start:start + exc.start].decode()}"')
            self.error('invalid unicode code point', start + len(prefix.encode()))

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
            following = self.data[self.pos:self.pos + 2]
            if following in (b'', b'\\'):
                self.error('EOF while parsing a string', len(self.data))
            if following != b'\\u':
                self.error('unexpected end of hex escape', self.pos + following.startswith(b'\\'))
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
            if self.peek() and self.depth == _JSON_DEPTH:
                self.error('recursion limit exceeded')
            self.depth += 1
            self.value()
            self.depth -= 1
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
    _instance(allow_inf_nan, bool)
    _check_cache_mode(cache_strings)
    _not_partial(allow_partial)
    if not isinstance(data, (str, bytes, bytearray)) or (isinstance(data, str) and not _encodable(data)):
        raise TypeError('Expected bytes, bytearray or str')
    return _from_json(data, None, allow_inf_nan)


def _lossy(text):
    """The text with replacements for what UTF-8 cannot hold."""
    text = str.__str__(text)
    return text if text.isascii() else text.encode('utf-8', 'surrogatepass').decode('utf-8', 'replace')


def _buffer(data):
    """The bytes that a str, bytes or bytearray holds, whatever its class defines."""
    if isinstance(data, str):
        return str.encode(data)
    return bytes((bytes if isinstance(data, bytes) else bytearray).__getitem__(data, slice(None)))


def _encodable(text):
    """Whether a text is free of surrogates. The native module cannot read one that has them."""
    try:
        str.encode(text)
    except UnicodeEncodeError:
        return False
    return True


@_guarded
def _from_json(data, collect, allow_inf_nan=True):
    raw = _buffer(data)

    def constant(name):
        if not allow_inf_nan:
            raise ValueError(name)
        return float(name)

    try:
        if b'\\ud' in raw or b'\\uD' in raw or _may_exceed_limits(raw):
            _JsonScanner(raw, allow_inf_nan).document()
        if raw.startswith(b'\xef\xbb\xbf'):
            raise ValueError('BOM')
        return _json_loads(raw.decode(), parse_int=_int_of, parse_constant=constant, object_pairs_hook=collect)
    except (JSONDecodeError, UnicodeDecodeError, ValueError):
        _JsonScanner(raw, allow_inf_nan).document()
        raise


# ---------------------------------------------------------------- validation: state and helpers

_LAX, _STRICT, _EXACT = 0, 1, 2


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
        self.seen, self.depth = set(), 0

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
        if self.json and id(mapping) in self.repeated:
            return self.repeated[id(mapping)][1]
        return mapping.items() if type(mapping) is dict else _mapping_entries(mapping)

    def refuses_text(self, default):
        """Strict mode for a scalar. JSON has only text for its object keys, so a key is always converted."""
        return self.is_strict(default) and not self.json_key


class ValidationInfo:
    __slots__ = '_config', '_context', '_data', '_field_name', '_mode'
    config, context, data, field_name, mode = map(property, map(operator.attrgetter, __slots__))

    def __init__(self, config, state, field_name):
        self._config, self._context, self._mode = None if config is _NO_CONFIG else config.given, state.context, state.mode
        self._data, self._field_name = state.data, field_name if state.field_name is None else state.field_name

    def __repr__(self):
        return (f'ValidationInfo(config={self.config!r}, context={self.context!r}, '
                f'data={self.data!r}, field_name={self.field_name!r})')


class _Node:
    def __init__(self, name, run, omits=False, **extra):
        self.name, self.run, self.omits = name, run, omits
        self.__dict__.update(extra)


_COMMON_KEYS = {'type', 'ref', 'metadata', 'serialization'}
_VALIDATORS = {}
_CONFIG_KEYS = {
    'title', 'strict', 'extra_fields_behavior', 'from_attributes', 'validate_by_alias', 'validate_by_name',
    'revalidate_instances', 'str_strip_whitespace', 'str_to_lower', 'str_to_upper', 'str_min_length',
    'str_max_length', 'validate_default', 'serialize_by_alias', 'ser_json_inf_nan', 'loc_by_alias',
    'cache_strings', 'hide_input_in_errors', 'use_enum_values', 'allow_inf_nan', 'regex_engine', 'ascii_only',
    'url_preserve_empty_path', 'typed_dict_total',
}
_CONFIG_DEFAULT_ONLY = {
    'ser_json_bytes': 'utf8', 'val_json_bytes': 'utf8', 'ser_json_timedelta': 'iso8601',
    'ser_json_temporal': 'iso8601', 'val_temporal_unit': 'infer', 'validation_error_cause': False,
    'coerce_numbers_to_str': False, 'polymorphic_serialization': False,
}


_NO_CONFIG = {}


def _check_config(config):
    if config is None:
        return _NO_CONFIG
    for key, value in config.items():
        default = _CONFIG_DEFAULT_ONLY.get(key)
        if key not in _CONFIG_KEYS and (key not in _CONFIG_DEFAULT_ONLY or type(value) is not type(default) or value != default):
            _unsupported(f'config setting {key!r}={value!r}')
    return config


def _validator(kind, keys=''):
    def register(builder):
        _VALIDATORS[kind] = builder, _COMMON_KEYS | set(keys.split())
        return builder

    return register


# The schema types of the native module. This one refuses those that it does not implement.
_SCHEMA_TYPES = set("""any none bool int float decimal fraction str bytes date time datetime timedelta literal
missing-sentinel ellipsis enum is-instance is-subclass callable list tuple set frozenset generator deque dict frozendict
ordered-dict counter function-after function-before function-wrap function-plain default nullable union tagged-union
chain lax-or-strict json-or-python typed-dict model-fields model dataclass-args dataclass named-tuple arguments
arguments-v3 call custom-error json url multi-host-url definitions definition-ref uuid complex""".split())


@contextlib.contextmanager
def _building(what):
    """Turns the error of a wrong schema into a SchemaError that names the schema, as the native module does."""
    try:
        yield
    except Exception as exc:
        _not_too_deep(exc)
        raise SchemaError(f'Error building {what}:\n  {_shown_error(exc)}') from None


class _Compiler:
    def __init__(self):
        self.nodes, self.names, self.references = {}, {}, set()

    def root(self, schema, config):
        node = self.build(schema, config)
        for ref in self.references - self.nodes.keys():
            raise SchemaError(f'Definitions error: definition `{ref}` was never filled')
        return node

    def build(self, schema, config):
        kind = _instance(_instance(schema, dict)['type'], str)
        if kind not in _VALIDATORS:
            if kind in _SCHEMA_TYPES:
                _unsupported(f'validation of schema type {kind!r}')
            raise SchemaError(f'Unknown schema type: "{kind}"')
        builder, allowed = _VALIDATORS[kind]
        unknown = schema.keys() - allowed
        if unknown:
            _unsupported(f'{sorted(unknown)} on schema type {kind!r}')
        with _building(f'"{kind}" validator'):
            return builder(self, schema, config)

    def items(self, schema, key, config):
        return self.build(schema[key], config) if key in schema else _ANY_NODE

    def define(self, ref, schema, config):
        try:
            node = self.build(schema, config)
        except _Unsupported as exc:
            node = _Refused(schema, exc)
        if ref in self.nodes:
            raise SchemaError(f'Duplicate ref: `{ref}`')
        self.nodes[ref] = node

    def reference(self, ref):
        self.references.add(ref)
        return _Reference(self, ref)


class _Refused:
    """A definition that is not implemented. It matters only to the values that reach it."""

    def __init__(self, schema, reason):
        self.schema, self.reason = schema, str(reason)

    @property
    def name(self):
        return self.schema['cls'].__name__ if self.schema['type'] == 'model' else self.default

    @property
    def default(self):
        raise _Unsupported(self.reason)

    def run(self, v, st):
        raise _Unsupported(self.reason)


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

def _run_any(v, st):
    st.floor(_STRICT)
    return v


_ANY_NODE = _Node('any', _run_any)


@_validator('any')
def _any(c, s, config):
    return _ANY_NODE


@_validator('none')
def _none(c, s, config):
    def run(v, st):
        if v is not None:
            _fail('none_required', v)

    return _Node('none', run)


# What Rust's `trim` removes. The `strip` of Python also takes U+001C to U+001F.
_RUST_SPACES = ('\t\n\v\f\r \x85\xa0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a'
                '\u2028\u2029\u202f\u205f\u3000')
_INT_TEXT = re.compile(r'-?(?:0|[1-9][0-9]*)\Z')
_LONG_INT_TEXT = re.compile('-?[1-9][0-9]{%d}' % _JSON_DIGITS)
_FLOAT_TEXT = re.compile(r'[+-]?(?:inf(?:inity)?|nan|(?:[0-9]+\.?[0-9]*|\.[0-9]+)(?:e[+-]?[0-9]+)?)\Z', re.A | re.I)


def _text_of(v, error):
    """The text in a str or bytes, or None for another value."""
    if isinstance(v, str):
        if not str.isascii(v) and not _encodable(v):
            _fail('string_unicode', v)
        return str.__str__(v)
    if isinstance(v, bytes):
        try:
            return bytes.decode(v)
        except UnicodeDecodeError:
            _fail(error, v)
    return None


def _as_float(v):
    """The float that Python makes of a value which is no text, or None."""
    if isinstance(v, float):
        return float.__float__(v)
    if isinstance(v, (str, bytes, bytearray)) or not (hasattr(type(v), '__float__') or hasattr(type(v), '__index__')):
        return None
    try:
        return float(v)
    except Exception as exc:
        _not_too_deep(exc)
        return None


def _without_underscores(text):
    """The text without its single underscores between other characters, or None if it has no or other ones."""
    if text[:1] == '_' or text[-1:] == '_' or '_' not in text or '__' in text:
        return None
    return text.replace('_', '')


def _cleaned_int(text):
    """The digits in a text with spaces, a sign, leading zeros, underscores or a zero fraction, or None."""
    size, text = len(text), text.strip(_RUST_SPACES)
    if text[:1] == '+':
        text = text[1:]
        if text[:1] == '-':
            return None
    sign = '-' if text[:1] == '-' else ''
    text = text[len(sign):]
    if sign and text[:1] in ('-', '+'):
        return None
    zeros = re.match('0[0_]*', text)
    if zeros:
        end = zeros.end()
        text = text[end - (text[end:end + 1] in ('', '.')):]
    if text[:1] not in tuple('0123456789-_'):
        return None
    whole, _, fraction = text.partition('.')
    if fraction and not fraction.strip('0'):
        text = whole
    joined = _without_underscores(text)
    if joined is None:
        if len(text) == size:
            return None
        joined = text
    return sign + joined


def _int_of(text):
    """`int` for a number of at most `_JSON_DIGITS` digits, whatever `sys.set_int_max_str_digits` allows."""
    try:
        return int(text)
    except ValueError:
        return int(decimal.Decimal(text))


def _int_from_text(text, original):
    if _LONG_INT_TEXT.match(text):
        _fail('int_parsing_size', original)
    if not _INT_TEXT.match(text):
        text = _cleaned_int(text) or ''
        if not _INT_TEXT.match(text) or _LONG_INT_TEXT.match(text):
            _fail('int_parsing', original)
    return _int_of(text)


def _int_from_float(number, original):
    if not math.isfinite(number):
        _fail('finite_number', original)
    if number % 1.0:
        _fail('int_from_float', original)
    if not -2.0**63 < number < 2.0**63:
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
    text = _text_of(v, 'int_parsing')
    if text is not None:
        return _int_from_text(text, v)
    if type(v) is not float and isinstance(v, (decimal.Decimal, fractions.Fraction)):
        if isinstance(v, decimal.Decimal) and not v.is_finite():
            _fail('finite_number', v)
        whole, parts = v.as_integer_ratio()
        if parts != 1:
            _fail('int_from_float', v)
        return whole
    number = _as_float(v)
    if number is not None:
        return _int_from_float(number, v)
    if type(type(v)) is enum.EnumMeta and hasattr(v, 'value'):
        # the native validator hands back a plain enum's value untouched
        return v.value
    _fail('int_type', v)


def _multiple(value, step):
    if type(step) is int:
        return value % step == 0
    fraction, nearest = math.modf(value / step)
    if abs(fraction) >= .5:
        nearest += math.copysign(1, fraction)
    return not abs(value - nearest * step) > 1e-9


_BOUNDS = (
    ('multiple_of', 'multiple_of', _multiple),
    ('le', 'less_than_equal', lambda v, x: v <= x),
    ('lt', 'less_than', lambda v, x: v < x),
    ('ge', 'greater_than_equal', lambda v, x: v >= x),
    ('gt', 'greater_than', lambda v, x: v > x),
)


def _bound(s, key, name):
    """A limit of a number. A step must be a positive number."""
    if name == 'int':
        try:
            limit = _to_int(s[key], _State(), False)
        except _Fail:
            limit = None
        if not isinstance(limit, int):
            raise ValueError(f"'{key}' must be coercible to an integer")
    else:
        limit = _as_float(s[key])
        if limit is None:
            limit = math.ldexp(s[key], 0)  # raises the error for the type
    if key == 'multiple_of' and not 0 < limit < math.inf:
        raise ValueError("'multiple_of' must be a finite number greater than 0")
    return limit


def _number(name, s, config, convert):
    limits = {'multiple_of': _bound(s, 'multiple_of', name)} if 'multiple_of' in s else {}
    default_strict = _strict(s, config)
    finite = name == 'float' and not _option(s, 'allow_inf_nan', bool, True, config)
    bounds = [(key, error, test, limits.get(key) or _bound(s, key, name)) for key, error, test in _BOUNDS if key in s]

    def run(v, st):
        out = convert(v, st, st.refuses_text(default_strict))
        if bounds and name == 'int' and not isinstance(out, int):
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
    if not strict:
        text = _text_of(v, 'float_parsing')
        if text is not None:
            st.floor(_LAX)
            for number in text.strip(_RUST_SPACES), _without_underscores(text) or '':
                if _FLOAT_TEXT.match(number):
                    return float(number)
            _fail('float_parsing', v)
    number = _as_float(v)
    if number is None and st.json and type(v) is int:  # a number in JSON may be too large for a float
        number = math.inf if v > 0 else -math.inf
    if number is None or (strict and isinstance(v, bool)):
        _fail('float_type', v)
    st.floor(_LAX if isinstance(v, bool) else _STRICT)
    return number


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
    text = _text_of(v, 'bool_parsing')
    if text is not None:
        text = text.lower() if text.isascii() else ''
        if text not in _TRUE and text not in _FALSE:
            _fail('bool_parsing', v)
        return text in _TRUE
    number = None
    if hasattr(type(v), '__index__'):
        try:
            number = operator.index(v)
        except Exception as exc:
            _not_too_deep(exc)
    if number is None or not -2**63 <= number < 2**63:
        number = _as_float(v)
        if number is None or number % 1.0 != 0 or not -2.0**63 < number < 2.0**63:
            _fail('bool_type', v)
    if number not in (0, 1):
        _fail('bool_parsing', v)
    return number == 1


@_validator('bool', 'strict')
def _bool(c, s, config):
    default_strict = _strict(s, config)
    return _Node('bool', lambda v, st: _to_bool(v, st, st.refuses_text(default_strict)))


@_leaf
def _to_str(v, st, strict):
    if type(v) is str and not st.json:
        return v
    if isinstance(v, str):
        st.floor(_STRICT)  # JSON text may also stand for a date or a UUID, so it is not exact
        return _text_of(v, None)
    if strict:
        _fail('string_type', v)
    st.floor(_LAX)
    if isinstance(v, (bytes, bytearray)):
        try:
            # The native module reads bytes from their buffer and asks a bytearray for its text.
            return bytes.decode(v) if isinstance(v, bytes) else v.decode()
        except UnicodeDecodeError:
            _fail('string_unicode', v)
    if type(type(v)) is enum.EnumMeta and hasattr(v, 'value'):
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
# The characters of `\\w` and `\\d` in the native engine, which knows Unicode 16. Python's tables depend on its version.
# Each part is the distance from the end of the last range and, after a dot, the length of the range less one, in base 36.
_WORDS = (
    '1c.9 7.p 4 1.p 1b a 4 5.m 1.u 1.cp 4.b e.4 7 1 h.38 1.1 2.3 1 6 1.2 1 1.j 1.2a 1.3u 1.4s 1.11 2 6.14 8.18 1 1.1 1.1 '
    '1 8.q 4.3 t.a 5.21 4.2t 1.7 2.9 1.i 2 g.1m 2.2s e.1h 4 2 2.19 i.r 4.a 5.n 1.5 8.22 1.3k 2.9 1.i 1.7 2.1 2.l 1.6 1 '
    '3.3 2.8 2.1 2.3 8 4.1 1.4 2.b a 1 2.2 1.5 4.1 2.l 1.6 1.1 1.1 1.1 2 1.4 4.1 2.2 3 7.3 1 7.f b.2 1.8 1.2 1.l 1.6 1.1 '
    '1.4 2.9 1.2 1.2 2 f.3 2.9 9.6 1.2 1.7 2.1 2.l 1.6 1.1 1.4 2.8 2.1 2.2 7.2 4.1 1.4 2.9 1 g.1 1.5 3.2 1.3 3.1 1 1.1 '
    '3.1 3.2 3.b 4.4 3.2 1.3 2 6 e.9 g.c 1.2 1.m 1.f 2.8 1.2 1.3 7.1 1.2 2 2.3 2.9 g.3 1.7 1.2 1.m 1.9 1.4 2.8 1.2 1.3 '
    '7.1 6.1 1.3 2.9 1.2 c.c 1.2 1.1e 1.2 1.4 5.3 7.4 2.9 a.5 1.2 1.h 3.n 1.8 1 2.6 3 4.5 1 1.7 6.9 2.1 d.1l 5.e 1.9 13.1 '
    '1 1.4 1.n 1 1.m 2.4 1 1.6 1.9 2.3 w n.1 6.9 b 1 1 4.9 1.z 4.j 1.h 1.z 9 1l.21 6.25 2.11 1 5 2.16 1.98 1.3 2.6 1 1.3 '
    '2.14 1.3 2.w 1.3 2.6 1 1.3 2.e 1.1k 1.3 2.1u 2.2 w.f g.2d 2.5 3.h7 2.g 1.p 5.22 3.a 7.l 9.l b.j c.c 1.2 1.1 c.2b 3 '
    '4.1 2.9 x.2 1.a 6.2g 7.16 5.1x a.u 1.b 4.b a.13 2.4 b.17 4.p 6.9 12.r 4.1q 1.s 2.a 6.9 d 8.u 1d.24 3.9 h.8 c.37 c.1j '
    '8.9 3.1c 2.a 5.16 2.2 g.2 1.12 5.et 2.5 2.11 2.5 2.7 1 1 1 1.u 2.1g 1.6 1 3.2 1.6 3.3 2.5 4.c 5.2 1.6 f.1 1d.1 j s d '
    'g.c 1f.w h 4 2.9 1 3.4 6 1 1 1.3 1.a 2.3 5.4 4 h.14 ml.1f 1ee.6c 6.8 c.11 1 5 2.1j 7 f.n 9.6 1.6 1.6 1.6 1.6 1.6 1.6 '
    '1.6 1.v 1b d1.2 p.e 1.4 2.4 4.2d 2.1 2.2 1.2h 1.3 5.16 1.2l h.v 1c.f e8.533 1s.h3g 1v.19 2.7g 3.r k.1e 1.9 1.36 11.8 '
    '2.2u 2.1u 2.1 1 1.7 l.1h 4 j.1f c.1x a.9 6.n 3 1.1c 2.z c.s 3.1s e.a 6.u 1.1i 9.d 2.9 6.m 3.20 o.2 2.f 2.4 a.5 2.5 '
    '2.5 9.6 1.6 1.16 1.d 6.3e 1.1 2.9 6.8mb c.m 4.1c 6is.a5 2.2x 12.6 c.4 5.b 1.c 1.4 1 1.1 1.1 1.2z x.a2 i.1r 2.1h 14.b '
    '4.f g.f 3.1 o.2 w.4 1.3q j.9 7.p 4 1.p b.2g 3.5 2.5 2.5 2.2 z.b 1.p 1.i 1.1 1.e 2.d y.3e 1x.1g 3s 3m.s 3.1c f v.v '
    'd.t 5.16 5.t 2.z 4.7 1.4 16.4d 2.9 6.z 4.z 4.13 8.1f c.a 1.e 1.6 1.1 1.a 1.e 1.6 1.1 3.1f c.8m 9.l a.7 o.5 1.15 1.8 '
    '1x.5 2 1.17 1.1 3 2.m a.m 9.u 1t.i 1.1 a.l a.p 1y.1j 6.1 1s.3 1.1 5.7 1.2 1.s 2.2 4 w.s 3.s z.7 1.t p.1h a.l a.i d.h '
    '32.20 1j.1e d.1e d.13 8.9 6.11 3.4 1.m 6y.15 1.1 3.1 g.2 1j.w a 8.w v.l 16.k r.m 9.1y v.f 9.1n 7 d.o 7.9 6.1g 1.9 '
    '4.3 8.z 2 9.1w 4.3 1.c 1 z.h 1.10 6.3 1q.6 1 1.3 1.e 1.9 7.1m 5.9 6.3 1.7 2.1 2.l 1.6 1.1 1.4 1.9 2.1 2.2 2 6 5.6 '
    '2.6 3.4 b.9 1 2 1.11 1.9 1 2 1.3 1.7 d.1 t.22 5.9 4.3 u.1x 1 8.9 4m.1h 2.8 n.5 y.1s 3 b.9 12.1k 7.9 6.j s.q 2.e 4.9 '
    '6.6 55.1m 2t.21 l.7 2 2.7 1.1 1.t 1.1 2.8 c.9 1y.7 2.19 2.7 1.1 r.1q 8 8.21 3 i.20 5j.w f.9 6.8 1.18 1.8 f.9 o.t 2.l '
    '1.d 21.6 1.1 1.17 3 1.1 1.8 8.9 6.5 1.1 1.10 1.1 1.5 7.9 8m.m 9.g 1.14 3.4 d.a 2d 27.pl 2u.32 h.5f 218.2o f.tr g.l '
    'a.32y 5.g6 5a1.1l 1c6.fs 7.u 1.9 6.26 1.9 6.t 2.4 b.1i 9.3 c.9 9.k 5.i c0.18 3.9 5i.1r 3k.22 4.1k 7.g 1s.1 1.1 b.1 '
    'e.4qf 8.yd 15.9 6w7.3 1.6 1.1 1.82 f t.2 2 e.3 8.az 1s4.2y 5.c 3.8 7.9 3.1 381.9 ee.19 2.m f2.4 3.5 8.7 2.6 u.3 44.2 '
    'cb.2c 1.1y 1.1 2 2.1 2.3 1.b 1 1.6 1.1s 1.3 2.7 1.6 1.r 1.3 1.4 1 3.6 1.9f 2.o 1.o 1.u 1.o 1.u 1.o 1.u 1.o 1.u 1.o '
    '1.7 2.1d e8.1i 4.1d 8 e m.4 1.e uo.u 6.5 5x.6 1.g 2.6 1.1 1.4 5.1p x 34.18 3.d 2.9 4 8x.u h.1l d2.15 5y.16 dh.6 1.3 '
    '1.1 1.e 1.5g b.6 15.23 4.9 x2.3 1.q 1.1 1 2 1.9 1.3 1 1 6 4 1 1 1.2 1.1 1 2 1 1 1 1 1.1 1 2.3 1.6 1.3 1.3 1 1.9 1.g '
    '5.2 1.4 1.g hg.p 6.p 6.p 21y.9 sm.wyn w.37d 6.65 2.4g1 e.5rk f.h9 1wi.f1 15u.3t6 5.38f f9e8.6n'
)
_DIGITS = (
    '1c.9 17q.9 3q.9 5i.9 bg.9 3a.9 3a.9 3a.9 3a.9 3a.9 3a.9 3a.9 3a.9 3a.9 2o.9 3a.9 1y.9 7q.9 1y.9 1fq.9 12.9 8c.9 3k.9 '
    '4m.9 6.9 52.9 2e.9 3q.9 6.9 r7q.9 iu.9 12.9 5i.9 m.9 2e.9 ba.9 geu.9 13a.9 1om.9 6.9 m4.9 3k.9 1o.9 40.9 7q.9 9i.9 '
    '3a.9 ae.9 2u.9 6.j 24.9 bq.9 2u.9 ie.9 2e.9 6u.9 1y.9 bq.9 d06.9 1t2.9 2e.9 3q.9 eu.9 iuu.9 250.1d 1ts.9 bq.9 dy.9 '
    '6v.9 np.9 3o6.9'
)


def _ranges(table):
    end = 0
    for part in table.split():
        gap, _, more = part.partition('.')
        start = end + int(gap, 36)
        end = start + int(more or '0', 36) + 1
        yield start, end - 1


@functools.lru_cache(None)
def _class_of(table):
    return ''.join(f'\\U{low:08x}-\\U{high:08x}' for low, high in _ranges(table))


@functools.lru_cache(None)
def _odd_letters():
    """Letters that this interpreter or the native engine does not know, so that they disagree about the case."""
    known = {code for low, high in _ranges(_WORDS) for code in range(low, high + 1)}
    odd = {chr(code) for code in known if unicodedata.category(chr(code)) == 'Cn'}
    if int(unicodedata.unidata_version.partition('.')[0]) > 16:
        letters = map(chr, set(range(sys.maxunicode + 1)) - known)
        odd.update(letter for letter in letters if letter.lower() != letter or letter.upper() != letter)
    return odd


_PATTERN_SIZE = 10 * 2**20  # the native engine refuses a larger pattern
_PATTERN_DEPTH = 60  # it refuses deeper nesting only from 250 on, but counts it in another way


class _RustPattern:
    """Rewrites a pattern of the native engine for `re`. It refuses each form that it does not know, because
    the two engines disagree about many. The result only answers whether a text matches."""

    def __init__(self, pattern, ascii_only):
        self.text, self.at, self.names, self.depth, self.folds = pattern, 0, set(), 0, False
        self.words = _ASCII_WORDS if ascii_only else _class_of(_WORDS)
        self.digits = '0-9' if ascii_only else _class_of(_DIGITS)
        self.source, size = self.alternatives(frozenset())
        if self.at < len(pattern) or size > _PATTERN_SIZE:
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
        """The rest of a group and its size. A flag that is set in it stays set for its later alternatives."""
        out, size = [], 0
        self.depth += 1
        if self.depth > _PATTERN_DEPTH:
            self.refuse()
        while self.at < len(self.text) and self.peek() != ')':
            if self.peek() == '|':
                self.at += 1
                out.append('|')
                size += 50
            elif re.compile(r'\(\?[a-zA-Z-]+\)').match(self.text, self.at):
                flags = self.flags(self.take(r'\(\?([a-zA-Z-]+)\)')[1], flags)
            else:
                source, part = self.repeated(*self.atom(flags))
                out.append(source)
                size += part
        self.depth -= 1
        return ''.join(out), size

    def flags(self, names, flags):
        on, minus, off = names.partition('-')
        if not set(on + off) <= set('ims') or len(set(on + off)) < len(on + off) or (minus and not off):
            self.refuse()
        self.folds = self.folds or 'i' in on
        return (flags | set(on)) - set(off)

    def repeated(self, atom, size):
        times = 0
        while self.peek() and self.peek() in '*+?{':
            low = high = 1
            if self.peek() == '{':
                found = self.take(r'\{([0-9]{1,9})(,?)([0-9]{0,9})\}')  # other digits are no count
                low, count = int(found[1]), found[0]
                high = int(found[3]) if found[3] else low + bool(found[2])
                if high < low:
                    self.refuse()
            else:
                count = self.take('[*+?]')[0]
            self.take(r'\??')
            times, size = times + 1, (size + 50 * (high > low or count in '*+?')) * max(high, 1)
            if times > _PATTERN_DEPTH or size > _PATTERN_SIZE:
                self.refuse()
            atom = f'(?:(?:{atom}){count})'
        return atom, size

    def atom(self, flags):
        """The next item of the pattern and at least the size that it has in the native engine."""
        char = self.peek()
        if char == '(':
            opening = self.take(r'\((?:\?(?:P?<([A-Za-z_][A-Za-z0-9_]*)>|([a-zA-Z-]*):))?')
            if opening[1] in self.names:
                self.refuse()
            self.names |= {opening[1]} - {None}
            inner, size = self.alternatives(self.flags(opening[2], flags) if opening[2] else flags)
            self.take(r'\)')
            return f'(?:{inner})', size + 70
        if char == '[':
            return self.char_class(flags)
        if char == '\\':
            return self.escape(flags)
        if char in '*+?{':
            self.refuse()
        self.at += 1
        if char == '^':
            return '(?m:^)' if 'm' in flags else r'\A', 40
        if char == '$':
            return '(?m:$)' if 'm' in flags else r'\Z', 40
        if char == '.':
            return r'[\s\S]' if 's' in flags else r'[^\n]', 1001
        return self.members([(char, char)], [], [], False, flags)

    def escape(self, flags):
        if self.peek(2) in (r'\A', r'\z'):
            self.at += 2
            return r'\A' if self.text[self.at - 1] == 'A' else r'\Z', 40
        if self.peek(2) in (r'\b', r'\B') and self.peek(3)[2:] != '{':
            self.at += 2
            within, edge = f'[{self.words}]', '(?:(?<={0})(?!{0})|(?<!{0})(?={0}))'
            edge = edge.format(within)
            return edge if self.text[self.at - 1] == 'b' else f'(?!{edge})', 40
        ranges, inside, outside = [], [], []
        self.escaped(ranges, inside, outside)
        return self.members(ranges, inside, outside, False, flags)

    def escaped(self, ranges, inside, outside):
        """Reads an escape that stands for characters: one of them, or a class."""
        kind = self.peek(2)[1:]
        classes = {'d': self.digits, 's': _SPACES, 'w': self.words}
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
        if self.peek() == ']':  # a literal here, which starts no range
            self.at += 1
            ranges.append((']', ']'))
        while True:
            if self.at >= len(self.text) or self.peek(2) in ('&&', '--', '~~'):
                self.refuse()
            if self.peek() == ']':
                self.at += 1
                return self.members(ranges, inside, outside, negated, flags, posix)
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

    def members(self, ranges, inside, outside, negated, flags, posix=()):
        """One character that is in a range or a class. Only ranges and POSIX classes depend on the case."""
        parts, listed = [], ''.join(posix) + ''.join(f'\\U{ord(low):08x}-\\U{ord(high):08x}' for low, high in ranges)
        if listed and 'i' in flags:
            if any(self.odd_case(low, high) for low, high in ranges):
                self.refuse()
            parts.append(f'(?![{_DOTLESS}])(?i:[{listed}])')
        elif listed:
            parts.append(f'[{listed}]')
        parts += [f'[{chars}]' for chars in inside] + [f'[^{chars}]' for chars in outside]
        either = f'(?:{"|".join(parts)})'
        # A POSIX class has the size of at most two ASCII ranges in the native engine.
        counted = ranges + [('\0', '\x7f')] * (2 * len(posix))
        return f'(?:(?!{either})[\\s\\S])' if negated else either, self.class_size(counted, inside, outside, negated, flags)

    def odd_case(self, low, high):
        """Whether the engines disagree about the case of a character in a range."""
        if high < '\x80':
            return False
        return (ord(high) - ord(low) > 0x3000 or any(low <= char <= high for char in _DOTLESS)
                or any(low <= char <= high for char in _odd_letters()))

    def class_size(self, ranges, inside, outside, negated, flags):
        """At least the size of a class in the native engine, measured with its limit."""
        sizes = {self.words: 50170, self.digits: 12750}
        size = sum(sizes.get(chars, 2000) for chars in inside + outside)
        folded = 'i' in flags  # the other case of an ASCII letter can be outside ASCII
        for low, high in ranges:
            one, cases = (80, 4) if high < '\x80' else (140 if low == high else 2000, 2)
            size += one * (cases if folded else 1)
        return size + (1000 * (1 + folded) if negated else 0)

class _Matcher:
    """Answers for a text as the native engine does. Most texts are ASCII and do not need the Unicode classes."""

    def __init__(self, pattern):
        self.pattern, self.unicode = pattern, None
        rewritten = _RustPattern(pattern, True)
        self.ascii, self.folds = re.compile(rewritten.source), rewritten.folds

    def search(self, text):
        if text.isascii():
            return self.ascii.search(text)
        if self.folds and not _odd_letters().isdisjoint(text):
            _unsupported(f'the pattern {self.pattern!r} on the text {text!r}, which has a letter of another Unicode version')
        if self.unicode is None:
            self.unicode = re.compile(_RustPattern(self.pattern, False).source)
        return self.unicode.search(text)


def _compile_pattern(pattern, engine):
    text = _shown(pattern) if isinstance(pattern, str) else getattr(pattern, 'pattern', None)
    if not isinstance(text, str) or not _encodable(text):
        raise SchemaError(f'Invalid pattern, must be str or re.Pattern: {_shown(pattern)}')
    if isinstance(pattern, re.Pattern):
        return text, pattern
    if engine == 'python-re':
        return text, re.compile(pattern)
    if engine != 'rust-regex':
        raise SchemaError(f'Invalid regex engine: {engine}')
    return text, _Matcher(text)


# Letters that got another case or class in a later version of Unicode than some interpreters have.
_LATER_CASED = '\u0295\u019b\u0264\u0277\u027c\ua7d3\ua7d5\uab4b\uab4c\U0001171e'


def _change_case(text, change):
    if not text.isascii() and any(char in _LATER_CASED or unicodedata.category(char) == 'Cn' for char in text):
        _unsupported(f'the change of the case of the text {text!r}, which has a letter of a later Unicode version')
    return change(text)


@_validator('str', 'strict min_length max_length pattern strip_whitespace to_lower to_upper regex_engine ascii_only')
def _str(c, s, config):
    def option(key):
        return _option(s, key, bool, False, config, 'str_' + key)

    pattern = None
    if 'pattern' in s:
        pattern = _compile_pattern(s['pattern'], _option(s, 'regex_engine', str, 'rust-regex', config))
    low, high = _length(s, 'min_length', config, 'str_min_length'), _length(s, 'max_length', config, 'str_max_length')
    strip, lower, upper = option('strip_whitespace'), option('to_lower'), option('to_upper')
    change = str.lower if lower else str.upper if upper else None
    ascii_only, default_strict = _option(s, 'ascii_only', bool, False, config), _strict(s, config)
    constrained = strip or change or pattern or ascii_only or low is not None or high is not None

    def run(v, st):
        out = _to_str(v, st, st.is_strict(default_strict))
        if constrained and not out.isascii() and not _encodable(out):
            _fail('string_unicode', out)
        if strip:
            out = out.strip(_RUST_SPACES)
        if ascii_only and not out.isascii():
            _fail('string_not_ascii', v)
        if low is not None and len(out) < low:
            _fail('string_too_short', v, {'min_length': low})
        if high is not None and len(out) > high:
            _fail('string_too_long', v, {'max_length': high})
        if pattern and pattern[1].search(out) is None:
            _fail('string_pattern_mismatch', v, {'pattern': pattern[0]})
        return _change_case(out, change) if change else out

    return _Node('constrained-str' if constrained else 'str', run)


def _expected(values):
    reprs = [repr(v) for v in values]
    return reprs[0] if len(reprs) == 1 else f'{", ".join(reprs[:-1])} or {reprs[-1]}'


def _is_word(value):
    return isinstance(value, int) and -2**63 <= value < 2**63


class _Lookup:
    """Finds the value of a literal, a member or a choice. The native module asks these tables in this order, and
    leaves the exactness of the match alone."""

    def __init__(self, pairs):
        self.bools, self.ints, self.texts, self.others, self.unhashable, self.equal = {}, {}, {}, {}, [], {}
        for key, value in pairs:
            table = {bool: self.bools, int: self.ints if _is_word(key) else None, str: self.texts}.get(type(key))
            if type(key) is str and not _encodable(key):
                raise SchemaError(f'error extracting str {key!r}')
            if table is not None:
                table[key] = self.equal[key] = value
            if table is None or table is self.bools:
                try:
                    self.others[key] = value
                except Exception as exc:
                    _not_too_deep(exc)
                    self.unhashable.append((key, value))

    def number(self, v):
        if not _is_word(v):
            _fail('int_parsing_size', v)
        return self.ints.get(v, _MISSING)

    def text(self, v):
        if not v.isascii() and not _encodable(v):
            _fail('string_unicode', v)
        return self.texts.get(v, _MISSING)

    def find(self, v, json_key=False):
        found = _MISSING
        if self.bools and (type(v) is bool or (json_key and v.isascii() and v.lower() in _TRUE | _FALSE)):
            found = self.bools.get(v.lower() in _TRUE if json_key else v, _MISSING)
        if found is _MISSING and self.ints and type(v) is int:
            found = self.number(v)
        if found is _MISSING and self.texts and type(v) is str:
            found = self.text(v)
        if found is _MISSING and self.others:
            found = self.hashed(self.others, v)
        if found is _MISSING:
            for key, value in self.unhashable:
                try:
                    if key == v:
                        return value
                except Exception as exc:
                    _not_too_deep(exc)
        return self.hashed(self.equal, v) if found is _MISSING else found

    @staticmethod
    def hashed(table, v):
        try:
            return table.get(v, _MISSING)
        except Exception as exc:  # not hashable
            _not_too_deep(exc)
            return _MISSING


@_validator('literal', 'expected')
def _literal(c, s, config):
    expected = _instance(s['expected'], list)
    if not expected:
        raise SchemaError('`expected` should have length > 0')
    message, lookup = _expected(expected), _Lookup((item, item) for item in expected)

    def run(v, st):
        found = lookup.find(v, st.json_key)
        if found is _MISSING:
            _fail('literal_error', v, {'expected': message})
        return found

    return _Node(f'literal[{",".join(repr(v) for v in expected)}]', run)


def _class_name(s, cls):
    if 'cls_repr' in s:
        return _instance(s['cls_repr'], str)
    return cls.__qualname__ if isinstance(cls, type) else repr(cls)


@_validator('enum', 'cls cls_repr members sub_type missing strict')
def _enum(c, s, config):
    members = _instance(s['members'], list)
    if not members:
        raise SchemaError('`members` should have length > 0')
    values = [member.value for member in members]
    message, lookup = _expected(values), _Lookup(zip(values, members))
    cls = _instance(s['cls'], type)
    name, sub_type, default_strict = _class_name(s, cls), _option(s, 'sub_type', str), _strict(s, config)
    if sub_type not in (None, 'int', 'str', 'float'):
        raise SchemaError("`sub_type` must be one of: 'int', 'str', 'float' or None")

    def member_of(v, st, strict):
        if sub_type is None:
            found = lookup.find(v, st.json_key)
            if found is not _MISSING or strict or st.json:
                return found
        try:
            if sub_type == 'str' or (sub_type is None and isinstance(v, str)):
                table, key = lookup.texts, _to_str(v, st, strict)
            elif sub_type == 'int' or isinstance(v, (int, float)):
                table, key = lookup.ints, _to_int(v, st, strict)
            elif sub_type == 'float':
                table, key = lookup.others, _to_float(v, st, strict)
            else:
                return _MISSING
        except _Fail:
            return _MISSING
        if not table:
            return _MISSING
        return lookup.number(key) if table is lookup.ints else lookup.text(key) if table is lookup.texts else table.get(key, _MISSING)

    def run(v, st):
        if type(v) is cls:
            return v
        strict = st.is_strict(default_strict)
        if strict and st.mode == 'python':
            _fail('is_instance_of', v, {'class': name})
        st.floor(_LAX)
        found = member_of(v, st, strict and not st.json_key)
        if found is not _MISSING:
            return found
        try:
            return cls(v)
        except ValueError:
            _fail('enum', v, {'expected': message})

    return _Node(f'{sub_type}-enum[{name}]' if sub_type else f'enum[{name}]', run)


@_validator('is-instance', 'cls cls_repr')
def _is_instance(c, s, config):
    cls = s['cls']
    try:
        isinstance('cls', cls)
    except Exception as exc:
        _not_too_deep(exc)
        raise SchemaError("'cls' must be valid as the first argument to 'isinstance'") from None
    name = _class_name(s, cls)

    def run(v, st):
        if st.json:
            _fail('needs_python_object', v, {'method_name': 'isinstance'})
        if not isinstance(v, cls):
            _fail('is_instance_of', v, {'class': name})
        return v

    return _Node(f'is-instance[{name}]', run)


@_validator('url', 'allowed_schemes max_length preserve_empty_path strict')
def _url(c, s, config):
    schemes = _option(s, 'allowed_schemes', list)
    if schemes is not None and not schemes:
        raise SchemaError('`allowed_schemes` should have length > 0')
    for scheme in schemes or ():
        _instance(scheme, str)
    default_strict, limit = _strict(s, config), _length(s, 'max_length')
    preserve = _option(s, 'preserve_empty_path', bool, False, config, 'url_preserve_empty_path')

    def run(v, st):
        url = Url._of(v, preserve, st.is_strict(default_strict), st, limit)
        if schemes and url.scheme not in schemes:
            _fail('url_scheme', v, {'expected_schemes': _expected(schemes)})
        st.floor(_LAX)
        return url

    return _Node(f'url[{",".join(repr(x) for x in schemes)}]' if schemes else 'url', run)


# ---------------------------------------------------------------- validation: collections

@_leaf
def _iterate(v, st, strict, make, error):
    """Returns the items of a list-like input and their number, if that is known, and records how exact the match was."""
    if not isinstance(v, make):
        if strict and not st.json:
            _fail(error, v)
        if st.json:
            # the native engine calls a JSON key that is not a frozen set no set
            if type(v) is not list:
                _fail('set_type' if st.json_key and make is frozenset else error, v)
            st.floor(_STRICT)
        else:
            st.floor(_LAX)
    for kind in (list, tuple, set, frozenset):
        if isinstance(v, kind):  # a subclass cannot change what the native engine reads
            return (v, len(v)) if type(v) is kind else (kind.__iter__(v), kind.__len__(v))
    if isinstance(v, (str, bytes, bytearray, abc.Mapping)):
        _fail(error, v)
    try:
        return iter(v), None
    except Exception as exc:
        _not_too_deep(exc)
        _fail(error, v)


def _pull(source):
    """The next item of an iterator as a tuple, an error that it raises, or None at its end."""
    try:
        return next(source),
    except StopIteration:
        return None
    except Exception as exc:
        _not_too_deep(exc)
        return exc


def _numbered(items, length, v, ahead=False):
    """The items with their numbers. The native engine reads some iterators one item `ahead`, which their owner can see."""
    return enumerate(items) if length is not None else _numbered_iterator(items, v, ahead)


def _numbered_iterator(items, v, ahead):
    item, index = _pull(items), 0
    while True:
        after = _pull(items) if ahead else None
        if item is None:
            return
        if isinstance(item, Exception):
            raise _Fail([_Line('iteration_error', v, {'error': _error_text(item)}, (index,))])
        yield index, item[0]
        item, index = after if ahead else _pull(items), index + 1


def _check_length(label, length, v, low):
    if low is not None and length < low:
        _fail('too_short', v, {'field_type': label, 'min_length': low, 'actual_length': length})


def _too_long(label, v, high, length=None):
    _fail('too_long', v, {'field_type': label, 'max_length': high, 'actual_length': length})


def _limits(s):
    return _length(s, 'min_length'), _length(s, 'max_length'), _option(s, 'fail_fast', bool, False)


class _ListNode(_Node):
    """A list waits for the name of a definition that is not built yet."""

    def __init__(self, item, run):
        self.item, self.run, self.known = item, run, None

    @property
    def name(self):
        if self.known is None:
            name = f'list[{self.item.name}]'
            if name == 'list[...]':
                return name
            self.known = name
        return self.known


@_validator('list', 'items_schema min_length max_length strict fail_fast')
def _list(c, s, config):
    item, default_strict, (low, high, fail_fast) = c.items(s, 'items_schema', config), _strict(s, config), _limits(s)
    unchecked = item is _ANY_NODE  # such items are only copied, which keeps a list an exact match

    def run(v, st):
        items, length = _iterate(v, st, st.is_strict(default_strict), list, 'list_type')
        if unchecked and isinstance(v, list) and not st.json:
            out = list(items)
            _check_length('List', length, v, low)
            if high is not None and length > high:
                _too_long('List', v, high, length)
            return out
        out, errors, count = [], [], 0
        for index, raw in _numbered(items, length, v, not unchecked):
            try:
                value, failed = raw if unchecked else item.run(raw, st), False
            except _Fail as exc:
                failed = exc.lines
            except PydanticOmit:
                continue
            count += 1
            if high is not None and count > high:
                _too_long('List', v, high, length)
            if failed:
                errors.extend(_prefix(failed, index))
                if fail_fast:
                    break
            else:
                out.append(value)
        if errors:
            raise _Fail(errors)
        _check_length('List', len(out), v, low)
        return out

    return _ListNode(item, run)


def _set_of(kind, make, label, error):
    def build(c, s, config):
        item, (low, high, fail_fast), default_strict = c.items(s, 'items_schema', config), _limits(s), _strict(s, config)

        def run(v, st):
            items, length = _iterate(v, st, st.is_strict(default_strict), make, error)
            out, errors = set(), []
            for index, raw in _numbered(items, length, v, True):
                try:
                    value = item.run(raw, st)
                    try:
                        out.add(value)
                    except TypeError:
                        _fail('set_item_not_hashable', raw)
                except _Fail as exc:
                    errors.extend(_prefix(exc.lines, index))
                    if fail_fast:
                        break
                except PydanticOmit:
                    pass
                else:
                    if high is not None and len(out) > high:
                        _too_long(label, v, high)
            if errors:
                raise _Fail(errors)
            _check_length(label, len(out), v, low)
            return out if make is set else make(out)

        return _Node(f'{kind}[{item.name}]', run)

    return build


_validator('set', 'items_schema min_length max_length strict fail_fast')(_set_of('set', set, 'Set', 'set_type'))
_validator('frozenset', 'items_schema min_length max_length strict fail_fast')(
    _set_of('frozenset', frozenset, 'Frozenset', 'frozen_set_type'))


@_validator('tuple', 'items_schema variadic_item_index min_length max_length strict fail_fast')
def _tuple(c, s, config):
    nodes = [c.build(item, config) for item in _instance(s['items_schema'], list)]
    names, variadic = [node.name for node in nodes], _length(s, 'variadic_item_index')
    default_strict, (low, high, fail_fast) = _strict(s, config), _limits(s)
    if variadic is not None:
        if variadic >= len(nodes):
            _unsupported(f'variadic_item_index={variadic} on a tuple of {len(nodes)} items')
        names.insert(variadic + 1, '...')
    head, tail = nodes[:variadic], [] if variadic is None else nodes[variadic + 1:]

    def fill(read, take, v, length):
        """Gives each item to its validator, and stops when `take` says so."""
        index = 0
        for node in head:
            if take(node, read(), index):
                return
            index += 1
        if variadic is None:
            if read() is not None:
                _too_long('Tuple', v, len(nodes), length)
            return
        held = collections.deque()  # the last items belong to the validators after the repeated one
        while len(held) < len(tail) and (item := read()) is not None:
            held.append(item)
        last = index
        while (item := read()) is not None:
            held.append(item)
            last = index
            if take(nodes[variadic], held.popleft(), index):
                return
            index += 1
        for place, node in enumerate(tail, last):  # the native engine counts these from the last repeated item
            if take(node, held.popleft() if held else None, place):
                return

    def run(v, st):
        items, length = _iterate(v, st, st.is_strict(default_strict), tuple, 'tuple_type')
        source, out, errors, broken, reads = iter(items), [], [], [], 0

        def read():
            nonlocal reads
            reads += 1
            item = None if broken else _pull(source)
            if isinstance(item, Exception):  # what is missing then counts as absent first
                broken.append(_Line('iteration_error', v, {'error': _error_text(item)}, (reads,)))
                return None
            return item

        def take(node, item, index):
            if item is None:
                if hasattr(node, 'default'):
                    out.append(node.default(st, index))
                else:
                    errors.append(_Line('missing', v, None, (index,)))
                return fail_fast and errors
            try:
                out.append(node.run(item[0], st))
            except _Fail as exc:
                errors.extend(_prefix(exc.lines, index))
            except PydanticOmit:
                pass
            if high is not None and len(out) > high:
                _too_long('Tuple', v, high, length)
            return fail_fast and errors

        fill(read, take, v, length)
        if broken:
            raise _Fail(broken)
        if low is not None and len(out) < low:
            errors.append(_Line('too_short', v, {'field_type': 'Tuple', 'min_length': low, 'actual_length': len(out)}))
        if errors:
            raise _Fail(errors)
        return tuple(out)

    return _Node(f'tuple[{", ".join(names)}]', run)


def _no_entries(mapping, returned):
    """How the running interpreter says that `items` returned something that has no items."""
    if sys.version_info < (3, 15):
        return f'{mapping.__name__}.items() returned a non-iterable (type {returned.__name__})'
    names = (cls.__qualname__ if cls.__module__ in ('builtins', '__main__') else f'{cls.__module__}.{cls.__qualname__}'
             for cls in (mapping, returned))
    return '{}.items() must return an iterable, not {}'.format(*names)


def _mapping_entries(v):
    try:
        entries = v.items()
        try:
            entries = iter(entries)
        except TypeError:
            raise TypeError(_no_entries(type(v), type(entries))) from None
        entries = list(entries)
    except Exception as exc:
        _not_too_deep(exc)
        _fail('mapping_type', v, {'error': _error_text(exc)})
    for entry in entries:
        if not isinstance(entry, tuple) or len(entry) != 2:
            _fail('mapping_type', v, {'error': 'Mapping items must be tuples of (key, value) pairs'})
        yield entry


def _mapping(v, st, strict):
    if not isinstance(v, dict if strict or st.json else (dict, abc.Mapping)):
        _fail('dict_type', v)


@_validator('dict', 'keys_schema values_schema min_length max_length strict fail_fast')
def _dict(c, s, config):
    key_node, value_node = c.items(s, 'keys_schema', config), c.items(s, 'values_schema', config)
    default_strict, (low, high, fail_fast) = _strict(s, config), _limits(s)

    def run(v, st):
        _mapping(v, st, st.is_strict(default_strict))
        out, errors = {}, []
        for key, value in st.entries(v):
            new_key = _MISSING
            st.json_key = st.json
            try:
                new_key = key_node.run(key, st)
            except _Fail as exc:
                errors.extend(_prefix(exc.lines, _loc_key(key), '[key]'))
            except PydanticOmit:
                continue
            finally:
                st.json_key = False
            if fail_fast and errors:
                break
            try:
                new_value = value_node.run(value, st)
            except _Fail as exc:
                errors.extend(_prefix(exc.lines, _loc_key(key)))
                continue
            except PydanticOmit:
                continue
            if fail_fast and errors:
                break
            if new_key is not _MISSING:
                out[new_key] = new_value
                if high is not None and len(out) > high:
                    _too_long('Dictionary', v, high)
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
    factory, value = s.get('default_factory', _MISSING), s.get('default', _MISSING)
    if factory is not _MISSING and value is not _MISSING:
        raise SchemaError("'default' and 'default_factory' cannot be used together")
    has_default = factory is not value
    takes_data = factory is not _MISSING and _option(s, 'default_factory_takes_data', bool, False)
    on_error = _option(s, 'on_error', str, 'raise')
    if on_error not in ('raise', 'omit', 'default'):
        _unsupported(f'on_error={on_error!r}')
    if on_error == 'default' and not has_default:
        raise SchemaError("'on_error = default' requires a `default` or `default_factory`")
    inner = c.build(s['schema'], config)
    check_default = _option(s, 'validate_default', bool, False, config)
    copied = value is not _MISSING and not _hashable(value)

    def default(st, *loc):
        if takes_data and st.field_error:
            raise _Fail([_Line('default_factory_not_called', PydanticUndefined, None, loc)])
        if value is _MISSING:
            made = factory() if not takes_data else factory(() if st.data is None else st.data)
        else:
            made = copy.deepcopy(value) if copied else value
        if not check_default:
            return made
        try:
            return st.run_python(inner, made)
        except PydanticUseDefault:
            raise
        except Exception as exc:
            _not_too_deep(exc)
            if on_error == 'omit':
                raise PydanticOmit from None
            if isinstance(exc, _Fail):
                _prefix(exc.lines, *loc)
            raise

    def run(v, st):
        if v is PydanticUndefined:
            if not has_default:
                _unsupported('PydanticUndefined as the input of a `default` schema that has no default')
            return default(st)
        try:
            return inner.run(v, st)
        except Exception as exc:  # as in the native module, also what a validator function raises
            _not_too_deep(exc)
            if has_default and (on_error == 'default' or isinstance(exc, PydanticUseDefault)):
                return default(st)
            if on_error == 'omit' and not isinstance(exc, PydanticUseDefault):
                raise PydanticOmit from None
            raise

    return _Node(f'default[{inner.name}]', run, omits=on_error == 'omit', **({'default': default} if has_default else {}))


def _hashable(value):
    try:
        hash(value)
    except Exception as exc:
        _not_too_deep(exc)
        return False
    return True


def _custom_error(s):
    """Returns a function that raises the custom error of a union, or None."""
    if 'custom_error_type' not in s:
        return None
    kind, context = _instance(s['custom_error_type'], str), _option(s, 'custom_error_context', dict)
    given = context.given if isinstance(context, _Kept) else context
    if kind not in _TEMPLATES:
        message = _instance(s['custom_error_message'], str)
        error = PydanticCustomError(kind, message, given)
    elif 'custom_error_message' in s:
        raise SchemaError("custom_error_message should not be provided if 'custom_error_type' matches a known error")
    else:
        error = PydanticKnownError(kind, context)

    def raise_it(v):
        line = _line_of(error, v)
        if given:  # its errors show the dict as it is now, and a known message has the values of the construction
            line.context = given
        raise _Fail([line])

    return raise_it


@_validator('union', 'choices mode strict auto_collapse custom_error_type custom_error_message custom_error_context')
def _union(c, s, config):
    choices = []
    for choice in _instance(s['choices'], list):
        schema, label = (choice[0], _shown(choice[1])) if isinstance(choice, tuple) else (choice, None)
        choices.append((label, c.build(schema, config)))
    mode = _option(s, 'mode', str, 'smart')
    if mode not in ('smart', 'left_to_right'):
        raise SchemaError(f'Invalid union mode: `{mode}`, expected `smart` or `left_to_right`')
    if not choices:
        raise SchemaError('One or more union choices required')
    if len(choices) == 1 and s.get('auto_collapse') is not False:
        return choices[0][1]
    custom = _custom_error(s)

    def failed(v, errors):
        if custom:
            custom(v)
        raise _Fail([line for label, node, lines in errors for line in _prefix(lines, node.name if label is None else label)])

    def first(v, st):
        errors = []
        for label, node in choices:
            try:
                return node.run(v, st)
            except _Fail as exc:
                errors.append((label, node, exc.lines))
        return failed(v, errors)

    def smart(v, st):
        outer = st.exact, st.fields_count
        best, errors, omitted = None, [], False
        for label, node in choices:
            st.exact, st.fields_count = _EXACT, None
            try:
                value = node.run(v, st)
            except _Fail as exc:
                errors.append((label, node, exc.lines))
                continue
            except PydanticOmit:
                omitted = omitted or best is None
                continue
            score = st.fields_count, st.exact
            if score == (None, _EXACT):
                st.exact, st.fields_count = outer
                return value
            if best is None or _better(score, best[1]):
                best = value, score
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

    # Every name is read, also behind a label, because the first reading settles the name of a definition.
    names = ','.join(name if label is None else label for label, name in [(label, node.name) for label, node in choices])
    return _Node(f'union[{names}]', first if mode == 'left_to_right' else smart)


def _better(new, old):
    if new[0] is not None and old[0] is not None and new[0] != old[0]:
        return new[0] > old[0]
    return new[1] > old[1]


def _alias_paths(alias):
    """The key paths of an alias: a key, a path of keys, or a list of paths."""
    paths = [[alias]] if isinstance(alias, str) else [alias] if isinstance(alias, list) and alias and isinstance(alias[0], str) else alias
    if not isinstance(paths, list) or not paths:
        _unsupported(f'the alias {alias!r}')
    for path in paths:
        if (not isinstance(path, list) or not path or not isinstance(path[0], str)
                or not all(isinstance(key, str) and _encodable(key) or isinstance(key, int) and _is_word(key) for key in path)):
            _unsupported(f'the alias {alias!r}')
    return [[key if isinstance(key, str) else int(key) for key in path] for path in paths]


_ENTRIES, _ITEMS, _ATTRIBUTES = 'the entries of a dict', 'the items of a mapping', 'the attributes of an object'


def _follow(source, path, kind):
    """The value at an alias path, or `_MISSING`. `kind` tells what the first key names in the source."""
    if kind is _ENTRIES:
        value = dict.get(source, path[0], _MISSING)
    elif kind is _ITEMS:
        value = source.get(path[0], PydanticUndefined)
        value = _MISSING if value is PydanticUndefined else value
    else:
        value = getattr(source, path[0], _MISSING)
    for key in path[1:]:
        if value is _MISSING:
            break
        if kind is _ATTRIBUTES and isinstance(key, str) and not isinstance(value, dict):
            value = getattr(value, key, _MISSING)
        elif isinstance(value, str):
            value = _MISSING
        else:
            try:
                value = value[key]
            except Exception as exc:  # whatever the item access of a foreign class raises means that nothing is there
                _not_too_deep(exc)
                value = _MISSING
    return value


class _Source:
    """Where a value keeps its fields: in its entries or, if that is allowed, in its attributes and keyword values."""

    def __init__(self, v, st, strict, from_attributes, *error):
        self.v, self.named = v, None
        if type(v) is dict:
            self.kind = _ENTRIES
        elif st.json:
            _fail(error[0], v, *error[1:])
        elif from_attributes if st.from_attributes is None else st.from_attributes:
            self.kind = _ENTRIES if isinstance(v, dict) else _ITEMS if isinstance(v, abc.Mapping) and not strict else _ATTRIBUTES
            if self.kind is _ATTRIBUTES and not self.applicable(v):
                if not (isinstance(v, tuple) and len(v) == 2 and isinstance(v[1], dict) and self.applicable(v[0])):
                    _fail('model_attributes_type', v)
                self.v, self.named = v
        elif isinstance(v, dict if strict else (dict, abc.Mapping)):
            self.kind = _ITEMS
        else:
            _fail(error[0], v, *error[1:])

    @staticmethod
    def applicable(v):
        module = getattr(type(v), '__module__', None)
        return isinstance(module, str) and module not in ('builtins', 'datetime', 'collections')

    def find(self, path):
        if self.named is not None:
            found = _follow(self.named, path, _ENTRIES)
            if found is not _MISSING:
                return found
        try:
            return _follow(self.v, path, self.kind)
        except Exception as exc:
            _not_too_deep(exc)
            if self.kind is _ATTRIBUTES:
                _fail('get_attribute_error', self.v, {'error': _error_text(exc)})
            raise

    def entries(self, st):
        return st.entries(self.v) if self.kind is _ITEMS or type(self.v) is dict else dict.items(self.v)


@_validator('tagged-union', 'choices discriminator custom_error_type custom_error_message custom_error_context '
                            'strict from_attributes')
def _tagged_union(c, s, config):
    discriminator = s['discriminator']
    paths = None if callable(discriminator) else _alias_paths(discriminator)
    if paths is None:
        shown = f'{_instance(discriminator.__name__, str)}()'
    else:
        shown = ' | '.join('.'.join(f"'{str.__str__(key)}'" if isinstance(key, str) else str(key) for key in path) for path in paths)
    choices = [(tag, c.build(schema, config)) for tag, schema in _instance(s['choices'], dict).items()]
    expected, lookup = ', '.join(repr(tag) for tag, _ in choices), _Lookup(choices)
    from_attributes, custom = _option(s, 'from_attributes', bool, True, config), _custom_error(s)

    def refused(v, kind, context):
        if custom:
            custom(v)
        _fail(kind, v, {'discriminator': shown, **context})

    def run(v, st):
        if paths is None:
            tag = discriminator(v)
            tag = _MISSING if tag is None else tag
        else:
            source = _Source(v, st, st.is_strict(False), from_attributes, 'dict_type')
            tag = next((tag for tag in map(source.find, paths) if tag is not _MISSING), _MISSING)
        if tag is _MISSING:
            refused(v, 'union_tag_not_found', {})
        try:
            node = lookup.find(tag)
        except _Fail:
            node = _MISSING
        if node is _MISSING:
            refused(v, 'union_tag_invalid', {'tag': _lossy(str(tag)), 'expected_tags': expected})
        try:
            return node.run(v, st)
        except _Fail as exc:
            raise _Fail(_prefix(exc.lines, _loc_key(tag))) from None

    return _Node(f'tagged-union[{",".join(node.name for _, node in choices)}]', run)


@_validator('chain', 'steps')
def _chain(c, s, config):
    steps = []
    for step in _instance(s['steps'], list):
        node = c.build(step, config)
        steps += getattr(node, 'steps', [node])
    if not steps:
        raise SchemaError('One or more steps are required for a chain validator')
    if len(steps) == 1:
        return steps[0]

    def run(v, st):
        v = steps[0].run(v, st)
        for node in steps[1:]:
            v = st.run_python(node, v)
        return v

    return _Node(f'chain[{",".join(n.name for n in steps)}]', run, steps=steps)


@_validator('lax-or-strict', 'lax_schema strict_schema strict')
def _lax_or_strict(c, s, config):
    lax, strict = c.build(s['lax_schema'], config), c.build(s['strict_schema'], config)
    default_strict = _strict(s, config)

    def run(v, st):
        if st.is_strict(default_strict):
            return strict.run(v, st)
        if st.exact is not None:  # a smart union prefers a choice whose strict form takes the value
            try:
                return strict.run(v, st)
            except Exception as exc:
                _not_too_deep(exc)
                st.floor(_LAX)
        return lax.run(v, st)

    return _Node(f'lax-or-strict[lax={lax.name},strict={strict.name}]', run)


@_validator('json-or-python', 'json_schema python_schema')
def _json_or_python(c, s, config):
    for_json, for_python = (c.build(schema, config) for schema in (s['json_schema'], s['python_schema']))

    def run(v, st):
        return (for_json if st.mode == 'json' else for_python).run(v, st)

    return _Node(f'json-or-python[json={for_json.name},python={for_python.name}]', run)


@_validator('definitions', 'schema definitions')
def _definitions(c, s, config):
    for definition in _instance(s['definitions'], list):
        c.define(_instance(_instance(definition, dict)['ref'], str), definition, config)
    return c.build(s['schema'], config)


class _Reference:
    """Runs a definition, which may still be missing when the reference is built."""

    def __init__(self, compiler, ref):
        self.nodes, self.names, self.ref = compiler.nodes, compiler.names, ref

    @property
    def name(self):
        if self.ref not in self.names:
            if self.ref not in self.nodes:
                return '...'
            self.names[self.ref] = '...'  # the name of a definition inside itself
            try:
                self.names[self.ref] = self.nodes[self.ref].name
            except BaseException:
                del self.names[self.ref]
                raise
        return self.names[self.ref]

    @property
    def default(self):
        return self.nodes[self.ref].default

    def run(self, v, st):
        node = self.nodes[self.ref]
        if st.json:
            return node.run(v, st)
        key = id(v), self.ref
        if key in st.seen:
            _fail('recursion_loop', v)
        st.seen.add(key)
        if st.depth == _recursion_limit:
            _fail('recursion_depth_exceeded', v)
        st.depth += 1
        try:
            return node.run(v, st)
        finally:
            st.depth -= 1
            st.seen.discard(key)


@_validator('definition-ref', 'schema_ref')
def _definition_ref(c, s, config):
    return c.reference(_instance(s['schema_ref'], str))


# ---------------------------------------------------------------- validation: user functions

def _call_user(value, function, *args):
    try:
        return function(*args)
    except ValidationError as exc:
        raise _Fail([line.copy() for line in exc._lines]) from None
    except (PydanticCustomError, PydanticKnownError) as exc:
        raise _Fail([_line_of(exc, value)]) from None
    except (ValueError, AssertionError) as exc:
        str(exc).encode()  # the native module needs the text, and raises the error of an exception without one
        _fail('value_error' if isinstance(exc, ValueError) else 'assertion_error', value, {'error': exc})


def _label(function):
    try:
        name = function.__name__
    except Exception as exc:
        _not_too_deep(exc)
        name = repr(function)
    return _instance(name, str)


class ValidatorCallable:
    """The handler that a wrap validator gets."""
    __slots__ = '_node', '_state', '_hide_input'

    def __init__(self, node, state, hide_input):
        self._node, self._state, self._hide_input = node, state, hide_input

    def __call__(self, input_value, outer_location=None):
        try:
            return self._state.run_python(self._node, input_value)
        except _Fail as exc:
            lines = exc.lines if outer_location is None else _prefix(exc.lines, _loc_key(outer_location))
            raise ValidationError._raised('ValidatorCallable', lines, 'python', self._hide_input) from None
        except (PydanticOmit, PydanticUseDefault) as exc:
            raise _uncaught(exc) from None

    def __repr__(self):
        return f'ValidatorCallable({self._node.name})'


def _function(mode):
    def build(c, s, config):
        inner = None if mode == 'plain' else c.build(s['schema'], config)
        spec = _instance(s['function'], dict)
        function, kind, field_name = spec['function'], _instance(spec['type'], str), spec.get('field_name', _MISSING)
        field_name = None if field_name is _MISSING else _kept_text(field_name)
        if kind not in ('with-info', 'no-info') or spec.keys() - {'type', 'function', 'field_name'}:
            _unsupported(f'the function schema {spec!r}')
        label = _label(function)
        hide_input = mode == 'wrap' and _option(config, 'hide_input_in_errors', bool, False)

        def call(v, st, *args):
            if kind == 'with-info':
                args += ValidationInfo(config, st, field_name),
            return _call_user(v, function, *args)

        def run(v, st):
            if mode == 'before':
                return st.run_python(inner, call(v, st, v))
            if mode == 'after':
                return call(v, st, inner.run(v, st))
            if mode == 'plain':
                return call(v, st, v)

            return call(v, st, v, ValidatorCallable(inner, st, hide_input))

        return _Node(f'function-{mode}[{label}()' + (f', {inner.name}]' if mode in ('before', 'after') else ']'), run)

    return build


for _mode in ('before', 'after', 'wrap', 'plain'):
    keys = 'function schema json_schema_input_schema' if _mode != 'plain' else 'function json_schema_input_schema'
    _validator(f'function-{_mode}', keys)(_function(_mode))


# ---------------------------------------------------------------- validation: fields and models

_FIELD_KEYS = {'type', 'schema', 'required', 'validation_alias', 'serialization_alias', 'serialization_exclude',
               'serialization_exclude_if', 'frozen', 'metadata', 'name', 'kw_only', 'init', 'init_only'}


class _Field:
    def __init__(self, c, name, spec, config, quote='"'):
        unknown = spec.keys() - _FIELD_KEYS
        if unknown:
            _unsupported(f'{sorted(unknown)} on field {name!r}')
        schema, self.name, self.label = spec['schema'], _own_text(name), str.__str__(name)
        try:
            self.node = c.build(schema, config)
        except Exception as exc:
            _not_too_deep(exc)
            raise SchemaError(f'Field {quote}{self.label}{quote}:\n  {_shown_error(exc)}') from None
        self.aliases = _alias_paths(spec['validation_alias']) if 'validation_alias' in spec else []
        self.by_name = [[self.name]]
        self.frozen = _option(spec, 'frozen', bool, False)


class _Rules:
    """The rules for the fields of a model, a typed dict or a dataclass."""

    def __init__(self, c, s, config):
        self.behavior = _behavior(s, config)
        for key in ('extras_schema', 'extras_keys_schema'):
            if key in s and self.behavior != 'allow':
                raise SchemaError(f'{key} can only be used if extra_behavior=allow')
        if 'extras_keys_schema' in s:
            _unsupported('extras_keys_schema')
        self.extras = c.build(s['extras_schema'], config) if 'extras_schema' in s else None

    def finish(self, config):
        self.loc_by_alias = _option(config, 'loc_by_alias', bool, True)
        self.by_alias = _option(config, 'validate_by_alias', bool, True)
        self.by_name = _option(config, 'validate_by_name', bool, False)


def _extra_behavior(value):
    value = _instance(value, str)
    if value not in ('allow', 'forbid', 'ignore'):
        raise SchemaError(f'Invalid extra_behavior: `{value}`')
    return value


class _FieldsRun:
    """The outcome of the fields so far."""

    def __init__(self, rules, st, v):
        self.rules, self.st, self.v = rules, st, v
        self.behavior = st.extra or rules.behavior
        self.by_alias = rules.by_alias if st.by_alias is None else st.by_alias
        self.by_name = rules.by_name if st.by_name is None else st.by_name
        if not self.by_alias and not self.by_name:
            raise ValueError('`validate_by_name` and `validate_by_alias` cannot both be set to `False`.')
        self.values, self.init_only, self.errors, self.used, self.set, self.count = {}, [], [], set(), set(), 0

    def paths(self, field):
        if not field.aliases:
            return field.by_name
        return (field.aliases if self.by_alias else []) + (field.by_name if self.by_name else [])

    def loc(self, field, path):
        return path if self.rules.loc_by_alias else (field.name,)

    def find(self, field, find):
        """The first alias path that leads to a value, and the value."""
        for path in self.paths(field):
            raw = find(path)
            if raw is not _MISSING:
                self.used.add(path[0])
                return path, raw
        return None, _MISSING

    def store(self, field, value):
        self.values[field.name] = value

    def present(self, field, loc, raw):
        try:
            value = field.node.run(raw, self.st)
        except _Fail as exc:
            self.failed(_prefix(exc.lines, *loc))
        else:
            self.store(field, value)
            self.set.add(field.name)
            self.count += 1

    def failed(self, lines):
        self.st.field_error = True
        self.errors.extend(lines)

    def absent(self, field, required=True):
        """Stores the default of a field, or adds an error if it has none."""
        if not hasattr(field.node, 'default'):
            loc = self.loc(field, self.paths(field)[0])
            return self.failed([_Line('missing', self.v, None, tuple(loc))] if required else [])
        try:
            self.store(field, field.node.default(self.st, field.name))
        except PydanticOmit:
            pass
        except _Fail as exc:
            self.failed(exc.lines)

    def extra(self, entries, forbidden, skipped=()):
        """The entries that no field has used, if they are allowed. Each one that is not is an error."""
        extra, node = {}, self.rules.extras
        for key, value in entries:
            if not isinstance(key, str) or not (str.isascii(key) or type(key) is str or _encodable(key)):
                self.errors.append(_Line('invalid_key', key, None, (_loc_key(key),)))
                continue
            if not str.isascii(key) and not _encodable(key):
                _fail('string_unicode', key)
            if str.__str__(key) in self.used:
                continue
            if self.behavior == 'forbid':
                self.errors.append(_Line(forbidden, value, None, (_loc_key(key),)))
            elif self.behavior == 'allow' and str.__str__(key) not in skipped:
                try:
                    extra[str.__str__(key)] = node.run(value, self.st) if node else value
                except _Fail as exc:
                    self.errors.extend(_prefix(exc.lines, _loc_key(key)))
        return extra


@_validator('model-fields', 'fields model_name computed_fields strict extras_schema extras_keys_schema '
                            'extra_behavior from_attributes')
def _model_fields(c, s, config):
    default_strict = _strict(s, config)
    from_attributes = _option(s, 'from_attributes', bool, False, config)
    rules, model_name = _Rules(c, s, config), _option(s, 'model_name', str, 'Model')
    fields = [_Field(c, name, _instance(spec, dict), config) for name, spec in _instance(s['fields'], dict).items()]
    rules.finish(config)

    def run(v, st):
        found = _FieldsRun(rules, st, v)
        source = _Source(v, st, st.is_strict(default_strict), from_attributes, 'model_type', {'class_name': model_name})
        extra = {}
        with st.fields_of(found.values):
            outer = st.field_name
            for field in fields:
                st.field_name = field.name
                try:
                    path, raw = found.find(field, source.find)
                except _Fail as exc:
                    found.errors.extend(_prefix(exc.lines, field.name))
                    continue
                if path is not None:
                    try:
                        found.present(field, found.loc(field, path), raw)
                        continue
                    except PydanticOmit:
                        st.field_error = True
                        continue
                    except PydanticUseDefault:
                        pass
                found.absent(field)
            st.field_name = outer
            if found.behavior != 'ignore' and source.kind is not _ATTRIBUTES:
                # JSON that repeats a key has one extra value for it
                extra = found.extra(v.items() if st.json else source.entries(st), 'extra_forbidden')
        if found.errors:
            raise _Fail(found.errors)
        st.count_fields(found.count)
        found.set.update(extra)
        return found.values, extra if found.behavior == 'allow' else None, found.set

    return _Node('model-fields', run)


@_validator('typed-dict', 'fields cls cls_name computed_fields strict extras_schema extras_keys_schema '
                          'extra_behavior total config')
def _typed_dict(c, s, config):
    config = _own_config(s)
    if _DEFERRED_ANNOTATIONS and not s['fields']:
        # an empty TypedDict cannot be told apart from one whose fields were lost, so refuse both
        _unsupported(f'TypedDict {s.get("cls_name") or config.get("title")!r} without visible fields on an '
                     'interpreter that defers annotations')
    default_strict, total = _strict(s, config), _option(s, 'total', bool, True, config, 'typed_dict_total')
    rules, fields = _Rules(c, s, config), []
    for name, spec in _instance(s['fields'], dict).items():
        field = _Field(c, name, _instance(spec, dict), config)
        field.required = _option(spec, 'required', bool, total)
        if type(field.node) is _Node and field.required:
            if 'required' in spec and hasattr(field.node, 'default'):
                raise SchemaError(f"Field '{field.label}': a required field cannot have a default value")
            if field.node.omits:
                raise SchemaError(f"Field '{field.label}': 'on_error = omit' cannot be set for required fields")
        fields.append(field)
    rules.finish(config)
    names, name = {field.name for field in fields}, _name_of(s, s.get('cls'), 'typed-dict')

    def run(v, st):
        _mapping(v, st, st.is_strict(default_strict))
        found, kind = _FieldsRun(rules, st, v), _ENTRIES if type(v) is dict else _ITEMS
        with st.fields_of(found.values):
            outer = st.field_name
            for field in fields:
                path, raw = found.find(field, lambda path: _follow(v, path, kind))
                if path is None:
                    found.absent(field, field.required)
                    continue
                st.field_name = field.name
                try:
                    found.present(field, found.loc(field, path), raw)
                except PydanticOmit:
                    st.field_error = True
                st.field_name = outer
        st.count_fields(found.count)
        if found.behavior != 'ignore':
            found.values.update(found.extra(st.entries(v), 'extra_forbidden', names))
        if found.errors:
            raise _Fail(found.errors)
        return found.values

    return _Node(name, run)


def _behavior(s, config):
    value = s['extra_behavior'] if 'extra_behavior' in s else config.get('extra_fields_behavior')
    return 'ignore' if value is None else _extra_behavior(value)


def _own_config(s):
    """Typed dicts, dataclasses and models ignore the configuration around them."""
    return _check_config(_instance(s['config'], dict)) if 'config' in s else _NO_CONFIG


def _texts(value):
    if isinstance(value, str):
        raise TypeError("Can't extract `str` to `Vec`")
    return [_kept_text(item) for item in _instance(value, abc.Sequence)]


def _revalidation(s, config):
    mode = _option(s, 'revalidate_instances', str, 'never', config)
    if mode not in ('always', 'subclass-instances', 'never'):
        raise SchemaError(f'Invalid revalidate_instances value: {mode}')
    return mode


def _instance_of(v, st, cls, origin, mode):
    """Whether a value is an instance of a class, or of its generic origin, and whether that has to be validated again."""
    if st.json:
        return False, False
    if isinstance(v, cls):
        return True, mode == 'always' or (mode == 'subclass-instances' and type(v) is not cls)
    return (True, True) if origin is not None and isinstance(v, origin) else (False, False)


@contextlib.contextmanager
def _without_instance(st):
    """`__init__` gives its object to the outermost model or dataclass only."""
    outer, st.self_instance = st.self_instance, None
    try:
        yield
    finally:
        st.self_instance = outer


@_validator('model', 'cls schema generic_origin custom_init root_model post_init revalidate_instances strict '
                     'frozen extra_behavior config')
def _model(c, s, config):
    config = _own_config(s)
    cls, origin = _instance(s['cls'], type), _option(s, 'generic_origin', type)
    inner, name, revalidate = c.build(s['schema'], config), cls.__name__, _revalidation(s, config)
    post_init, frozen, custom_init, root = _kept_text(s['post_init']) if 'post_init' in s else None, *(
        _option(s, key, bool, False) for key in ('frozen', 'custom_init', 'root_model'))

    def fill(instance, v, st, fields_set=None):
        if root:
            outer, st.field_name = st.field_name, 'root'
            try:
                value = inner.run(v, st)
            finally:
                st.field_name = outer
            instance = cls.__new__(cls) if instance is None else instance
            object.__setattr__(instance, '__pydantic_fields_set__', set() if v is PydanticUndefined else {'root'})
            object.__setattr__(instance, 'root', value)
        else:
            validated = inner.run(v, st)
            if not isinstance(validated, tuple) or len(validated) != 3:
                _unsupported(f'a validator of the model {name!r} that does not return its three parts')
            values, extra, found = validated
            instance = cls.__new__(cls) if instance is None else instance
            for key, value in (('__dict__', values), ('__pydantic_extra__', extra), ('__pydantic_private__', None),
                               ('__pydantic_fields_set__', found if fields_set is None else fields_set)):
                object.__setattr__(instance, key, value)
        if post_init is not None:
            _call_user(v, getattr(instance, post_init), st.context)
        return instance

    def construct(v, st, fields_set=None):
        if custom_init and isinstance(v, dict):
            return _call_user(v, lambda: cls(**v))
        return fill(None, v, st, fields_set)

    def run(v, st):
        if st.self_instance is not None:
            instance = st.self_instance
            with _without_instance(st):
                return fill(instance, v, st)
        found, again = _instance_of(v, st, cls, origin, revalidate)
        if not found:
            st.floor(_STRICT)
            return construct(v, st)
        if not again:
            return v
        if root:
            return construct(v.root, st, v.__pydantic_fields_set__)
        fields_set, values, extra = v.__pydantic_fields_set__, v.__dict__, v.__pydantic_extra__
        return construct(values if extra is None else {**values, **extra}, st, fields_set)

    return _Node(name, run)


@_validator('dataclass-args', 'dataclass_name fields computed_fields collect_init_only extra_behavior extras_schema')
def _dataclass_args(c, s, config):
    rules, fields = _Rules(c, s, config), []
    for spec in _instance(s['fields'], list):
        field = _Field(c, _instance(spec, dict)['name'], spec, config, "'")
        if type(field.node) is _Node and field.node.omits:
            raise SchemaError(f'Field `{field.label}`: omit_on_error cannot be used with arguments')
        for key, default in (('kw_only', True), ('init', True), ('init_only', False)):
            setattr(field, key, _option(spec, key, bool, default))
        fields.append(field)
    collect, name = _option(s, 'collect_init_only', bool, False), _instance(s['dataclass_name'], str)
    rules.finish(config)
    names, positional = {field.name for field in fields}, sum(not field.kw_only for field in fields)

    def run(v, st):
        if isinstance(v, ArgsKwargs):
            args, kwargs = v.args, v.kwargs or {}
        elif isinstance(v, dict):
            args, kwargs = (), v
        else:
            _fail('dataclass_type', v, {'class_name': name})
        found, init_only = _FieldsRun(rules, st, v), []
        found.store = lambda field, value: (init_only.append(value) if field.init_only
                                            else found.values.__setitem__(field.name, value))
        with st.fields_of(found.values):
            outer = st.field_name
            for index, field in enumerate(fields):
                argument(found, index, field, args, kwargs, outer)
            st.field_name = outer
            for index in range(positional, len(args)):
                found.errors.append(_Line('unexpected_positional_argument', args[index], None, (index,)))
            if len(kwargs) != len(found.used):
                entries = st.entries(kwargs) if type(kwargs) is dict else dict.items(kwargs)
                found.values.update(found.extra(entries, 'unexpected_keyword_argument', names))
        st.count_fields(found.count)
        if found.errors:
            raise _Fail(found.errors)
        return found.values, tuple(init_only) if collect else None

    def argument(found, index, field, args, kwargs, outer):
        st = found.st
        if not field.init:
            st.field_name = outer
            if hasattr(field.node, 'default'):
                try:
                    found.store(field, field.node.default(st, field.name))
                    found.count += 1
                except PydanticOmit:
                    pass
                except _Fail as exc:
                    found.errors.extend(exc.lines)
            return
        by_place = args[index] if not field.kw_only and index < len(args) else _MISSING
        path, by_key = found.find(field, lambda path: _follow(kwargs, path, _ENTRIES))
        st.field_name = field.name
        if by_place is not _MISSING and path is not None:
            found.errors.append(_Line('multiple_argument_values', by_key, None, (field.name,)))
        elif by_place is not _MISSING:
            found.present(field, (index,), by_place)
        elif path is not None:
            found.present(field, found.loc(field, path), by_key)
        else:
            found.absent(field)

    return _Node(f'dataclass-args[{name}]', run)


@_validator('dataclass', 'cls cls_name generic_origin schema fields post_init revalidate_instances strict frozen '
                         'slots config')
def _dataclass(c, s, config):
    config = _own_config(s)
    cls, origin = _instance(s['cls'], type), _option(s, 'generic_origin', type)
    name = _name_of(s, cls)
    inner, post_init = c.build(s['schema'], config), _option(s, 'post_init', bool, False)
    names, default_strict = _texts(s['fields']), _strict(s, config)
    revalidate = _revalidation(s, config)
    frozen, slots = (_option(s, key, bool, False) for key in ('frozen', 'slots'))
    args = s['schema']
    while args['type'].startswith('function-') and 'schema' in args:
        args = args['schema']
    lost = set(names) - {f['name'] for f in args.get('fields', ())} if args['type'] == 'dataclass-args' else ()
    if _DEFERRED_ANNOTATIONS and lost:
        _unsupported(f'dataclass {cls.__name__!r}, whose fields pydantic cannot see because this interpreter defers '
                     'annotations: add `from __future__ import annotations`')

    def fill(instance, v, validated):
        if not isinstance(validated, tuple) or len(validated) != 2:
            _unsupported(f'a validator of the dataclass {name!r} that does not return its two parts')
        values, init_only = validated
        instance = cls.__new__(cls) if instance is None else instance
        for key, value in values.items() if slots else [('__dict__', values)]:
            object.__setattr__(instance, key, value)
        if post_init:
            _call_user(v, instance.__post_init__, *(init_only or ()))
        return instance

    def run(v, st):
        if st.self_instance is not None:
            instance = st.self_instance
            with _without_instance(st):
                return fill(instance, v, inner.run(v, st))
        found, again = _instance_of(v, st, cls, origin, revalidate)
        if found:
            return fill(None, v, inner.run({key: getattr(v, key) for key in names}, st)) if again else v
        if st.is_strict(default_strict) and st.mode == 'python':
            _fail('dataclass_exact_type', v, {'class_name': name})
        validated = inner.run(v, st)
        st.floor(_STRICT)
        return fill(None, v, validated)

    return _Node(name, run)


def _uncaught(exc):
    """The error for an omitted value, or a wanted default, that nothing around the value takes."""
    if isinstance(exc, PydanticOmit):
        return SchemaError('Uncaught Omit error, please check your usage of `default` validators.')
    return SchemaError('Uncaught `PydanticUseDefault` exception: the error was raised in a field validator '
                       'and no default value is available for that field.')


class _Kept(dict):
    """A dict as it was at the construction, with the one that the caller gave. A function or an error gets that one."""

    def __init__(self, given):
        super().__init__(dict.items(given))
        self.given = given


def _snapshot(value, made=None):
    """A schema as it is now, because it is built when it is first used and the caller may change it until then. The
    dicts, lists, tuples and sets that describe it are copied. What the native module keeps as it is stays the same
    object: callbacks, classes, defaults, metadata and the values of a literal. A function gets the dict of the
    configuration, and an error that of its context, which a copy keeps with it."""
    made = {} if made is None else made
    if id(value) in made:  # a part that is shared or that holds itself
        return made[id(value)]
    if isinstance(value, dict):
        out = made[id(value)] = {}
        typed = isinstance(dict.get(value, 'type'), str)  # a schema, not a map of names
        for key, part in dict.items(value):
            if typed and key in ('default', 'metadata'):
                out[key] = part
            elif typed and key in ('config', 'custom_error_context') and isinstance(part, dict):
                out[key] = _Kept(part)
            elif typed and key in ('expected', 'members') and isinstance(part, list):
                out[key] = list(list.__iter__(part))
            else:
                out[key] = _snapshot(part, made)
    elif isinstance(value, list):
        out = made[id(value)] = []
        out.extend(_snapshot(part, made) for part in list.__iter__(value))
    elif isinstance(value, tuple):
        out = made[id(value)] = tuple(_snapshot(part, made) for part in tuple.__iter__(value))
    elif isinstance(value, set):
        out = set(set.__iter__(value))
    else:
        out = value
    return out


_TOO_DEEP = object()


def _taken(schema):
    """The snapshot of a schema, or `_TOO_DEEP` for one that is too deep to copy. It is refused when it is used."""
    try:
        return _snapshot(schema)
    except RecursionError:
        return _TOO_DEEP


def _buildable(schema):
    if schema is _TOO_DEEP:
        _unsupported(_DEEPER)
    return schema


class SchemaValidator:
    def __init__(self, schema, config=None, _use_prebuilt=True):
        if config is not None:
            _instance(config, dict)
        _instance(_use_prebuilt, bool)
        self._given = schema, config  # what the native module pickles
        self._schema, self._config = _taken(schema), config if config is None else _Kept(config)
        self._built = None

    def __reduce__(self):
        schema, config = self._given
        return SchemaValidator, (schema, config or None)

    def __repr__(self):
        return f'SchemaValidator(title="{self.title}")'

    @_guarded
    def _node(self):
        if self._built is None:
            config = _check_config(self._config)
            built = _Compiler().root(_buildable(self._schema), config)
            self._hide_input = _option(config, 'hide_input_in_errors', bool, False)
            _check_cache_mode(config.get('cache_strings', True))
            self._title = config['title'] if 'title' in config else built.name
            self._built = built
        return self._built

    @property
    def title(self):
        self._node()
        return self._title

    def _error(self, lines, mode):
        return ValidationError._raised(self._title, lines, mode, self._hide_input)

    @_guarded
    def _run(self, value, state, default=False):
        node = self._node()
        try:
            if default:
                return Some(node.default(state)) if hasattr(node, 'default') else None
            return node.run(value, state)
        except _Fail as exc:
            raise self._error(exc.lines, state.mode) from None
        except (PydanticOmit, PydanticUseDefault) as exc:
            raise _uncaught(exc) from None

    @staticmethod
    def _state(mode, strict, extra, from_attributes, context, self_instance, by_alias, by_name, allow_partial=False):
        _flags(strict)
        if extra is not None:
            _instance(extra, str)
        _flags(from_attributes)
        _not_partial(allow_partial)
        _flags(by_alias, by_name)
        try:
            extra = extra if extra is None else _extra_behavior(extra)
        except SchemaError as exc:
            raise ValueError(f'SchemaError: {exc}') from None
        return _State(strict, extra, from_attributes, context, self_instance, by_alias, by_name, mode)

    def validate_python(self, input, *, strict=None, extra=None, from_attributes=None, context=None,
                        self_instance=None, allow_partial=False, by_alias=None, by_name=None):
        return self._run(input, self._state('python', strict, extra, from_attributes, context, self_instance,
                                            by_alias, by_name, allow_partial))

    @_guarded
    def isinstance_python(self, input, *, strict=None, extra=None, from_attributes=None, context=None,
                          self_instance=None, by_alias=None, by_name=None):
        state = self._state('python', strict, extra, from_attributes, context, self_instance, by_alias, by_name)
        node = self._node()
        try:
            node.run(input, state)
        except _Fail:
            return False
        except (PydanticOmit, PydanticUseDefault) as exc:
            raise _uncaught(exc) from None
        return True

    def validate_json(self, input, *, strict=None, extra=None, context=None, self_instance=None,
                      allow_partial=False, by_alias=None, by_name=None):
        state = self._state('json', strict, extra, None, context, self_instance, by_alias, by_name, allow_partial)
        self._node()
        if not isinstance(input, (str, bytes, bytearray)):
            raise self._error([_Line('json_type', input)], 'json')
        if isinstance(input, str) and not _encodable(input):
            raise self._error([_Line('string_unicode', input)], 'json')

        def collect(pairs):
            out = dict(pairs)
            if len(out) < len(pairs):
                state.repeated[id(out)] = out, pairs
            return out

        try:
            data = _from_json(input, collect)
        except ValueError as exc:
            raise self._error([_Line('json_invalid', input, {'error': str(exc)})], 'json') from None
        return self._run(data, state)

    def validate_strings(self, *args, **kwargs):
        _unsupported('SchemaValidator.validate_strings')

    def validate_assignment(self, *args, **kwargs):
        _unsupported('SchemaValidator.validate_assignment')

    def get_default_value(self, *, strict=None, context=None):
        _flags(strict)
        return self._run(None, _State(strict, context=context), True)


# ---------------------------------------------------------------- serialization: state, warnings and filters

_CHECK_EXACT, _CHECK_SUBCLASS = 1, 2  # how a union checks the type of a value; 0 stands for no check
_CYCLE, _DEPTH = 'Circular reference detected (id repeated)', 'Maximum serialization depth exceeded'


class _Ser:
    """The state of one serialization. While `writing` is set the serializers return JSON text, otherwise values."""

    def __init__(self, mode, by_alias=None, exclude_unset=False, exclude_defaults=False, exclude_none=False,
                 exclude_computed_fields=False, round_trip=False, context=None, fallback=None, inf_nan='null',
                 warn='none', serialize_unknown=False, polymorphic=None):
        self.mode, self.json, self.by_alias = mode, mode == 'json', by_alias
        self.exclude_unset, self.exclude_defaults, self.exclude_none = exclude_unset, exclude_defaults, exclude_none
        self.exclude_computed_fields, self.round_trip = exclude_computed_fields, round_trip
        self.context, self.fallback, self.serialize_unknown = context, fallback, serialize_unknown
        self.polymorphic = polymorphic  # None or False, which a function reads
        self.inf_nan, self.warn, self.warnings = inf_nan, warn, []
        self.check, self.model, self.field_name = 0, None, None
        self.seen, self.depth, self.writing = set(), 0, False

    def write(self, indent, ensure_ascii):
        self.writing, self.indent = True, None if indent is None else ' ' * indent
        self.quote = _quote_ascii if ensure_ascii else encode_basestring

    def copy(self):
        """The state for a function that serializes values later or on its own. It never writes."""
        twin = copy.copy(self)
        twin.warnings, twin.seen, twin.writing = list(self.warnings), set(self.seen), False
        return twin

    def warning(self, error):
        if self.warn != 'none':
            self.warnings.append(error)

    def mismatch(self, expected, value):
        """Reports a value that does not have the type of the schema. The caller then infers what it is."""
        if value is not None:
            error = PydanticSerializationUnexpectedValue(None, self.field_name, expected, value)
            if self.check:
                raise error
            self.warning(error)

    @_guarded
    def finish(self):
        if self.warn == 'none' or not self.warnings:
            return
        lines = ''.join(f'\n  {PydanticSerializationUnexpectedValue.__repr__(error)}' for error in self.warnings)
        message = f'Pydantic serializer warnings:{lines}'
        if self.warn == 'error':
            raise PydanticSerializationError(message)
        if '\0' in message:
            position = len(message.partition('\0')[0].encode())
            raise ValueError(f'nul byte found in provided data at position: {position}')
        _warnings.warn(message, UserWarning, stacklevel=4)  # the caller of the serializer


class _Unwritable(Exception):
    """What the JSON writer of the native module refuses without a Python exception. The error for an unknown type
    is `whole`: it does not get the usual introduction."""

    def __init__(self, text, whole=False):
        super().__init__(text)
        self.text, self.whole = text, whole


def _written_error(exc):
    return exc.text if isinstance(exc, _Unwritable) else _shown_error(exc)


def _is_all(choice):
    return choice is True or choice is Ellipsis


def _chosen(spec, key, argument):
    """What an include or exclude says about one key: `_MISSING` for nothing, else its value or `...`."""
    if isinstance(spec, dict):
        return _merged_choice(spec, key)
    contains = getattr(spec, '__contains__', None)
    try:
        found = contains(key)
    except Exception as exc:
        _not_too_deep(exc)
        raise TypeError(f'`{argument}` argument must be a set or dict.') from None
    return ... if found or contains('__all__') else _MISSING


_NO_RULE = object()  # an include or exclude that says None about a key: it filters nothing, but SerializationInfo shows it


def _filter(key, include, exclude):
    """Applies include/exclude to one key; returns None to drop it, else the nested (include, exclude)."""
    next_include = next_exclude = None
    if exclude is not None and exclude is not _NO_RULE:
        found = _chosen(exclude, key, 'exclude')
        if _is_all(found):
            return None
        next_exclude = None if found is _MISSING else _NO_RULE if found is None else found
    if include is not None and include is not _NO_RULE:
        found = _chosen(include, key, 'include')
        if found is _MISSING:
            return None
        next_include = None if _is_all(found) else _NO_RULE if found is None else found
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
    """The indices of an include or exclude counted from the start. An iterator has no length to count from."""
    def fix(key):
        try:
            if length is not None:
                return key.__mod__(length)
            negative = bool(key < 0)
        except Exception as exc:
            _not_too_deep(exc)
            return key
        if negative:
            raise ValueError('Negative indices cannot be used to exclude items on unsized iterables')
        return key

    if isinstance(spec, dict):
        return {fix(key): choice for key, choice in spec.items()}
    return {fix(key) for key in spec} if isinstance(spec, set) else spec


def _selected(items, include, exclude, length=None):
    """The items of a sequence that the filters keep, each with its own filters."""
    if include is None and exclude is None:
        for item in items:
            yield item, (None, None)
        return
    counted = False
    for index, item in enumerate(items):
        if not counted:
            include, exclude, counted = _positive(include, length), _positive(exclude, length), True
        nested = _filter(index, include, exclude)
        if nested is not None:
            yield item, nested


# ---------------------------------------------------------------- serialization: JSON text

def _wrapped(parts, brackets, ex):
    if not parts:
        return brackets
    if ex.indent is None:
        return brackets[0] + ','.join(parts) + brackets[1]
    inner = ',\n'.join(parts).replace('\n', f'\n{ex.indent}')
    return f'{brackets[0]}\n{ex.indent}{inner}\n{brackets[1]}'


def _array(parts, ex):
    return _wrapped(parts, '[]', ex)


class _Object:
    """Collects the entries of an object. JSON text keeps two entries whose keys have the same text."""
    __slots__ = 'ex', 'parts'

    def __init__(self, ex):
        self.ex, self.parts = ex, [] if ex.writing else {}

    def add(self, key, value):
        if self.ex.writing:
            self.parts.append(f'{self.ex.quote(key)}:{"" if self.ex.indent is None else " "}{value}')
        else:
            self.parts[key] = value

    def done(self):
        return _wrapped(self.parts, '{}', self.ex) if self.ex.writing else self.parts


def _text(text, ex):
    return ex.quote(_encoded(text)) if ex.writing else text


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


def _int_text(value):
    try:
        return int.__repr__(value)
    except ValueError:  # Python limits the number of digits, and the native module does not
        return str(decimal.Decimal(int.__int__(value)))


def _quote_ascii(text):
    return '"%s"' % '\x7f'.join(encode_basestring_ascii(part)[1:-1] for part in text.split('\x7f'))


# ---------------------------------------------------------------- serialization: texts for values

def _double(value):
    """The number that C reads from a value. A subclass of `float` cannot change it."""
    return math.ldexp(value, 0)


def _rounded(value):
    """A positive number rounded as in Rust, where a half goes up."""
    return math.floor(value) + (value % 1 >= 0.5)


def _offset(zone, moment):
    delta = zone.utcoffset(moment)
    if delta is None:
        return ''
    exact = _double(delta.total_seconds())
    seconds = _rounded(min(abs(exact), 2**31 - 1)) if exact == exact else 0
    return f'{"-" if exact < 0 else "+"}{seconds // 3600:02}:{seconds // 60 % 60:02}' if seconds else 'Z'


def _time_text(value, moment=None):
    fraction = f'.{value.microsecond:06}' if value.microsecond else ''
    zone = value.tzinfo
    offset = '' if zone is None else _offset(zone, moment)
    return f'{value.hour:02}:{value.minute:02}:{value.second:02}{fraction}{offset}'


def _date_text(value):
    return f'{value.year:04}-{value.month:02}-{value.day:02}'


def _timedelta_text(value):
    if type(value) is datetime.timedelta:
        micros = value // datetime.timedelta(microseconds=1)
    else:
        total = _double(value.total_seconds())
        if total != total:
            raise ValueError('NaN values not permitted')
        whole = abs(total) if math.isinf(total) else math.floor(abs(total))
        if whole >= 86400 * 10**9:
            _unsupported('a timedelta of a class that reports more than 999999999 days')
        micros = (whole * 1_000_000 + _rounded((abs(total) - whole) * 1e6)) * (1 if total >= 0 else -1)
    sign, micros = '-' if micros < 0 else '', abs(micros)
    seconds, micros = divmod(micros, 1_000_000)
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


def _uuid_text(value):
    digits = f'{value.int:032x}'
    return '-'.join((digits[:8], digits[8:12], digits[12:16], digits[16:20], digits[20:]))


def _complex_text(value):
    real, imaginary = value.real, value.imag
    text = f'{_rust_float(imaginary)}j'
    if real == 0:
        return text
    plus = '+' if imaginary != imaginary or math.copysign(1, imaginary) > 0 else ''
    return f'{_rust_float(real)}{plus}{text}'


def _shown_repr(value):
    try:
        return _lossy(repr(value))
    except Exception as exc:
        _not_too_deep(exc)
        return f'<unprintable {type(value).__qualname__} object>'


_TEXTS = {'datetime': lambda v: f'{_date_text(v)}T{_time_text(v, v)}', 'date': _date_text, 'time': _time_text,
          'timedelta': _timedelta_text, 'uuid': _uuid_text, 'complex': _complex_text, 'decimal': _shown,
          'fraction': _shown}


def _decoded(value, writing=False):
    try:
        return (bytes if isinstance(value, bytes) else bytearray).decode(value)
    except UnicodeDecodeError as exc:
        if not writing:
            raise UnicodeDecodeError('utf-8', exc.object, exc.start, exc.start + 1, 'invalid utf-8') from None
        what = ('incomplete utf-8 byte sequence' if exc.reason == 'unexpected end of data'
                else f'invalid utf-8 sequence of {exc.end - exc.start} bytes')
        raise _Unwritable(f'{what} from index {exc.start}') from None


# ---------------------------------------------------------------- serialization: inference

_FROZEN_DICT = getattr(builtins, 'frozendict', None)
_EXACT_KINDS = {
    type(None): 'none', int: 'int', bool: 'bool', float: 'float', str: 'str', list: 'list', dict: 'dict',
    collections.OrderedDict: 'ordered_dict', collections.Counter: 'counter', decimal.Decimal: 'decimal',
    fractions.Fraction: 'fraction', bytes: 'bytes', tuple: 'tuple', set: 'set', frozenset: 'frozenset',
    collections.deque: 'deque', datetime.datetime: 'datetime', datetime.date: 'date', datetime.time: 'time',
    datetime.timedelta: 'timedelta', bytearray: 'bytearray', Url: 'via_str', complex: 'complex', uuid.UUID: 'uuid',
    pathlib.Path: 'via_str', re.Pattern: 'pattern', **({_FROZEN_DICT: 'frozendict'} if _FROZEN_DICT else {}),
}
_MIXED_KINDS = (
    (collections.OrderedDict, 'ordered_dict'), (collections.Counter, 'counter'), (collections.deque, 'deque'),
    (decimal.Decimal, 'decimal'), (fractions.Fraction, 'fraction'), (uuid.UUID, 'uuid'), (enum.Enum, 'enum'),
    (types.GeneratorType, 'generator'), (pathlib.Path, 'via_str'), (re.Pattern, 'pattern'))
_LEAVES = {'none', 'bool', 'int', 'str'}
# the kinds whose values change without the JSON mode, because they hold others or by a rule of their own
_NESTED = {'list', 'tuple', 'set', 'frozenset', 'deque', 'dict', 'ordered_dict', 'counter', 'frozendict',
           'serializable', 'dataclass', 'generator', 'fraction', 'unknown'}


def _kind_of(v):
    """What a value is for the serializers that no schema guides, by the same steps as in the native module."""
    cls = type(v)
    if not isinstance(v, type):
        for attribute, kind in (('__pydantic_serializer__', 'serializable'), ('__dataclass_fields__', 'dataclass')):
            try:
                if hasattr(v, attribute):
                    return kind
            except Exception as exc:
                _not_too_deep(exc)
    if type(cls) is enum.EnumMeta:
        return 'enum'
    if hasattr(cls, '__next__'):
        return 'generator'
    base = cls.__base__
    while base is not None:
        if base in _EXACT_KINDS:
            kind = _EXACT_KINDS[base]
            return f'{kind}_subclass' if base in (int, float, str) else kind
        base = base.__base__
    for base, kind in _MIXED_KINDS:
        if isinstance(v, base):
            return kind
    ipaddress = sys.modules.get('ipaddress')
    if ipaddress and isinstance(v, (ipaddress.IPv4Address, ipaddress.IPv6Address, ipaddress.IPv4Network,
                                    ipaddress.IPv6Network)):
        return 'via_str'
    return 'unknown'


def _infer(v, ex, include=None, exclude=None):
    """Serializes a value by its type alone."""
    kind = _EXACT_KINDS.get(type(v)) or _kind_of(v)
    if kind in _LEAVES:
        if ex.json and ex.depth >= _recursion_limit:
            return _stopped(v, ex, _DEPTH)
        return _PUT[kind](v, ex, include, exclude) if ex.writing else v
    if not ex.json and kind not in _NESTED:
        return v
    key = id(v)
    if key in ex.seen:
        return _stopped(v, ex, _CYCLE)
    ex.seen.add(key)
    if ex.depth >= _recursion_limit:
        return _stopped(v, ex, _DEPTH)
    ex.depth += 1
    try:
        return _PUT[kind](v, ex, include, exclude)
    finally:
        ex.depth -= 1
        ex.seen.discard(key)


def _stopped(v, ex, error):
    if ex.writing and ex.serialize_unknown:
        return ex.quote('...')
    if ex.json:
        raise ValueError(error)
    return v


def _put_float(v, ex, include, exclude):
    number = _double(v)
    if ex.writing:
        return _float_text(number, ex.inf_nan)
    if ex.inf_nan == 'null' and not math.isfinite(number):
        return None
    return number


def _put_items(v, ex, include, exclude):
    # what a subclass of a builtin type defines does not count, but a deque is read like any object
    kind = next((base for base in (list, tuple, set, frozenset) if isinstance(v, base)), collections.deque)
    length, items = (len(v), iter(v)) if kind is collections.deque else (kind.__len__(v), kind.__iter__(v))
    if kind in (set, frozenset) or (include is None and exclude is None):
        out = [_infer(item, ex) for item in items]
    else:
        out = [_infer(item, ex, *nested) for item, nested in _selected(items, include, exclude, length)]
    if ex.writing:
        return _array(out, ex)
    if ex.json or kind is list:
        return out
    return kind(out, v.maxlen) if kind is collections.deque else kind(out)


def _put_dict(v, ex, include, exclude, pairs=None):
    kind = None
    if pairs is None:
        if type(v) is not dict:
            kinds = collections.OrderedDict, collections.Counter, _FROZEN_DICT
            kind = next((base for base in kinds if base and isinstance(v, base)), None)
        pairs = dict.items(v) if kind in (None, collections.Counter) else v.items()
    out = _Object(ex)
    for key, item in pairs:
        nested = _filter(key, include, exclude)
        if nested is not None:
            key = _infer_key(key, ex) if ex.json else _infer(key, ex, *nested)
            out.add(key, _infer(item, ex, *nested))
    return out.done() if ex.json or kind is None else kind(out.done())


def _put_dataclass(v, ex, include, exclude):
    pairs = ((name, getattr(v, _instance(name, str))) for name, field in _instance(v.__dataclass_fields__, dict).items()
             if field._field_type is dataclasses._FIELD)
    return _put_dict(v, ex, include, exclude, pairs)


def _put_serializable(v, ex, include, exclude):
    serializer = _serializer_of(v)
    outer, node = ex.inf_nan, serializer._node()
    ex.inf_nan = serializer._inf_nan
    try:
        return node.ser(v, ex, include, exclude)
    finally:
        ex.inf_nan = outer


def _serializer_of(v):
    found = v.__pydantic_serializer__
    if type(found) is not SchemaSerializer and hasattr(found, 'rebuild'):
        found = found.rebuild(parent_namespace_depth=0) or found
    return _instance(found, SchemaSerializer)


def _put_iterator(v, ex, include, exclude):
    if not ex.json:
        _unsupported('python-mode serialization of iterators')
    out = [_infer(item, ex, *nested) for item, nested in _selected(iter(v), include, exclude)]
    return _array(out, ex) if ex.writing else out


def _put_unknown(v, ex, include, exclude):
    if ex.fallback is not None:
        return _infer(ex.fallback(v), ex, include, exclude)
    if not ex.json:
        return v
    return _text(_unknown_text(v, ex, ex.writing), ex)


def _unknown_text(v, ex, writing=False):
    if not ex.serialize_unknown:
        message = f'Unable to serialize unknown type: {_shown_repr(type(v))}'
        raise _Unwritable(message, True) if writing else PydanticSerializationError(message)
    try:
        return _lossy(str(v))
    except Exception as exc:
        _not_too_deep(exc)
        return f'<Unserializable {type(v).__qualname__} object>'


_PUT = {
    'none': lambda v, ex, i, e: 'null', 'bool': lambda v, ex, i, e: 'true' if v else 'false',
    'int': lambda v, ex, i, e: _int_text(v), 'str': lambda v, ex, i, e: ex.quote(_encoded(v)),
    'int_subclass': lambda v, ex, i, e: _int_text(v) if ex.writing else int.__int__(v),
    'str_subclass': lambda v, ex, i, e: ex.quote(_encoded(v)) if ex.writing else _encoded(v),
    **dict.fromkeys(('float', 'float_subclass'), _put_float),
    **dict.fromkeys(('list', 'tuple', 'set', 'frozenset', 'deque'), _put_items),
    **dict.fromkeys(('dict', 'ordered_dict', 'counter', 'frozendict'), _put_dict),
    **dict.fromkeys(('bytes', 'bytearray'), lambda v, ex, i, e: _text(_decoded(v, ex.writing), ex)),
    **{kind: lambda v, ex, i, e, text=text: _text(text(v), ex) for kind, text in _TEXTS.items()},
    'via_str': lambda v, ex, i, e: _text(str(v), ex), 'pattern': lambda v, ex, i, e: _text(str(v.pattern), ex),
    'enum': lambda v, ex, i, e: _infer(v.value, ex, i, e), 'dataclass': _put_dataclass,
    'serializable': _put_serializable, 'generator': _put_iterator, 'unknown': _put_unknown,
}


def _infer_key(v, ex, include=None, exclude=None):
    """The text that a value becomes as the key of an object, by its type alone."""
    kind = (_EXACT_KINDS.get(type(v)) or _kind_of(v)).removesuffix('_subclass')
    if kind == 'str':
        return _encoded(v)
    if kind in ('none', 'bool'):
        return 'None' if v is None else 'true' if v else 'false'
    if kind == 'float' and ex.inf_nan == 'null' and not math.isfinite(_double(v)):
        return 'None'
    if kind in ('int', 'float', 'via_str'):
        return _lossy(str(v))
    if kind in ('bytes', 'bytearray'):
        return _decoded(v)
    if kind in _TEXTS:
        return _TEXTS[kind](v)
    if kind == 'tuple':
        return ','.join([_infer_key(part, ex) for part in tuple.__iter__(v)])
    if kind == 'enum':
        return _infer_key(v.value, ex)
    if kind == 'pattern':
        return _lossy(str(v.pattern))
    if kind in ('dataclass', 'serializable'):
        return _instance_key(v)
    if kind != 'unknown':
        raise TypeError(f'`{kind}` not valid as object key')
    return _infer_key(ex.fallback(v), ex) if ex.fallback is not None else _unknown_text(v, ex)


def _instance_key(v):
    hash(v)
    return _lossy(str(v))


# ---------------------------------------------------------------- serialization: building from a schema

def _never(asked):
    return False


def _always(asked):
    return True


class _Out:
    """The serializer for one schema. `ser` makes a value or JSON text, `key` the text of the key of an object. `retry`
    tells whether a union tries it again with subclasses; `asked` holds the definitions that this question has reached.
    `default` returns what `exclude_defaults` leaves out."""

    def __init__(self, name, ser, key, retry=_never, default=None):
        self.name, self.ser, self.key, self.retry, self.default = name, ser, key, retry, default


_ANY = _Out('any', _infer, _infer_key)
_SERIALIZERS = {}
_CONFIG_MODES = {
    'ser_json_temporal': ('TemporalMode', 'iso8601', 'seconds', 'milliseconds'),
    'ser_json_timedelta': ('TimedeltaMode', 'iso8601', 'float'),
    'ser_json_bytes': ('BytesMode', 'utf8', 'base64', 'hex'),
    'ser_json_inf_nan': ('InfNanMode', 'null', 'constants', 'strings'),
}


def _config_mode(key, value):
    (label, *known), value = _CONFIG_MODES[key], _instance(value, str)
    if value not in known:
        raise SchemaError(f'Invalid {label} serialization mode: `{value}`, expected '
                          + ''.join(f'{mode} or ' for mode in known))
    if key != 'ser_json_inf_nan' and value != known[0]:
        _unsupported(f'{key.removeprefix("ser_json_")}_mode={value!r}')
    return value


def _inf_nan_mode(config):
    return _config_mode('ser_json_inf_nan', config['ser_json_inf_nan']) if 'ser_json_inf_nan' in config else 'null'


def _serializer(*kinds):
    def register(builder):
        _SERIALIZERS.update(dict.fromkeys(kinds, builder))
        return builder

    return register


class _SerCompiler:
    def __init__(self):
        self.nodes, self.references = {}, set()

    def root(self, schema, config):
        node = self.build(schema, config)
        for ref in self.references - self.nodes.keys():
            raise SchemaError(f'Definitions error: definition `{ref}` was never filled')
        return node

    def build(self, schema, config):
        node = self.chosen(schema, config)
        if _instance(schema['type'], str) in ('model', 'dataclass'):  # which counts here also with a `serialization`
            _own_config(schema)
            _instance(schema['cls'], type)
        return node

    def chosen(self, schema, config):
        if 'serialization' in _instance(schema, dict):
            spec = _instance(schema['serialization'], dict)
            kind = _option(spec, 'type', str)
            if kind in ('function-plain', 'function-wrap'):
                with _building(f'`{kind}` serializer'):
                    return _function_serializer(self, schema, spec, config, kind == 'function-wrap')
            if kind is not None and kind not in ('include-exclude-sequence', 'include-exclude-dict', 'base64'):
                return self.build(spec, config)
            if kind is not None or 'include' in spec or 'exclude' in spec:
                _unsupported(f'the serialization {spec!r}')
        kind = _instance(schema['type'], str)
        if kind not in _SERIALIZERS:
            if kind in _SCHEMA_TYPES or kind == 'format':
                _unsupported(f'serialization of schema type {kind!r}')
            raise SchemaError(f'Unknown serialization schema type: `{kind}`')
        with _building(f'`{kind}` serializer'):
            return _SERIALIZERS[kind](self, schema, config)

    def child(self, schema, key, config):
        return self.build(schema[key], config) if key in schema else _ANY

    def define(self, ref, schema, config):
        try:
            node = self.build(schema, config)
        except _Unsupported as exc:
            node = _refused_serializer(str(exc))
        if ref in self.nodes:
            raise SchemaError(f'Duplicate ref: `{ref}`')
        self.nodes[ref] = node


def _refused_serializer(reason):
    """A definition that is not implemented. It matters only to the values that reach it."""
    def refuse(*args):
        raise _Unsupported(reason)

    return _Out('...', refuse, refuse, refuse)


# ---------------------------------------------------------------- serialization: scalars

def _by_type(name, accepts, write, convert, key, retry=_never):
    """`write` returns the JSON text of a value, or None when the value is not of the type."""
    def ser(v, ex, include=None, exclude=None):
        if ex.writing:
            text = write(v, ex)
            if text is not None:
                return text
        elif accepts(v):
            return convert(v, ex, include, exclude)
        ex.mismatch(name, v)
        return _infer(v, ex, include, exclude)

    def as_key(v, ex, include=None, exclude=None):
        if accepts(v):
            return key(v)
        ex.mismatch(name, v)
        return _infer_key(v, ex)

    return _Out(name, ser, as_key, retry)


def _as_is(v, ex, include, exclude):
    return v


def _subclassed(kind, exact):
    def convert(v, ex, include, exclude):
        if type(v) is kind:
            return v
        if ex.check == _CHECK_EXACT:
            raise PydanticSerializationUnexpectedValue()
        return exact(v) if ex.json else _infer(v, ex, include, exclude)

    return convert


def _write_int(v, ex):
    try:
        return _int_text(operator.index(v))
    except Exception as exc:
        _not_too_deep(exc)
        return None


def _write_float(inf_nan):
    def write(v, ex):
        try:
            return _float_text(_double(v), inf_nan)
        except Exception as exc:
            _not_too_deep(exc)
            return None

    return write


_NONE_OUT = _by_type('none', lambda v: v is None, lambda v, ex: 'null' if v is None else None, _as_is, lambda v: 'None')
_BOOL_OUT = _by_type('bool', lambda v: type(v) is bool, lambda v, ex: _PUT['bool'](v, ex, None, None)
                    if type(v) is bool else None, _as_is, lambda v: 'true' if v else 'false')
_INT_OUT = _by_type('int', lambda v: isinstance(v, int), _write_int, _subclassed(int, int.__int__),
                    lambda v: _lossy(str(v)), _always)
_STR_OUT = _by_type('str', lambda v: isinstance(v, str), lambda v, ex: ex.quote(_encoded(v)) if isinstance(v, str) else None,
                    lambda v, ex, i, e: _encoded(v) if ex.json and type(v) is not str else v, _lossy)
_FLOAT_OUTS = {inf_nan: _by_type('float', lambda v: isinstance(v, (int, float)), _write_float(inf_nan),
                                 _subclassed(float, _double), lambda v: _lossy(str(v)))
               for inf_nan in ('null', 'constants', 'strings')}
_URL_OUT = _by_type('url', lambda v: isinstance(v, Url), lambda v, ex: ex.quote(Url.__str__(v)) if isinstance(v, Url) else None,
                    lambda v, ex, i, e: Url.__str__(v) if ex.json else v, lambda v: Url.__str__(v))
for _out in (_NONE_OUT, _BOOL_OUT, _INT_OUT, _STR_OUT, _URL_OUT):
    _serializer(_out.name)(lambda c, s, config, out=_out: out)


@_serializer('any', 'is-instance', 'is-subclass', 'callable', 'function-plain')
def _ser_any(c, s, config):
    return _ANY


@_serializer('float')
def _ser_float(c, s, config):
    return _FLOAT_OUTS[_inf_nan_mode(config)]


@_serializer('literal')
def _ser_literal(c, s, config):
    expected = _instance(s['expected'], list)
    if not expected:
        raise SchemaError('`expected` should have length > 0')
    name = f'literal[{",".join(repr(item) for item in expected)}]'
    numbers, texts, others = set(), set(), []
    for item in expected:
        number = None if isinstance(item, bool) else _word(item)
        if number is not None:
            numbers.add(number)
        elif isinstance(item, str):
            texts.add(_encoded(item))
        else:
            others.append(item)

    def found(v):
        """The exact text or number for a value of this literal, or the value itself, or `_MISSING`."""
        if numbers and type(v) is not bool and _word(v) in numbers:
            return _word(v)
        if texts and isinstance(v, str) and _encoded(v) in texts:
            return _encoded(v)
        return v if others and v in others else _MISSING

    def ser(v, ex, include=None, exclude=None):
        if ex.check:
            plain = found(v)
            if plain is not v and plain is not _MISSING:
                return plain if ex.json else v
            if plain is _MISSING:
                ex.mismatch(name, v)
        return _infer(v, ex, include, exclude)

    def key(v, ex, include=None, exclude=None):
        if ex.check:
            plain = found(v)
            if plain is not v and plain is not _MISSING:
                return str(plain)
            if plain is _MISSING:
                ex.mismatch(name, v)
        return _infer_key(v, ex)

    return _Out(name, ser, key)


def _word(v):
    """The value as an integer of 64 bits, or None."""
    try:
        number = operator.index(v)
    except Exception as exc:
        _not_too_deep(exc)
        return None
    return int(number) if -2**63 <= number < 2**63 else None


@_serializer('enum')
def _ser_enum(c, s, config):
    sub_type = _option(s, 'sub_type', str)
    if sub_type not in (None, 'int', 'str', 'float'):
        raise SchemaError("`sub_type` must be one of: 'int', 'str', 'float' or None")
    value = {None: _ANY, 'int': _INT_OUT, 'str': _STR_OUT}.get(sub_type) or _ser_float(c, s, config)
    cls = _instance(s['cls'], type)

    def ser(v, ex, include=None, exclude=None):
        if type(v) is not cls:
            ex.mismatch('enum', v)
            return _infer(v, ex, include, exclude)
        return value.ser(v.value, ex, include, exclude) if ex.json else v

    def key(v, ex, include=None, exclude=None):
        if type(v) is not cls:
            ex.mismatch('enum', v)
            return _infer_key(v, ex)
        return value.key(v.value, ex, include, exclude)

    return _Out('enum', ser, key, value.retry)


# ---------------------------------------------------------------- serialization: containers

def _no_key(kind, name):
    """A value whose schema is a container cannot be a key. What the schema does not describe is tried anyway."""
    def key(v, ex, include=None, exclude=None):
        if v is None:
            raise TypeError(f'`{kind}` not valid as object key')
        ex.mismatch(name, v)
        return _infer_key(v, ex)

    return key


@_serializer('list')
def _ser_list(c, s, config):
    item = c.child(s, 'items_schema', config)
    name = f'list[{item.name}]'

    def ser(v, ex, include=None, exclude=None):
        if not isinstance(v, list):
            ex.mismatch(name, v)
            return _infer(v, ex, include, exclude)
        out = [item.ser(x, ex, *nested) for x, nested in _selected(list.__iter__(v), include, exclude, list.__len__(v))]
        return _array(out, ex) if ex.writing else out

    return _Out(name, ser, _no_key('list', name), item.retry)


@_serializer('set', 'frozenset')
def _ser_set(c, s, config):
    item, label = c.child(s, 'items_schema', config), _instance(s['type'], str)
    name, kind = f'{label}[{item.name}]', set if label == 'set' else frozenset

    def ser(v, ex, include=None, exclude=None):
        if not isinstance(v, kind):
            ex.mismatch(name, v)
            return _infer(v, ex, include, exclude)
        out = [item.ser(x, ex, include, exclude) for x in kind.__iter__(v)]
        return _array(out, ex) if ex.writing else out if ex.json else kind(out)

    return _Out(name, ser, _no_key(label, name))


@_serializer('tuple')
def _ser_tuple(c, s, config):
    items = [c.build(item, config) for item in _instance(s['items_schema'], list)]
    names, variadic = [item.name for item in items], _length(s, 'variadic_item_index')
    if variadic is not None:
        if variadic >= len(items):
            _unsupported(f'variadic_item_index={variadic} with {len(items)} items')
        names.insert(variadic + 1, '...')
    name = f'tuple[{", ".join(names)}]'

    def each(v, ex, include, exclude, method):
        """The results for the items. An item without a schema counts as extra, unless one schema repeats."""
        length, out = tuple.__len__(v), []
        if variadic is not None:
            chosen = items[:variadic] + [items[variadic]] * max(0, length + 1 - len(items)) + items[variadic + 1:]
        elif ex.check == _CHECK_EXACT and length != len(items):
            raise PydanticSerializationUnexpectedValue(f'Expected {len(items)} items, but got {length}')
        else:
            chosen = items + [_ANY] * (length - len(items))
        extra = variadic is None and length > len(items)
        for (index, item), nested in _selected(enumerate(tuple.__iter__(v)), include, exclude, length):
            if extra and index >= len(items):
                ex.warning(PydanticSerializationUnexpectedValue('Unexpected extra items present in tuple'))
                extra = False
            out.append(getattr(chosen[index], method)(item, ex, *nested))
        if extra or (variadic is None and length < len(items)):
            which = 'extra items' if extra else 'too few items'
            ex.warning(PydanticSerializationUnexpectedValue(f'Unexpected {which} present in tuple'))
        return out

    def ser(v, ex, include=None, exclude=None):
        if not isinstance(v, tuple):
            ex.mismatch(name, v)
            return _infer(v, ex, include, exclude)
        out = each(v, ex, include, exclude, 'ser')
        return _array(out, ex) if ex.writing else out if ex.json else tuple(out)

    def key(v, ex, include=None, exclude=None):
        if not isinstance(v, tuple):
            ex.mismatch(name, v)
            return _infer_key(v, ex)
        return ','.join(each(v, ex, None, None, 'key'))

    return _Out(name, ser, key, _always)


@_serializer('dict')
def _ser_dict(c, s, config):
    keys, values = c.child(s, 'keys_schema', config), c.child(s, 'values_schema', config)
    name = f'dict[{keys.name}, {values.name}]'

    def ser(v, ex, include=None, exclude=None):
        if not isinstance(v, dict):
            ex.mismatch(name, v)
            return _infer(v, ex, include, exclude)
        out = _Object(ex)
        for key, value in dict.items(v):
            nested = _filter(key, include, exclude)
            if nested is not None:
                key = keys.key(key, ex, *(nested if ex.writing else ())) if ex.json else keys.ser(key, ex)
                out.add(key, values.ser(value, ex, *nested))
        return out.done()

    return _Out(name, ser, _no_key('dict', name))


# ---------------------------------------------------------------- serialization: schemas around others

@_serializer('function-before', 'function-after', 'function-wrap', 'custom-error')
def _ser_inner(c, s, config):
    return c.build(s['schema'], config)


@_serializer('call')
def _ser_call(c, s, config):
    return c.child(s, 'return_schema', config)


@_serializer('lax-or-strict')
def _ser_lax_or_strict(c, s, config):
    return c.build(s['strict_schema'], config)


@_serializer('chain')
def _ser_chain(c, s, config):
    steps = _instance(s['steps'], list)
    if not steps:
        _unsupported('a chain without steps')
    return c.build(steps[-1], config)


@_serializer('arguments')
def _ser_arguments(c, s, config):
    raise SchemaError('`arguments` validators require a custom serializer')


@_serializer('nullable')
def _ser_nullable(c, s, config):
    inner = c.build(s['schema'], config)

    def ser(v, ex, include=None, exclude=None):
        if v is None:
            return 'null' if ex.writing else None
        return inner.ser(v, ex, include, exclude)

    def key(v, ex, include=None, exclude=None):
        return 'None' if v is None else inner.key(v, ex, include, exclude)

    return _Out('nullable', ser, key, inner.retry)


@_serializer('default')
def _ser_default(c, s, config):
    factory, value = s.get('default_factory', _MISSING), s.get('default', _MISSING)
    if factory is not _MISSING and value is not _MISSING:
        raise SchemaError("'default' and 'default_factory' cannot be used together")
    takes_data = _option(s, 'default_factory_takes_data', bool, False) if factory is not _MISSING else False
    default = (lambda: value) if value is not _MISSING else None if factory is _MISSING or takes_data else factory
    inner = c.build(s['schema'], config)
    return _Out('default', inner.ser, inner.key, inner.retry, default)


@_serializer('json-or-python')
def _ser_json_or_python(c, s, config):
    text, python = c.build(s['json_schema'], config), c.build(s['python_schema'], config)

    def ser(v, ex, include=None, exclude=None):
        # `to_python` keeps to the Python side in JSON mode too, except for the keys of a dictionary
        return (text if ex.writing else python).ser(v, ex, include, exclude)

    return _Out(f'json-or-python[json={text.name}, python={python.name}]', ser, text.key)


@_serializer('definitions')
def _ser_definitions(c, s, config):
    for definition in _instance(s['definitions'], list):
        c.define(_instance(_instance(definition, dict)['ref'], str), definition, config)
    return c.build(s['schema'], config)


@_serializer('definition-ref')
def _ser_definition_ref(c, s, config):
    ref, nodes = _instance(s['schema_ref'], str), c.nodes
    c.references.add(ref)

    def ser(v, ex, include=None, exclude=None):
        entry = id(v), id(nodes), ref
        if entry in ex.seen:
            raise ValueError(_CYCLE)
        ex.seen.add(entry)
        if ex.depth >= _recursion_limit:
            raise ValueError(_DEPTH)
        ex.depth += 1
        try:
            return nodes[ref].ser(v, ex, include, exclude)
        finally:
            ex.depth -= 1
            ex.seen.discard(entry)

    def key(v, ex, include=None, exclude=None):
        return nodes[ref].key(v, ex, include, exclude)

    def retry(asked):
        if ref in asked:  # its answer counts where it was asked first
            return False
        asked.add(ref)
        return nodes[ref].retry(asked)

    return _Out('definition-ref', ser, key, retry)


# ---------------------------------------------------------------- serialization: unions

class _Union:
    """The choices of a union. A choice returns values, also while the union writes, as it may turn out to be wrong."""

    def __init__(self, choices):
        if not choices:
            raise SchemaError('One or more union choices required')
        self.choices = choices

    def retry(self, asked):
        return any(choice.retry(asked) for choice in self.choices)

    @staticmethod
    def attempt(choice, method, check, v, ex, include, exclude):
        outer = ex.check, ex.writing
        ex.check, ex.writing = check, False
        try:
            return getattr(choice, method)(v, ex, include, exclude)
        finally:
            ex.check, ex.writing = outer

    def first(self, choices, method, check, v, ex, include, exclude, errors):
        """The result of the first choice that takes the value, in a list, or None."""
        for choice in choices:
            try:
                return [self.attempt(choice, method, check, v, ex, include, exclude)]
            except BaseException as exc:
                _not_too_deep(exc)
                errors.append(exc)
        return None

    def run(self, method, v, ex, include, exclude, chosen=None):
        choices, errors = self.choices if chosen is None else [chosen], []
        found = self.first(choices, method, ex.check or _CHECK_EXACT, v, ex, include, exclude, errors)
        if found is None and ex.check:
            raise errors[0] if chosen is not None else _union_error(errors)
        if found is None and self.retry(set()):
            found = self.first(choices, method, _CHECK_SUBCLASS, v, ex, include, exclude, [])
        if found is None:
            for exc in errors:
                ex.warning(exc if isinstance(exc, PydanticSerializationUnexpectedValue)
                           else PydanticSerializationUnexpectedValue(_shown_error(exc)))
        return found

    def out(self, name, choose=lambda v, ex: None):
        def ser(v, ex, include=None, exclude=None):
            found = self.run('ser', v, ex, include, exclude, choose(v, ex))
            if found is None:
                return _infer(v, ex, include, exclude)
            return _infer(found[0], ex) if ex.writing else found[0]

        def key(v, ex, include=None, exclude=None):
            found = self.run('key', v, ex, include, exclude, choose(v, ex))
            return _infer_key(v, ex) if found is None else found[0]

        return _Out(f'{name}[{", ".join(choice.name for choice in self.choices)}]', ser, key, self.retry)


@_serializer('union')
def _ser_union(c, s, config):
    choices = [c.build(choice[0] if isinstance(choice, tuple) else choice, config)
               for choice in _instance(s['choices'], list)]
    return choices[0] if len(choices) == 1 else _Union(choices).out('Union')


@_serializer('tagged-union')
def _ser_tagged_union(c, s, config):
    discriminator = s['discriminator']
    paths = None if callable(discriminator) else _alias_paths(discriminator)
    tags = {tag: c.build(choice, config) for tag, choice in _instance(s['choices'], dict).items()}
    if len(tags) == 1:
        return next(iter(tags.values()))

    def tag_of(v):
        for path in paths or [None]:
            try:
                if path is None:
                    return discriminator(v)
                tag = _follow(v, path, _ENTRIES if isinstance(v, dict) else _ATTRIBUTES)
            except BaseException as exc:
                _not_too_deep(exc)
                continue
            if tag is not _MISSING:
                return tag
        return _MISSING

    def choose(v, ex):
        tag = tag_of(v)
        hash(tag)  # its error is that of the native module, unlike that of a dictionary in newer versions of Python
        chosen = tags.get(tag)
        if chosen is None and not ex.check:
            text = ('Defaulting to left to right union serialization - failed to get discriminator value for tagged '
                    'union serialization')
            text += ' [input_value=None, input_type=NoneType]' if v is None else ''
            ex.warning(PydanticSerializationUnexpectedValue(text, None, None, v))
        return chosen

    return _Union(list(tags.values())).out('TaggedUnion', choose)


# ---------------------------------------------------------------- serialization: user functions

_WHEN_USED = 'always', 'unless-none', 'json', 'json-unless-none'


def _when_used(spec, default):
    when = _option(spec, 'when_used', str, default)
    if when not in _WHEN_USED:
        raise SchemaError(f'Invalid value for `when_used`: {_debug(when)}')
    return when


def _is_used(when, v, ex):
    return (ex.json or not when.startswith('json')) and not (v is None and when.endswith('unless-none'))


class SerializationInfo:
    """What a serializer function gets when it asks for it with `info_arg`."""
    __slots__ = '_values', '_absent'

    def __init__(self, ex, include, exclude, field_name=None):
        filters = {'include': include, 'exclude': exclude, 'context': ex.context}
        self._absent = {key for key, value in filters.items() if value is None}
        self._values = {
            **{key: None if value is _NO_RULE else value for key, value in filters.items()}, 'mode': ex.mode, 'by_alias': ex.by_alias,
            'exclude_unset': ex.exclude_unset, 'exclude_defaults': ex.exclude_defaults, 'exclude_none': ex.exclude_none,
            'exclude_computed_fields': ex.exclude_computed_fields, 'round_trip': ex.round_trip,
            'serialize_as_any': False, 'polymorphic_serialization': ex.polymorphic, 'field_name': field_name}

    def __getattr__(self, name):
        value = self._values.get(name, _MISSING)
        if value is _MISSING or (name == 'field_name' and value is None):
            raise AttributeError("No attribute named 'field_name'" if name == 'field_name' else
                                 f"'SerializationInfo' object has no attribute {name!r}")
        return value

    @property
    def __dict__(self):
        return {key: value for key, value in list(self._values.items())[:11] if key not in self._absent}

    def mode_is_json(self):
        return self.mode == 'json'

    def __repr__(self):
        shown = {**dict(list(self._values.items())[:11]), 'by_alias': bool(self.by_alias)}
        return 'SerializationInfo(' + ', '.join(
            f"{key}='{value}'" if key == 'mode' else f'{key}={value!r}' for key, value in shown.items()) + ')'


class SerializationCallable:
    """The handler of a wrap serializer. Every call starts from the state that the serializer had."""
    __slots__ = '_node', '_state', '_filters'

    def __init__(self, node, ex, include, exclude):
        self._node, self._state, self._filters = node, ex.copy(), (include, exclude)

    def __call__(self, value, index_key=None):
        ex, nested = self._state.copy(), self._filters
        if index_key is not None:
            index = _place(index_key)
            if index is not None:
                nested = _filter(index, *(_positive(spec, None) for spec in nested))
            elif isinstance(index_key, (str, int)):
                nested = _filter(index_key, *nested)
            else:
                raise TypeError(f"'index_key' is expected to be an integer or a string, got '{_shown_repr(index_key)}'")
            if nested is None:
                raise PydanticOmit
        result = self._node.ser(value, ex, *nested)
        ex.finish()
        return result

    def __repr__(self):
        return f'SerializationCallable(serializer={self._node.name})'


def _place(v):
    try:
        index = operator.index(v)
    except Exception as exc:
        _not_too_deep(exc)
        return None
    return int(index) if 0 <= index < 2**64 else None


def _function_serializer(c, s, spec, config, wrap):
    function, is_field = spec['function'], _option(spec, 'is_field_serializer', bool, False)
    info_arg, label = _option(spec, 'info_arg', bool, False), _label(function)

    def without():
        """The serializer for the schema itself."""
        return c.build({key: value for key, value in s.items() if key not in ('serialization', 'ref')}, config)

    inner = None if not wrap else c.build(spec['schema'], config) if 'schema' in spec else without()
    returns, when = c.child(spec, 'return_schema', config), _when_used(spec, 'always')
    if not wrap and when != 'always':
        inner = without()
    name = f'wrap_function[{label}, {inner.name}]' if wrap else f'plain_function[{label}]'

    def call(v, ex, include, exclude):
        """What the function returns, or `_MISSING` when it does not take the value and a warning says so."""
        try:
            args = [v]
            if wrap:
                args.append(SerializationCallable(inner, ex, include, exclude))
            if is_field:
                if ex.model is None:
                    raise RuntimeError(f'Function {"wrap" if wrap else "plain"} serializer expected to be run inside '
                                       'the context of a model field but no model was found')
                args.insert(0, ex.model)
            if info_arg:
                if is_field and ex.field_name is None:
                    raise RuntimeError('Model field context expected for field serialization info but no model field '
                                       'was found')
                args.append(SerializationInfo(ex, include, exclude, _shown(ex.field_name) if is_field else None))
            return function(*args)
        except BaseException as exc:
            _not_too_deep(exc)
            if isinstance(exc, PydanticSerializationUnexpectedValue):
                if ex.check:
                    raise
                ex.warning(exc)
                return _MISSING
            if isinstance(exc, PydanticSerializationError):
                raise PydanticSerializationError(exc._message) from None
            raise PydanticSerializationError(f'Error calling function `{label}`: {_shown_error(exc)}') from exc

    def ser(v, ex, include=None, exclude=None):
        if not _is_used(when, v, ex):
            return inner.ser(v, ex, include, exclude)
        result = call(v, ex, include, exclude)
        return _infer(v, ex, include, exclude) if result is _MISSING else returns.ser(result, ex)

    def key(v, ex, include=None, exclude=None):
        if not _is_used(when, v, ex):
            return inner.key(v, ex, include, exclude)
        result = call(v, ex, include, exclude)
        return _infer_key(v, ex) if result is _MISSING else returns.key(result, ex)

    return _Out(name, ser, key, lambda asked: (inner is not None and inner.retry(asked)) or returns.retry(asked))


@_serializer('to-string')
def _ser_to_string(c, s, config):
    when = _when_used(s, 'json-unless-none')

    def ser(v, ex, include=None, exclude=None):
        if ex.writing:
            return 'null' if v is None and when.endswith('unless-none') else _text(str(v), ex)
        return str(v) if _is_used(when, v, ex) else v

    def key(v, ex, include=None, exclude=None):
        return 'None' if v is None and when.endswith('unless-none') else _lossy(str(v))

    return _Out('to-string', ser, key)


# ---------------------------------------------------------------- serialization: fields and models

@functools.cache
def _sentinel():
    """The value of a field that is left out: `pydantic_core.MISSING`."""
    from pydantic_core import MISSING
    return MISSING


class _OutField:
    def __init__(self, c, label, name, spec, config, required=True):
        self.name, self.required = _own_text(name), required
        self.excluded = _option(spec, 'serialization_exclude', bool, False)
        if self.excluded:
            return
        self.alias = _own_text(spec['serialization_alias']) if 'serialization_alias' in spec else None
        self.has_condition, self.condition = 'serialization_exclude_if' in spec, spec.get('serialization_exclude_if')
        self.node = _named('Field', label, c, _instance(spec['schema'], dict), config)


class _OutComputed:
    def __init__(self, c, spec, config):
        self.name = _own_text(_instance(spec, dict)['property_name'])
        self.node = _named('Computed field', self.name, c, _instance(spec['return_schema'], dict), config)
        self.alias = _own_text(spec.get('alias', self.name))
        self.has_condition, self.condition = 'serialization_exclude_if' in spec, spec.get('serialization_exclude_if')


def _named(kind, name, c, schema, config):
    try:
        return c.build(schema, config)
    except Exception as exc:
        _not_too_deep(exc)
        shown = str.__str__(name) if isinstance(name, str) else name
        raise SchemaError(f'{kind} `{shown}`:\n  {_shown_error(exc)}') from None


def _is_left_out(field, value, ex):
    if (value is None and ex.exclude_none) or value is _sentinel():
        return True
    return field is not None and field.has_condition and _instance(field.condition(value), bool)


class _OutFields(_Out):
    """The named fields of a model, a dataclass or a typed dict. A model gives its extra values apart (`apart`), and a
    typed dict among the others (`among`)."""

    def __init__(self, c, s, fields, config, extras=None):
        super().__init__('general-fields', self.serialize, _no_key('fields', 'general-fields'))
        self.fields = {field.name: field for field in fields}
        self.required = sum(field.required for field in self.fields.values())
        self.extras, self.extra_node = extras, c.child(s, 'extras_schema', config) if extras else _ANY
        self.by_alias = _option(config, 'serialize_by_alias', bool, False)
        self.computed = [_OutComputed(c, spec, config) for spec in _option(s, 'computed_fields', list, ())]

    def serialize(self, v, ex, include=None, exclude=None):
        values, extra = v, None
        if self.extras == 'apart' and isinstance(v, tuple) and tuple.__len__(v) == 2:
            values, extra = v
        elif self.extras == 'apart':
            values = None
        if not isinstance(values, dict) or not (extra is None or isinstance(extra, dict)):
            ex.mismatch('general-fields', v)
            return _infer(v, ex, include, exclude)
        if ex.model is None:
            raise PydanticSerializationUnexpectedValue('No model found for fields serialization')
        return self.emit(ex.model, list(dict.items(values)), dict.items(extra) if extra is not None else (), ex, include, exclude)

    def emit(self, model, values, extra, ex, include, exclude):
        out, outer, found = _Object(ex), ex.field_name, 0
        by_alias = self.by_alias if ex.by_alias is None else ex.by_alias
        try:
            for name, value in values:
                field = self.fields.get(_instance(name, str))
                if field is None:
                    if self.extras == 'among':
                        ex.field_name = name
                        self.add_extra(out, name, value, ex, include, exclude)
                        ex.field_name = outer
                    elif ex.check == _CHECK_EXACT:
                        raise PydanticSerializationUnexpectedValue(f'Unexpected field `{str.__str__(name)}`', name, type(model).__name__)
                    continue
                found += field.required
                nested = None if field.excluded else _filter(name, include, exclude)
                if nested is None or _is_left_out(field, value, ex) or (
                        ex.exclude_defaults and field.node.default is not None and value == field.node.default()):
                    continue
                ex.field_name = name
                out.add(field.name if not by_alias or field.alias is None else field.alias, field.node.ser(value, ex, *nested))
                ex.field_name = outer
            if ex.check and found < self.required:
                raise PydanticSerializationUnexpectedValue(f'Expected {self.required} fields but got {found}', outer,
                                                           type(model).__name__, model)
            for name, value in extra:
                self.add_extra(out, _own_text(name), value, ex, include, exclude)
            for field in () if ex.round_trip or ex.exclude_computed_fields else self.computed:
                nested = _filter(field.name, include, exclude)
                if nested is None:
                    continue
                value = getattr(model, field.name)
                if not _is_left_out(field, value, ex):
                    ex.field_name = field.name
                    out.add(field.alias if by_alias else field.name, field.node.ser(value, ex, *nested))
                    ex.field_name = outer
        finally:
            ex.field_name = outer
        return out.done()

    def add_extra(self, out, name, value, ex, include, exclude):
        nested = _filter(name, include, exclude)
        if nested is not None and not _is_left_out(None, value, ex):
            out.add(name, self.extra_node.ser(value, ex, *nested))


def _no_extras_schema(s, allowed):
    if 'extras_schema' in s and not allowed:
        raise SchemaError('extras_schema can only be used if extra_behavior=allow')


@_serializer('model-fields')
def _ser_model_fields(c, s, config):
    allowed, fields = _behavior(s, config) == 'allow', _instance(s['fields'], dict)
    _no_extras_schema(s, allowed)
    return _OutFields(c, s, [_OutField(c, name, name, _instance(spec, dict), config) for name, spec in fields.items()],
                      config, 'apart' if allowed else None)


@_serializer('typed-dict')
def _ser_typed_dict(c, s, config):
    total = _option(s, 'total', bool, True, config, 'typed_dict_total')
    _option(config, 'serialize_by_alias', bool)
    allowed, specs = _behavior(s, config) == 'allow', _instance(s['fields'], dict)
    _no_extras_schema(s, allowed)
    fields = _OutFields(c, s, [_OutField(c, name, name, _instance(spec, dict), config, _option(spec, 'required', bool, total))
                               for name, spec in specs.items()], config, 'among' if allowed else None)

    def ser(v, ex, include=None, exclude=None):
        outer, ex.model = ex.model, v
        try:
            return fields.serialize(v, ex, include, exclude)
        finally:
            ex.model = outer

    return _Out('typed-dict', ser, _no_key('typed-dict', 'typed-dict'))


@_serializer('dataclass-args')
def _ser_dataclass_args(c, s, config):
    fields = []
    allowed = _behavior(s, config) == 'allow'
    for index, spec in enumerate(_instance(s['fields'], list)):
        name = _instance(spec, dict)['name']
        if not _option(spec, 'init_only', bool, False):
            fields.append(_OutField(c, index, name, spec, config))
    rest = {key: value for key, value in s.items() if key != 'extras_schema'}  # which only the validator uses
    return _OutFields(c, rest, fields, config, 'among' if allowed else None)


def _class_serializer(cls, inner, accepts, values, field_name=None):
    """`accepts` tells which other values serialize like this class when no union checks them, and `values` returns
    what the inner serializer gets."""
    name = cls.__name__

    def is_one(v, ex):
        return type(v) is cls if ex.check == _CHECK_EXACT else isinstance(v, cls) if ex.check else accepts(v)

    def ser(v, ex, include=None, exclude=None):
        if not (isinstance(v, cls) if field_name and ex.check != _CHECK_EXACT else is_one(v, ex)):
            ex.mismatch(name, v)
            return _infer(v, ex, include, exclude)
        value, outer = values(v, ex), (ex.model, ex.field_name)
        ex.model, ex.field_name = v, field_name or ex.field_name
        try:
            if isinstance(value, _Attributes):
                return inner.emit(v, value, (), ex, include, exclude)
            return inner.ser(value, ex, include, exclude)
        finally:
            ex.model, ex.field_name = outer

    def key(v, ex, include=None, exclude=None):
        if is_one(v, ex):
            return _instance_key(v)
        ex.mismatch(name, v)
        return _infer_key(v, ex)

    return _Out(name, ser, key, _always)


@_serializer('model')
def _ser_model(c, s, config):
    config = _own_config(s)
    cls = _instance(s['cls'], type)
    inner, root = c.build(s['schema'], config), _option(s, 'root_model', bool, False)
    allowed = _behavior(s, config) == 'allow'

    def values(v, ex):
        if root:
            return v.root
        out = _instance(v.__dict__, dict)
        if ex.exclude_unset:
            fields_set = _instance(v.__pydantic_fields_set__, set)
            out = {key: value if key in fields_set else _sentinel() for key, value in dict.items(out)}
        return (out, v.__pydantic_extra__) if allowed else out

    return _class_serializer(cls, inner, lambda v: hasattr(v, '__dict__'), values, 'root' if root else None)


class _Attributes:
    """The fields of a dataclass, read one by one while they are serialized."""

    def __init__(self, v, names):
        self.v, self.names = v, names

    def __iter__(self):
        for name in self.names:
            yield name, getattr(self.v, name)


@_serializer('dataclass')
def _ser_dataclass(c, s, config):
    config = _own_config(s)
    cls = _instance(s['cls'], type)
    inner = c.build(s['schema'], config)
    names = [_kept_text(name) for name in _instance(s['fields'], list)]

    def values(v, ex):
        fields = _Attributes(v, names)
        return fields if isinstance(inner, _OutFields) else dict(fields)

    return _class_serializer(cls, inner, lambda v: hasattr(v, '__dataclass_fields__'), values)


# ---------------------------------------------------------------- serialization: public functions

def _refuse(serialize_as_any, polymorphic_serialization):
    if _instance(serialize_as_any, bool):
        _unsupported('serialize_as_any')
    if polymorphic_serialization is not None and _instance(polymorphic_serialization, bool):
        _unsupported('polymorphic_serialization')


def _warnings_mode(value):
    if isinstance(value, bool):
        return 'warn' if value else 'none'
    text = isinstance(value, str) and _encodable(value)
    if text and value in ('none', 'warn', 'error'):
        return value
    shown = "'None'" if value is None else f"'{type(value).__name__}' object"
    raise TypeError(
        "failed to extract enum WarningsArg ('Bool | Literal')\n- variant Bool (Bool): TypeError: failed to extract field "
        f"WarningsArg::Bool.0, caused by TypeError: {shown} is not an instance of 'bool'\n- variant Literal (Literal): "
        f"TypeError: failed to extract field WarningsArg::Literal.0, caused by {'Value' if text else 'Type'}"
        "Error: Invalid warnings parameter, should be `'none'`, `'warn'`, `'error'` or a `bool`")


@_guarded
def _to_bytes(node, value, ex, include, exclude, indent, ensure_ascii):
    ex.write(indent, ensure_ascii)
    try:
        return node.ser(value, ex, include, exclude).encode()
    except BaseException as exc:
        _not_too_deep(exc)
        whole = isinstance(exc, _Unwritable) and exc.whole
        raise PydanticSerializationError(('' if whole else 'Error serializing to JSON: ') + _written_error(exc)) from None


@_guarded
def _to_value(node, value, ex, include, exclude):
    return node.ser(value, ex, include, exclude)


class SchemaSerializer:
    def __init__(self, schema, config=None, _use_prebuilt=True):
        self._given = _instance(schema, dict), config if config is None else _instance(config, dict)
        _instance(_use_prebuilt, bool)
        self._schema, self._config = _taken(schema), config if config is None else _Kept(config)
        self._built = None

    def __reduce__(self):
        schema, config = self._given
        return SchemaSerializer, (schema, config or None, False)

    def __repr__(self):
        return f'SchemaSerializer(serializer={self._node().name})'

    @_guarded
    def _node(self):
        if self._built is None:
            config = self._config or {}
            _check_config({key: value for key, value in config.items() if key not in _CONFIG_MODES})
            built = _SerCompiler().root(_buildable(self._schema), config)
            for key in _CONFIG_MODES:
                if key in config:
                    _config_mode(key, config[key])
            self._inf_nan, self._built = _inf_nan_mode(config), built
        return self._built

    def to_python(self, value, *, mode=None, include=None, exclude=None, by_alias=None, exclude_unset=False,
                  exclude_defaults=False, exclude_none=False, exclude_computed_fields=False, round_trip=False,
                  warnings=True, fallback=None, serialize_as_any=False, polymorphic_serialization=None,
                  context=None):
        mode = 'python' if mode is None else _instance(mode, str)
        _flags(by_alias)
        flags = [_instance(flag, bool) for flag in (exclude_unset, exclude_defaults, exclude_none,
                                                    exclude_computed_fields, round_trip)]
        warn = _warnings_mode(warnings)
        _refuse(serialize_as_any, polymorphic_serialization)
        node = self._node()
        ex = _Ser(mode, by_alias, *flags, context, fallback, self._inf_nan, warn,
                  polymorphic=polymorphic_serialization)
        result = _to_value(node, value, ex, include, exclude)
        ex.finish()
        return result

    def to_json(self, value, *, indent=None, ensure_ascii=False, include=None, exclude=None, by_alias=None,
                exclude_unset=False, exclude_defaults=False, exclude_none=False, exclude_computed_fields=False,
                round_trip=False, warnings=True, fallback=None, serialize_as_any=False,
                polymorphic_serialization=None, context=None):
        indent = _indent(indent)
        _flags(ensure_ascii, by_alias)
        flags = [_instance(flag, bool) for flag in (exclude_unset, exclude_defaults, exclude_none,
                                                    exclude_computed_fields, round_trip)]
        warn = _warnings_mode(warnings)
        _refuse(serialize_as_any, polymorphic_serialization)
        node = self._node()
        ex = _Ser('json', by_alias, *flags, context, fallback, self._inf_nan, warn,
                  polymorphic=polymorphic_serialization)
        result = _to_bytes(node, value, ex, include, exclude, indent, ensure_ascii)
        ex.finish()
        return result


def _indent(value):
    return _length({'indent': value}, 'indent') if value is not None else None


def _inferring(by_alias, exclude_none, round_trip, timedelta_mode, temporal_mode, bytes_mode, inf_nan_mode,
               serialize_unknown, fallback, serialize_as_any, polymorphic_serialization, context):
    """The state for a value without a schema. No warning comes from it."""
    for flag in (by_alias, exclude_none, round_trip):
        _instance(flag, bool)
    modes = {'ser_json_timedelta': timedelta_mode, 'ser_json_temporal': temporal_mode, 'ser_json_bytes': bytes_mode,
             'ser_json_inf_nan': inf_nan_mode}
    for mode in modes.values():
        _instance(mode, str)
    _instance(serialize_unknown, bool)
    _refuse(serialize_as_any, polymorphic_serialization)
    for key in _CONFIG_MODES:
        _config_mode(key, modes[key])
    return _Ser('json', by_alias, exclude_none=exclude_none, round_trip=round_trip, context=context, fallback=fallback,
                inf_nan=inf_nan_mode, serialize_unknown=serialize_unknown, polymorphic=polymorphic_serialization)


def to_jsonable_python(value, *, include=None, exclude=None, by_alias=True, exclude_none=False, round_trip=False,
                       timedelta_mode='iso8601', temporal_mode='iso8601', bytes_mode='utf8', inf_nan_mode='constants',
                       serialize_unknown=False, fallback=None, serialize_as_any=False, polymorphic_serialization=None,
                       context=None):
    ex = _inferring(by_alias, exclude_none, round_trip, timedelta_mode, temporal_mode, bytes_mode, inf_nan_mode,
                    serialize_unknown, fallback, serialize_as_any, polymorphic_serialization, context)
    return _to_value(_ANY, value, ex, include, exclude)


def to_json(value, *, indent=None, ensure_ascii=False, include=None, exclude=None, by_alias=True, exclude_none=False,
            round_trip=False, timedelta_mode='iso8601', temporal_mode='iso8601', bytes_mode='utf8',
            inf_nan_mode='constants', serialize_unknown=False, fallback=None, serialize_as_any=False,
            polymorphic_serialization=None, context=None):
    indent = _indent(indent)
    _flags(ensure_ascii)
    ex = _inferring(by_alias, exclude_none, round_trip, timedelta_mode, temporal_mode, bytes_mode, inf_nan_mode,
                    serialize_unknown, fallback, serialize_as_any, polymorphic_serialization, context)
    return _to_bytes(_ANY, value, ex, include, exclude, indent, ensure_ascii)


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
    """The schemas in one entry: a schema, a wrapper of one such as an argument, a choice with its label, or a list."""
    if isinstance(value, dict):
        if isinstance(value.get('type'), str):
            yield value
        elif 'schema' in value:
            yield from _child_schemas(value['schema'])
    elif isinstance(value, (list, tuple)):
        for item in value:
            yield from _child_schemas(item)


@_guarded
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
                    entries = s[key]
                    if key in ('fields', 'choices') and isinstance(entries, dict):
                        entries = list(entries.values())  # a field or a tag may have the name `schema` or `type`
                    for child in _child_schemas(entries):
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
