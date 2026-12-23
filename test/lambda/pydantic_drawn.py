"""Draws cases at the borders of what pydantic-core accepts, for test_pydantic_core.py.

Each function of GROUPS draws one case from a random.Random. It returns a text that shows the case, a function that
runs it and, if the case has something that the pure module lacks, the refusals that this permits. The drawing must not
depend on the module, because both modules have to get the same cases. No object in a case shows its address, because a
message can show a part of it.
EVERY has the groups that are not drawn: each wrong value in each place of a schema, a configuration or a call.
The pure module may refuse a case only up to the part of the group that each table states."""
import collections
import copy
import dataclasses
import datetime
import decimal
import enum
import fractions
import json
import pickle
import types

from pydantic_core import (
    ArgsKwargs, PydanticCustomError, PydanticKnownError, PydanticOmit, PydanticSerializationUnexpectedValue, PydanticUndefined, PydanticUseDefault, SchemaError, SchemaSerializer, SchemaValidator,
    TzInfo, Url, ValidationError, from_json, to_json)
import pydantic_written
from pydantic._internal._schema_gather import _schema_gather
from pydantic_core import core_schema as cs
from pydantic_schemas import TOO_DEEP, Letter, One, Record, Text, Word, is_endless, lacking, with_frames


def chance(rng, part):
    return rng.random() < part


def some(rng, choices, low=0, high=None):
    return rng.sample(choices, rng.randint(low, len(choices) if high is None else high))


def options(rng, **choices):
    """Each option with one of its values, or without it."""
    return {name: rng.choice(values) for name, values in choices.items() if chance(rng, .35)}


# numbers and texts

class Whole(int):
    pass


class Real(float):
    pass


class Indexed:
    def __index__(self):
        return 3

    def __repr__(self):
        return 'Indexed()'


class Floating:
    def __float__(self):
        return 2.5

    def __repr__(self):
        return 'Floating()'


class Broken:
    def __index__(self):
        raise ValueError('no index')

    def __eq__(self, other):
        raise ValueError('no comparison')

    def __repr__(self):
        return 'Broken()'

    __hash__ = object.__hash__


class Mixed(enum.Enum):
    TEXT = 'x'
    WHOLE = 5
    REAL = 1.5
    YES = True
    NOTHING = None


def number_text(rng):
    if chance(rng, .15):
        size = rng.choice([4299, 4300, 4301])
        return rng.choice(['', '-', '+', ' ', '1_', '0', 'x', '1.']) + rng.choice('09') * size + rng.choice(['', ' ', 'x', '.0', '_1'])
    return ''.join(rng.choice('0011_.+-9e \x1cinfa\x85\u2003٣') for _ in range(rng.randint(1, 8)))


def number(rng):
    return rng.choice([
        lambda: rng.choice([-1, 1]) * (2 ** rng.choice([0, 1, 31, 53, 63, 64, 1024]) + rng.randint(-2, 2)),
        lambda: float(rng.choice([-1, 1]) * (2 ** rng.choice([0, 1, 31, 53, 63, 64, 1023]) + rng.randint(-2, 2))),
        lambda: rng.uniform(-3, 3), lambda: rng.uniform(-3, 3) * 10 ** rng.randint(-12, 12), lambda: rng.randint(-20, 20) / 10,
        lambda: rng.choice([0.0, -0.0, float('inf'), float('-inf'), float('nan'), 5e-324, True, False]),
        lambda: rng.choice([Whole(4), Real(2.0), Real(2.5), One.ONE, Indexed(), Floating(), Broken(), *Mixed, 3 + 0j]),
        lambda: rng.choice([decimal.Decimal(x) for x in ('1', '1.5', '1E+30', 'NaN', 'sNaN', '-Infinity', '0E-5')]),
        lambda: fractions.Fraction(rng.randint(-4, 4), rng.randint(1, 3))])()


def written(rng, value):
    """A text or bytes for a number, or the text of a line."""
    text = rng.choice(['', ' ', '\n', '\x1c', '\x1f', '\xa0', '\u200b', '\ufeff']) + value + rng.choice(['', '', ' ', '\x1d'])
    return rng.choice([text, text, value, Text(value), value.encode(), value.encode() + b'\xff', bytearray(value.encode())])


def scalar_value(rng):
    return rng.choice([
        lambda: number(rng), lambda: written(rng, number_text(rng)),
        lambda: written(rng, rng.choice(['true', 'TRUE', 'oFF', 'y', 'N', 'yes ', '1', '0', 'İ', 'ſ', 'aΣ', 'ß', '\ud800'.encode('utf-8', 'replace').decode()])),
        lambda: rng.choice([None, '\ud800', 'a\udfff', Text('\ud800'), [], {}, (), object, b'', '', 'x', 'é', 'K'])])()


def scalar_schema(rng):
    def limit():
        return rng.choice([rng.randint(-3, 3), rng.choice([.5, 1.5, 1e-9, 1e6, 1e10, float('inf'), float('nan')])])

    def whole():
        return rng.choice([rng.randint(-3, 3), 2 ** 63, '2'])

    return rng.choice([
        lambda: cs.int_schema(**options(rng, strict=[True, False], multiple_of=[1, 2, 3, 10**20], gt=[whole()], ge=[whole()], lt=[whole()], le=[whole()])),
        lambda: cs.float_schema(**options(rng, strict=[True], multiple_of=[.1, 1.0, 1e-4, 1e-9, .5, 3, 1e10], gt=[limit()], ge=[limit()], lt=[limit()],
                                          le=[limit()], allow_inf_nan=[True, False])),
        lambda: cs.bool_schema(**options(rng, strict=[True, False])),
        lambda: cs.str_schema(**options(rng, strict=[True], min_length=[0, 1, 3], max_length=[0, 2, 4], strip_whitespace=[True], to_lower=[True],
                                        to_upper=[True], ascii_only=[True], pattern=['^[a-z ]+$', r'^\w', '1'])),
    ])()


def json_of(value):
    try:
        return json.dumps(value)
    except (TypeError, ValueError):
        return None


def validated(rng, schema, value, config=None):
    """Validates a value, also as JSON or as the key of a JSON object."""
    strict, text = rng.choice([None, None, True, False]), json_of(value)
    shown = f'{schema} {config} strict={strict} {value!r:.90}'
    way = rng.choice(['python', 'python', 'json', 'key']) if text else 'python'
    if way == 'key' and isinstance(value, (str, int, float)):
        text = json.dumps({value if isinstance(value, str) else text: 1})
        return f'key {shown}', lambda: SchemaValidator(cs.dict_schema(schema), config).validate_json(text, strict=strict)
    if way == 'json':
        return f'json {shown}', lambda: SchemaValidator(schema, config).validate_json(text, strict=strict)
    return shown, lambda: SchemaValidator(schema, config).validate_python(value, strict=strict)


def scalars(rng):
    schema = scalar_schema(rng)
    if chance(rng, .2):
        schema = cs.union_schema([schema, scalar_schema(rng)])
    config = options(rng, strict=[True], str_strip_whitespace=[True], str_max_length=[1, 2], allow_inf_nan=[False], ascii_only=[True]) if chance(rng, .2) else None
    return validated(rng, schema, scalar_value(rng), config)


def lookups(rng):
    """Literals, enums and tags: values that are equal but not of one type, and that have no hash."""
    pool = [0, 1, 2, -1, True, False, None, 'x', 'y', '1', 'true', 1.0, 1.5, 2**63, -2**63, 2**70, b'x', (1,), [1], {'a': 1}, Letter.X, Word.X,
            One.ONE, Text('x'), Whole(2), '\ud800', float('nan'), Broken]
    expected, value = some(rng, pool, 1, 5), rng.choice([*pool, 1.0, '2', '5', b'5', 5, ' 1', 'é', decimal.Decimal(1)])
    if chance(rng, .4):
        return validated(rng, cs.literal_schema(expected), value)
    if chance(rng, .5):
        fits = {'int': int, 'str': str, 'float': float, None: object}
        kind = rng.choice([*fits])
        members = {f'M{index}': item for index, item in enumerate(expected) if isinstance(item, fits[kind])} or {'M': fits[kind]() if kind else None}
        cls = enum.Enum('Drawn', members, type=fits[kind] if kind in ('int', 'str') and chance(rng, .3) else None)
        if chance(rng, .4):
            cls._missing_ = classmethod(rng.choice([lambda cls, value: None, lambda cls, value: [*cls][0], lambda cls, value: 5]))
        schema = cs.enum_schema(cls, list(cls), sub_type=kind, **options(rng, strict=[True, False]))
        return validated(rng, schema, rng.choice([value, [*cls][0]]), rng.choice([None, {'use_enum_values': True}, {'strict': True}]))
    item = cs.typed_dict_schema({'tag': cs.typed_dict_field(cs.any_schema())}, **options(rng, extra_behavior=['forbid']))
    choices = {tag: item for tag in expected if type(tag).__hash__ and tag is not Broken}
    error = rng.choice([{}, {}, {'custom_error_type': 'mine', 'custom_error_message': 'no {x}', 'custom_error_context': {'x': 1}}, {'custom_error_type': 'missing'}])
    schema = cs.tagged_union_schema(choices, rng.choice(['tag', [['up', 'tag'], ['tag']], tag_of]), **error, **options(rng, from_attributes=[False, True]))
    source = rng.choice([{'tag': value}, {'up': {'tag': value}, 'tag': 0}, {'up': 'tag', 'tag': value}, {'tag': value, 'b': 1}, Record({'tag': value}), {}, 5, None])
    return validated(rng, rng.choice([schema, schema, cs.union_schema([schema, cs.none_schema()])]), source)


