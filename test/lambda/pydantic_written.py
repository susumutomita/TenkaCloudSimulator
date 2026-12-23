"""Draws the cases of pydantic_drawn.py that serialize: values without a schema, schemas with values that fit them more
or less, and wrong schemas and arguments."""
import collections
import contextlib
import dataclasses
import datetime
import decimal
import enum
import fractions
import ipaddress
import pathlib
import re
import types
import uuid
import warnings

from pydantic_core import (
    ArgsKwargs, MISSING, PydanticCustomError, PydanticOmit, PydanticSerializationError, PydanticSerializationUnexpectedValue, PydanticUndefined, SchemaSerializer,
    TzInfo, Url, to_json, to_jsonable_python)
from pydantic_core import core_schema as cs
from pydantic_schemas import Letter, One, Record, Text, Word, is_endless, lacking, stable


def chance(rng, part):
    return rng.random() < part


def options(rng, part=.3, **choices):
    return {name: rng.choice(values) for name, values in choices.items() if chance(rng, part)}


# values

class Whole(int):
    def __repr__(self):
        return 'whole'

    def __str__(self):
        return 'a \ud800 whole'


class Real(float):
    def __float__(self):
        return 9.5

    def __str__(self):
        return 'real'


class Loud(str):
    def __str__(self):
        return 'loud'


class Raw(bytes):
    pass


class Moment(datetime.datetime):
    def __str__(self):
        return 'moment'


class Mixed(enum.Enum):
    TEXT = 'x'
    WHOLE = 5
    REAL = float('inf')
    LIST = (1, b'\xff')
    NOTHING = None


class Level(enum.IntFlag):
    LOW = 1
    HIGH = 2


class Zone(datetime.tzinfo):
    """A time zone whose offset is odd, missing or broken."""

    def __init__(self, offset):
        self.offset = offset

    def utcoffset(self, moment):
        if isinstance(self.offset, Exception):
            raise self.offset
        return self.offset

    def tzname(self, moment):
        return 'zone'

    def dst(self, moment):
        return None

    def __repr__(self):
        return f'Zone({self.offset!r})'


class Speechless:
    def __repr__(self):
        raise ValueError('no text')

    __str__ = __repr__


class Deaf:
    """An object that fails when a serializer asks for an attribute."""

    def __getattr__(self, name):
        raise RuntimeError(f'no {name}')

    def __repr__(self):
        return 'Deaf()'


class Shelf(list):
    def __iter__(self):
        return iter(['other'])

    def __len__(self):
        return 9


class Drawer(dict):
    def items(self):
        return [('other', 1)]


class Both(collections.abc.Mapping):
    def __getitem__(self, key):
        return 1

    def __iter__(self):
        return iter('ab')

    def __len__(self):
        return 2

    def __repr__(self):
        return 'Both()'


class Bare:
    def __repr__(self):
        return 'Bare()'


class Items:
    """An iterator with a text of its own, because that of a builtin one has its address."""

    def __init__(self, items):
        self.items = iter(items)

    def __iter__(self):
        return self

    def __next__(self):
        return next(self.items)

    def __repr__(self):
        return 'Items()'


class Served:
    """An object with a serializer of its own."""

    def __init__(self, schema, name):
        self.a, self.name, self.__pydantic_serializer__ = 1, name, SchemaSerializer(schema)

    def __repr__(self):
        return f'Served({self.name})'


Point = collections.namedtuple('Point', 'x y')


@dataclasses.dataclass(unsafe_hash=True)
class Pair:
    a: object = 1
    b: object = None
    c: dataclasses.InitVar[int] = 0
    kind = 'pair'


@dataclasses.dataclass(slots=True)
class Tight:
    a: object = 1
    b: object = 2


def failing(count):
    yield from range(count)
    raise ValueError('closed')


def numbered(rng):
    return rng.choice([
        lambda: rng.choice([0, 1, -1, 2**63, -2**70, True, False, Whole(3), Whole(2**70), One.ONE, Level.LOW | Level.HIGH]),
        lambda: rng.choice([0.0, -0.0, 1.0, .1, 1e16, 1e15, 1e-5, 123456789012345680.0, 1e100, 5e-324, float('nan'), float('inf'), float('-inf'), Real(2.5), Real('nan')]),
        lambda: rng.uniform(-3, 3) * 10 ** rng.randint(-20, 20),
        lambda: decimal.Decimal(rng.choice(['1', '1.50', '1E+30', 'NaN', 'sNaN', '-Infinity', '0E-5', '-0'])), lambda: fractions.Fraction(1, 3),
        lambda: complex(rng.choice([0.0, -0.0, 1.5, float('nan'), 1e20]), rng.choice([0.0, -0.0, -2.0, 1e-7, float('inf'), float('-inf')]))])()


