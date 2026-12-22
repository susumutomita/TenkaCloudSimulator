"""Compares internal/aws/provision/pydantic_core.py with the native pydantic_core.

Usage: python test/lambda/test_pydantic_core.py, with the packages in requirements.txt installed.
It runs every case once with each module in its own process. Results, errors and warnings must be equal.
"""

import collections
import dataclasses
import datetime
import decimal
import enum
import fractions
import json
import os
import pathlib
import random
import re
import shutil
import subprocess
import sys
import sysconfig
import tempfile
import types
import uuid
import warnings
from pathlib import Path
from typing import Any, Dict, List, Literal, Optional, Set, Tuple, Union

MODULE = Path(__file__).resolve().parents[2] / 'internal/aws/provision/pydantic_core.py'


def build_pure_package(target):
    """A pydantic_core package holding the published .py files, our module, and no .so."""
    published = Path(sysconfig.get_paths()['purelib']) / 'pydantic_core'
    package = Path(target) / 'pydantic_core'
    package.mkdir()
    for name in ('__init__.py', 'core_schema.py'):
        shutil.copy(published / name, package / name)
    shutil.copy(MODULE, package / '_pydantic_core.py')


def run_side(script, pure_dir):
    env = {k: v for k, v in os.environ.items() if k != 'PYTHONPATH'}
    env['PYTHONHASHSEED'] = '0'
    env['PYTHONDONTWRITEBYTECODE'] = '1'
    if pure_dir:
        env['PYTHONPATH'] = pure_dir
    proc = subprocess.run([sys.executable, script, '--child'], env=env, capture_output=True, text=True, timeout=55)
    if proc.returncode:
        sys.exit(f'child failed ({"pure" if pure_dir else "native"}):\n{proc.stderr[-4000:]}')
    return json.loads(proc.stdout.splitlines()[-1])


def check_side(pure_dir):
    import pydantic_core

    origin = pydantic_core._pydantic_core.__file__
    assert bool(pure_dir) == origin.endswith('_pydantic_core.py'), origin


def stable(text):
    return re.sub(r'0x[0-9a-f]+', '0x?', text)


def compare(script):
    with tempfile.TemporaryDirectory() as pure_dir:
        build_pure_package(pure_dir)
        native, pure = run_side(script, None), run_side(script, pure_dir)
    keys = list(dict.fromkeys([*native, *pure]))
    different = [k for k in keys if native.get(k) != pure.get(k)]
    for key in different[:int(os.environ.get('SHOW', '15'))]:
        print(f'DIFF {key}\n  native: {str(native.get(key))[:600]}\n  pure:   {str(pure.get(key))[:600]}')
    print(f'{len(keys) - len(different)}/{len(keys)} cases identical, {len(different)} different')
    return 1 if different or not keys else 0

results = {}


def record(key, function):
    import pydantic_core

    with warnings.catch_warnings(record=True) as caught:
        warnings.simplefilter('always')
        try:
            out = ['ok', repr(function())]
        except pydantic_core.ValidationError as exc:
            out = ['invalid', repr(exc.errors()), str(exc), repr(exc.errors(include_url=False, include_input=False))]
            try:
                out.append(exc.json())
            except Exception as other:
                out.append(type(other).__name__)
        except Exception as exc:
            out = ['raised', type(exc).__name__, str(exc)]
    notes = [str(w.message) for w in caught if 'Pydantic serializer' in str(w.message)]
    key = f'{len(results):05} {key}'
    results[stable(key)] = [stable(x) for x in out + notes]


class Color(enum.Enum):
    RED = 'r'
    GREEN = 'g'


class Name(str, enum.Enum):
    ONE = '1'


class Number(enum.IntEnum):
    ONE = 1


class Plain(enum.Enum):
    A = 1


class Text(str):
    pass


class Whole(int):
    pass