def tag_of(value):
    return value['tag'] if isinstance(value, dict) else getattr(value, 'tag', None)


# iterators

class Source:
    """An iterator that counts how often it is read, and that may fail."""

    def __init__(self, items, fails_at, error):
        self.items, self.fails_at, self.error, self.reads = items, fails_at, error, 0

    def __iter__(self):
        return self

    def __next__(self):
        self.reads += 1
        if self.reads - 1 == self.fails_at:
            raise self.error
        if self.reads > len(self.items):
            raise StopIteration
        return self.items[self.reads - 1]

    def __repr__(self):
        return f'Source({self.items}, {self.fails_at}, {self.reads})'


class Speechless(Exception):
    def __str__(self):
        raise ValueError('no text')


class Mute(ValueError):
    __str__ = Speechless.__str__


class Shelf(collections.abc.Mapping):
    """A mapping whose entries may be broken."""

    def __init__(self, entries, broken=None):
        self.entries, self.broken = entries, broken

    def __getitem__(self, key):
        return self.entries[key]

    def __iter__(self):
        return iter(self.entries)

    def __len__(self):
        return len(self.entries)

    def items(self):
        if isinstance(self.broken, Exception):
            raise self.broken
        return super().items() if self.broken is None else self.broken

    def __repr__(self):
        return f'Shelf({self.entries})'


class Queue(list):
    def __iter__(self):
        return iter(['other'])


def source(rng):
    items = [rng.choice([1, 2, 1, 'x', None, '3', [1]]) for _ in range(rng.randint(0, 5))]
    error = rng.choice([RuntimeError('stopped'), ValueError(), KeyError('k'), Speechless(), StopAsyncIteration('s')])
    return Source(items, rng.choice([None, None, *range(len(items) + 2)]), error)


def container_schema(rng):
    item = rng.choice([
        cs.any_schema(), cs.int_schema(), cs.with_default_schema(cs.int_schema(), on_error='omit'), cs.with_default_schema(cs.int_schema(), default=7),
        cs.with_default_schema(cs.int_schema(), default='x', validate_default=True), cs.nullable_schema(cs.int_schema())])
    limits = options(rng, min_length=[0, 1, 3], max_length=[0, 1, 2, 4], fail_fast=[True], strict=[False])
    return rng.choice([
        lambda: cs.list_schema(item, **limits), lambda: cs.list_schema(**limits), lambda: cs.set_schema(item, **limits),
        lambda: cs.frozenset_schema(item, **limits), lambda: cs.dict_schema(item, item, **limits),
        lambda: cs.tuple_schema([rng.choice([item, cs.int_schema(), cs.any_schema()]) for _ in range(rng.randint(0, 3))], **limits),
        lambda: variadic(rng, [rng.choice([item, cs.int_schema(), cs.any_schema()]) for _ in range(rng.randint(1, 4))], limits)])()


def variadic(rng, items, limits):
    return cs.tuple_schema(items, variadic_item_index=rng.randrange(len(items)), **limits)


def iterators(rng):
    schema = container_schema(rng)
    if chance(rng, .2):
        schema = cs.union_schema([schema, container_schema(rng)], mode=rng.choice(['smart', 'left_to_right']))
    if chance(rng, .3):
        entries = {rng.choice([1, 2, 'x', None, (1,)]): rng.choice([1, 'x']) for _ in range(3)}
        broken = rng.choice([None, [(1, 2), 3], [(1, 2, 3)], [[1, 2]], RuntimeError('closed'), 5, [(1, 2), (1, 'x'), (2, 2)]])
        value = rng.choice([Shelf(entries, broken), Queue([1, 'x']), collections.deque([1, 2, 'x']), entries.values(), types.MappingProxyType(entries),
                            collections.OrderedDict(entries), 'ab', b'ab', range(2), {1: 2}.items(), int, list[int], Text('ab')])
        return f'{schema} {value!r}', lambda: SchemaValidator(schema).validate_python(value)
    value = source(rng)

    def run():
        try:
            return SchemaValidator(schema).validate_python(value), value.reads
        except NotImplementedError:  # a refusal
            raise
        except Exception as exc:
            return type(exc).__name__, str(exc), value.reads

    return f'{schema} {value!r}', run


# schemas that are wrong

SCHEMAS = {
    'any': {}, 'none': {}, 'bool': {'strict': True}, 'int': {'strict': False, 'multiple_of': 2, 'ge': 1, 'gt': 0, 'le': 5, 'lt': 6},
    'float': {'allow_inf_nan': False, 'multiple_of': .5, 'gt': 0.0, 'ge': .5, 'lt': 5.5, 'le': 5.0},
    'str': {'pattern': 'a', 'max_length': 5, 'min_length': 1, 'strip_whitespace': True, 'to_lower': True, 'to_upper': False, 'regex_engine': 'rust-regex',
            'ascii_only': True, 'strict': False},
    'literal': {'expected': ['a', 1]}, 'enum': {'cls': Letter, 'members': list(Letter), 'sub_type': 'str', 'cls_repr': 'L', 'strict': False},
    'is-instance': {'cls': int, 'cls_repr': 'I'}, 'list': {'items_schema': {'type': 'int'}, 'min_length': 1, 'max_length': 2, 'fail_fast': True, 'strict': False},
    'set': {'items_schema': {'type': 'int'}, 'min_length': 1, 'max_length': 2, 'fail_fast': True}, 'frozenset': {'items_schema': {'type': 'int'}, 'max_length': 2},
    'tuple': {'items_schema': [{'type': 'int'}], 'variadic_item_index': 0, 'min_length': 1, 'max_length': 2, 'fail_fast': True},
    'dict': {'keys_schema': {'type': 'str'}, 'values_schema': {'type': 'int'}, 'min_length': 1, 'max_length': 2, 'fail_fast': True},
    'default': {'schema': {'type': 'int'}, 'default': 1, 'on_error': 'default', 'validate_default': True, 'default_factory': dict, 'default_factory_takes_data': False},
    'nullable': {'schema': {'type': 'int'}},
    'union': {'choices': [{'type': 'int'}, ({'type': 'str'}, 'label')], 'mode': 'smart', 'auto_collapse': False, 'custom_error_type': 'mine',
              'custom_error_message': 'm', 'custom_error_context': {'a': 1}},
    'tagged-union': {'choices': {'a': {'type': 'int'}, 1: {'type': 'str'}}, 'discriminator': 'a', 'from_attributes': True, 'custom_error_type': 'missing'},
    'chain': {'steps': [{'type': 'int'}, {'type': 'any'}]}, 'lax-or-strict': {'lax_schema': {'type': 'int'}, 'strict_schema': {'type': 'any'}, 'strict': False},
    'json-or-python': {'json_schema': {'type': 'int'}, 'python_schema': {'type': 'any'}},
    'typed-dict': {'fields': {'a': {'type': 'typed-dict-field', 'schema': {'type': 'int'}, 'required': True, 'validation_alias': 'b'}}, 'extra_behavior': 'allow',
                   'extras_schema': {'type': 'int'}, 'total': True, 'strict': False, 'cls_name': 'T', 'cls': Record, 'config': {'strict': True}},
    'model-fields': {'fields': {'a': {'type': 'model-field', 'schema': {'type': 'int'}, 'validation_alias': [['b', 0]], 'frozen': True}}, 'model_name': 'M',
                     'extra_behavior': 'allow', 'extras_schema': {'type': 'int'}, 'from_attributes': True, 'strict': False},
    'model': {'cls': Record, 'schema': {'type': 'model-fields', 'fields': {}}, 'revalidate_instances': 'always', 'root_model': False, 'custom_init': False,
              'post_init': None, 'frozen': False, 'config': {}, 'generic_origin': Record},
    'dataclass-args': {'dataclass_name': 'D', 'fields': [{'type': 'dataclass-field', 'name': 'a', 'schema': {'type': 'int'}, 'kw_only': False, 'init': True,
                                                          'init_only': False, 'validation_alias': [['b'], ['c']], 'frozen': False}], 'collect_init_only': True, 'extra_behavior': 'allow'},
    'dataclass': {'cls': Record, 'cls_name': 'D', 'schema': {'type': 'dataclass-args', 'dataclass_name': 'D', 'fields': []}, 'fields': ['a'], 'post_init': False,
                  'slots': False, 'frozen': False, 'strict': False, 'revalidate_instances': 'never', 'config': {}},
    'function-plain': {'function': {'type': 'no-info', 'function': repr}}, 'function-before': {'function': {'type': 'no-info', 'function': repr}, 'schema': {'type': 'any'}},
    'function-after': {'function': {'type': 'with-info', 'function': max, 'field_name': 'f'}, 'schema': {'type': 'any'}},
    'function-wrap': {'function': {'type': 'no-info', 'function': max}, 'schema': {'type': 'any'}},
    'definitions': {'schema': {'type': 'definition-ref', 'schema_ref': 'r'}, 'definitions': [{'type': 'int', 'ref': 'r'}]}, 'definition-ref': {'schema_ref': 'r'},
    'url': {'allowed_schemes': ['http'], 'max_length': 30, 'preserve_empty_path': True, 'strict': False},
    'nope': {}, 'date': {}, 'model-field': {'schema': {'type': 'int'}},
}
WRONG = [None, 0, -1, 1, 5, 1.5, 0.0, '', 'x', '5', True, False, [], {}, (), [1], ['a'], {'a': 1}, int, len, float('nan'), float('inf'), 2**63, 2**70, b'a', '\ud800', '[',
         {'type': 'int'}, {'type': 'x'}, {'type': 5}, [{'type': 'int'}], [[]], [['a', 1.5]], {'type': 'default', 'schema': {'type': 'int'}, 'on_error': 'omit'},
         {'type': 'default', 'schema': {'type': 'int'}, 'default': 'x'}]