def moment(rng):
    whole = datetime.timedelta(**{rng.choice(['seconds', 'minutes', 'hours']): rng.randint(-23, 23)}) + rng.choice([datetime.timedelta(), datetime.timedelta(seconds=29.5),
                                                                                                                        datetime.timedelta(microseconds=1)])
    zone = rng.choice([None, None, datetime.timezone.utc, datetime.timezone(whole), datetime.timezone(whole, 'named'), TzInfo(rng.randint(-86399, 86399)), Zone(whole), Zone(None),
                       Zone(RuntimeError('lost')), Zone(5), Zone(datetime.timedelta(days=1))])
    micros = rng.choice([0, 1, 120000, 999999])
    return rng.choice([
        lambda: datetime.datetime(rng.choice([1, 1969, 2024]), 2, 28, 1, 2, 3, micros, zone), lambda: Moment(2024, 2, 29, 0, 0, 0, micros, zone),
        lambda: datetime.time(23, 59, rng.randint(0, 59), micros, zone), lambda: datetime.date(rng.choice([1, 2024]), 12, 31),
        lambda: datetime.timedelta(rng.choice([0, 0, -1, 1, 400, -999999999, 999999999]), rng.choice([0, 1, 59, 3600, 86399]), micros)])()


def worded(rng):
    return rng.choice([
        lambda: rng.choice(['', 'x', 'é', '\x00"\\/\b\f\n\r\t\x1f\x7f', '\u2028😀', '\ud800', 'a\udfff', 'None', '1', Text('t'), Loud('u'), Text('\ud800'), Word.X, Letter.X, *Mixed]),
        lambda: rng.choice([b'', b'b', b'\xc3\xa9', b'a\xff', b'\xed\xa0\x80', bytearray(b'c'), bytearray(b'\xff'), Raw(b'r')]),
        lambda: rng.choice([uuid.UUID(int=5), pathlib.PurePosixPath('/a/b'), pathlib.PurePosixPath('\ud800'), pathlib.PureWindowsPath('c:\\d'), re.compile('a+'), re.compile(b'a'),
                            ipaddress.ip_address('1.2.3.4'), ipaddress.ip_network('::/8'), ipaddress.ip_interface('1.2.3.4/8'), Url('http://a.test/é')])])()


def odd(rng):
    return rng.choice([
        None, None, ..., NotImplemented, int, Bare(), Bare(), Speechless(), Deaf(), len, PydanticUndefined, MISSING, ArgsKwargs((1,), {'a': 2}), ArgsKwargs((), None),
        Pair, types, ValueError('v'), range(2), types.SimpleNamespace(a=1), Record({'a': 1, '__pydantic_serializer__': 5}),
        Served(cs.any_schema(serialization=cs.plain_serializer_function_ser_schema(shown)), 'shown'), Served(cs.int_schema(), 'int'),
        Served(cs.float_schema(serialization=cs.plain_serializer_function_ser_schema(lambda given: float('inf'), return_schema=cs.float_schema())), 'inf'), Record({'b': 1, '__dataclass_fields__': {}})])


def value(rng, depth):
    if depth <= 0 or chance(rng, .2):
        return rng.choice([numbered, numbered, moment, worded, worded, odd])(rng)
    items = [value(rng, depth - 1) for _ in range(rng.randint(0, 3))]
    keys = [value(rng, 0) if chance(rng, .4) else rng.choice(['a', 'b', 'c', '1', 1, 0, -1, None, True, 1.0]) for _ in items]
    keys = [key if type(key).__hash__ else str(type(key)) for key in keys]
    try:
        named = dict(zip(keys, items))
    except Exception:  # two times that cannot be compared
        named = {}
    return rng.choice([
        lambda: items, lambda: items, lambda: tuple(items), lambda: named, lambda: named, lambda: {rng.choice(['a', 'b']): item for item in items},
        lambda: Shelf(items), lambda: Drawer(named), lambda: collections.OrderedDict(named), lambda: collections.defaultdict(list, named),
        lambda: collections.Counter(a=2, b=1), lambda: collections.deque(items, maxlen=rng.choice([None, 2])), lambda: types.MappingProxyType(named), Both,
        lambda: {rng.choice([1, 'x', None, (1, b'\xff')])}, lambda: frozenset([rng.choice([1.5, 'x', Letter.X])]), lambda: Point(*(items * 2 + [1, 2])[:2]),
        lambda: Pair(*items[:2]), lambda: Tight(*items[:2]), lambda: Pair(b=Pair(a=items)), lambda: Items(items), lambda: Items(items), lambda: Items(failing(len(items))),
        lambda: named.values(), lambda: Items(enumerate(items))])()


def looped(rng):
    ring = rng.choice([[1], {'a': 1}, Pair()])
    held = rng.choice([ring, [ring], {'b': ring}, (ring,), Pair(ring)])
    if isinstance(ring, list):
        ring.append(held)
    elif isinstance(ring, dict):
        ring['r'] = held
    else:
        ring.b = held
    return held