VALUES = [
    None, True, False, 0, 1, 2, -1, 10, 60, 61, 2**70, Whole(5), 0.0, 1.0, 1.5, -0.0, 1e16, float('nan'), float('inf'),
    '', ' ', 'a', 'abc', '0', '1', '10', ' 10 ', '+10', '-0', '1_000', '1__0', '_1', '1.0', '1.', '.5', '10.5', '1e3',
    '0x10', '60', '61', '00010', '0_1', '+_1', 'nan', 'Inf', '-infinity', '1_000.5', '\t5\n', '١', 'true', 'TRUE', 'on',
    'off', 'yes', 'no', 'y', 'n', 't', 'f', ' true', 'r', 'x' * 80, 'é' * 60, 'a\nb', Text('t'), '9' * 4400, b'', b'10',
    b'true', b'\xff', bytearray(b'1'), [], [1], ['1', 'x', None], (), (1, 'a'), (1, 'a', 2), {1}, frozenset(),
    {}, {'a': 1}, {'a': '1', 'b': None}, {1: 'x'}, {'a': {'b': 'x'}}, types.MappingProxyType({'a': 1}),
    collections.deque([1]), range(3), decimal.Decimal('10'), decimal.Decimal('1.5'), decimal.Decimal('NaN'),
    fractions.Fraction(4, 2), Color.RED, Name.ONE, Number.ONE, Plain.A, object,
]


def case_types():
    from typing_extensions import Annotated

    from aws_lambda_powertools.event_handler.openapi.params import Body, Path, Query
    from pydantic import Field, Strict

    return {
        'limit': Annotated[Optional[int], Query(gt=0, le=60)],
        'positive': Annotated[Optional[int], Query(gt=0)],
        'token': Annotated[Optional[str], Query(min_length=0)],
        'path0': Annotated[str, Path(min_length=0)],
        'path1': Annotated[str, Path(min_length=1)],
        'flag': Annotated[bool, Query()],
        'body': Annotated[str, Body(embed=True)],
        'optbody': Annotated[Optional[str], Body(embed=True)],
        'int': int, 'float': float, 'bool': bool, 'str': str, 'none': None, 'any': Any,
        'sint': Annotated[int, Strict()], 'sstr': Annotated[str, Strict()], 'sbool': Annotated[bool, Strict()],
        'sfloat': Annotated[float, Strict()], 'bounded': Annotated[float, Field(gt=0.5, lt=10, multiple_of=0.5)],
        'even': Annotated[int, Field(multiple_of=2, ge=0)], 'finite': Annotated[float, Field(allow_inf_nan=False)],
        'sized': Annotated[str, Field(min_length=2, max_length=3, pattern='^a.*$')],
        'ints': List[int], 'sized_list': Annotated[List[int], Field(min_length=1, max_length=2)],
        'int_set': Set[int], 'small_set': Annotated[Set[int], Field(min_length=2, max_length=2)],
        'pair': Tuple[int, str], 'many': Tuple[int, ...], 'strs': Dict[str, str], 'counts': Dict[str, int],
        'int_keys': Dict[int, int], 'literal': Literal['a', 1, True], 'letters': Literal['r', '1'],
        'ints_literal': Literal[1, 2], 'color': Color, 'name': Name, 'number': Number, 'plain': Plain,
        'int_or_str': Union[int, str], 'str_or_int': Union[str, int], 'float_or_int': Union[float, int],
        'bool_or_int': Union[bool, int], 'mixed': Union[Literal['a'], List[int], Dict[str, int], None],
        'nested': Optional[List[Optional[Dict[str, Tuple[int, float]]]]], 'uniq': Union[Color, Set[str], float],
    }


def scalar_cases():
    from pydantic import TypeAdapter

    for name, annotation in case_types().items():
        adapter = TypeAdapter(annotation)
        record(f'{name} title', lambda: adapter.validator.title)
        for value in VALUES:
            record(f'{name} {value!r:.60}', lambda: adapter.validate_python(value))
            record(f'{name} strict {value!r:.60}', lambda: adapter.validate_python(value, strict=True))
            if type(value) in (type(None), bool, int, float, str, list, dict):
                try:
                    text = json.dumps(value)
                except (TypeError, ValueError):
                    continue
                record(f'{name} json {text:.60}', lambda: adapter.validate_json(text))
                record(f'{name} dump {value!r:.60}', lambda: adapter.dump_python(value, mode='json'))
                record(f'{name} dumpj {value!r:.60}', lambda: adapter.dump_json(value))