CONFIG = ['strict', 'title', 'extra_fields_behavior', 'loc_by_alias', 'str_max_length', 'hide_input_in_errors', 'cache_strings', 'validate_default', 'from_attributes',
          'regex_engine', 'allow_inf_nan', 'validate_by_name', 'validate_by_alias', 'revalidate_instances', 'str_strip_whitespace', 'str_to_lower', 'str_min_length',
          'coerce_numbers_to_str', 'use_enum_values', 'val_json_bytes', 'nope']


def spoiled(rng, value, depth=0):
    """The same schema with one part missing or replaced."""
    if isinstance(value, (dict, list)) and value and chance(rng, .8 if depth < 4 else 0):
        value = value.copy()
        key = rng.choice([*value]) if isinstance(value, dict) else rng.randrange(len(value))
        if chance(rng, .2):
            del value[key]
        else:
            value[key] = spoiled(rng, value[key], depth + 1)
        return value
    return rng.choice(WRONG)


def every_spoiled(value, wrong):
    """The schema with each of its parts missing, with each wrong value in place of each part, and with each text of another type."""
    if isinstance(value, (dict, list)):
        for key in list(value) if isinstance(value, dict) else range(len(value)):
            less, rest = value.copy(), value[key]
            del less[key]
            yield less
            for part in [*wrong, *([Text(rest)] if isinstance(rest, str) else ()), *every_spoiled(rest, wrong)]:
                more = value.copy()
                more[key] = part
                yield more
            if isinstance(key, str):
                yield {Text(name) if name == key else name: part for name, part in value.items()}


def every_wrong_schema():
    """Each case with one wrong part, for the validators and for the serializers."""
    for kind, parts in SCHEMAS.items():
        for schema in every_spoiled({'type': kind, **parts}, WRONG):
            yield f'validator {schema}', lambda: SchemaValidator(schema).validate_python({'a': 1}), lacking(schema, ways=('validation',))
    for kind, parts in pydantic_written.SCHEMAS.items():
        for schema in every_spoiled({'type': kind, **parts}, pydantic_written.WRONG):
            yield f'serializer {ascii(schema)}', lambda: SchemaSerializer(schema).to_json({'a': 1}), lacking(schema, ways=('serialization',))
    for parts in pydantic_written.SERIALIZATIONS:
        for part in every_spoiled(parts, pydantic_written.WRONG):
            schema = {'type': 'any', 'serialization': part}
            yield f'serialization {ascii(schema)}', lambda: SchemaSerializer(schema).to_json({'a': 1}), lacking(schema, ways=('serialization',))


def every_wrong_setting():
    """Each setting of a configuration and each argument of a serializer with each wrong value."""
    fields = {'a': cs.typed_dict_field(cs.str_schema(pattern='a')), 'b': cs.typed_dict_field(cs.with_default_schema(cs.float_schema(), default=1), required=False)}
    typed = cs.typed_dict_schema(fields)
    configured = [(cs.str_schema(), 'ab '), (cs.str_schema(pattern='a'), 'b'), (cs.float_schema(), float('inf')), (cs.with_default_schema(cs.int_schema(), default='x'), PydanticUndefined),
                  (cs.enum_schema(Letter, list(Letter)), 5), (typed, {'a': 'ab ', 'c': 1}), (cs.tagged_union_schema({'x': typed}, 'tag'), 1), (cs.url_schema(), 'http://a.test'),
                  (cs.model_schema(Record, cs.model_fields_schema({'a': cs.model_field(cs.str_schema())})), Record({'a': 'b'})),
                  (cs.dataclass_schema(One, cs.dataclass_args_schema('D', [cs.dataclass_field('a', cs.str_schema())]), ['a']), {'a': 1})]
    for key in [*CONFIG, 'validation_error_cause', 'ser_json_bytes', 'val_temporal_unit', 'polymorphic_serialization', 'frozen', 'extra_behavior']:
        for value in [*WRONG, 'utf8', 'infer', Text('utf8')]:
            for schema, given in configured:
                yield f'config {key} {value!r} {schema["type"]}', lambda: SchemaValidator(schema, {key: value}).validate_python(given), lacking(schema, {key: value}, ('validation',))
    for key in pydantic_written.CONFIGURED:
        for value in pydantic_written.WRONG:
            yield (f'serializer config {key} {ascii(value)}', lambda: SchemaSerializer(cs.any_schema(), {key: value}).to_json({'a': float('inf')}),
                   lacking({}, {key: value}, ('serialization',)))
    for key in pydantic_written.FLAGS:
        for value in pydantic_written.WRONG:
            for way in ('to_json', 'to_python', 'function'):
                yield (f'{way} {key} {ascii(value)}', lambda: pydantic_written.called(way, cs.dict_schema(), None, {'a': float('inf')}, {key: value}),
                       pydantic_written.lacking_flags({key: value}))


def drawn_schema(rng):
    kind = rng.choice([*SCHEMAS])
    parts = SCHEMAS[kind]
    required = {'expected', 'cls', 'members', 'items_schema', 'schema', 'choices', 'discriminator', 'steps', 'lax_schema', 'strict_schema', 'json_schema', 'python_schema',
                'fields', 'function', 'schema_ref', 'definitions', 'dataclass_name'}
    return {'type': kind, **{key: value for key, value in parts.items() if key in required or chance(rng, .4)}}


def wrong_schemas(rng):
    schema = drawn_schema(rng)
    wrong = chance(rng, .8)
    schema = spoiled(rng, schema) if wrong else schema
    config = None if wrong else rng.choice([None, {rng.choice(CONFIG): rng.choice(WRONG)}])
    value = rng.choice([1, 'a', '7', None, {'a': 1}, {'b': [2]}, [1], [1, 2, 3], {'a': 1, 'z': 'q'}, 'http://a.test'])

    def run():
        validator = SchemaValidator(schema, config)
        title = validator.title
        try:
            return title, validator.validate_python(value)
        except SchemaError as exc:
            return title, 'SchemaError', str(exc)

    return f'{schema} {config} {value!r}', run, lacking(schema, config, ('validation',))


# JSON

def json_text(rng):
    def nested(depth, inside):
        opened = [rng.choice(['[', '{"a":', '[1,', '{"b":2,"a":', '[[],']) for _ in range(depth)]
        return ''.join(opened) + inside + ''.join(']' if part[0] == '[' else '}' for part in reversed(opened))

    if chance(rng, .3):
        return nested(rng.choice([199, 200, 201, 202]), rng.choice(['1', '[]', '{}', '"]"', '[1]', ' ', '"[[{{"', 'x', '{"a":[]}', '']))
    if chance(rng, .4):
        digits = rng.choice('01') + rng.choice('09') * rng.choice([4298, 4299, 4300, 5000])
        text = rng.choice(['', '-', '"', '1.', '"\\']) + digits + rng.choice(['', '.5', 'e1', '"', 'x', '.', 'E'])
        return rng.choice(['%s', '[%s]', '{"a":%s}', '[1, "b", %s', ' %s ']) % text
    return ''.join(rng.choice(['{', '}', '[', ']', ':', ',', '"', '"a"', '1', '0', '.', 'e', '-', ' ', '\n', 'true', 'null', '\\', 'u', 'NaN', '-Infinity', '\\ud83d', '\\ude00',
                               'é', '\x01', '{"a":1,', '[1,']) for _ in range(rng.randint(1, 9)))