def selection(rng, depth=2):
    """A value for `include` or `exclude`."""
    keys = [0, 1, 2, -1, -2, 'a', 'b', 'c', 'z', '1', '__all__', '__all__', True, 1.0, None, (1,)]
    chosen = rng.sample(keys, rng.randint(0, 3))
    if chance(rng, .05):
        return rng.choice([5, 'a', [0], ('a',), ['__all__'], {'a': 5}, {'a': 'b'}, {0: [1]}, Both(), {-5}, {2**70}])
    if depth <= 0 or chance(rng, .5):
        return rng.choice([set, set, frozenset, lambda keys: dict.fromkeys(keys, True), lambda keys: dict.fromkeys(keys, ...)])(chosen)
    return {key: rng.choice([True, ..., None, False, selection(rng, depth - 1), selection(rng, depth - 1)]) for key in chosen}


def shown(given, *more):
    return f'shown {type(given).__name__}'


def lifted(given):
    return [given] if not isinstance(given, list) else 1


def refused(given):
    raise rng_free_errors()[len(type(given).__name__) % 6]


def rng_free_errors():
    return [ValueError('no'), TypeError(), PydanticSerializationError('mine'), PydanticSerializationUnexpectedValue('odd', 'f', 'T', 3), PydanticOmit(), KeyError('k')]


class Patient:
    """A fallback that returns the same value three times. The native module does not survive one that never stops."""
    calls = 0

    def __call__(self, given):
        self.calls += 1
        return given if self.calls < 4 else 'done'

    def __repr__(self):
        return 'Patient()'


def fallbacks():
    return [shown, lifted, refused, Patient(), lambda given: None, lambda given: {given: 1} if type(given).__hash__ and not isinstance(given, dict) else 0, 5]


CONFIG = {'ser_json_inf_nan': ['null', 'constants', 'strings', 'strings'], 'serialize_by_alias': [True, False], 'ser_json_bytes': ['utf8'], 'ser_json_timedelta': ['iso8601'],
          'ser_json_temporal': ['iso8601']}


def flags(rng, functions=False):
    out = {'include': [selection(rng)], 'exclude': [selection(rng)], 'by_alias': [True, False], 'exclude_none': [True], 'round_trip': [True, False], 'context': [5, {'c': 1}]}
    out = options(rng, .12, **out) | options(rng, .2, fallback=fallbacks())
    if functions:
        return out | options(rng, .3, inf_nan_mode=['null', 'constants', 'strings'], serialize_unknown=[True, True, False]) | options(
            rng, .1, bytes_mode=['utf8'], timedelta_mode=['iso8601'], temporal_mode=['iso8601'])
    return out | options(rng, .15, exclude_unset=[True], exclude_defaults=[True], exclude_computed_fields=[True], warnings=['none', 'error', 'warn', False, True])


def layout(rng):
    return options(rng, .2, indent=[0, 1, 2, None], ensure_ascii=[True, False])


def iterates(given, seen=None):
    """Whether a value holds an iterator."""
    seen = set() if seen is None else seen
    if isinstance(given, collections.abc.Iterator):
        return True
    if id(given) in seen:
        return False
    seen.add(id(given))
    if isinstance(given, dict):
        parts = [*dict.keys(given), *dict.values(given)]
    elif isinstance(given, list):
        parts = [*list.__iter__(given)]
    elif isinstance(given, (tuple, set, frozenset, collections.deque, types.MappingProxyType, type({}.values()))):
        parts = [*given.values()] if isinstance(given, types.MappingProxyType) else [*given]
    else:
        parts = [*getattr(given, '__dict__', {}).values()] + [getattr(given, name, None) for name in getattr(type(given), '__slots__', ()) if name in ('a', 'b', '__pydantic_extra__')]
    return any(iterates(part, seen) for part in parts)


def unwritten(given, mode):
    """The refusal of a value that holds an iterator, which the pure module writes only as JSON."""
    return ['python-mode serialization of iterators'] if mode != 'json' and iterates(given) else []


def written_values(rng):
    """Values without a schema, through each function and as each kind of output."""
    given = looped(rng) if chance(rng, .04) else value(rng, rng.randint(0, 3))
    way = rng.choice(['to_json', 'to_json', 'to_jsonable_python', 'python', 'mode', 'json'])
    names = f'{type(given).__name__}' if isinstance(given, (Speechless, Shelf)) else safe(given)
    if way.startswith('to_'):
        chosen = flags(rng, True) | (layout(rng) if way == 'to_json' else {})
        return f'{way} {names} {safe(chosen)}', lambda: (to_json if way == 'to_json' else to_jsonable_python)(given, **chosen)
    config, chosen = options(rng, .3, **CONFIG), flags(rng)
    if way == 'json':
        chosen |= layout(rng)
        return f'any to_json {config} {names} {safe(chosen)}', lambda: SchemaSerializer(cs.any_schema(), config).to_json(given, **chosen)
    mode = rng.choice(['json', 'json', 'other']) if way == 'mode' else 'python'
    return f'any {mode} {config} {names} {safe(chosen)}', lambda: SchemaSerializer(cs.any_schema(), config).to_python(given, mode=mode, **chosen), unwritten(given, mode)


def safe(given):
    """The text of a case. An object may have none."""
    try:
        return stable(ascii(given))[:300]
    except RecursionError:  # the two modules leave a different number of frames
        raise
    except Exception:
        return f'<{type(given).__name__}>'