JSON_TEXTS = [
    '', ' ', '{', '}', '[', ']', '[1,', '[1,]', '{"a":}', '{"a" 1}', '{a:1}', '{"a":1,}', 'tru', 'truex', 'nul', '"ab',
    '1 2', '01', '1.', '-', '-x', '1e', '1e+', '+1', '.5', 'NaN', 'Infinity', '-Infinity', '-Inf', '[1 2]',
    '{"a":1 "b":2}', '\n\n  x', '"\x01"', '"\\x"', '"\\ud800"', '"\\udc00"', '"\\ud800\\u0041"', '"\\ud83d\\ude00"',
    '"\\u12"', '"\\u12g4"', 'é', '["é", x]', b'\xff', b'"\xff"', '{"a":1', '{"a":', '{"a"', '{"a":1,', '[1', '"\\',
    '{"a":1}x', '[[[]]]', '{"a":1,"a":2}', '  7  ', '1E5', '-0.5e-3', '123456789012345678901234567890',
]


def json_cases():
    import pydantic_core

    for text in JSON_TEXTS:
        record(f'from_json {text!r}', lambda: pydantic_core.from_json(text))
    rng = random.Random(1)
    pieces = ['{', '}', '[', ']', ':', ',', '"', 'a', '1', '0', '.', 'e', '-', ' ', '\n', 'true', '\\', 'u']
    for _ in range(600):
        text = ''.join(rng.choice(pieces) for _ in range(rng.randint(1, 9)))
        record(f'fuzz {text!r}', lambda: pydantic_core.from_json(text))


def model_classes():
    from typing_extensions import Annotated, NotRequired, TypedDict

    import pydantic as p
    from pydantic.dataclasses import dataclass as pydantic_dataclass

    class Address(p.BaseModel):
        city: str
        zip_code: Optional[str] = p.Field(None, alias='zipCode')

    class Sub(Address):
        floor: int = 1

    class User(p.BaseModel):
        user_id: int = p.Field(alias='userId')
        name: str = 'anon'
        tags: List[str] = p.Field(default_factory=list)
        address: Optional[Address] = None
        others: Dict[str, Address] = {}
        history: List[Address] = []
        secret: str = p.Field('s', exclude=True)
        nick: str = p.Field('n', validation_alias=p.AliasChoices('nick', p.AliasPath('names', 0)),
                            serialization_alias='nickName')
        score: Optional[float] = None

        @p.computed_field
        @property
        def label(self) -> str:
            return f'{self.name}#{self.user_id}'

    class Hooks(p.BaseModel):
        model_config = p.ConfigDict(extra='allow', str_strip_whitespace=True, validate_default=True)
        a: int = 3
        b: str = ' b '
        c: Annotated[int, p.BeforeValidator(lambda v: v if v != 'ten' else 10)] = 0
        d: Annotated[str, p.PlainValidator(lambda v: str(v))] = ''
        e: Annotated[int, p.WrapValidator(lambda v, h: h(v) + 1)] = 0

        @p.field_validator('a')
        @classmethod
        def check_a(cls, value, info):
            if value == 13:
                raise ValueError(f'unlucky {info.field_name}')
            assert value != 14, 'also unlucky'
            return value

        @p.model_validator(mode='after')
        def check_model(self):
            if self.a == 15:
                raise ValueError('model level')
            return self

        @p.field_serializer('a')
        def show_a(self, value):
            return f'a={value}'

    class Wrapped(p.BaseModel):
        x: int = 0

        @p.model_serializer(mode='wrap')
        def wrap(self, handler, info):
            return {'data': handler(self), 'mode': info.mode}

    class Forbid(p.BaseModel):
        model_config = p.ConfigDict(extra='forbid', from_attributes=True)
        x: int

        @p.model_validator(mode='before')
        @classmethod
        def before(cls, value):
            return value

    class Private(p.BaseModel):
        x: int = 1
        _hidden: int = p.PrivateAttr(5)

        def model_post_init(self, context):
            self._hidden = self.x * 2

    class Custom(p.BaseModel):
        x: int

        def __init__(self, **data):
            data.setdefault('x', 42)
            super().__init__(**data)

    class Root(p.RootModel[List[int]]):
        pass

    class Tree(p.BaseModel):
        value: int = 0
        children: List['Tree'] = []

    class Cat(p.BaseModel):
        kind: Literal['cat']
        lives: int = 9

    class Dog(p.BaseModel):
        kind: Literal['dog', 'puppy']
        bark: str

    class Zoo(p.BaseModel):
        pet: Union[Cat, Dog] = p.Field(discriminator='kind')
        any_pet: Union[Cat, Dog, str, None] = None
        when: Union[int, Address, Sub] = 0

    @dataclasses.dataclass
    class Point:
        x: int
        y: int = 0

    @pydantic_dataclass
    class Strictish:
        name: str
        points: List[Point] = dataclasses.field(default_factory=list)
        total: int = dataclasses.field(default=0, init=False)

        def __post_init__(self):
            self.total = len(self.points)

    class Options(TypedDict):
        limit: int
        token: NotRequired[Optional[str]]

    return locals()