def json_texts(rng):
    text = json_text(rng)
    text = rng.choice([text, text, text.encode(), text.encode() + b'\xff', bytearray(text.encode()), b'\xef\xbb\xbf' + text.encode(), 'a\ud800' + text])
    shown = f'{len(text)} {text!r:.80} {text!r:.80}' if len(text) < 300 else f'{len(text)} {text[:60]!r} {text[-60:]!r}'
    if chance(rng, .5):
        flags = options(rng, allow_inf_nan=[True, False, 1], cache_strings=['all', 'keys', 'none', True, False, 'some', None], allow_partial=[False, 'off', 'on', True, 'x', 1])
        return f'from_json {flags} {shown}', lambda: from_json(text, **flags), [f'allow_partial={mode!r}' for mode in ('on', True) if flags.get('allow_partial') is mode]
    schema = rng.choice([cs.any_schema(), cs.int_schema(), cs.float_schema(), cs.str_schema(), cs.list_schema(cs.any_schema()), cs.dict_schema()])
    return f'validate_json {schema} {shown}', lambda: SchemaValidator(schema).validate_json(text)


# functions, defaults and references

def shown_info(value, info):
    return info.mode, info.field_name, info.context, info.config, None if info.data is None else dict(info.data), value


def raising(error):
    def fail(value, *_):
        if value in ('x', 3, None):
            raise error
        return value

    return fail


def outer_place(value, handler):
    return handler(value, 'place')


def twice(value, handler):
    return [handler(value), handler([value])]


def told(value, handler):
    try:
        return handler(value)
    except ValidationError as exc:
        return exc.title, exc.errors(include_url=False)


def replaced(value, handler):
    try:
        return handler(value)
    except ValidationError as exc:
        raise ValueError(f'{exc.error_count()} errors') from exc


ERRORS = [ValueError('no'), ValueError(), AssertionError('never'), KeyError('k'), TypeError('t'), Speechless(), Mute(), ValueError('\ud800'), PydanticOmit(), PydanticUseDefault(),
          PydanticCustomError('mine', 'not {x}', {'x': 1.0}), PydanticKnownError('greater_than', {'gt': 1e20}), PydanticKnownError('missing', {}), UnicodeError('u')]


def factory_of(data):
    return repr(data)


def broken_factory():
    raise ValueError('no default')


def composed_schema(rng, depth, refs):
    if depth <= 0:
        return rng.choice([
            cs.int_schema(), cs.str_schema(), cs.any_schema(), cs.none_schema(), cs.bool_schema(), cs.int_schema(strict=True), cs.float_schema(), cs.literal_schema(['x', 3]),
            cs.no_info_plain_validator_function(rng.choice([str, raising(rng.choice(ERRORS))])), cs.with_info_plain_validator_function(shown_info),
            *[cs.definition_reference_schema(ref) for ref in refs]])

    def inner():
        return composed_schema(rng, depth - 1, refs)

    def default():
        given = rng.choice([{}, {'default': rng.choice([1, 'x', None, [1], {'a': []}])}, {'default_factory': rng.choice([list, broken_factory])},
                            {'default_factory': factory_of, 'default_factory_takes_data': True}])
        return cs.with_default_schema(inner(), **given, **options(rng, validate_default=[True, False], on_error=['raise', 'omit', 'default'] if given else ['raise', 'omit']))

    def function():
        function = raising(rng.choice(ERRORS))
        return rng.choice([
            lambda: cs.no_info_before_validator_function(function, inner()), lambda: cs.no_info_after_validator_function(function, inner()),
            lambda: cs.with_info_after_validator_function(shown_info, inner(), field_name=rng.choice([None, 'given'])),
            lambda: cs.with_info_before_validator_function(shown_info, inner()),
            lambda: cs.no_info_wrap_validator_function(rng.choice([outer_place, twice, told, replaced]), inner())])()

    def fields():
        return cs.typed_dict_schema({name: cs.typed_dict_field(schema, **({} if 'default' in schema or schema.get('on_error') == 'omit' else options(rng, required=[True, False])))
                                     for name in some(rng, ['a', 'b', 'c'], 1, 3) for schema in [inner()]}, **options(rng, total=[False], extra_behavior=['allow', 'forbid']))

    def union():
        error = rng.choice([{}, {}, {'custom_error_type': 'mine', 'custom_error_message': 'none {x}', 'custom_error_context': {'x': 'y'}}, {'custom_error_type': 'missing'}])
        return cs.union_schema([rng.choice([inner(), (inner(), rng.choice(['label', 5, '\ud800']))]) for _ in range(rng.randint(1, 3))], **error,
                               **options(rng, mode=['left_to_right'], auto_collapse=[False, True]))

    return rng.choice([
        lambda: cs.chain_schema([inner() for _ in range(rng.randint(1, 3))]), default, default, function, function, fields, fields, union, lambda: cs.nullable_schema(inner()),
        lambda: cs.list_schema(inner()), lambda: cs.dict_schema(cs.str_schema(), inner()), lambda: cs.lax_or_strict_schema(inner(), inner()),
        lambda: cs.tuple_schema([inner(), inner()], **options(rng, variadic_item_index=[0, 1])),
        lambda: cs.json_or_python_schema(inner(), inner())])()


def composed_value(rng, depth):
    if depth <= 0 or chance(rng, .3):
        return rng.choice(['x', 3, None, 1, '3', 1.5, True, 'y', [], {}])
    return rng.choice([lambda: [composed_value(rng, depth - 1) for _ in range(rng.randint(0, 3))],
                       lambda: {rng.choice(['a', 'b', 'c', 'd']): composed_value(rng, depth - 1) for _ in range(rng.randint(0, 3))}])()


def composed(rng):
    """Functions, defaults, chains and references, through each method of a validator."""
    refs = some(rng, ['r', 's', 'lost'], 0, 2) if chance(rng, .4) else []
    schema = composed_schema(rng, rng.randint(1, 3), refs)
    if refs:
        definitions = [{'type': 'definition-ref', 'schema_ref': 'r', 'ref': 'r'}]
        while is_endless(definitions, "'type': 'function-" in str(definitions)):  # a function can put its value into a larger one
            definitions = [{**composed_schema(rng, rng.randint(0, 2), refs), 'ref': ref} for ref in refs if ref != 'lost' or chance(rng, .5)]
        schema = cs.definitions_schema(schema, definitions)
    config = rng.choice([None, None, {}, {'title': 'T'}, {'validate_default': True}, {'hide_input_in_errors': True}, {'strict': True}])
    value, loops = composed_value(rng, 3), chance(rng, .1)
    if loops and isinstance(value, (list, dict)):
        value.append(value) if isinstance(value, list) else value.update(a=value)
    arguments = options(rng, strict=[True, False], context=[{'c': 1}, 5]) if chance(rng, .4) else {}
    text = None if loops else json.dumps(value)
    way = rng.choice(['python', 'python', 'isinstance', 'json', 'default'])

    def run():
        validator = SchemaValidator(schema, config)
        if way == 'default':
            return validator.title, validator.get_default_value(**arguments)
        if way == 'json' and text:
            return validator.title, validator.validate_json(text, **arguments)
        return validator.title, (validator.isinstance_python if way == 'isinstance' else validator.validate_python)(value, **arguments)

    return f'{way} {schema} {config} {arguments} {value}', run


# models and dataclasses

class Guarded:
    """An object with attributes that cannot be read."""
    a = 1

    @property
    def b(self):
        raise ValueError('closed')

    @property
    def c(self):
        raise AttributeError('gone')

    d = {'e': [1, {'f': 'deep'}]}

    def __repr__(self):
        return 'Guarded()'


class Base:
    __slots__ = '__dict__', '__pydantic_fields_set__', '__pydantic_extra__', '__pydantic_private__'

    def after(self, *context):
        self.__dict__['after'] = context
        if self.__dict__.get('a') == 'x':
            raise ValueError('after')

    def __repr__(self):
        return (f'{type(self).__name__}({self.__dict__}, {getattr(self, "__pydantic_fields_set__", 0) and sorted(self.__pydantic_fields_set__)}, '
                f'{getattr(self, "__pydantic_extra__", 0)}, {getattr(self, "__pydantic_private__", 0)})')


ALIASES = ['z', 'a', ['d', 'e', 0], ['d', 'e', -1, 'f'], ['d', 0], [['z'], ['a', 0], ['b']], [['b', 'c'], ['c']], ['l', 1], ['n', 5]]
FLAGS = {'from_attributes': [True, True, False], 'validate_by_name': [True, False], 'validate_by_alias': [True, False], 'loc_by_alias': [False], 'strict': [True],
         'extra_fields_behavior': ['allow', 'forbid'], 'revalidate_instances': ['always', 'subclass-instances']}