# serializers

def told(info):
    return repr(info), sorted(info.__dict__), info.mode, info.by_alias, info.context, info.include, info.exclude, info.mode_is_json(), getattr(info, 'field_name', 'none')


def plain(given):
    return given


def plain_info(given, info):
    return [*told(info), given]


def field_plain(self, given):
    return type(self).__name__, given


def field_info(self, given, info):
    return [type(self).__name__, info.field_name, given]


def wrap(given, handler):
    return handler(given)


def wrap_info(given, handler, info):
    return [repr(handler), *told(info), handler(given)]


def field_wrap(self, given, handler):
    return {type(self).__name__: handler(given)}


def field_wrap_info(self, given, handler, info):
    return {info.field_name: handler(given)}


def placed(place):
    def inner(given, handler):
        try:
            return handler(given, place)
        except PydanticOmit:
            return 'omitted'

    return inner


def careful(given, handler):
    try:
        return handler([given]), handler(given)
    except (NotImplementedError, RecursionError):  # a refusal, or a sign of how many frames the module has used
        raise
    except Exception as exc:
        return f'{type(exc).__name__}: {exc}'


PLAIN = [(plain, False, False), (shown, False, False), (lifted, False, False), (refused, False, False), (plain_info, False, True), (field_plain, True, False), (field_info, True, True)]
WRAP = [(wrap, False, False), (wrap_info, False, True), (field_wrap, True, False), (field_wrap_info, True, True), (careful, False, False), (refused_wrap := (
    lambda given, handler: refused(given)), False, False), *[(placed(place), False, False) for place in (0, 'a', -1, 1.5, True, 2**64)]]


def serialization(rng, depth):
    """A `serialization` for any schema."""
    if chance(rng, .15):
        return rng.choice([cs.to_string_ser_schema(**options(rng, .5, when_used=['always', 'json', 'unless-none', 'json-unless-none'])), {'type': 'str'}, {'type': 'any'}, {'type': 'int'}])
    wraps = chance(rng, .5)
    function, is_field, info = rng.choice(WRAP if wraps else PLAIN)
    chosen = options(rng, .3, return_schema=[serializer_schema(rng, depth - 1)], when_used=['always', 'json', 'unless-none', 'json-unless-none'])
    if wraps:
        return cs.wrap_serializer_function_ser_schema(function, is_field_serializer=is_field, info_arg=info, **chosen, **options(rng, .2, schema=[serializer_schema(rng, depth - 1)]))
    return cs.plain_serializer_function_ser_schema(function, is_field_serializer=is_field, info_arg=info, **chosen)


class Model:
    kind = 'model'
    __slots__ = '__dict__', '__pydantic_fields_set__', '__pydantic_extra__', '__pydantic_private__'

    def __init__(self, values, fields_set=(), extra=None):
        self.__dict__.update(values)
        self.__pydantic_fields_set__, self.__pydantic_extra__ = set(fields_set), extra

    @property
    def total(self):
        return len(self.__dict__)

    @property
    def broken(self):
        raise ValueError('no total')

    def __repr__(self):
        return f'{type(self).__name__}({safe(self.__dict__)}, {sorted(self.__pydantic_fields_set__)}, {self.__pydantic_extra__})'


class Child(Model):
    pass


class Other(Model):
    pass


class Rooted(Model):
    pass


@dataclasses.dataclass
class Data:
    a: object = 1
    b: object = 'x'

    @property
    def total(self):
        return 5


CONDITIONS = [lambda given: given == 1, lambda given: False, lambda given: 1, lambda given: given is None]


def serializer_field(rng, kind, depth, name=None):
    schema = serializer_schema(rng, depth)
    if chance(rng, .25):
        schema = cs.with_default_schema(schema, **rng.choice([{'default': 1}, {'default': 'x'}, {'default_factory': list}, {'default': float('nan')},
                                                             {'default_factory': lambda data: 1, 'default_factory_takes_data': True}]))
    out = {'type': kind, 'schema': schema, **options(rng, .15, serialization_alias=['z', '', 'a', 'é'], serialization_exclude=[True, False], serialization_exclude_if=CONDITIONS)}
    if kind == 'typed-dict-field':
        out |= options(rng, .3, required=[True, False])
    return out | ({'name': name, **options(rng, .1, init_only=[True])} if name else {})