INPUTS = {
    'Address': [{'city': 'c', 'zipCode': 'z'}, {'city': 'c', 'zip_code': 'z'}, {}, {'city': None}, None, 1, 'x', []],
    'User': [
        {'userId': '7'}, {'user_id': 7}, {}, {'userId': 'x', 'name': 2, 'tags': 'no', 'address': {'city': 3}},
        {'userId': 1, 'tags': ['a'], 'address': {'city': 'c'}, 'others': {'k': {'city': 'd'}}, 'history': [{'city': 'e'}],
         'secret': 'q', 'names': ['zed'], 'score': '1.5'}, {'userId': 1, 'others': {'k': {}}, 'history': [{}, 1]},
        {'userId': 1, 'names': []}, {'userId': 1, 'nick': 'k'}, {'userId': 1, 'score': float('inf')},
    ],
    'Hooks': [{}, {'a': '5', 'b': ' x ', 'c': 'ten', 'd': 5, 'e': '1', 'z': [1, (2,)]}, {'a': 13}, {'a': 14},
              {'a': 15}, {'a': 'x', 'c': 'nine', 'e': 'y'}],
    'Wrapped': [{}, {'x': '2'}],
    'Forbid': [{'x': 1}, {'x': 1, 'y': 2}, {1: 2}, {}, types.SimpleNamespace(x='3'), types.SimpleNamespace(), 5, None],
    'Private': [{}, {'x': 4}],
    'Custom': [{}, {'x': 'y'}],
    'Root': [[1, '2'], 'x', [], None],
    'Tree': [{}, {'children': [{'children': [{'value': '3'}]}]}, {'children': [{'children': [{'value': 'n'}]}]}],
    'Zoo': [{'pet': {'kind': 'cat'}}, {'pet': {'kind': 'puppy', 'bark': 'w'}, 'any_pet': {'kind': 'dog', 'bark': 'b'}},
            {'pet': {'kind': 'eel'}}, {'pet': {}}, {'pet': 3}, {'pet': {'kind': 'dog'}, 'any_pet': 4, 'when': 'x'},
            {'pet': {'kind': 'cat'}, 'when': {'city': 'c', 'floor': 2}, 'any_pet': 'free'}],
    'Point': [{'x': '1'}, {}, {'x': 1, 'y': 'n', 'z': 0}, 3],
    'Strictish': [{'name': 'n', 'points': [{'x': 1}, {'x': '2', 'y': 3}]}, {'points': [{}]}, 'x'],
    'Options': [{'limit': '1'}, {'limit': 1, 'token': None, 'z': 1}, {}, {'limit': 'x', 'token': 3}, []],
}

DUMPS = [
    {}, {'by_alias': True}, {'exclude_unset': True}, {'exclude_defaults': True}, {'exclude_none': True},
    {'mode': 'json'}, {'round_trip': True}, {'exclude_computed_fields': True}, {'include': {'name', 'label', 'a', 'x'}},
    {'exclude': {'name', 'x', 'a'}}, {'include': {'history': {0: {'city'}}, 'others': {'k': {'city'}}}},
    {'exclude': {'history': {'__all__': {'city'}}, 'address': True}}, {'include': {'history': {-1: True}}},
]