def class_field(rng, kind, name):
    schema = rng.choice([cs.any_schema(), cs.int_schema(), cs.str_schema(), cs.with_info_plain_validator_function(shown_info), cs.nullable_schema(cs.int_schema()),
                         cs.no_info_plain_validator_function(raising(rng.choice(ERRORS)))])
    if chance(rng, .4):
        schema = cs.with_default_schema(schema, **rng.choice([{'default': 'd'}, {'default': 3}, {'default_factory': factory_of, 'default_factory_takes_data': True}]),
                                        **options(rng, validate_default=[True], on_error=['default']))
    out = {'type': kind, 'schema': schema, **options(rng, validation_alias=ALIASES)}
    if kind == 'dataclass-field':
        out |= {'name': name, **options(rng, kw_only=[False, False, True], init=[False], init_only=[True])}
    return out


def classes(rng):
    """Models, typed dicts and dataclasses: where a field comes from, extra values, instances and hooks."""
    names, flags = some(rng, ['a', 'b', 'c'], 0, 3), {'extra_behavior': 'allow'} if chance(rng, .2) else options(rng, extra_behavior=['forbid', 'ignore'])
    if flags.get('extra_behavior') == 'allow' and chance(rng, .5):
        flags['extras_schema'] = cs.int_schema()
    config = options(rng, **FLAGS) if chance(rng, .6) else None
    kind = rng.choice(['typed-dict', 'model', 'model', 'model', 'dataclass', 'dataclass', 'root'])
    instance, cls = None, type(rng.choice(['Drawn', 'Other']), (Base,), {'__slots__': ()})
    child = type('Child', (cls,), {'__slots__': ()})
    made = object.__new__(rng.choice([cls, child]))
    made.__dict__.update(rng.choice([{'a': 1}, {'a': '7', 'b': 'x'}, {}]))
    made.__pydantic_fields_set__, made.__pydantic_extra__, made.__pydantic_private__ = {'a'}, rng.choice([None, {'z': 1}, {'a': 2}]), None
    if kind == 'typed-dict':
        schema = cs.typed_dict_schema({name: class_field(rng, 'typed-dict-field', name) for name in names}, config=config, **options(rng, total=[False]), **flags)
    elif kind == 'dataclass':
        fields = sorted((class_field(rng, 'dataclass-field', name) for name in names), key=lambda field: field.get('kw_only', True))
        for field in fields:
            if field['schema'].get('on_error') == 'omit':
                del field['schema']['on_error']
        cls = dataclasses.make_dataclass('Data', [(name, object, None) for name in names], namespace={'__post_init__': Base.after}, repr=False)
        cls.__repr__ = lambda self: f'Data({self.__dict__})'
        made = object.__new__(cls)
        made.__dict__.update({name: rng.choice([1, '7', 'x']) for name in names})
        flags.pop('extras_schema', None)
        schema = cs.dataclass_schema(cls, cs.dataclass_args_schema('Data', fields, **options(rng, collect_init_only=[True]), **flags), names, config=config,
                                     **options(rng, post_init=[True], strict=[True], revalidate_instances=['always']))
        if any(field.get('init_only') for field in fields) and not schema['schema'].get('collect_init_only'):
            schema['schema']['collect_init_only'] = True
    else:
        inner = (class_field(rng, 'model-field', 'root')['schema'] if kind == 'root' else
                 cs.model_fields_schema({name: class_field(rng, 'model-field', name) for name in names}, model_name='Named', **options(rng, from_attributes=[True, False]), **flags))
        if kind == 'root':
            made.root = '7'
        if chance(rng, .15):
            inner = cs.no_info_before_validator_function(raising(rng.choice(ERRORS)), inner)
        schema = cs.model_schema(cls, inner, config=config, root_model=kind == 'root',
                                 **options(rng, post_init=['after'], revalidate_instances=['always', 'subclass-instances', 'never'], generic_origin=[Base]))
    named = {rng.choice(['a', 'b', 'c', 'z', 'n', 'x', 'a']): rng.choice([1, '7', 'x', None, [3, 4], {'c': 3}]) for _ in range(rng.randint(0, 4))}
    if chance(rng, .3):
        named |= rng.choice([{'d': {'e': [1, {'f': 2}]}}, {'l': [1, 2]}, {1: 2}, {'\ud800': 1}, {None: 1}, {'d': 'text'}])
    value = rng.choice([lambda: named, lambda: named, lambda: made, lambda: Record(named), Guarded, lambda: (Record({'a': 5}), named), lambda: Shelf(named),
                        lambda: ArgsKwargs(tuple(rng.choice([1, 'x', '7']) for _ in range(rng.randint(0, 4))), named), lambda: 5,
                        lambda: collections.OrderedDict(named), lambda: 'x', lambda: object, lambda: [('a', 1)]])()
    arguments = options(rng, strict=[True, False], extra=['allow', 'forbid', 'ignore'], from_attributes=[True, False], by_alias=[True, False], by_name=[True, False],
                        context=[1]) if chance(rng, .5) else {}
    if kind != 'typed-dict' and chance(rng, .2):
        instance = arguments['self_instance'] = object.__new__(cls)
    text = json_of(value) if chance(rng, .4) else None
    if text and chance(rng, .3):
        text = '{"a": 5, ' + (text[1:] if len(text) > 2 and text[0] == '{' else '"a": "x", "z": 1}')

    def run():
        validator = SchemaValidator(schema)
        if text:
            arguments.pop('from_attributes', None)
            out = validator.validate_json(text, **arguments)
        else:
            out = validator.validate_python(value, **arguments)
        return validator.title, out, out is instance, out is made, made if out is not made else None

    return f'{schema} {arguments} {text or value!r}', run


# URLs

FOREIGN = ['xn--mnchen-3ya.de', 'www.XN--a', 'xn--', 'münchen.de', '３']  # hosts that need the rules for international names


def urls(rng):
    scheme = rng.choice(['http', 'http', 'https', 'HTTPS', 'ws', 'ftp', 'foo', 'mailto', 'a+b', 'data', 'file', '1a', ''])
    host = rng.choice([
        *FOREIGN, 'example.com', 'EXAMPLE.com.', 'a_b.c', '1.2.3.4', '0x1234', '192.00.2.1', '1.2.3', '256', '1.2.3.256', '0x', '0x.', '08', '1.0x7f.1', '4294967296', '1..2', 'a.1', 'a.0x', '.',
        '..', 'a..b', 'a%20b', '%41b', 'a%2eb', '%zz', 'a b', '[::1]', '[1::2', 'a]b', '', 'localhost', "a'b", 'a{b', 'a|b', 'a<b',
        '\x7f', '%31', 'a!b', '1.2.3.4.5', '00000000000000000001', '0x00000000000000001'])
    user = rng.choice(['', '', '', 'u@', 'u:p@', ':p@', 'u:@', ':@', '@', 'a@b@', 'a:b:c@', 'ü :/@', 'a%zz:;=@'])
    port = rng.choice(['', '', '', ':', ':80', ':443', ':0', ':65535', ':65536', ':080', ':x', ':8\\', ':21', ':00000000000000000001', ':8 '])
    path = rng.choice(['', '', '/', '/a/b', '/a/../b', '/../..', '/a/./b/.', '/%2e%2E/x', '/a/.%2e', '//x', '/a//../b', '/c:/../x', '/c|/..', '/a b"<>`{}', '/é/%zz', '\\x\\..\\y', '/a^|[]', 'x/y',
                       '/a\tb', '/.', '/..', '/.//a', "/'"])
    query = rng.choice(['', '', '', '?', '?a=1&b=%41+c&&d', "?q='é\"<>#", '?a b', '?%zz', '?a=b=c&=x', '?\\', '?\x01'])
    fragment = rng.choice(['', '', '', '#', '#f g', '#a#b', '#é`<', '#\x00', '#\\', '#%'])
    start = rng.choice([':', '://', '://', '://', '://', ':/', ':///', ':\\\\', ''])
    text = scheme + start + user + host + port + path + query + fragment
    text = rng.choice([text] * 8 + [f' {text}\n', f'{text}\x00', text.replace('a', 'a\t', 1)])
    flags = options(rng, strict=[True], max_length=[5, 20], preserve_empty_path=[True], allowed_schemes=[['http', 'foo']])
    given = rng.choice([text, text, text, text.encode(), Text(text)])
    lacks = ['IPv6 addresses in URLs'] if host[:1] == '[' else []

    def foreign(*names):
        return [f'the internationalized host name {name!r} in a URL' for name in names if name]

    def parts(url):
        return (str(url), repr(url), url.scheme, url.username, url.password, url.host, url.port, url.path, url.query, url.fragment, url.query_params(), url.unicode_string(),
                url.unicode_host(), url == Url(str(url)), copy.deepcopy(url), pickle.loads(pickle.dumps(url)), bool(url))

    if chance(rng, .2):
        built = {'scheme': scheme, 'host': host} | options(rng, username=['u', ''], password=['p:', ''], port=[80, 0, 65536], path=['p', '/p', ''], query=['q=1', ''], fragment=['f', ''])
        return f'Url.build {built}', lambda: parts(Url.build(**built)), lacks + foreign(host in FOREIGN and host) + ["the URL scheme 'file'"] * (scheme == 'file')
    lacks += foreign(host in FOREIGN and (f'{host}x' if path == 'x/y' and not port else host), user == 'ü :/@' and 'ü ', not user + host + port and path == '/é/%zz' and 'é')
    lacks += ["the URL scheme 'file'"] * f'{scheme}{start}{user}{host}{port}'.startswith('file:')
    if chance(rng, .15):
        given, lacks = rng.choice([' ', '', 5]), []
    if chance(rng, .4):
        chosen = {'preserve_empty_path': True} if chance(rng, .2) else {}
        return f'Url {given!r} {chosen}', lambda: parts(Url(given, **chosen)), lacks
    return f'{flags} {given!r}', lambda: parts(SchemaValidator(cs.url_schema(**flags)).validate_python(given)), lacks