def described(rng, depth):
    """A typed dict, a model or a dataclass."""
    names = rng.sample(['a', 'b', 'c'], rng.randint(1, 3))
    computed = [cs.computed_field(rng.choice(['total', 'total', 'total', 'broken', 'gone']), serializer_schema(rng, 0), **options(rng, .3, alias=['t', '']), **options(
        rng, .2, serialization_exclude_if=CONDITIONS))] if chance(rng, .25) else []
    common = {**({'computed_fields': computed} if computed else {}), **options(rng, .3, extra_behavior=['allow', 'forbid'])}
    extras = {'extras_schema': serializer_schema(rng, 0)} if common.get('extra_behavior') == 'allow' and chance(rng, .4) else {}
    config = options(rng, .5, **CONFIG) if chance(rng, .3) else {}
    kind = rng.choice(['typed-dict', 'typed-dict', 'model', 'model', 'model', 'dataclass', 'root'])
    if kind == 'typed-dict':
        common.pop('computed_fields', None) if chance(rng, .8) else None
        return {'type': kind, 'fields': {name: serializer_field(rng, 'typed-dict-field', depth) for name in names}, **common, **extras, **options(rng, .3, total=[False]),
                **({'config': config} if config else {})}
    if kind == 'dataclass':
        names = rng.choice([['a', 'b'], ['a'], ['b', 'a', 'c']])
        inner = {'type': 'dataclass-args', 'dataclass_name': 'Data', 'fields': [serializer_field(rng, 'dataclass-field', depth, name) for name in names], **common}
        return cs.dataclass_schema(Data, wrapped(rng, inner), rng.choice([names, names, ['a', 'b']]), config=config or None)
    if kind == 'root':
        return cs.model_schema(Rooted, serializer_schema(rng, depth), root_model=True, config=config or None)
    inner = {'type': 'model-fields', 'fields': {name: serializer_field(rng, 'model-field', depth) for name in names}, **common, **extras}
    return cs.model_schema(rng.choice([Model, Model, Child]), wrapped(rng, inner), config=config or None)


def wrapped(rng, schema):
    return cs.no_info_wrap_validator_function(wrap, schema) if chance(rng, .1) else schema


def serializer_schema(rng, depth, refs=()):
    def inner():
        return serializer_schema(rng, depth - 1, refs)

    if depth <= 0:
        out = rng.choice([
            cs.any_schema, cs.any_schema, cs.int_schema, cs.int_schema, cs.str_schema, cs.str_schema, cs.float_schema, cs.float_schema, cs.bool_schema, cs.none_schema, cs.url_schema,
            lambda: cs.literal_schema(rng.sample([1, 'x', True, None, 2, 'a', Letter.X, 1.5, b'b', 2**70, One.ONE], rng.randint(1, 3))),
            lambda: rng.choice([cs.enum_schema(Letter, list(Letter)), cs.enum_schema(Word, list(Word), sub_type='str'), cs.enum_schema(One, list(One), sub_type='int'),
                                cs.enum_schema(Mixed, list(Mixed), sub_type=rng.choice(['float', 'int', 'str', None]))]),
            lambda: cs.is_instance_schema(int), cs.callable_schema, lambda: cs.no_info_plain_validator_function(wrap),
            *[lambda ref=ref: cs.definition_reference_schema(ref) for ref in refs]])()
    else:
        out = rng.choice([
            lambda: described(rng, depth - 1), lambda: described(rng, depth - 1), lambda: described(rng, depth - 1),
            lambda: cs.union_schema([rng.choice([inner(), (inner(), 'label')]) for _ in range(rng.randint(1, 3))]),
            lambda: cs.union_schema([inner(), inner()]), lambda: cs.tagged_union_schema(
                {tag: inner() for tag in rng.sample(['a', 'x', 1, 'model'], rng.randint(1, 3))},
                rng.choice(['a', 'kind', [['a', 0], ['b']], lambda given: 'a', lambda given: [given], lambda given: given['a'], lambda given: None])),
            lambda: cs.list_schema(inner()), lambda: cs.list_schema(), lambda: cs.set_schema(inner()), lambda: cs.frozenset_schema(inner()),
            lambda: cs.dict_schema(serializer_schema(rng, rng.choice([0, 0, 1]), refs), inner()), lambda: cs.dict_schema(inner(), inner()),
            lambda: cs.tuple_schema([inner() for _ in range(rng.randint(0, 3))]), lambda: cs.tuple_schema([inner(), inner()], variadic_item_index=rng.choice([0, 1])),
            lambda: cs.nullable_schema(inner()), lambda: cs.with_default_schema(inner(), default=1), lambda: cs.json_or_python_schema(inner(), inner()),
            lambda: cs.lax_or_strict_schema(inner(), inner()), lambda: cs.chain_schema([inner(), inner()]), lambda: cs.no_info_after_validator_function(plain, inner()),
            lambda: cs.custom_error_schema(inner(), 'mine', custom_error_message='m'), lambda: cs.call_schema(cs.arguments_schema([]), plain, **options(rng, .5, return_schema=[inner()]))])()
    if chance(rng, .12):
        out = {**out, 'serialization': serialization(rng, depth)}
    return out