def model_cases():
    import pydantic_core
    from pydantic import TypeAdapter

    classes = model_classes()
    for name, inputs in INPUTS.items():
        adapter = TypeAdapter(classes[name])
        for value in inputs:
            key = f'{name} {value!r:.80}'
            record(key, lambda: adapter.validate_python(value))
            record(f'{key} attrs', lambda: adapter.validate_python(value, from_attributes=True))
            record(f'{key} strict', lambda: adapter.validate_python(value, strict=True))
            if isinstance(value, (dict, list)):
                record(f'{key} json', lambda: adapter.validate_json(json.dumps(value)))
                record(f'{key} json strict', lambda: adapter.validate_json(json.dumps(value), strict=True))
            try:
                obj = adapter.validate_python(value)
            except Exception:
                continue
            for options in DUMPS:
                shown = {k: sorted(v) if isinstance(v, set) else v for k, v in options.items()}
                record(f'{key} dump {shown}', lambda: adapter.dump_python(obj, **options))
            record(f'{key} dump_json', lambda: adapter.dump_json(obj, indent=2))
            record(f'{key} jsonable', lambda: pydantic_core.to_jsonable_python(obj))
            record(f'{key} to_json', lambda: pydantic_core.to_json(obj, by_alias=False, exclude_none=True))
            if hasattr(obj, 'model_dump'):
                record(f'{key} model_dump', lambda: obj.model_dump())
                record(f'{key} model_dump_json', lambda: obj.model_dump_json(by_alias=True))
                record(f'{key} state', lambda: (sorted(obj.model_fields_set), obj.__pydantic_extra__,
                                                obj.__pydantic_private__, obj == obj.model_copy(deep=True)))
    record('keyword init', lambda: classes['User'](userId='3', name=None))
    record('dataclass init', lambda: classes['Strictish']('n', [(1,)]))
    record('dataclass args', lambda: classes['Strictish']('n', [], 1, extra=2))
    record('revalidate same', lambda: classes['Zoo'](pet=classes['Cat'](kind='cat'), when=classes['Sub'](city='s')))
    record('isinstance', lambda: (TypeAdapter(int).validator.isinstance_python('1'),
                                  TypeAdapter(int).validator.isinstance_python('x')))
    loop = {}
    loop['children'] = [loop]
    record('recursive input', lambda: classes['Tree'].model_validate(loop))
    wrong = classes['User'].model_construct(user_id='oops', name=3, tags=(1,), address={'city': 'c'},
                                           history=[1], others=None, score='s')
    record('mistyped dump', lambda: wrong.model_dump())
    record('mistyped dump_json', lambda: wrong.model_dump_json())
    record('mistyped error', lambda: wrong.model_dump(warnings='error'))
    record('subclass as base', lambda: classes['User'].model_construct(
        user_id=1, address=classes['Sub'](city='c')).model_dump())
    for value in [{'a': 1}, {'a': None}, [1], 1.5, 'x', None, classes['Cat'](kind='cat'), b'b', (1,)]:
        annotations = {'dict': Dict[str, Optional[str]], 'union': Union[int, str], 'list': List[str],
                       'tuple': Tuple[int, str], 'optional': Optional[int], 'any': Any}
        for label, annotation in annotations.items():
            adapter = TypeAdapter(annotation)
            record(f'dump {label} {value!r}', lambda: adapter.dump_python(value))
            record(f'dump json {label} {value!r}', lambda: adapter.dump_python(value, mode='json', exclude_none=True))