# errors and small types

def errors(rng):
    kind = rng.choice(['known', 'known', 'custom', 'data', 'data', 'zone', 'unexpected', 'schema', 'arguments'])
    number = rng.choice([1, 0, -1, 1.5, 1e20, 1e-7, -0.0, 2**63, 2**70, True, None, 'x', '\ud800', [], float('nan'), float('inf'), Whole(3), Real(2.5), decimal.Decimal('1.50'), Broken(), b'1'])
    types_ = ['greater_than', 'too_long', 'too_short', 'string_too_long', 'decimal_max_digits', 'timezone_offset', 'missing', 'value_error', 'union_tag_invalid', 'mapping_type',
              'enum', 'no_such', 'custom_error', 'model_type', 'uuid_version', 'multiple_of', 'time_delta_parsing', 'json_invalid', 'list_type', 'needs_python_object']
    keys = ['gt', 'multiple_of', 'field_type', 'max_length', 'min_length', 'actual_length', 'max_digits', 'tz_expected', 'tz_actual', 'error', 'expected', 'tag', 'discriminator',
            'expected_tags', 'class_name', 'expected_version', 'method_name', 'other']
    context = {key: rng.choice([number, rng.choice([1, 2, 'x', 5.0])]) for key in keys if chance(rng, .9)} if chance(rng, .9) else rng.choice([None, {}])
    name = rng.choice(types_)
    custom = rng.choice(['mine', 'x.y']), rng.choice(['m', '{gt} {max_length}', '{other}{expected_plural}', 'é{error}']), rng.choice([context, None, {'gt': '{max_length}', 'max_length': number}])

    def seen(error):
        return repr(error), str(error), error.message(), error.type, error.message_template, error.context, error.args, vars(error)

    if kind == 'known':
        return f'{name} {context}', lambda: seen(PydanticKnownError(name, *([] if context is None else [context])))
    if kind == 'custom':
        return f'{custom}', lambda: seen(pickle.loads(pickle.dumps(PydanticCustomError(*custom))))
    if kind == 'zone':
        seconds, other = rng.choice([number, rng.uniform(-90000, 90000), rng.randint(-86401, 86401), 59.99999999]), datetime.timezone(datetime.timedelta(minutes=rng.randint(-99, 99)))
        moment = datetime.datetime(2024, 1, 2, 3, 4, 5)
        return f'TzInfo {seconds!r}', lambda: (lambda zone: (repr(zone), str(zone), zone.tzname(None), zone.utcoffset(None), zone.dst(None), moment.replace(tzinfo=zone).isoformat(),
            moment.replace(tzinfo=datetime.timezone.utc).astimezone(zone), zone == other, zone < other, zone >= TzInfo(60), zone == 5, zone != TzInfo(60),
            copy.deepcopy(zone) is zone, pickle.loads(pickle.dumps(zone)) == zone))(TzInfo(seconds))
    if kind == 'unexpected':
        values = [rng.choice([None, 'a', '', 5, 'b\n']), rng.choice([None, 'f']), rng.choice([None, 't', '']), rng.choice([None, 5, 'x' * 60, 'é' * 40, 0])][:rng.randint(0, 4)]
        return f'unexpected {values}', lambda: (lambda error: (repr(error), str(error), error.args))(PydanticSerializationUnexpectedValue(*values))
    if kind == 'schema':
        text = rng.choice(['m', 'a"b\\\n\t', '\u200bé\xa0', '\u0301x\u0301', '\x00\x1b', 5, '\ud800'])
        return f'SchemaError {text!r}', lambda: (lambda error: (repr(error), str(error), error.args, error.errors(), error.error_count()))(SchemaError(text))
    if kind == 'arguments':
        given = [rng.choice([(), (1,), [1], None]), rng.choice([None, {}, {'a': 1}, {1: 2}, 5])][:rng.randint(1, 2)]
        return f'ArgsKwargs {given}', lambda: (lambda value: (repr(value), value.args, value.kwargs, value == ArgsKwargs((1,)), value != ArgsKwargs((1,)), value == 1))(ArgsKwargs(*given))
    lines = [{'type': rng.choice([name, name, PydanticCustomError(*custom), 5])} | options(rng, ctx=[context, context, None, 5], input=[number, {'a': [float('inf')]}, object, ValueError('v'), 'x' * 70],
                                                                                             loc=[(), ('a',), [1, 'a.b', None, 1.5], 'ab', (True, -1, 2**70), ('\ud800',)]) for _ in range(rng.randint(0, 2))]
    mode, hide, title = rng.choice(['python', 'json', 'string', 'xml', 5]) if chance(rng, .4) else 'python', chance(rng, .2), rng.choice(['T', 'T', '', 5])
    flags = {key: False for key in ('include_url', 'include_context', 'include_input') if chance(rng, .3)}

    indent = rng.choice([None, None, 0, 2])

    def shown():
        error = ValidationError.from_exception_data(title, lines, mode, hide)
        try:
            text = error.json(indent=indent, **flags)
        except ValueError as exc:
            text = type(exc).__name__, str(exc)
        copied = pickle.loads(pickle.dumps(error)) if all(line['type'] != 5 and line.get('input') is not object for line in lines) and hide else None
        return repr(error), error.errors(**flags), text, error.title, error.error_count(), repr(copied)

    named = [{**line, 'type': custom if isinstance(line['type'], PydanticCustomError) else line['type']} for line in lines]
    return f'title {title!r} {named} {mode} {hide} {flags} {indent}', shown, lacking({}, {'title': title}) if title == 5 else ()


# patterns

def patterns(rng):
    """Patterns with their flags and repeated parts, on texts that are near a match."""
    plain = ['a', 'b', '1', ' ', 'é', '\\.', '.', '\\d', '\\w', '\\s', '\\S', '\\W', '\\D', '\\b', '^', '$', '[a-c]', '[^a]', '[\\w-]', '[^\\d]', '[0-9_]', '[é-ü]', '\\n', '_']
    odd = ['K', 'ſ', '\\B', '\\A', '\\z', '\\Z', '\\x41', '\\u{e9}', '\\pL', '\\p{Lu}', '[[:alpha:]]', '[a&&b]', '[]a]', '[a-', '[\\]]', '[-a]', '[a-c--b]', '\\1', '{', '\\q', '(']

    drawn = []

    def rare(part, choices, others):
        """One of the choices, or one of the others, which the pure module may refuse."""
        if chance(rng, part):
            drawn.append(rng.choice(others))
            return drawn[-1]
        return rng.choice(choices)

    def repeated():
        item = rng.choice(plain)
        if item in ('\\b', '^', '$'):
            drawn.append(item)
        return item + rare(.05, ['*', '+', '?', '{2}', '{1,2}', '*?', '+?', '??', '{2,}'], ['{,2}', '{2,1}', '++', '{', '**'])

    def part(depth):
        return rng.choice([
            lambda: rare(.06, plain, odd), lambda: rare(.06, plain, odd), repeated, lambda: 'a' if depth == 0 else
            '(' + rare(.05, ['', '?:', '?:', '?i:', '?P<n>', '?s-i:', '?m:'], ['?x: ', '?=', '?<n>', '?u:', '?']) + joined(depth - 1) + ')'])()

    def joined(depth):
        return '|'.join(''.join(part(depth) for _ in range(rng.randint(1, 3))) for _ in range(rng.choice([1, 1, 1, 2])))

    pattern = rare(.03, ['', '^', '(?i)', '(?s)', '(?m)'], ['(?x)', '(?-u)', '(?ii)', '(?i-i)']) + joined(2) + rng.choice(['', '', '$'])
    texts = [''.join(rng.choice('aabbAcéÉKkſs1_ \n.-٣\u212a') for _ in range(rng.randint(0, 6))) for _ in range(4)]

    def run():
        validator = SchemaValidator(cs.str_schema(pattern=pattern))
        return [validator.isinstance_python(text) for text in texts]

    return f'{pattern!r} {texts}', run, [f'the pattern {pattern!r}'] if drawn or pattern.count('<n>') > 1 else []


# what a caller changes later

SETTINGS = {'title': ['before', 'T'], 'str_to_lower': [True, False], 'str_strip_whitespace': [True, False], 'str_max_length': [1, 9], 'strict': [True, False],
            'loc_by_alias': [False], 'hide_input_in_errors': [True], 'allow_inf_nan': [False], 'validate_default': [True]}