def fitting(rng, schema, depth, definitions):
    """A value for a schema. Some parts of it do not fit."""
    kind = schema['type']
    if chance(rng, .12) or depth <= 0:
        return value(rng, 1)

    def part(inner):
        return fitting(rng, inner, depth - 1, definitions)

    def fields(described):
        entries = {field.get('name', name) if isinstance(name, int) else name: part(field['schema']) for name, field in (
            enumerate(described['fields']) if isinstance(described['fields'], list) else described['fields'].items()) if chance(rng, .93)}
        return {Text(name) if chance(rng, .03) else name: rng.choice([1, None, 'x', MISSING]) if chance(rng, .1) else entry for name, entry in entries.items()} | (
            {rng.choice(['d', 'd', Text('d'), Word.X, 1]): value(rng, 0)} if chance(rng, .2) else {})

    def model_values(inner):
        return fields(inner if 'fields' in inner else inner['schema'])

    def tagged():
        tag = rng.choice([*schema['choices']])
        out = part(schema['choices'][tag])
        return {**out, 'a': rng.choice([tag, [tag]])} if isinstance(out, dict) and chance(rng, .6) else out

    return {
        'int': lambda: rng.choice([1, 2, True, Whole(4), 1.0, 2**70]), 'str': lambda: rng.choice(['x', 'é', Text('t'), Word.X, '\ud800']), 'bool': lambda: rng.choice([True, False, 1]),
        'float': lambda: rng.choice([1.5, 1, float('nan'), float('inf'), Real(2.5), True, 10**400]), 'none': lambda: None, 'url': lambda: Url('http://a.test/b'),
        'literal': lambda: rng.choice(schema['expected']), 'enum': lambda: rng.choice(schema['members']),
        'list': lambda: rng.choice([list, list, Shelf])([part(schema.get('items_schema', cs.any_schema())) for _ in range(rng.randint(0, 3))]),
        'set': lambda: {item for item in [part(schema['items_schema'])] if hashed(item)}, 'frozenset': lambda: frozenset(item for item in [part(schema['items_schema'])] if hashed(item)),
        'dict': lambda: {key: part(schema['values_schema']) for key in [part(schema['keys_schema']) for _ in range(rng.randint(0, 2))] if hashed(key)},
        'tuple': lambda: tuple(part(item) for item in schema['items_schema'] + schema['items_schema'][:rng.choice([0, 0, 0, 1])])[:rng.choice([1, 9, 9, 9])],
        'nullable': lambda: rng.choice([None, part(schema['schema'])]), 'default': lambda: rng.choice([1, part(schema['schema'])]), 'json-or-python': lambda: part(schema['python_schema']),
        'lax-or-strict': lambda: part(schema['strict_schema']), 'chain': lambda: part(schema['steps'][-1]), 'function-after': lambda: part(schema['schema']),
        'custom-error': lambda: part(schema['schema']), 'typed-dict': lambda: fields(schema), 'definition-ref': lambda: part(definitions[schema['schema_ref']]),
        'model': lambda: rooted(part(schema['schema'])) if schema.get('root_model') else rng.choice([schema['cls'], schema['cls'], Child, Other])(
            model_values(schema['schema']), rng.sample(['a', 'b', 'c'], 2), rng.choice([None, {'e': 1}, {'e': value(rng, 0), 'a': None}, {1: 2}])),
        'dataclass': lambda: data(rng, model_values(schema['schema'])),
        'union': lambda: part((lambda choice: choice[0] if isinstance(choice, tuple) else choice)(rng.choice(schema['choices']))), 'tagged-union': tagged,
    }.get(kind, lambda: value(rng, 1))()


def hashed(given):
    try:
        return hash(given) is not None
    except Exception:
        return False


def rooted(given):
    out = Rooted({}, ())
    out.__dict__['root'] = given
    return out


def data(rng, values):
    out = Data()
    out.__dict__.update(values)
    if chance(rng, .1):
        out.__dict__.pop('a')
        out.__dict__['c'] = 1
    return out


def serializers(rng):
    """Schemas with values that fit them more or less."""
    refs = rng.sample(['r', 's'], rng.randint(1, 2)) if chance(rng, .15) else []
    schema, definitions = serializer_schema(rng, rng.randint(0, 3), refs), {}
    if refs:
        while not definitions or is_endless(definitions.values()):
            definitions = {ref: {**serializer_schema(rng, rng.randint(1, 2), refs), 'ref': ref} for ref in refs}
    given = fitting(rng, schema, 5, definitions)
    if refs:
        schema = cs.definitions_schema(schema, list(definitions.values()))
    config, chosen = options(rng, .2, **CONFIG), flags(rng)
    way = rng.choice(['python', 'json', 'json', 'text', 'text'])
    if way == 'text':
        chosen |= layout(rng)

    def run():
        serializer = SchemaSerializer(schema, config)
        bool(repr(serializer))
        return serializer.to_json(given, **chosen) if way == 'text' else serializer.to_python(given, mode=way, **chosen)

    return f'{way} {ascii(schema)} {config} {safe(given)} {safe(chosen)}', run, unwritten(given, 'json' if way == 'text' else way)