def jsonable_cases():
    import pydantic_core

    utc = datetime.timezone.utc
    cycle = []
    cycle.append(cycle)
    Data = dataclasses.make_dataclass('Data', ['a'])
    values = [
        *[v for v in VALUES if v is not object], Data(1), uuid.UUID(int=1), datetime.date(2020, 1, 2),
        datetime.datetime(2020, 1, 2, 3, 4, 5, 6, tzinfo=utc), datetime.datetime(2020, 1, 2), datetime.time(1, 2),
        datetime.timedelta(days=400, seconds=3, microseconds=5), datetime.timedelta(seconds=-61), datetime.timedelta(0),
        pathlib.PurePosixPath('/a'), {1: 2, None: 3, 1.5: 5, (1, 'a'): 6, Color.RED: 7, False: 0}, object(), int,
        complex(1, 2), cycle, {'é\u2028\x7f"\\/\t': '\x00\b\f\r\n'}, [1e16, 1e15, 1e-5, 1e-7, 1.5e300, 2e22, -1e-5],
        {'b': [], 'c': {}}, '\ud800', '😀é',
    ]
    for value in values:
        record(f'jsonable {value!r:.60}', lambda: pydantic_core.to_jsonable_python(value))
        record(f'to_json {value!r:.60}', lambda: pydantic_core.to_json(value))
        record(f'to_json indent {value!r:.60}', lambda: pydantic_core.to_json(value, indent=2, ensure_ascii=True))
    record('fallback', lambda: pydantic_core.to_jsonable_python([object], fallback=lambda v: 'fb'))
    record('unknown', lambda: pydantic_core.to_jsonable_python(len, serialize_unknown=True))


def core_cases():
    """Schema types built directly, for the ones pydantic rarely emits from plain annotations."""
    from pydantic_core import PydanticCustomError, PydanticKnownError, PydanticOmit, PydanticUseDefault
    from pydantic_core import SchemaSerializer, SchemaValidator
    from pydantic_core import core_schema as cs

    def boom(kind):
        def function(value, *rest):
            if value == 'omit':
                raise PydanticOmit
            if value == 'default':
                raise PydanticUseDefault
            raise {'value': ValueError('nope'), 'assert': AssertionError('as'),
                   'custom': PydanticCustomError('my_t', 'x={x} y={y}', {'x': 1}),
                   'known': PydanticKnownError('greater_than', {'gt': 5}), 'type': TypeError('te')}[kind]

        return function

    def info_wrap(value, handler, info):
        return [handler(value), info.mode, info.context, info.field_name, info.config]

    int_, str_ = cs.int_schema(), cs.str_schema()
    schemas = {
        'chain': cs.chain_schema([cs.str_schema(strip_whitespace=True), int_]),
        'lax-or-strict': cs.lax_or_strict_schema(int_, str_),
        'json-or-python': cs.json_or_python_schema(int_, str_),
        'is-instance': cs.is_instance_schema(Color),
        'left-to-right': cs.union_schema([int_, str_], mode='left_to_right'),
        'custom-union': cs.union_schema([(int_, 'n'), str_], custom_error_type='oops',
                                        custom_error_message='bad {x}', custom_error_context={'x': 1}),
        'known-union': cs.union_schema([int_, str_], custom_error_type='int_type'),
        'tuple-middle': cs.tuple_schema([str_, int_, cs.bool_schema()], variadic_item_index=1),
        'frozenset': cs.frozenset_schema(int_, max_length=2),
        'str-transform': cs.str_schema(strip_whitespace=True, to_upper=True, max_length=3),
        'dollar': cs.str_schema(pattern='^a+$'),
        'tag-function': cs.tagged_union_schema({'i': int_, 's': str_}, lambda v: {int: 'i', str: 's'}.get(type(v))),
        'tag-path': cs.tagged_union_schema({'a': cs.dict_schema()}, [['x', 0], ['y']]),
        'definitions': cs.definitions_schema(cs.list_schema(cs.definition_reference_schema('n')),
                                             [cs.int_schema(ref='n')]),
        'default-omit': cs.list_schema(cs.with_default_schema(int_, on_error='omit')),
        'default-replace': cs.with_default_schema(int_, default=7, on_error='default'),
        'typed': cs.typed_dict_schema({
            'a': cs.typed_dict_field(int_, validation_alias=[['x', 0], ['y']]),
            'b': cs.typed_dict_field(cs.with_default_schema(int_, default_factory=lambda d: d.get('a', 0) + 1,
                                                            default_factory_takes_data=True), required=False),
        }, extra_behavior='allow', extras_schema=int_),
        'fields': cs.model_fields_schema({'a': cs.model_field(int_)}, extra_behavior='forbid'),
        'wrap-info': cs.with_info_wrap_validator_function(info_wrap, int_),
    }
    for kind in ('value', 'assert', 'custom', 'known', 'type'):
        schemas[f'after-{kind}'] = cs.no_info_after_validator_function(boom(kind), int_)
        schemas[f'list-{kind}'] = cs.list_schema(cs.no_info_plain_validator_function(boom(kind)))
    extra = ['omit', 'default', ['1', 'omit'], ' 7 ', 'aaa', 'aaa\n', {'x': ['5']}, {'y': 'n', 'z': '1'},
             {'x': ['a']}, {'a': 1, 'z': 'q'}, ['s', 1, 2, True], {'x': ['a'], 'y': 1}]
    for name, schema in schemas.items():
        validator = SchemaValidator(schema)
        record(f'{name} title', lambda: validator.title)
        for value in VALUES + extra:
            record(f'{name} {value!r:.60}', lambda: validator.validate_python(value))
            record(f'{name} strict {value!r:.60}', lambda: validator.validate_python(value, strict=True, context=1))
            if type(value) in (str, int, list, dict):
                try:
                    text = json.dumps(value)
                except (TypeError, ValueError):
                    continue
                record(f'{name} json {text:.60}', lambda: validator.validate_json(text))
        serializer = SchemaSerializer(schema)
        if name.startswith(('list-', 'after-', 'wrap', 'fields', 'tag-function')):
            continue
        for value in (1, 'a', [1], (1,), {'a': 1}, None, True, 1.5, {1}):
            record(f'{name} ser {value!r}', lambda: serializer.to_python(value, mode='json'))