def changed_settings(rng):
    """The caller changes a configuration after it has made the validator. The rules stay, and a function sees the change."""
    outer, inner = (rng.choice([None, {}, options(rng, **SETTINGS), options(rng, **SETTINGS)]) for _ in range(2))
    field = cs.with_info_after_validator_function(shown_info, rng.choice([cs.str_schema(), cs.float_schema(), cs.int_schema(), composed_schema(rng, 1, [])]))
    schema = rng.choice([
        lambda: cs.typed_dict_schema({'a': cs.typed_dict_field(field)}, config=inner), lambda: cs.dataclass_schema(
            One, cs.dataclass_args_schema('One', [cs.dataclass_field('a', field)]), ['a'], config=inner),
        lambda: cs.model_schema(type('Drawn', (Base,), {'__slots__': ()}), cs.model_fields_schema({'a': cs.model_field(field)}), config=inner)])()
    value, early = {'a': rng.choice([' AB', 'ab', 1.5, float('inf'), '3', composed_value(rng, 1)])}, chance(rng, .3)
    change = rng.choice([dict.clear, lambda settings: settings.update(title='new', str_to_lower=True, strict=True)])
    shown = f'{schema} {outer} {value!r} {early} {change.__name__}'

    def run():
        validator = SchemaValidator(schema, outer)
        if early:
            validator.title  # the pure module reads the configuration when it is needed
        for settings in (outer, inner):
            if settings is not None:
                change(settings)
        return validator.title, validator.validate_python(value), validator.validate_python(value)

    return shown, run


def emptied(part):
    for item in [*part.values()] if isinstance(part, dict) else [*part] if isinstance(part, (list, tuple)) else ():
        emptied(item)
    if isinstance(part, (dict, list)):
        part.clear()


def emptied_schemas(rng):
    """The caller empties every dict and every list of a schema after it has made a validator or a serializer."""
    if chance(rng, .5):
        schema, value = pydantic_written.serializer_schema(rng, 2), pydantic_written.value(rng, 1)
        shown, made, use = pydantic_written.safe(value), SchemaSerializer, lambda serializer: serializer.to_python(value, mode='json')
    else:
        schema, value = composed_schema(rng, 2, []), composed_value(rng, 2)
        shown, made, use = repr(value), SchemaValidator, lambda validator: (validator.title, validator.validate_python(value))
    shown = f'{made.__name__} {ascii(schema)} {shown}'

    def run():
        built = made(schema)
        emptied(schema)
        return use(built)

    return shown, run


def decimal_settings(rng):
    """The decimal context of the caller, which has no influence on the text of a float."""
    signals = [decimal.FloatOperation, decimal.Inexact, decimal.Rounded, decimal.Subnormal, decimal.Overflow, decimal.InvalidOperation, decimal.Clamped]
    context = decimal.Context(prec=rng.choice([1, 3, 28]), rounding=rng.choice([decimal.ROUND_UP, decimal.ROUND_HALF_EVEN, decimal.ROUND_DOWN]), Emin=rng.choice([0, -3, -999999]),
                              Emax=rng.choice([0, 3, 999999]), capitals=rng.choice([0, 1]), clamp=rng.choice([0, 1]), traps=some(rng, signals, 0, 3))
    exact = rng.choice([rng.uniform(-3, 3) * 10 ** rng.randint(-20, 20), (rng.getrandbits(53) | 1) * 2.0**rng.randint(-60, 20), 2.0**rng.randint(44, 56) + rng.randint(0, 64) / 8, 5e-324, 1e22,
                        1.7e308, .5, -0.0])
    text = rng.choice([decimal.Decimal('1.50'), decimal.Decimal('1E+30'), decimal.Decimal('-1e-30')])
    limited = SchemaValidator(cs.float_schema(gt=exact)), SchemaValidator(cs.float_schema(multiple_of=abs(exact) or 1.0))

    def invalid(validator):
        try:
            return validator.validate_python(-abs(exact) * 1.5)
        except ValidationError as error:
            return str(error), error.errors(), error.json()

    name, run = rng.choice([
        ('errors', lambda: [invalid(validator) for validator in limited]), ('complex', lambda: to_json([complex(1, exact), complex(exact), {complex(exact): exact}])),
        ('message', lambda: PydanticKnownError('greater_than', {'gt': exact}).message()), ('decimal', lambda: to_json([text, {text: 1}])),
        ('input', lambda: [SchemaValidator(schema).validate_python(text) for schema in (cs.float_schema(), cs.int_schema(), cs.any_schema())])])

    def within():
        with decimal.localcontext(context):
            return run()

    return f'{name} {exact!r} {text} {context}', within


# the frames of the stack

def few_frames(rng):
    """A case of another group when few frames of the stack are left. The pure module gives the whole answer or refuses."""
    name = rng.choice([name for name in GROUPS if name not in ('few frames', 'deep values')])
    shown, run, *lacks = GROUPS[name][0](rng)
    frames = rng.randint(8, 45)
    return f'{frames} {name} {shown}', lambda: with_frames(frames, run), [TOO_DEEP, *(text for texts in lacks for text in texts)]


class Linked(Base):
    __slots__ = ()


def inside(value, handler):
    return handler(value)


def deep_values(rng):
    """Values that nest deeply, through each kind of part and each method."""
    ref = cs.definition_reference_schema('part')
    links = {
        'typed-dict': (lambda: cs.typed_dict_schema({'n': cs.typed_dict_field(cs.nullable_schema(ref))}), lambda value: {'n': value}),
        'list': (lambda: cs.list_schema(cs.nullable_schema(ref)), lambda value: [value]), 'dict': (lambda: cs.dict_schema(cs.str_schema(), cs.nullable_schema(ref)), lambda value: {'k': value}),
        'model': (lambda: cs.model_schema(Linked, cs.model_fields_schema({'n': cs.model_field(cs.nullable_schema(ref))})), lambda value: {'n': value}),
        'tuple': (lambda: cs.tuple_schema([cs.nullable_schema(ref)]), lambda value: [value]),
        'union': (lambda: cs.nullable_schema(cs.union_schema([cs.int_schema(), cs.list_schema(ref)])), lambda value: [value]),
        'wrap': (lambda: cs.no_info_wrap_validator_function(inside, cs.list_schema(cs.nullable_schema(ref))), lambda value: [value]),
        'default': (lambda: cs.with_default_schema(cs.list_schema(cs.nullable_schema(ref)), default=5, on_error='default'), lambda value: [value])}
    kind = rng.choice([*links])
    make, link = links[kind]
    depth, frames, way = rng.choice([3, 20, 60, 120, 180]), rng.choice([900, 900, 400, 150]), rng.choice(['json', 'python', 'isinstance', 'written', 'text', 'any', 'schema'])
    value = rng.choice([None, None, 'x'])
    for _ in range(depth):
        value = link(value)

    def run():
        if way == 'schema':
            schema = cs.any_schema()
            for _ in range(depth):
                schema = {'type': 'list', 'items_schema': schema}
            return SchemaValidator(schema).validate_python([[1]]), SchemaSerializer(schema).to_json([[1]])
        if way == 'any':
            return from_json(json.dumps(value)) == value, to_json(value)
        schema = cs.definitions_schema(ref, [{**make(), 'ref': 'part'}])
        if way in ('written', 'text'):
            given = SchemaValidator(schema).validate_json(json.dumps(value)) if depth < 60 else value
            serializer = SchemaSerializer(schema)
            return [serializer.to_json(given, warnings=False) if way == 'text' else serializer.to_python(given, warnings=False) for _ in range(2)]
        validator = SchemaValidator(schema)
        try:
            return [validator.validate_json(json.dumps(value)) if way == 'json' else getattr(validator, f'{way.replace("python", "validate")}_python')(value) for _ in range(2)]
        except ValidationError as error:
            return error.errors(), str(error)

    needed = 60 + 12 * depth  # the frames that the pure module needs at most
    return f'{kind} {depth} {frames} {way}', lambda: with_frames(frames, run), [TOO_DEEP] if needed > frames else []


def far(answer):
    """A function that takes eight frames of the stack to find its answer."""
    def step(left):
        if left:
            return step(left - 1)
        if isinstance(answer, Exception):
            raise answer
        return answer

    return lambda *_: step(6)


def having(**answers):
    """An object with these special methods. One without a text shows its class."""
    methods = {name: far(answer) if answer is not None else None for name, answer in answers.items()}
    return type('Having', (), {'__repr__': lambda self: 'Having()', **methods})()


class Open(type):
    __instancecheck__, __repr__ = far(True), far('open')


class Named:
    __name__, __call__ = property(far('named')), far(5)


class Fields:
    __dataclass_fields__ = property(far({}))


class Told(ValueError):
    __str__ = far('told')


def first(value, handler):
    return handler(value, having(__index__=0))