def later_calls(rng):
    """The last of several calls on one serializer. What an earlier one left behind, also when it failed, must not show.
    The pure module lacks a part of the definition `s`, and a union asks that whether a subclass is worth another try."""
    r, s = cs.definition_reference_schema('r'), cs.definition_reference_schema('s')

    def model(cls, part):
        return cs.model_schema(cls, cs.model_fields_schema({'a': cs.model_field(part)}))

    lacks = rng.choice([model(Other, cs.date_schema()), model(Other, cs.date_schema()), model(Other, cs.nullable_schema(s)), cs.nullable_schema(r), cs.date_schema()])
    definitions = {'r': {**model(Model, rng.choice([cs.int_schema(), cs.int_schema(), cs.nullable_schema(r), cs.union_schema([s, r, cs.int_schema()])])), 'ref': 'r'}, 's': {**lacks, 'ref': 's'}}
    choices = [cs.dict_schema(cs.str_schema(), r), *rng.sample([cs.list_schema(s), s, cs.nullable_schema(s)], rng.randint(1, 2)),
               *rng.sample([r, cs.list_schema(r), serializer_schema(rng, 1, ['r', 's'])], rng.randint(0, 1))]
    schema = cs.union_schema(rng.sample(choices, len(choices)))
    values = [fitting(rng, schema, 5, definitions), *({'x': rng.choice([Model, Model, Child, Other])({'a': rng.choice([1, None, 'x']), 'b': 2})} for _ in range(3))]
    values = [given for given in values if not iterates(given)]  # an iterator has other items when it is read again
    calls = [(rng.choice(values), rng.choice(['python', 'json', 'text'])) for _ in range(rng.randint(2, 3))]

    def run():
        serializer = SchemaSerializer(cs.definitions_schema(schema, list(definitions.values())))

        def write(given, way):
            return serializer.to_json(given) if way == 'text' else serializer.to_python(given, mode=way)

        for call in calls[:-1]:
            with contextlib.suppress(Exception), warnings.catch_warnings():
                warnings.simplefilter('ignore')
                write(*call)
        return write(*calls[-1])

    lacks = [text for text in lacking([definitions, schema], ways=('serialization',)) if text.endswith("of schema type 'date'")]
    return f'{ascii(schema)} {ascii(definitions)} {safe(calls)}', run, lacks


# wrong schemas and arguments

SCHEMAS = {
    'any': {}, 'none': {}, 'int': {}, 'bool': {}, 'str': {}, 'float': {}, 'url': {}, 'callable': {}, 'literal': {'expected': [1, 'a']},
    'enum': {'cls': Letter, 'members': [Letter.X], 'sub_type': 'str'}, 'list': {'items_schema': {'type': 'int'}}, 'set': {'items_schema': {'type': 'int'}},
    'tuple': {'items_schema': [{'type': 'int'}, {'type': 'str'}], 'variadic_item_index': 1}, 'dict': {'keys_schema': {'type': 'str'}, 'values_schema': {'type': 'int'}},
    'nullable': {'schema': {'type': 'int'}}, 'default': {'schema': {'type': 'int'}, 'default': 1, 'default_factory': list, 'default_factory_takes_data': True},
    'union': {'choices': [{'type': 'int'}, ({'type': 'str'}, 'l')]}, 'tagged-union': {'choices': {'a': {'type': 'int'}, 'b': {'type': 'str'}}, 'discriminator': 'a'},
    'chain': {'steps': [{'type': 'int'}, {'type': 'str'}]}, 'lax-or-strict': {'lax_schema': {'type': 'int'}, 'strict_schema': {'type': 'str'}},
    'json-or-python': {'json_schema': {'type': 'int'}, 'python_schema': {'type': 'str'}}, 'function-wrap': {'function': {'type': 'no-info', 'function': wrap}, 'schema': {'type': 'int'}},
    'function-plain': {'function': {'type': 'no-info', 'function': plain}}, 'arguments': {'arguments_schema': []}, 'call': {'function': plain, 'return_schema': {'type': 'int'}},
    'custom-error': {'schema': {'type': 'int'}, 'custom_error_type': 'x'}, 'nope': {}, 'date': {}, 'model-field': {'schema': {'type': 'int'}},
    'typed-dict': {'fields': {'a': {'type': 'typed-dict-field', 'schema': {'type': 'int'}, 'required': True, 'serialization_alias': 'b', 'serialization_exclude': False,
                                    'serialization_exclude_if': callable}}, 'total': True, 'extra_behavior': 'allow', 'extras_schema': {'type': 'int'}, 'config': {'serialize_by_alias': True},
                   'computed_fields': [{'type': 'computed-field', 'property_name': 'total', 'return_schema': {'type': 'int'}, 'alias': 't'}]},
    'model': {'cls': Model, 'root_model': False, 'config': {'serialize_by_alias': True}, 'schema': {
        'type': 'model-fields', 'fields': {'a': {'type': 'model-field', 'schema': {'type': 'int'}, 'serialization_alias': 'b'}}, 'extra_behavior': 'ignore'}},
    'dataclass': {'cls': Data, 'fields': ['a'], 'schema': {'type': 'dataclass-args', 'dataclass_name': 'D', 'fields': [
        {'type': 'dataclass-field', 'name': 'a', 'schema': {'type': 'int'}, 'init_only': False}]}},
    'definitions': {'schema': {'type': 'definition-ref', 'schema_ref': 'r'}, 'definitions': [{'type': 'int', 'ref': 'r'}]}, 'definition-ref': {'schema_ref': 'r'},
}
SERIALIZATIONS = [
    {'type': 'function-plain', 'function': plain, 'is_field_serializer': False, 'info_arg': False, 'return_schema': {'type': 'int'}, 'when_used': 'json'},
    {'type': 'function-wrap', 'function': wrap, 'is_field_serializer': False, 'info_arg': False, 'schema': {'type': 'int'}, 'return_schema': {'type': 'str'}, 'when_used': 'always'},
    {'type': 'to-string', 'when_used': 'always'}, {'type': 'model', 'cls': Model, 'schema': {'type': 'any'}}, {'type': 'int'}, {'type': 'nope'}, {}, {'type': 'date'},
    {'type': 'nullable', 'schema': {'type': 'int'}}]