def public_cases():
    import pydantic_core as core

    record('from_exception_data', lambda: _raise(core.ValidationError.from_exception_data('T', [
        {'type': 'missing', 'loc': ('a', 0), 'input': {}}, {'type': 'greater_than', 'input': 1, 'ctx': {'gt': 1}},
        {'type': core.PydanticCustomError('c', 'm {a} {b}', {'a': 2}), 'input': 1},
        {'type': 'value_error', 'input': 1, 'ctx': {'error': 'boo'}},
    ])))
    for error in (core.PydanticKnownError('too_short', {'field_type': 'L', 'min_length': 1, 'actual_length': 0}),
                  core.PydanticCustomError('a', 'b {c}', {'c': 'd'})):
        record(f'error {error}', lambda: (repr(error), str(error), error.message(), error.type, error.context))
    record('small types', lambda: (core.PydanticUndefined, core.ArgsKwargs((1,), {'a': 2}), core.Some(1),
                                   core.TzInfo(-5400).tzname(None), repr(core.TzInfo(3600))))
    for text in ['/', 'abc', '', 'http://', 'http://a.com', 'HTTP://ExAmple.COM:80/A b?q=1#f', 'mailto:a@b.com',
                 'https://user:pw@h.io:8443', 'https://a.com/x/../y', 'ws://h:1/', 'https://1.2.3.4/p', 'http://a:x/']:
        record(f'url {text}', lambda: str(core.SchemaValidator(core.core_schema.url_schema()).validate_python(text)))


def _raise(error):
    raise error


def openapi_cases():
    from typing_extensions import Annotated

    from aws_lambda_powertools.event_handler import APIGatewayHttpResolver
    from aws_lambda_powertools.event_handler.openapi.params import Body, Path, Query

    app = APIGatewayHttpResolver(enable_validation=True)

    @app.put('/users/<userId>')
    def update(userId: Annotated[str, Path(min_length=1)], email: Annotated[Optional[str], Body(embed=True)],
               limit: Annotated[Optional[int], Query(gt=0, le=60)] = 10) -> Dict[str, str]:
        return {}

    record('openapi schema', lambda: app.get_openapi_json_schema(title='t', description='d'))


if __name__ == '__main__':
    if '--child' in sys.argv:
        check_side(os.environ.get('PYTHONPATH'))
        for group in (scalar_cases, json_cases, model_cases, jsonable_cases, core_cases, public_cases, openapi_cases):
            group()
        print(json.dumps(results))
    else:
        sys.exit(compare(__file__))