class Slow(Shelf):
    items = far([('a', 1)])


def reading(items):
    for item in items:
        yield far(item)()


class Stopping:
    __repr__ = lambda self: 'Stopping()'

    def __iter__(self):
        yield 1
        raise Told


def every_depth():
    """Calls that take an error for an answer about a value or a schema, with each small number of free frames."""
    number, any_, field = cs.int_schema(), cs.any_schema(), cs.typed_dict_field
    index, real, text, broken = having(__index__=1), having(__float__=2.5), having(__str__='told', __repr__='shown'), ValueError('no')
    failing, typed = cs.no_info_plain_validator_function(far(broken)), cs.typed_dict_schema({'a': field(number)})
    checks = [
        (number, index), (number, text), (cs.float_schema(gt=1.0), real), (cs.float_schema(gt=9.5), real), (cs.bool_schema(), index), (cs.bool_schema(), real), (cs.bool_schema(), type('Odd', (type(index),), {'__float__': None})()),
        (cs.literal_schema([Letter.X, 1]), Letter.X), (cs.literal_schema([having(__eq__=True, __hash__=None)]), text), (cs.literal_schema([1]), having(__eq__=True, __hash__=1)), (cs.literal_schema([having(__eq__=True, __hash__=1)]), 5),
        (cs.enum_schema(Letter, list(Letter), sub_type='str'), 'x'), (cs.enum_schema(Letter, list(Letter)), 5),
        (cs.model_fields_schema({'a': cs.model_field(number)}, from_attributes=True), having(__getattr__=5)), (cs.model_fields_schema({'c': cs.model_field(number)}, from_attributes=True), Guarded()),
        (cs.typed_dict_schema({'a': field(number, validation_alias=['b', 'c'])}), {'b': having(__getitem__=5)}), (cs.dict_schema(), Slow({})), (cs.list_schema(number), lambda: reading([1, 'x'])),
        (cs.set_schema(number), lambda: reading([1])), (cs.list_schema(number), Stopping()), (cs.set_schema(any_), [having(__hash__=1)]), (cs.list_schema(number), lambda: having(__iter__=iter([1]))),
        (cs.list_schema(cs.with_default_schema(typed, on_error='omit')), [{'a': 1}]), (failing, None), (cs.no_info_plain_validator_function(far(Told())), None),
        (cs.with_default_schema(failing, default=7, on_error='default'), None), (cs.with_default_schema(typed, default=7, on_error='default'), {'a': 1}),
        (cs.with_default_schema(typed, default={'a': 1}, validate_default=True, on_error='omit'), PydanticUndefined),
        (cs.union_schema([typed, cs.dict_schema()]), {'a': '1'}), (cs.union_schema([cs.lax_or_strict_schema(cs.str_schema(), cs.no_info_plain_validator_function(far('strict'))), any_]), 'x'),
        (cs.union_schema([typed, cs.dict_schema()], mode='left_to_right'), {'a': '1'}), (cs.tagged_union_schema({'x': cs.typed_dict_schema({'t': field(any_)})}, 't'), {'t': 'x'}),
        (cs.tagged_union_schema({Letter.X: any_, 2: any_}, far(Letter.X)), 1), (cs.str_schema(pattern='^a+$'), 'aa'), (cs.dict_schema(number, number), {text: 1}),
        (cs.model_schema(Linked, cs.model_fields_schema({'a': cs.model_field(number)})), {'a': '1'}), (cs.is_instance_schema(Open('Open', (), {})), 'x'), (cs.url_schema(), 'http://a.test/b?c#d')]
    writes = [
        (any_, [1.5, {'a': (1, None, Letter.X)}, 1.5j, decimal.Decimal('1.5'), datetime.timedelta(1), fractions.Fraction(1, 2)]), (any_, having(__getattr__=AttributeError('no'))), (cs.float_schema(), 1.5),
        (cs.float_schema(), 'x'), (cs.float_schema(), real), (number, 5), (number, index), (number, text), (cs.union_schema([cs.literal_schema([1, 2]), cs.str_schema()]), index), (any_, Fields()), (any_, Open('Open', (), {})()),
        (cs.list_schema(number, serialization=cs.wrap_serializer_function_ser_schema(first)), [[1, 2]]), (cs.enum_schema(Letter, list(Letter)), Letter.X), (cs.literal_schema([Letter.X, 1]), Letter.X),
        (cs.dict_schema(number, cs.float_schema()), {1: 2.5}), (cs.any_schema(serialization=cs.plain_serializer_function_ser_schema(far(1))), 1),
        (cs.int_schema(serialization=cs.wrap_serializer_function_ser_schema(inside)), 5), (cs.tuple_schema([number, number], variadic_item_index=0), (1, 2)),
        (cs.any_schema(serialization=cs.to_string_ser_schema()), text), (cs.tagged_union_schema({'x': cs.typed_dict_schema({'t': field(any_)}), 'y': cs.typed_dict_schema({'t': field(any_)})}, far('x')), {'t': 1}),
        (cs.union_schema([cs.model_schema(Base, cs.model_fields_schema({'a': cs.model_field(number)})), typed]), {'a': 1}),
        (cs.union_schema([cs.any_schema(serialization=cs.plain_serializer_function_ser_schema(far(1))), number]), 5)]
    held = having(__hash__=1)
    calls = {
        'title': lambda: SchemaValidator(cs.no_info_plain_validator_function(Named())).title, 'default': lambda: SchemaValidator(cs.with_default_schema(any_, default=held)).get_default_value().value is held,
        'to_json unknown': lambda: to_json([text, {text: 1}], serialize_unknown=True), 'to_json contains': lambda: to_json({'a': 1, 'b': 2}, exclude=having(__contains__=False)),
        'to_json index': lambda: to_json([1, 2], exclude={having(__mod__=0, __hash__=1): True}), 'from_json': lambda: from_json('{"a": [1, {"b": "\\ud83d"}]}'),
        'gather': lambda: _schema_gather.gather_schemas_for_cleaning(cs.list_schema(cs.list_schema(cs.definition_reference_schema('a'))), {'a': cs.set_schema(ref='a')}),
        'known text': lambda: PydanticKnownError('value_error', {'error': text}).message(), 'url': lambda: str(Url('http://a.test/b')), 'known': lambda: PydanticKnownError('too_short', {'field_type': 'L', 'min_length': index, 'actual_length': 1}).message(),
        'custom': lambda: str(PydanticCustomError('mine', 'not {x}', {'x': text}))}
    calls = [*calls.items()]
    for schema, given in checks:
        built, value = SchemaValidator(schema), given if isinstance(given, types.FunctionType) else lambda given=given: given
        calls += [(f'validate {schema} {given!r}', lambda built=built, value=value: built.validate_python(value())), (f'ask {schema} {given!r}', lambda built=built, value=value: built.isinstance_python(value())),
                  (f'build {schema} {given!r}', lambda schema=schema, value=value: SchemaValidator(schema).validate_python(value()))]
        try:
            built.validate_python(value())
        except ValidationError as error:
            calls += [(f'{show.__name__} {schema} {given!r}', lambda error=error, show=show: show(error)) for show in (str, ValidationError.errors, ValidationError.json)]
    for schema, value in writes:
        built = SchemaSerializer(schema)
        calls += [(f'write {schema} {value!r}', lambda built=built, value=value: built.to_python(value)), (f'write json {schema} {value!r}', lambda built=built, value=value: built.to_json(value, exclude={'b'})),
                  (f'build {schema} {value!r}', lambda schema=schema, value=value: SchemaSerializer(schema).to_json(value))]
    for name, call in calls:
        for frames in range(5, 34):
            yield f'{frames} {name}', lambda: with_frames(frames, call), [TOO_DEEP]


# The pure module knows few of the settings.
EVERY = {'every wrong part': (every_wrong_schema, .04), 'every wrong setting': (every_wrong_setting, .4), 'every depth': (every_depth, .3)}

# GROUPS: the function, how many cases it draws, and the part of them that the pure module may refuse.
GROUPS = {
    'scalars': (scalars, 800, .02), 'lookups': (lookups, 1000, .02), 'iterators': (iterators, 1500, .02), 'wrong schemas': (wrong_schemas, 1200, .04),
    'json texts': (json_texts, 500, .08), 'composed': (composed, 1500, .05), 'classes': (classes, 1500, .05), 'urls': (urls, 1500, .3), 'errors': (errors, 1500, .05),
    'patterns': (patterns, 150, .35), 'written values': (pydantic_written.written_values, 1500, .05), 'serializers': (pydantic_written.serializers, 2000, .05),
    'wrong serializers': (pydantic_written.wrong_serializers, 1000, .06), 'later calls': (pydantic_written.later_calls, 400, .7), 'changed settings': (changed_settings, 300, .02), 'emptied schemas': (emptied_schemas, 400, .02),
    'decimal settings': (decimal_settings, 300, .02), 'few frames': (few_frames, 1500, .3), 'deep values': (deep_values, 400, .4),
}