WRONG = [None, 0, -1, 1, 5, 1.5, '', 'x', 'str', 'always', True, False, [], {}, (), [1], ['a'], {'a': 1}, int, len, b'a', '\ud800', {'type': 'int'}, {'type': 'x'}, {'type': 5}, [{'type': 'int'}],
         [[]], [['a', 1]], 'null', 'strings', 'utf8']
REQUIRED = {'expected', 'cls', 'schema', 'choices', 'discriminator', 'steps', 'strict_schema', 'json_schema', 'python_schema', 'fields', 'schema_ref', 'definitions', 'function', 'items_schema'}


CONFIGURED = ['ser_json_temporal', 'ser_json_timedelta', 'ser_json_bytes', 'ser_json_inf_nan', 'serialize_by_alias', 'extra_fields_behavior', 'typed_dict_total']
FLAGS = ['mode', 'by_alias', 'exclude_unset', 'exclude_defaults', 'exclude_none', 'exclude_computed_fields', 'round_trip', 'warnings', 'serialize_as_any', 'polymorphic_serialization',
         'indent', 'ensure_ascii', 'timedelta_mode', 'temporal_mode', 'bytes_mode', 'inf_nan_mode', 'serialize_unknown', 'include', 'exclude', 'fallback']
LACKING_FLAGS = {'serialize_as_any', 'polymorphic_serialization'}


def lacking_flags(chosen):
    """The flags that the pure module lacks among the chosen ones. It takes each of them when it is not on."""
    return [name for name, value in chosen.items() if name in LACKING_FLAGS and value is True]


def called(way, schema, config, given, chosen):
    """The result of a method of a serializer, or of a function without a schema."""
    function = to_jsonable_python if 'indent' not in chosen and 'ensure_ascii' not in chosen else to_json
    if way != 'function':
        serializer = SchemaSerializer(schema, config)
        bool(repr(serializer))  # the pure module builds a serializer when it is needed
        function = getattr(serializer, way)
    try:
        return function(given, **chosen)
    except TypeError as exc:
        if 'unexpected keyword' in str(exc):  # the rest of the text depends on the interpreter
            return 'unexpected argument'
        raise


def spoiled(rng, given, depth=0):
    if isinstance(given, (dict, list)) and given and chance(rng, .85 if depth < 5 else 0):
        given = given.copy()
        key = rng.choice([*given]) if isinstance(given, dict) else rng.randrange(len(given))
        if chance(rng, .2):
            del given[key]
        else:
            given[key] = spoiled(rng, given[key], depth + 1)
        return given
    return rng.choice(WRONG)


def wrong_serializers(rng):
    """Schemas and arguments with one wrong part."""
    kind = rng.choice([*SCHEMAS])
    schema = {'type': kind, **{key: part for key, part in SCHEMAS[kind].items() if key in REQUIRED or chance(rng, .4)}}
    if chance(rng, .3):
        schema['serialization'] = {key: part for key, part in rng.choice(SERIALIZATIONS).items() if key in ('type', 'cls', 'function') or chance(rng, .5)}
    config, chosen = {}, {}
    if chance(rng, .7):
        schema = spoiled(rng, schema)
    elif chance(rng, .4):
        config = {rng.choice(CONFIGURED): rng.choice(WRONG)}
        config = rng.choice([config, config, config, 5, None])
    else:
        chosen = {name: rng.choice(WRONG) for name in rng.sample(FLAGS, rng.choice([1, 1, 2]))}
    given = rng.choice([1, 'a', None, {'a': 1}, {'a': 'x', 'z': 1}, [1], (1, 'a'), Letter.X, Model({'a': 1}, {'a'}), Data(), {1}, 1.5, float('inf')])
    way = rng.choice(['to_python', 'to_json', 'to_python', 'to_json', 'function', 'function'] if chosen else ['to_python', 'to_json'])
    # A function without a schema gets neither of them.
    lacks = [] if way == 'function' else lacking(schema, config, ('serialization',))
    lacks += lacking_flags(chosen)
    return f'{way} {ascii(schema)} {config} {given!r} {chosen!r}', lambda: called(way, schema, config, given, chosen), lacks
