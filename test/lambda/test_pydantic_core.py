"""Compares internal/aws/provision/pydantic_core.py with the native pydantic_core.

Usage: python test/lambda/test_pydantic_core.py, with the packages in requirements.txt installed.
It runs every case once with each module in its own process. Results, errors and warnings must be equal.
RANDOM_SEED=<integer> draws other cases, and RANDOM_SCALE=<number> that many times as many.
"""

import collections
import contextlib
import dataclasses
import datetime
import decimal
import dis
import enum
import fractions
import json
import os
import pathlib
import pickle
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

from pydantic_schemas import TOO_DEEP, stable, with_frames

MODULE = Path(__file__).resolve().parents[2] / 'internal/aws/provision/pydantic_core.py'


def build_pure_package(target):
    """A pydantic_core package holding the published .py files, our module, and no .so."""
    published = Path(sysconfig.get_paths()['purelib']) / 'pydantic_core'
    package = Path(target) / 'pydantic_core'
    package.mkdir()
    for name in ('__init__.py', 'core_schema.py'):
        shutil.copy(published / name, package / name)
    shutil.copy(MODULE, package / '_pydantic_core.py')


def start_side(script, pure_dir):
    env = {k: v for k, v in os.environ.items() if k != 'PYTHONPATH'}
    env['PYTHONHASHSEED'] = '0'
    env['PYTHONDONTWRITEBYTECODE'] = '1'
    if pure_dir:
        env['PYTHONPATH'] = pure_dir
    return subprocess.Popen([sys.executable, script, '--child'], env=env, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)


def finish_side(name, proc):
    out, err = proc.communicate(timeout=240)
    if proc.returncode:
        sys.exit(f'child failed ({name}):\n{err[-4000:]}')
    return json.loads(out.splitlines()[-1])


def check_side(pure_dir):
    import pydantic  # both modules read its version once, which must not happen where few frames are left
    import pydantic_core

    origin = pydantic_core._pydantic_core.__file__
    assert bool(pure_dir) == origin.endswith('_pydantic_core.py'), origin
    if pure_dir:  # the version that all URLs of this run show must not come from a call that failed
        for frames in range(5):
            with contextlib.suppress(RecursionError):
                with_frames(frames, pydantic_core._pydantic_core._error_url_prefix)


def around(*texts):
    """The texts from a little before their first difference."""
    start = max(0, next((i for i, chars in enumerate(zip(*texts)) if len(set(chars)) > 1), min(map(len, texts))) - 200)
    return tuple(('...' if start else '') + text[start:start + 600] for text in texts)


def compare(script):
    with tempfile.TemporaryDirectory() as pure_dir:
        build_pure_package(pure_dir)
        sides = {'native': start_side(script, None), 'pure': start_side(script, pure_dir)}
        (native, lacks), (pure, _) = (finish_side(*side) for side in sides.items())
    keys = list(dict.fromkeys([*native, *pure]))
    different = [k for k in keys if native.get(k) != pure.get(k)]
    refusals = {k for k in different if k in native and is_refusal(pure.get(k), lacks.get(k, ()))}
    different = [k for k in different if k not in refusals]
    different += too_many(keys, {k for k in refusals if native[k] != ['crashed']})
    for key in different[:int(os.environ.get('SHOW', '15'))]:
        texts = around(str(native.get(key)), str(pure.get(key)))
        print(f'DIFF {key}\n  native: {texts[0]}\n  pure:   {texts[1]}')
    print(f'{len(keys) - len(different) - len(refusals)}/{len(keys)} cases identical, {len(different)} different, '
          f'{len(refusals)} refused by name')
    return 1 if different or not keys else 0


def group_of(key):
    """The group of a drawn case, or None."""
    match = re.match(r'\d+ drawn ([\w ]+) \|', key)
    return match and match[1]


def is_refusal(result, lacks):
    """Whether the pure module refused a case with one of the refusals that were drawn with it, word for word. A refusal
    of something that the case does not have compares nothing. It fails here even if it would do no harm."""
    if result is None or result[:2] != ['raised', 'NotImplementedError']:
        return False
    refusal = re.sub(r'^(.* the pattern .*) at position \d+$', r'\1', result[2], flags=re.DOTALL)
    return refusal in {f'pure pydantic_core does not implement {text}' for text in lacks}


def too_many(keys, refusals):
    """The groups in which the pure module refuses more than it may, because a refusal compares nothing."""
    from pydantic_drawn import EVERY, GROUPS

    drawn, refused = (collections.Counter(map(group_of, chosen)) for chosen in (keys, refusals))
    return [f'{refused[name]} of {drawn[name]} cases of the group {name!r} are refused, at most {part:.0%} may be'
            for name, (*_, part) in {**GROUPS, **EVERY}.items() if refused[name] > part * drawn[name]]


results, permitted = {}, {}
PURE = bool(os.environ.get('PYTHONPATH'))


def outcome(function):
    import pydantic_core

    try:
        return ['ok', repr(function())]
    except pydantic_core.ValidationError as exc:
        out = ['invalid', repr(exc.errors()), str(exc), repr(exc.errors(include_url=False, include_input=False))]
        try:
            return [*out, exc.json()]
        except Exception as other:
            return [*out, type(other).__name__]


def type_names(text):
    """The text of an error as Python code names a type. Only what the interpreter says of a value or of the operands of
    an operator changes, where it names a type of C code in full."""
    name = r"'pydantic_core\._pydantic_core\.(\w+)'"
    before = r"((?:unhashable type:|argument of type|object of type|instances of|cannot use| and) )"
    return re.sub(rf"{before}{name}|{name}(?= object (?:is|has|cannot) | and ')",
                  lambda found: f"{found[1] or ''}'{found[2] or found[3]}'", text)


def raised_by_case(exc):
    """Whether a `raise` of a function of these tests made this error. Then its text is what the case said."""
    trace = exc.__traceback__
    while trace and trace.tb_next:
        trace = trace.tb_next
    if not trace:
        return False
    code = trace.tb_frame.f_code
    return Path(code.co_filename).parent == Path(__file__).parent and dis.opname[code.co_code[trace.tb_lasti]] == 'RAISE_VARARGS'


def record(key, function, lacks=()):
    """Runs a case. `lacks` has the refusals of the pure module that this case permits."""
    said = False
    with warnings.catch_warnings(record=True) as caught:
        warnings.simplefilter('always')
        try:
            out = outcome(function)
        except Exception as exc:
            if type(exc) is NameError:  # a mistake in the case, on which both modules would agree
                raise
            kind = 'NotImplementedError' if isinstance(exc, NotImplementedError) else type(exc).__name__
            text = str(exc) if type(exc).__name__ != 'Speechless' else ''
            said = raised_by_case(exc)
            out = ['raised', kind, text if said else type_names(text)]
        except BaseException as exc:
            if type(exc).__name__ != 'PanicException':  # the native module crashed, so a refusal is the only answer
                raise
            out = ['crashed']
    notes = [f'{w.message} at {Path(w.filename).name}:{w.lineno}' for w in caught if 'Pydantic serializer' in str(w.message)]
    key = stable(f'{len(results):05} {key}')
    results[key] = [x if said else stable(x) for x in out] + [stable(x) for x in notes]
    if lacks:
        permitted[key] = [stable(text) for text in lacks]


def refused(key, function, option, native='ok'):
    """A case that the pure module must refuse with an error that names the option, because it cannot give the
    native answer. `native` is what the native module does: `ok` or the name of its error."""
    kind, shown, refusal = 'ok', '', False
    try:
        shown = repr(function())
    except Exception as exc:
        kind, shown, refusal = type(exc).__name__, str(exc), isinstance(exc, NotImplementedError)
    if PURE:
        kind = native if refusal and option in shown else f'{kind} {shown}, not a refusal of {option}'
    results[f'{len(results):05} refused {key}'] = kind


def check_comparison():
    """The comparison itself has to notice a silent answer, the refusal of another option and a changed text."""
    from pydantic_drawn import every_wrong_setting, urls
    from pydantic_schemas import lacking

    global PURE

    def refuse():
        raise NotImplementedError('no support for the option a')

    PURE = True
    for function in (lambda: None, refuse, lambda: '0x12', lambda: '0x34'):
        refused('option', function, 'the option a')
    refused('option', refuse, 'the option b')
    assert [text == 'ok' for text in results.values()] == [False, True, False, False, False], results

    # the address of an object is no difference, a text that looks like one is
    objects = [object(), lambda: None, b'<a at 0x1>', 'it\'s "0x1"', len]
    assert stable(repr([object(), object()])) == '[<object object at ?>, <object object at ?>]'
    assert stable(repr(objects)) == repr(objects).replace(hex(id(objects[0])), '?').replace(hex(id(objects[1])), '?')
    for text in ('abc at 0x12345678>', '<a at 0x12345678>', 'x...12345678>', '"<a at 0x12345678>', "'<a at 0x12345678>", '\'""<a at 0x12345678>'):
        for shown in (repr(text), repr(text.encode()), repr([text]), json.dumps(text), text.lstrip('<')):
            assert stable(shown) == shown, shown

    # a message of a function of the caller stays as it is
    for text, other in (('<order at 0x12>', '<order at 0x34>'), ("bad 'pydantic_core._pydantic_core.Url'", "bad 'Url'")):
        assert stable(type_names(text)) != stable(type_names(other)), text
    for said in ("'{}' object is not subscriptable", "unsupported operand type(s) for +: '{}' and 'int'", "for +: 'int' and '{}'", "unhashable type: '{}'"):
        assert type_names(said.format('pydantic_core._pydantic_core.Url')) == said.format('Url'), said

    # what a function of a case says stays as it is, also in the form of the interpreter or with an address
    def say(text):
        def function():
            raise TypeError(text)

        return function

    said = ["unhashable type: 'pydantic_core._pydantic_core.Url'", "unhashable type: 'Url'", 'order <memory at 0x12>', 'order <memory at 0x34>']
    for text in said:
        record('said', say(text))
    assert [result[2] for result in list(results.values())[-len(said):]] == said
    for function, by_case in ((say('x'), True), (lambda: None + 1, False)):
        try:
            function()
        except TypeError as exc:
            assert raised_by_case(exc) is by_case

    # a case is not refused for what it does not use
    flagged = {key: lacks for key, _, lacks in every_wrong_setting() if key.split()[0] in ('to_json', 'to_python', 'function')}
    for key in ('to_python serialize_as_any False', 'to_json polymorphic_serialization None', 'function polymorphic_serialization False'):
        assert not flagged[key], key
    assert flagged['to_json serialize_as_any True'] == ['serialize_as_any']
    assert not lacking({'type': 'str'}, {'strict': True}, ('validation',))
    assert not lacking({'type': 'str', 'discriminator': 5}, ways=('serialization',))
    assert not lacking({'type': 'tagged-union', 'choices': {}, 'discriminator': 'a'}, ways=('serialization',))
    assert lacking({'type': 'tagged-union', 'choices': {}, 'discriminator': 5}, ways=('serialization',)) == ['the alias 5']
    from pydantic_written import LACKING_FLAGS, later_calls, wrong_serializers

    for index in range(500):
        key, _, lacks = later_calls(random.Random(index))
        assert bool(lacks) == ("'type': 'date'" in key), key
        key, _, lacks = wrong_serializers(random.Random(index))
        assert not any(text.startswith('validation of') for text in lacks), key
        assert not key.startswith('function ') or set(lacks) <= LACKING_FLAGS, key

    # a drawn case may be refused for what it has, and for nothing else
    drawn = [urls(random.Random(index)) for index in range(500)]
    for text, shows in {"the URL scheme 'file'": r"\bfile[:']", 'IPv6 addresses in URLs': r'\[[:1]', "the internationalized host name 'xn--' in a URL": 'xn--(?!m)',
                        "the internationalized host name 'example.com' in a URL": None}.items():
        refusal = ['raised', 'NotImplementedError', f'pure pydantic_core does not implement {text}']
        permits = [shown for shown, *_ in drawn if shows and re.search(shows, shown)]
        assert [shown for shown, _, lacks in drawn if is_refusal(refusal, lacks)] == permits and bool(permits) == bool(shows), text
    assert is_refusal(['raised', 'NotImplementedError', "pure pydantic_core does not implement the pattern '(' at position 1"], lacking({'type': 'str', 'pattern': '('}))
    config = lacking({'type': 'str'}, {'coerce_numbers_to_str': 1})
    for text, permits in (("config setting 'coerce_numbers_to_str'=1", True), ("config setting 'coerce_numbers_to_str'=0", False),
                          ("config setting 'title'=1", False), ('serialize_as_any', False)):
        refusal = f'pure pydantic_core does not implement {text}'
        assert is_refusal(['raised', 'NotImplementedError', refusal], config) == permits, text
        assert not is_refusal(['raised', 'ValueError', refusal], config) and not is_refusal(['ok', refusal], config)

    try:
        record('mistake', lambda: no_such_name)
    except NameError:
        return
    raise AssertionError('a mistake in a case has to end the run')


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


def numbers(items):
    yield from items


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
    b'"a\\t\xff"', b'"\\u00e9\xff"', b'["\\ud83d\\ude00\\n\xff"]', b'{"\\\\\xc3": 1}',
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
        {'b': [], 'c': {}}, '\ud800', '😀é', memoryview(b'm'),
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


PATTERNS = [
    '[$]', '(?m)^a$', r'^\w+$', r'^\w$', r'\bb\b', r'\B', r'^[^\W_]+$', r'^\s$', r'^\d+$', r'\D', r'^\S+$', '^a$', '^a+$', r'\Aa\z',
    'a|^$', '^.$', '(?s)^.$', '(?i)^k$', '(?i)^[a-z]$', '(?i)^[^k]$', '(?i)^i$', '(?i:A)b', 'a(?i)b|C', '(?im-s)^A$', '^(?:ab)*$',
    '^(?P<x>a)(?<y>b)?$', '^a{2}$', '^a{1,}?$', '^a{0,2}$', r'^[\w.-]+@[\w-]+\.[a-z]{2,}$', '^[]a]$', '^[^]a]$', '^[a-]$', '^[-a]$',
    r'^[\]\\]$', '^[[:alpha:]]$', '^[[:^digit:]_]$', r'^\x{e9}\u0301?$', r'^\x61\t?$', r'^\.\-\/\ $', '^é$', '^(a|b|)$', '^#&~$', '',
]
UNKNOWN_PATTERNS = [r'\p{L}', r'\b{start}a', '(?x) a', '(?U)a+', '[a&&b]', '[a[b]]', '[a--b]', '[a~~b]', '(?i)[a-\u0131]', '(?i)[[:^lower:]]']
WRONG_PATTERNS = ['(?=ok)', '(?!a)b', '(?<=a)b', r'(a)\1', 'a{2,1}', 'a{', '{', '*a', '[b-a]', r'[a-\d]', '[a', '(a', 'a)', r'\Z', r'\e', r'\0',
                  '(?a)b', '(?i-i)a', '[]', 'a\\', '(?P<1>a)', r'\x{110000}', r'\ud800',
                  '^[[:digit:]]{500000}$|^a$', '(?i)[a-z]{40000}', '(?i)[^a-z]{7000}']
TEXTS = ['', 'a', 'b', 'A', 'ab', 'aB', 'aaa', 'a\n', 'a\nb', '\n', '$', '^', 'K', 'k', '\u212a', 'i', 'I', '\u0130', '\u0131', '\u017f', '_', '-', '.', ']',
         '\\', '5', '٣', '²', 'é', 'e\u0301', 'a\u0301', '\u203f', '\u200d', '\u24b6', '\x1c', '\x85', '\u2028', ' ', '.-/ ', 'a@b.co', 'é@b.co', '#&~', 'a b b']
URLS = ['https://sample.test/', 'https://sample.test', 'HTTP://A.test/x?y=1#z', ' https://a.test/', 'https:/a.test/', 'https:///a.test/',
        'https://a.test/b c', 'https://a.test/%zz', 'https://a.test/%2f', 'https://a.test/?q=[1]', 'https://u:p@a.test/', 'https://a.test:99999/',
        'mailto:a@b.test', 'x', '', 'https://a.test/#a b']


def without_input(validator, value):
    """How far the native module read an iterator before it failed shows in the input, and is not compared."""
    import pydantic_core

    try:
        return validator.validate_python(value)
    except pydantic_core.ValidationError as exc:
        return exc.errors(include_input=False)


def validator_cases():
    """Patterns, URLs, lengths after omitted items and alias options: here two engines disagree about valid input."""
    from pydantic_core import SchemaValidator
    from pydantic_core import core_schema as cs

    for pattern in PATTERNS:
        for engine in ('rust-regex', 'python-re'):
            schema = cs.str_schema(pattern=pattern, regex_engine=engine)
            for text in TEXTS:
                record(f'{engine} {pattern!r} {text!r}', lambda: SchemaValidator(schema).validate_python(text))
    for pattern in UNKNOWN_PATTERNS:
        refused(f'pattern {pattern!r}', lambda: SchemaValidator(cs.str_schema(pattern=pattern)).isinstance_python('a'),
                f'the pattern {pattern!r}')
    for pattern in WRONG_PATTERNS:
        refused(f'pattern {pattern!r}', lambda: SchemaValidator(cs.str_schema(pattern=pattern)).isinstance_python('a'),
                f'the pattern {pattern!r}', 'SchemaError')
    for flags in (0, re.I, re.M, re.A):
        compiled = SchemaValidator(cs.str_schema(pattern=re.compile(r'^\w(?=b)b$', flags)))
        for text in ('ab', 'AB', 'éb', 'ab\n', 'ab\nc'):
            record(f'compiled {flags} {text!r}', lambda: compiled.validate_python(text))

    for options in ({}, {'strict': True}, {'max_length': 21}, {'strict': True, 'allowed_schemes': ['https']}, {'preserve_empty_path': True}):
        validator = SchemaValidator(cs.url_schema(**options))
        either = SchemaValidator(cs.union_schema([cs.url_schema(**options), cs.str_schema()]))
        for url in URLS:
            record(f'url {options} {url}', lambda: validator.validate_python(url))
            record(f'url bytes {options} {url}', lambda: validator.validate_python(url.encode()))
            record(f'url json {options} {url}', lambda: validator.validate_json(json.dumps(url)))
            record(f'url or str {options} {url}', lambda: either.validate_python(url))
        record(f'url again {options}', lambda: validator.validate_python(validator.validate_python('https://a.test/')))
        record(f'url number {options}', lambda: validator.validate_python(3))

    omitted = cs.with_default_schema(cs.int_schema(), on_error='omit')
    replaced = cs.with_default_schema(cs.int_schema(), default=0)
    for limit in ({}, {'max_length': 1}, {'max_length': 2, 'min_length': 2}, {'max_length': 0}):
        schemas = {}
        for name, item in {'omit': omitted, 'int': cs.int_schema(), 'default': replaced}.items():
            schemas |= {
                f'list {name}': cs.list_schema(item, **limit), f'set {name}': cs.set_schema(item, **limit),
                f'frozenset {name}': cs.frozenset_schema(item, **limit), f'dict {name}': cs.dict_schema(item, item, **limit),
                f'tuple {name}': cs.tuple_schema([item, item], **limit),
                f'tuple tail {name}': cs.tuple_schema([item, cs.str_schema()], variadic_item_index=0, **limit),
                f'tuple rest {name}': cs.tuple_schema([item], variadic_item_index=0, **limit),
                f'list fast {name}': cs.list_schema(item, fail_fast=True, **limit), f'set fast {name}': cs.set_schema(item, fail_fast=True, **limit),
            }
        schemas['list'] = cs.list_schema(**limit)
        for name, schema in schemas.items():
            validator = SchemaValidator(schema)
            for value in [[1, 'x'], ['x', 1], [1, 2], [1, 1], ['x', 'y'], [], [1, 2, 'x', 3], (1, 'x'), (1, 2, 3), {1, 2}, {1: 1, 2: 'x'}, {'x': 1},
                          {1: 1, 2: 2}, {'x': 1, 1: 'x', 2: 3}, collections.deque([1, 2])]:
                record(f'{name} {limit} {value!r}', lambda: validator.validate_python(value))
            for value in ([1, 'x'], [1, 2]):
                record(f'{name} {limit} iterator {value!r}', lambda: without_input(validator, iter(value)))
                record(f'{name} {limit} json {value!r}', lambda: validator.validate_json(json.dumps(value)))

    field = cs.typed_dict_field(cs.int_schema(), validation_alias='b')
    for config in (None, {'validate_by_alias': False}, {'validate_by_name': True}, {'validate_by_alias': False, 'validate_by_name': False}):
        schemas = {
            'typed': cs.typed_dict_schema({'a': cs.typed_dict_field(cs.int_schema())}, config=config),
            'alias': cs.typed_dict_schema({'a': field}, config=config), 'empty': cs.typed_dict_schema({}, config=config),
            'fields': cs.model_fields_schema({'a': cs.model_field(cs.int_schema(), validation_alias='b')}),
            'dataclass': cs.dataclass_args_schema('D', [cs.dataclass_field('a', cs.int_schema(), validation_alias='b')]),
            'union': cs.union_schema([cs.typed_dict_schema({'a': field}), cs.int_schema()]),
        }
        for name, schema in schemas.items():
            validator = SchemaValidator(schema, config)
            for flags in [{}, {'by_alias': False}, {'by_name': False}, {'by_name': True}, {'by_alias': False, 'by_name': False},
                          {'by_alias': False, 'by_name': True}, {'by_alias': True, 'by_name': True}]:
                for value in ({'a': 1}, {'b': 2}, {'a': 1, 'b': 2}, 5):
                    key = f'{name} {config} {flags} {value!r}'
                    record(key, lambda: validator.validate_python(value, **flags))
                    record(f'{key} json', lambda: validator.validate_json(json.dumps(value), **flags))


def serializer_cases():
    """Unions, filters and equal keys, where a wrong choice drops data without an error."""
    from typing_extensions import Annotated, NotRequired, TypedDict

    import pydantic as p
    import pydantic_core
    from pydantic_core import PydanticSerializationUnexpectedValue, SchemaSerializer
    from pydantic_core import core_schema as cs

    int_, str_ = cs.int_schema(), cs.str_schema()

    def typed(fields, **options):
        return cs.typed_dict_schema({name: field if field['type'] == 'typed-dict-field' else cs.typed_dict_field(field)
                                     for name, field in fields.items()}, **options)

    def refuse(value):
        raise PydanticSerializationUnexpectedValue('refused')

    a, b = typed({'a': int_}), typed({'b': int_})
    optional = typed({'a': int_, 'b': cs.typed_dict_field(int_, required=False)})
    allowed = typed({'a': int_}, extra_behavior='allow')
    hidden = typed({'a': int_, 'b': cs.typed_dict_field(int_, serialization_exclude=True)})
    renamed = typed({'a': cs.typed_dict_field(int_, serialization_alias='z'),
                     'b': cs.typed_dict_field(int_, serialization_alias='z')}, config={'serialize_by_alias': True})
    x = typed({'tag': cs.literal_schema(['x']), 'a': int_})
    y = typed({'tag': cs.literal_schema(['y']), 'b': int_})
    schemas = {
        'a|b': cs.union_schema([a, b]), 'b|a': cs.union_schema([b, a]), 'part': cs.union_schema([optional, b]),
        'allowed': cs.union_schema([allowed, b]), 'hidden': cs.union_schema([hidden, a]), 'renamed': renamed,
        'renamed union': cs.union_schema([renamed, a]), 'loose': cs.union_schema([typed({'a': int_}, total=False), b]),
        'nested union': cs.union_schema([cs.union_schema([a, str_]), cs.union_schema([int_, b])]),
        'nested field': cs.union_schema([typed({'a': a}), typed({'a': b}), typed({'a': cs.nullable_schema(int_)})]),
        'lists': cs.union_schema([cs.list_schema(a), cs.list_schema(b), cs.dict_schema(str_, a)]),
        'list': cs.list_schema(cs.union_schema([a, b])), 'dict': cs.dict_schema(str_, cs.union_schema([a, b])),
        'numbers': cs.union_schema([int_, cs.float_schema(), str_]), 'float|a': cs.union_schema([cs.float_schema(), a]),
        'tuples': cs.union_schema([cs.tuple_schema([int_]), cs.tuple_schema([int_, str_]), cs.set_schema(int_)]),
        'refused': cs.union_schema([cs.any_schema(serialization=cs.plain_serializer_function_ser_schema(refuse)), a]),
        'wrapped': cs.union_schema([typed({'a': cs.int_schema(serialization=cs.wrap_serializer_function_ser_schema(
            lambda value, handler: handler(value), schema=int_))}), b]),
        'tag path': cs.tagged_union_schema({'x': a, 'y': b}, 'tag'), 'tagged': cs.tagged_union_schema({'x': x, 'y': y}, 'tag'),
        'tag deep': cs.tagged_union_schema({'x': allowed, 'y': b}, [['m', 0], ['tag']]),
        'tag function': cs.tagged_union_schema({'x': a, 'y': b, 1: int_}, lambda v: 'x' if 'a' in v else 'y'),
        'tag nested': cs.union_schema([cs.tagged_union_schema({'x': x, 'y': y}, 'tag'), a, str_]),
        'tag one': cs.tagged_union_schema({'x': a}, 'tag'), 'typed': a, 'typed allowed': allowed,
    }
    values = [{'a': 1}, {'b': 3}, {'a': 1, 'b': 2}, {'b': 2, 'a': 1}, {}, {'c': 1}, {'a': 'n'}, {'a': None}, {'a': {'b': 1}},
              {'a': {'a': 1}}, {'tag': 'x', 'a': 1}, {'tag': 'y', 'b': 3}, {'tag': 'y', 'a': 1}, {'tag': 'q', 'b': 3},
              {'tag': 'x', 'b': 3}, {'tag': ['x'], 'a': 1}, {'m': ['y'], 'b': 1}, {'m': 'y', 'a': 1}, [{'b': 1}], [{'a': 1}, {'b': 2}],
              {'k': {'b': 1}, 'l': {'a': 2, 'c': 3}}, {1: 2, 'a': 1}, 1, 1.5, True, Whole(2), Number.ONE, 's', None, float('nan'),
              (1,), (1, 's'), (1, 's', 2), ('s',), {1}, b'b']
    for name, schema in schemas.items():
        serializer = SchemaSerializer(schema)
        for value in values:
            record(f'{name} {value!r}', lambda: serializer.to_python(value))
            record(f'{name} mode json {value!r}', lambda: serializer.to_python(value, mode='json'))
            record(f'{name} to_json {value!r}', lambda: serializer.to_json(value))
        record(f'{name} silent', lambda: serializer.to_python({'c': 1}, warnings=False))
        record(f'{name} error', lambda: serializer.to_json({'c': 1}, warnings='error'))

    class One(p.BaseModel):
        kind: Literal['one'] = 'one'
        n: int = 0

    class Two(p.BaseModel):
        kind: Literal['two'] = 'two'
        n: Union[str, None] = None

    class More(One):
        extra: int = 5

    class Open(p.BaseModel):
        model_config = p.ConfigDict(extra='allow')
        n: int = 0

    @dataclasses.dataclass
    class Data:
        n: int = 0

    @dataclasses.dataclass
    class Child(Data):
        m: str = 'm'

    class Entry(TypedDict):
        n: int
        m: NotRequired[Union[One, Two]]

    annotations = {
        'models': Union[One, Two], 'reversed': Union[Two, One], 'chosen': Annotated[Union[One, Two], p.Field(discriminator='kind')],
        'open': Union[Open, One], 'dataclasses': Union[Data, Two], 'entries': Union[Entry, One, List[Entry]],
        'optional': Optional[Annotated[Union[Two, One], p.Field(discriminator='kind')]], 'model': One, 'dataclass': Data,
        'list': List[Union[int, One, Dict[str, Union[int, Two]]]],
    }
    broken, extended = One.model_construct(n='s'), One()
    del broken.__dict__['kind']
    extended.__dict__['cached'] = 7
    objects = {
        'one': One(n=3), 'two': Two(n='t'), 'more': More(), 'open': Open(n=1, z=[1]), 'data': Data(4), 'child': Child(),
        'broken': broken, 'extended': extended, 'wrong': One.model_construct(kind='two', n='s'), 'entry': {'n': 1},
        'entry one': {'n': 1, 'm': Two()}, 'entry wrong': {'n': 'x', 'm': Two.model_construct(n=4)}, 'number': 1, 'none': None,
        'dict': {'kind': 'two', 'n': 2}, 'list': [1, One(), {'k': Two(n='u')}, {'k': 's'}], 'space': types.SimpleNamespace(n=1),
    }
    for name, annotation in annotations.items():
        adapter = p.TypeAdapter(annotation)
        for label, value in objects.items():
            record(f'{name} {label}', lambda: adapter.dump_python(value))
            record(f'{name} {label} json', lambda: adapter.dump_python(value, mode='json', exclude_unset=True))
            record(f'{name} {label} to_json', lambda: adapter.dump_json(value))

    data = {'list': [{'a': 1, 'b': 2}, {'a': 3, 'b': 4}], 'numbers': [1, 2], 'tuple': (1, 2, 3),
            'dict': {'k': {'a': 1, 'b': [1, 2]}, 'l': {'a': 3}}, 'set': {1}}
    whole = {'list': cs.list_schema(cs.dict_schema(str_, int_)), 'numbers': cs.list_schema(int_),
             'tuple': cs.tuple_schema([int_], variadic_item_index=0), 'dict': cs.dict_schema(str_, cs.any_schema()),
             'set': cs.set_schema(int_)}
    filters = [
        {0: {'b'}, '__all__': True}, {0: True, '__all__': {'b'}}, {0: {'b'}, '__all__': {'a'}}, {0: {'b': True}, '__all__': {'b': {'c'}}},
        {0: {'b': {'c'}}, '__all__': {'b': True}}, {0: False, '__all__': {'a'}}, {0: None}, {0: ..., 1: {'a'}}, {0: 5, '__all__': {'a'}},
        {0: {'a'}, '__all__': 5}, {'__all__': {'a'}}, {'__all__': ...}, {'__all__': False}, {-1}, {-3}, {-1: {'a'}}, {-3: {'a'}, 1: {'b'}},
        {5}, {'x'}, {'__all__'}, set(), {}, frozenset({0}), [0], ['__all__'], 5, 'k', {'k'}, {'k': {'b'}}, {'k': {'b': {0}}},
        {'k': {'b': {-3}}, '__all__': {'a'}}, {'k': {'b': {0}}, '__all__': {'b': {1}}}, {True: {'a'}}, {1.0},
    ]
    for name, value in data.items():
        serializer = SchemaSerializer(whole[name])
        for chosen in filters:
            for side in ('include', 'exclude'):
                key = f'{name} {side} {chosen!r}'
                record(f'{key} to_json', lambda: pydantic_core.to_json(value, **{side: chosen}))
                record(f'{key} schema', lambda: serializer.to_python(value, **{side: chosen}))
                record(f'{key} schema to_json', lambda: serializer.to_json(value, **{side: chosen}))
        record(f'{name} both', lambda: serializer.to_python(value, include={0: {'a', 'b'}, 'k': ...}, exclude={'__all__': {'b'}}))
    record('empty list filter', lambda: pydantic_core.to_json([], exclude={-1}))

    class Frozen(p.BaseModel):
        model_config = p.ConfigDict(frozen=True)
        n: int

    Hashed = dataclasses.make_dataclass('Hashed', ['n'], frozen=True)
    ring = {'k': []}
    ring['k'].append(ring)
    anything = SchemaSerializer(cs.any_schema())
    for value in [*[v for v in VALUES if v is not object], ring, collections.OrderedDict(a=1), collections.Counter('aab'),
                  collections.deque([1, (2,)], maxlen=3), Frozen(n=1), Hashed(2), (Hashed(2), b'\xff'), bytearray(b'b'), {float('inf'): 1}, complex(1, 2)]:
        record(f'any {type(value).__name__} {value!r:.60}', lambda: anything.to_python(value))
        record(f'any json {value!r:.60}', lambda: anything.to_json(value))
        if type(value).__hash__:
            record(f'any key {value!r:.60}', lambda: anything.to_python({value: 1}))
            record(f'any json key {value!r:.60}', lambda: anything.to_json({value: 1}))
            record(f'key {value!r:.60}', lambda: pydantic_core.to_json({value: 1}))

    record('iterator', lambda: anything.to_json(iter([1, {2}])))
    record('iterator key', lambda: anything.to_json({iter([1]): 1}))
    for make in (iter, enumerate, numbers):
        record(f'iterator {make.__name__}', lambda: (anything.to_json(make([1, 2])), pydantic_core.to_jsonable_python(make([1, 2]))))
        record(f'iterator {make.__name__} as int', lambda: SchemaSerializer(cs.int_schema()).to_json(make([1, 2])))
    refused('iterator python', lambda: anything.to_python(iter([1])), 'python-mode serialization of iterators')
    refused('iterator python key', lambda: anything.to_python({iter([1]): 1}), 'python-mode serialization of iterators')

    text = cs.dict_schema(cs.any_schema(), cs.any_schema())
    for value in [{1: 'a', '1': 'b'}, {'1': 'b', 1: 'a', 1.0: 'c'}, {None: 1, 'None': 2}, {True: 1, 'true': {2: 1, '2': 1}},
                  [{Name.ONE: 1, 'x': 0, '1': 2}], {'k': {1.5: 'a', '1.5': 'b'}}]:
        for indent in (None, 2):
            record(f'equal keys {value!r} {indent}', lambda: pydantic_core.to_json(value, indent=indent))
        record(f'equal keys jsonable {value!r}', lambda: pydantic_core.to_jsonable_python(value))
        for name, schema in {'dict': text, 'any': cs.any_schema(), 'list': cs.list_schema(text),
                             'union': cs.union_schema([str_, text]), 'typed': typed({'k': text}, total=False),
                             'wrap': cs.any_schema(serialization=cs.wrap_serializer_function_ser_schema(
                                 lambda v, handler: handler(v), schema=text))}.items():
            record(f'equal keys {name} {value!r}', lambda: SchemaSerializer(schema).to_json(value))
            record(f'equal keys {name} python {value!r}', lambda: SchemaSerializer(schema).to_python(value, mode='json'))


def random_cases():
    """Random schemas, because the engines differ where rules meet: a default in a field of a choice of a union."""
    from pydantic_core import SchemaError, SchemaSerializer, SchemaValidator
    from pydantic_schemas import Drawer

    drawer = Drawer(int(os.environ.get('RANDOM_SEED', '989')))
    for index in range(int(os.environ.get('RANDOM_SCHEMAS', '2500'))):
        schema = drawer.schema(drawer.random.randint(1, 3))
        try:
            validator, serializer = SchemaValidator(schema), SchemaSerializer(schema)
            validator.title  # the pure module builds the schema only when it is needed
        except SchemaError:
            results[f'{len(results):05} random {index}'] = 'refused schema'
            continue
        for _ in range(4):
            value, text, options = drawer.value(3), drawer.text(3), drawer.validation()
            attributes, written = drawer.pick([True, None]), drawer.serialization()
            shown = f'{index} {schema} {value!r} {text}'
            record(f'random validate {options} {attributes} {shown}',
                   lambda: validator.validate_python(value, from_attributes=attributes, **options))
            if text is not None:
                record(f'random validate json {options} {shown}', lambda: validator.validate_json(text, **options))
            for mode in ('python', 'json'):
                record(f'random write {mode} {written} {shown}', lambda: serializer.to_python(value, mode=mode, **written))
            record(f'random write text {written} {shown}', lambda: serializer.to_json(value, **written))


def drawn_cases():
    """Cases at the borders of what the module accepts. RANDOM_SCALE draws more of them, RANDOM_GROUPS some groups."""
    from pydantic_drawn import EVERY, GROUPS

    seed, scale = os.environ.get('RANDOM_SEED', '989'), float(os.environ.get('RANDOM_SCALE', '1'))
    for name, (draw, count, _) in GROUPS.items():
        if name not in os.environ.get('RANDOM_GROUPS', name).split(','):
            continue
        for index in range(int(count * scale)):
            shown, function, *lacks = draw(random.Random(f'{seed} {name} {index}'))
            record(f'drawn {name} | {index} {shown}', function, *lacks)
    for name, (every, _) in EVERY.items() if scale else ():
        if name in os.environ.get('RANDOM_GROUPS', name).split(','):
            for shown, function, *lacks in every():
                record(f'drawn {name} | {shown}', function, *lacks)


class Tokens:
    """An iterator that fails when it is read too often, and counts how often it was read."""

    def __init__(self, *items):
        self.items, self.reads = items, 0

    def __iter__(self):
        return self

    def __next__(self):
        self.reads += 1
        if self.reads > len(self.items):
            raise RuntimeError('read too often')
        return self.items[self.reads - 1]

    def __repr__(self):
        return f'Tokens({self.items})'


class Named(str):
    """A text whose `str` differs from its characters."""

    def __str__(self):
        return 'shown'


class Mute(str):
    def __str__(self):
        raise ValueError('no text')


def wrong_schemas():
    int_ = {'type': 'int'}
    return [
        {'type': 'int', 'multiple_of': 0}, {'type': 'float', 'multiple_of': 0}, {'type': 'float', 'multiple_of': float('inf')}, {'type': 'float', 'multiple_of': -1.0},
        *[{'type': kind, option: limit, **({'items_schema': []} if kind == 'tuple' else {})} for kind in ('str', 'list', 'set', 'frozenset', 'dict', 'tuple')
          for option in ('min_length', 'max_length') for limit in (-1, 1.5, None, 2**64)],
        {'type': 'literal', 'expected': []}, {'type': 'union', 'choices': []}, {'type': 'enum', 'cls': Color, 'members': []}, {'type': 'chain', 'steps': []},
        {'type': 'default', 'schema': int_, 'on_error': 'default'}, {'type': 'default', 'schema': int_, 'default': 1, 'default_factory': lambda: 2},
        {'type': 'default', 'schema': {'type': 'default', 'schema': int_, 'on_error': 'omit'}, 'default': 1}, {'type': 'int', 'strict': 1}, {'type': 'str', 'to_lower': 'yes'},
        {'type': 'union', 'choices': [int_], 'mode': 'best'}, {'type': 'definition-ref', 'schema_ref': 'lost'}, {'type': 'url', 'allowed_schemes': []}, {'type': 5}, {},
    ]


def validator_boundary_cases():
    """Input at the borders of the rules, where a small mistake gives another answer without an error."""
    import pydantic_core as core
    from pydantic_core import SchemaValidator
    from pydantic_core import core_schema as cs

    def valid(key, schema, value, config=None, **options):
        record(f'{key} {value!r:.60} {options}', lambda: SchemaValidator(schema, config).validate_python(value, **options))
        try:
            text = json.dumps(value)
        except (TypeError, ValueError):
            return
        record(f'{key} json {text:.60} {options}', lambda: SchemaValidator(schema, config).validate_json(text, **options))

    for step, value in [(1.0, 1e10 + .1), (1e-4, 1e6), (.1, 1e-9), (.1, .3), (.5, 1e-10), (3, 1e300), (1e10, 1.0), (.1, float('inf'))]:
        valid(f'multiple of {step}', cs.float_schema(multiple_of=step), value)
        valid(f'multiple of {step}', cs.float_schema(multiple_of=step), -value)
    valid('int beyond float', cs.float_schema(strict=True), -2**1024)

    for pattern in ('(?ii)a', '(?i-i)a', '(?P<x>a)(?P<x>b)', '(?P<x>a)|(?P<x>b)'):
        refused(f'pattern {pattern}', lambda: SchemaValidator(cs.str_schema(pattern=pattern)).isinstance_python('a'), f'the pattern {pattern!r}', 'SchemaError')
    for pattern in (r'^\w+$', r'^\W+$', r'^[\w-]+$', r'a\b'):
        for text in ('\u1c89', '\u0897', 'a\u0897', 'é', '\u1c89-'):
            record(f'word {pattern} {ascii(text)}', lambda: SchemaValidator(cs.str_schema(pattern=pattern)).validate_python(text))

    refused('url with an encoded name', lambda: core.Url('http://test.xn--bcher-kva.example').unicode_host(), 'the internationalized host name')
    refused('url with a wrong encoded name', lambda: core.Url('http://XN--a.b'), 'the internationalized host name', 'ValidationError')
    for url in ('http://0x1234', 'http://192.00.2.1', 'http://1.2.3', 'http://256.1.1.1', 'http://a.0x1', 'http://a.b.09', 'http://192.0.2.1', 'http://1.2.3.4.b',
                'http://x:@host', 'http://:@host', 'http://@host', 'http://:p@host'):
        record(f'url {url}', lambda: (lambda u: (str(u), u.username, u.password, u.host, u.unicode_host(), u.unicode_string()))(core.Url(url)))

    def mode(value, info):
        return info.mode, value

    text = cs.is_instance_schema(str)
    for key, schema in {'two steps': cs.chain_schema([cs.str_schema(), text]), 'first step': cs.chain_schema([text, cs.str_schema()]),
                        'nested': cs.chain_schema([cs.chain_schema([cs.str_schema(), text]), text]),
                        'told': cs.chain_schema([cs.str_schema(), cs.with_info_plain_validator_function(mode)]),
                        'tuple': cs.chain_schema([cs.list_schema(), cs.tuple_schema([cs.int_schema()], strict=True)])}.items():
        valid(f'chain {key}', schema, 'x')
        valid(f'chain {key}', schema, [1])

    for key, fields in (('typed-dict', {'a': {**cs.typed_dict_field(cs.int_schema()), 'validation_alias': None}}), ('model-fields', {'a': {**cs.model_field(cs.int_schema()), 'validation_alias': None}}),
                        ('dataclass-args', [{**cs.dataclass_field('a', cs.int_schema()), 'validation_alias': None}])):
        schema = {'type': key, 'fields': fields, **({'dataclass_name': 'D'} if key == 'dataclass-args' else {})}
        refused(f'{key} with the alias None', lambda: SchemaValidator(schema).validate_python({'a': 1}), 'the alias None', 'SchemaError')

    refused('a setting of another type than its default', lambda: SchemaValidator(cs.str_schema(), {'coerce_numbers_to_str': 0.0}).validate_python('a'),
            "'coerce_numbers_to_str'=0.0", 'SchemaError')
    a = Named('a')
    for key, schema in (('name', cs.typed_dict_schema({a: cs.typed_dict_field(cs.int_schema())}, cls_name=a)), ('discriminator', cs.tagged_union_schema({'b': cs.int_schema(), 'c': cs.str_schema()}, a)),
                        ('path', cs.tagged_union_schema({'b': cs.int_schema(), 'c': cs.str_schema()}, [[a, 0], ['b', a]])), ('reference', cs.definition_reference_schema(a)),
                        ('extra', cs.typed_dict_schema({}, extra_behavior=a)), ('field', cs.typed_dict_schema({a: {'type': 'typed-dict-field', 'schema': {'type': 'nope'}}}))):
        record(f'text of another type as {key}', lambda: SchemaValidator(schema).validate_python({'a': 'x'}))
    record('text of another type as title', lambda: SchemaValidator(cs.int_schema(), {'title': a}).validate_python('x'))
    record('text of another type as error', lambda: core.PydanticKnownError(a))

    to_r = cs.definition_reference_schema('r')
    early = cs.definitions_schema(cs.list_schema(cs.definition_reference_schema('s')), [
        {**to_r, 'ref': 's'}, {**cs.union_schema([(cs.definition_reference_schema('s'), 'label'), cs.int_schema()]), 'ref': 'r'}])
    record('title with a definition named before its target', lambda: SchemaValidator(early).validate_python(1))
    for kind in ('nullable', 'default'):
        endless = cs.definitions_schema(cs.definition_reference_schema('r'), [{'type': kind, 'schema': cs.definition_reference_schema('r'), 'ref': 'r'}])
        record(f'endless {kind}', lambda: SchemaValidator(endless).validate_python(1))

    for value in (1, 'x', None):
        for options in ({}, {'validate_default': True}, {'validate_default': True, 'on_error': 'omit'}, {'on_error': 'default'}, {'default_factory': lambda: 2}):
            schema = {**cs.with_default_schema(cs.int_schema(), default=value), **options}
            record(f'default {value!r} {[*options.items()][:2]!r:.60}', lambda: SchemaValidator(schema).get_default_value())

    int_, limits = cs.int_schema(), {'max_length': 1}
    for key, schema in {'tuple': cs.tuple_schema([int_]), 'tuple of two': cs.tuple_schema([int_, int_]), 'tuple tail': cs.tuple_schema([int_], variadic_item_index=0, **limits),
                        'tuple middle': cs.tuple_schema([int_, int_, cs.str_schema()], variadic_item_index=1, max_length=2), 'list': cs.list_schema(int_, **limits),
                        'set': cs.set_schema(int_, **limits), 'frozenset': cs.frozenset_schema(int_, max_length=9), 'plain list': cs.list_schema(**limits)}.items():
        for items in ((), (1,), (1, 2), (1, 2, 3), (1, 'x', 3)):
            source = Tokens(*items)
            record(f'iterator {key} {items}', lambda: SchemaValidator(schema).validate_python(source))
            record(f'iterator {key} {items} reads', lambda: source.reads)

    for depth in (199, 200, 201, 202):
        for text in ('[' * depth + '1' + ']' * depth, '{"a":' * depth + '1' + '}' * depth, '[' * depth + r'"\u00e9"' + ']' * depth):
            record(f'depth {depth} {text[:3]} {text[depth:depth + 3]}', lambda: core.from_json(text))
            record(f'depth {depth} {text[:3]} {text[depth:depth + 3]} schema', lambda: SchemaValidator(cs.any_schema()).validate_json(text))
    for digits in (4299, 4300, 4301):
        for text in ('1' * digits, '-' + '1' * digits, f'[{"1" * digits}]', '"' + '1' * digits + '"', '1' * digits + '.5'):
            record(f'digits {digits} {text[:2]} {text[-2:]}', lambda: core.from_json(text))
            record(f'digits {digits} {text[:2]} {text[-2:]} int', lambda: SchemaValidator(int_).validate_json(text))
    for mode_ in ('all', 'keys', 'none', True, False, 'some', '', None, 1):
        record(f'cache mode {mode_!r}', lambda: core.from_json('x' if mode_ == 'some' else '1', cache_strings=mode_))

    for text in ('\x1c1', '1\x1f', '\u20031', '\x851', ' 1_0', '1_0 ', '1_0', '1.' + '0' * 4300, '1.' + '0' * 4301 + '1', '0' * 4300 + '1', '-' + '0' * 4301 + '1', '1' * 4301, ' x\x1c'):
        for schema in (int_, cs.float_schema(), cs.str_schema(strip_whitespace=True)):
            for value in (text, text.encode()):
                record(f'space {schema} {value[:9]!r} {len(value)}', lambda: SchemaValidator(schema).validate_python(value))

    for cls in (Color, Name, Number, Plain):
        for value in (cls(next(iter(cls)).value), next(iter(cls)).value, 'none'):
            for config in ({'use_enum_values': True}, {}):
                valid(f'enum {cls.__name__} {config}', cs.enum_schema(cls, list(cls)), value, config)

    for schema in wrong_schemas():
        for key, chosen in (('', schema), ('nested ', {'type': 'list', 'items_schema': schema})):
            record(f'wrong schema {key}{schema!r:.120}', lambda: SchemaValidator(chosen).title)


def serializer_boundary_cases():
    """Values, options and schemas at the borders of the rules for output."""
    from pydantic_core import SchemaSerializer, to_json, to_jsonable_python
    from pydantic_core import core_schema as cs

    int_ = cs.int_schema()

    def written(key, value, **options):
        for function in (to_json, to_jsonable_python):
            record(f'{key} {function.__name__} {value!r:.80} {options}', lambda: function(value, **options))

    for schema in wrong_schemas():
        for key, chosen in (('', schema), ('nested ', {'type': 'list', 'items_schema': schema})):
            if schema.get('type') != 'chain':  # the native module ends with a panic
                record(f'wrong schema {key}{schema!r:.120} to_json', lambda: SchemaSerializer(chosen).to_json([]))

    source = [{'a': 1, 'b': 2}, {'a': 3, 'b': 4}, 5]
    for options in ({'exclude': {0}}, {'include': {0: {'a'}}}, {'exclude': {'__all__': {'a'}}}, {'include': {1, 2}, 'exclude': {1: {'b'}}}, {'exclude': {-1}},
                    {'include': {-1: {'a'}}}, {'exclude': {'x'}}, {'exclude': {1.0}}, {'include': set()}):
        for value in (lambda: iter(source), lambda: (item for item in source), lambda: {'k': iter(source)}):
            chosen = {side: {'k': given} for side, given in options.items()} if isinstance(value(), dict) else options
            key = f'iterator filter {chosen} {type(value()).__name__}'
            for function in (to_json, to_jsonable_python, SchemaSerializer(cs.any_schema()).to_json):
                record(f'{key} {function.__qualname__}', lambda: function(value(), **chosen))

    def by_alias(value, info):
        return info.by_alias

    record_ = dataclasses.make_dataclass('Record', ['n'])
    model = type('Model', (), {'total': 5, '__pydantic_fields_set__': {'n'}, '__pydantic_extra__': None})()
    model.n = 1
    computed, asked = [cs.computed_field('total', int_, alias='')], cs.plain_serializer_function_ser_schema(by_alias, info_arg=True)
    fields = {'typed': (cs.typed_dict_schema({'n': cs.typed_dict_field(int_, serialization_alias='')}), {'n': 1}),
              'model': (cs.model_schema(type(model), cs.model_fields_schema({'n': cs.model_field(int_, serialization_alias='')}, computed_fields=computed)), model),
              'dataclass': (cs.dataclass_schema(record_, cs.dataclass_args_schema('Record', [cs.dataclass_field('n', int_, serialization_alias='')]), ['n']), record_(1)),
              'info': (cs.any_schema(serialization=asked), 1)}
    for key, (schema, value) in fields.items():
        for config in (None, {'serialize_by_alias': True}):
            for flag in ({}, {'by_alias': None}, {'by_alias': True}, {'by_alias': False}):
                serializer = SchemaSerializer(schema if config is None or key == 'info' else {**schema, 'config': config}, config)
                record(f'alias {key} {config} {flag}', lambda: (serializer.to_json(value, **flag), serializer.to_python(value, **flag)))

    def rules(value, info):
        return sorted(info.__dict__), info.include, info.exclude

    listed = cs.list_schema(cs.any_schema(serialization=cs.plain_serializer_function_ser_schema(rules, info_arg=True)))
    for options in ({'exclude': {0: None}}, {'include': {'__all__': None}}, {'include': {0: {1}}}, {}):
        record(f'filter rules {options}', lambda: SchemaSerializer(listed).to_python([1], **options))

    def named(owner, value, info):
        return info.field_name

    asked = cs.any_schema(serialization=cs.plain_serializer_function_ser_schema(named, is_field_serializer=True, info_arg=True))
    record('field name of another text type', lambda: SchemaSerializer(
        cs.typed_dict_schema({}, extra_behavior='allow', extras_schema=asked)).to_python({Named('a'): 1, 'b': 2}))
    for name in (Named('a'), Mute('a')):
        for part in (int_, {'type': 'nope'}):
            record(f'field name {type(name).__name__} {part}', lambda: SchemaSerializer(cs.typed_dict_schema({name: cs.typed_dict_field(part)})).to_json({name: 'v'}))

    odd = [float('inf'), float('-inf'), float('nan'), 1.5]
    for inf_nan in ('null', 'constants', 'strings', 'none', '', None):
        for value in [odd, {key: key for key in odd}, float('inf'), {'k': (float('nan'),)}]:
            written('non-finite', value, inf_nan_mode=inf_nan)
            for schema in (cs.any_schema(), cs.list_schema(cs.float_schema()), cs.dict_schema(cs.float_schema(), cs.float_schema())):
                config = {'ser_json_inf_nan': inf_nan}
                for name, options in {'to_json': {}, 'to_python': {'mode': 'json'}}.items():
                    record(f'non-finite {name} {schema} {config} {value}', lambda: getattr(SchemaSerializer(schema, config), name)(value, **options))
    for option in ('timedelta_mode', 'temporal_mode', 'bytes_mode', 'inf_nan_mode'):
        written('unknown mode', 1, **{option: 'other'})

    for seconds in (61, -61, 29.5, 30, 60, 3599, -3599, 86399, 0, 0.5):
        zone = datetime.timezone(datetime.timedelta(seconds=seconds))
        for value in (datetime.time(0, 1, 2, tzinfo=zone), datetime.datetime(2024, 1, 2, 3, 4, 5, 6, tzinfo=zone)):
            written(f'offset {seconds}', value)
            written(f'offset {seconds}', {value: 1})
    for value in (-1j, complex(float('inf'), float('nan')), complex(-0.0, 1), complex(1, -0.0), complex(1.5, 1e-7), complex(float('nan'), float('-inf')), 0j, complex(1e20, 2)):
        written('complex', value)
        written('complex', {value: 1})

    tagged = cs.tagged_union_schema({'x': int_, 'y': cs.str_schema()}, 'tag')
    for value in ({'tag': ['x']}, {'tag': {}}, {'tag': {1}}, {'tag': None}, {}):
        for key, schema in {'': tagged, 'nested ': cs.union_schema([tagged, int_]), 'list ': cs.list_schema(tagged)}.items():
            for name in ('to_json', 'to_python'):
                record(f'tag {key}{name} {value}', lambda: getattr(SchemaSerializer(schema), name)([value] if key == 'list ' else value))


def sibling_cases():
    """A field or a tag with the name of a key of a schema does not hide the definitions of its siblings."""
    from pydantic import BaseModel, Field

    class Item(BaseModel):
        x: int

    for name in ('schema', 'type', 'other'):
        def made():
            from pydantic import create_model

            box = create_model('Box', **{name: (str, ...), 'child': (Item, ...), 'again': (Item, ...)})
            return box.model_validate({name: 'v', 'child': {'x': '5'}, 'again': {'x': 1}}).model_dump()

        record(f'sibling of a field {name}', made)

        def tagged():
            from pydantic import create_model

            first = create_model('First', kind=(Literal[name], ...), child=(Item, ...))
            second = create_model('Second', kind=(Literal['b'], ...), child=(Item, ...))
            box = create_model('Box', pick=(Union[first, second], Field(discriminator='kind')), child=(Item, ...))
            return box.model_validate({'pick': {'kind': name, 'child': {'x': 1}}, 'child': {'x': 2}}).model_dump()

        record(f'sibling of a choice {name}', tagged)


def reused_cases():
    """A caller may change its dicts and lists after it has made a validator or a serializer."""
    from pydantic_core import SchemaSerializer, SchemaValidator
    from pydantic_core import core_schema as cs

    def reused(key, build, change, run):
        built, given = build()
        change(given)
        record(f'reused {key}', lambda: run(built))

    def validator(schema, config=None):
        return lambda: (lambda given: (SchemaValidator(*given), given))((schema(), config and dict(config)))

    def serializer(schema, config=None):
        return lambda: (lambda given: (SchemaSerializer(*given), given))((schema(), config and dict(config)))

    reused('type', validator(cs.int_schema), lambda g: g[0].update(type='str'), lambda v: v.validate_python('1'))
    reused('pickled', validator(cs.int_schema), lambda g: g[0].update(type='str'), lambda v: pickle.loads(pickle.dumps(v)).validate_python('1'))
    reused('nested', validator(lambda: cs.list_schema(cs.int_schema())), lambda g: g[0]['items_schema'].update(type='str'), lambda v: v.validate_python(['1']))
    reused('strict', validator(cs.int_schema, {'strict': False}), lambda g: g[1].update(strict=True), lambda v: v.validate_python('1'))
    reused('literal', validator(lambda: cs.literal_schema([1, 2])), lambda g: g[0]['expected'].append(3), lambda v: v.validate_python(3))
    def refusing(kind, context, **message):
        return lambda: cs.union_schema([cs.int_schema()], auto_collapse=False, custom_error_type=kind, custom_error_context=context, **message)

    reused('custom context', validator(refusing('mine', {'a': 1}, custom_error_message='m {a}')),
           lambda g: g[0]['custom_error_context'].update(a=2), lambda v: v.validate_python('x'))
    reused('known context', validator(refusing('greater_than', {'gt': 1})),
           lambda g: g[0]['custom_error_context'].update(gt=2), lambda v: v.validate_python('x'))
    reused('default object', validator(lambda: cs.with_default_schema(cs.list_schema(), default=[1])), lambda g: g[0]['default'].append(2),
           lambda v: v.get_default_value().value)
    reused('field named default', validator(lambda: cs.typed_dict_schema({'default': cs.typed_dict_field(cs.int_schema())})),
           lambda g: g[0]['fields']['default']['schema'].update(type='str'), lambda v: v.validate_python({'default': '1'}))
    reused('added serialization', serializer(cs.any_schema), lambda g: g[0].update(serialization={'type': 'to-string'}), lambda z: z.to_json(1))
    reused('inf mode', serializer(cs.float_schema, {'ser_json_inf_nan': 'null'}), lambda g: g[1].update(ser_json_inf_nan='constants'),
           lambda z: z.to_json(float('inf')))

    def shared():
        ref = cs.definition_reference_schema('n')
        node = cs.typed_dict_schema({'next': cs.typed_dict_field(cs.nullable_schema(ref)), 'other': cs.typed_dict_field(ref, required=False)}, ref='n')
        schema = cs.definitions_schema(ref, [node])
        ring = cs.any_schema(metadata={})
        ring['metadata']['ring'] = ring
        loop = cs.list_schema(cs.int_schema(), metadata={'parts': []})
        loop['metadata']['parts'].append(loop)
        return (SchemaValidator(schema).validate_python({'next': {'next': None}}), SchemaSerializer(ring).to_json(1),
                SchemaValidator(loop).validate_python([1]))

    record('reused recursive parts', shared)

    deep = cs.int_schema()
    for _ in range(1500):
        deep = cs.list_schema(deep)
    for key, use in (('validator', lambda: SchemaValidator(deep).title), ('serializer', lambda: SchemaSerializer(deep).to_python([]))):
        refused(f'reused schema too deep for a {key}', use, 'deeper than this interpreter allows')


def configured_cases():
    """The rules stay as they were when a caller changes the configuration. A function of the caller sees the change."""
    from pydantic_core import SchemaValidator
    from pydantic_core import core_schema as cs

    for given in ({'title': 'A', 'strict': False}, {}, None):
        for kind, config in (('config', given), ('schema config', None)):
            seen = []
            told = cs.with_info_plain_validator_function(lambda value, info: seen.append(info.config) or dict(info.config or {}))
            fields = cs.typed_dict_schema({'a': cs.typed_dict_field(told), 'b': cs.typed_dict_field(cs.int_schema())}, **({'config': given} if config is None else {}))
            built = SchemaValidator(fields, config)
            if given is not None:
                given.update(title='B', strict=True)
            record(f'configured {kind} {given}', lambda: (built.validate_python({'a': 1, 'b': '1'}), seen[-1] is given, built.title))


def repeated_cases():
    """A call that failed leaves nothing behind that a later call takes for an answer."""
    from pydantic_core import SchemaSerializer, SchemaValidator
    from pydantic_core import core_schema as cs
    from pydantic_written import Child, Model

    ref = cs.definition_reference_schema
    known = cs.model_schema(Model, cs.model_fields_schema({'a': cs.model_field(cs.int_schema())}), ref='known')
    dated = cs.model_schema(Model, cs.model_fields_schema({'a': cs.model_field(cs.date_schema())}), ref='dated')
    choices = cs.union_schema([cs.list_schema(ref('dated')), cs.dict_schema(cs.str_schema(), ref('known'))])
    written = SchemaSerializer(cs.definitions_schema(choices, [known, dated]))
    for call in ('first', 'second', 'third'):
        refused(f'{call} call of a serializer with a date', lambda: written.to_json({'x': Child({'a': 1, 'b': 2})}), "serialization of schema type 'date'")

    # a list asks its items whether a union tries it again, so this one asks itself
    node = cs.list_schema(cs.nullable_schema(ref('node')), ref='node')
    for name, value in (('list', [[None]]), ('dict', {'x': Child({'a': 1, 'b': 2})})):
        for choices in ([ref('node'), cs.dict_schema(cs.str_schema(), ref('known'))], [cs.dict_schema(cs.str_schema(), ref('known')), ref('node')], [ref('node'), cs.list_schema(ref('known'))]):
            asking = SchemaSerializer(cs.definitions_schema(cs.union_schema(choices), [known, node]))
            record(f'union of {len(choices)} with a recursive list and a {name} {choices[-1]}', lambda: (asking.to_json(value), asking.to_json(value)))

    # the error of a union names its choices, here a list of lists that are defined after it
    lists = [cs.list_schema(ref(f'list{index + 1}'), ref=f'list{index}') for index in range(9)]
    named = cs.definitions_schema(ref('union'), [cs.union_schema([ref('list0'), cs.int_schema()], ref='union'), *lists, cs.list_schema(ref='list9')])
    for frames in range(5, 45):
        built = SchemaValidator(named)
        built.validate_python(1)
        with contextlib.suppress(Exception):
            with_frames(frames, lambda: built.validate_python('x'))
        record(f'names after a call with {frames} frames', lambda: built.validate_python('x'))


def endless(value, *rest):
    return endless(value)


class Endless:
    __index__ = __float__ = __str__ = __repr__ = __hash__ = lambda self: endless(self)


def full_stack_cases():
    """A RecursionError may come from the frames that the pure module needs and the native module does not. So it is
    refused before it can lead to a default value, an omitted item or another way to write. This refuses on purpose
    also what would be safe, such as a function of the caller that raises the error itself."""
    from pydantic_core import SchemaSerializer, SchemaValidator
    from pydantic_core import core_schema as cs

    def full(*args):
        raise RecursionError('the stack is full')

    call = cs.no_info_plain_validator_function(full)
    for key, schema, value, native in (
            ('omitted item', cs.list_schema(cs.with_default_schema(call, on_error='omit')), [1], 'ok'),
            ('default', cs.with_default_schema(call, default=5, on_error='default'), 1, 'ok'),
            ('next choice', cs.union_schema([cs.lax_or_strict_schema(cs.int_schema(), call), cs.str_schema()]), 1, 'ok'),
            ('function alone', call, 1, 'RecursionError')):
        refused(f'full stack {key}', lambda: SchemaValidator(schema).validate_python(value), TOO_DEEP, native)
    written = cs.any_schema(serialization=cs.plain_serializer_function_ser_schema(full))
    refused('full stack serializer', lambda: SchemaSerializer(written).to_json(1), TOO_DEEP, 'PydanticSerializationError')


def endless_cases():
    """A function of the caller that calls itself without end fills the stack. The pure module may answer as the native
    module does only where no default value and no other choice can hide that."""
    from pydantic_core import SchemaSerializer, SchemaValidator, to_json, to_jsonable_python
    from pydantic_core import core_schema as cs

    class Items:
        __repr__ = lambda self: 'Items()'

        def __iter__(self):
            yield 1
            endless(1)

    class Reached:
        __getattr__ = __getitem__ = endless
        __repr__ = lambda self: 'Reached()'

    call, number, attribute = cs.no_info_plain_validator_function(endless), cs.int_schema(), {'a': cs.model_field(cs.int_schema())}
    for schema, value in ((call, lambda: 1), (cs.with_default_schema(call, default=5, on_error='default'), lambda: 1), (cs.list_schema(cs.with_default_schema(call, on_error='omit')), lambda: [1]),
                          (cs.union_schema([call, number]), lambda: 1), (cs.union_schema([cs.lax_or_strict_schema(number, call), cs.str_schema()]), lambda: 1), (number, Endless), (cs.float_schema(), Endless),
                          (cs.bool_schema(), Endless), (cs.literal_schema([1]), Endless), (cs.list_schema(), Items), (cs.list_schema(number), Items), (cs.model_fields_schema(attribute, from_attributes=True), Reached),
                          (cs.typed_dict_schema({'a': cs.typed_dict_field(number, validation_alias=['b', 'c'])}), lambda: {'b': Reached()}), (cs.tagged_union_schema({'x': number, 'y': number}, endless), lambda: 1)):
        record(f'endless {schema} {value.__name__}', lambda: SchemaValidator(schema).validate_python(value()), [TOO_DEEP])
        record(f'endless isinstance {schema} {value.__name__}', lambda: SchemaValidator(schema).isinstance_python(value()), [TOO_DEEP])
    written = cs.any_schema(serialization=cs.plain_serializer_function_ser_schema(endless))
    for schema in (written, cs.union_schema([written, number]), cs.tagged_union_schema({'x': number, 'y': cs.str_schema()}, endless)):
        for name, write in (('text', lambda: SchemaSerializer(schema).to_json(1)), ('python', lambda: SchemaSerializer(schema).to_python(1)), ('json', lambda: SchemaSerializer(schema).to_python(1, mode='json'))):
            record(f'endless {name} {schema}', write, [TOO_DEEP])
    for name, write in (('unknown', lambda: to_json(Endless())), ('shown', lambda: to_json(Endless(), serialize_unknown=True)), ('attribute', lambda: to_json(Reached())),
                        ('fallback', lambda: to_json(object(), fallback=endless)), ('python fallback', lambda: to_jsonable_python(object(), fallback=endless))):
        record(f'endless {name}', write, [TOO_DEEP])


class Stored(bytes):
    """Bytes whose methods tell of other content than the bytes themselves."""

    def decode(self, *args):
        return '0'

    def __bytes__(self):
        return b'8'


class Held(bytearray):
    decode, __bytes__ = Stored.decode, Stored.__bytes__


class Told(str):
    def encode(self, *args):
        return b'9'

    def isascii(self):
        return False


def stored_cases():
    """The content of a text or of bytes is read from the object, whatever its class defines."""
    from pydantic_core import SchemaSerializer, SchemaValidator, Url, from_json, to_json, to_jsonable_python
    from pydantic_core import core_schema as cs

    for value in (Stored(b'1'), Held(b'1'), Told('1')):
        name = type(value).__name__
        for schema in (cs.int_schema(), cs.float_schema(), cs.bool_schema(), cs.str_schema(), cs.str_schema(max_length=3), cs.url_schema(),
                       cs.literal_schema(['1']), cs.union_schema([cs.int_schema(), cs.str_schema()])):
            record(f'stored {name} {schema}', lambda: SchemaValidator(schema).validate_python(value))
            record(f'stored {name} json {schema}', lambda: SchemaValidator(schema).validate_json(value))
        record(f'stored {name} from_json', lambda: from_json(value))
        record(f'stored {name} to_json', lambda: (to_json(value), to_jsonable_python(value), to_json({value: value})))
        record(f'stored {name} written', lambda: SchemaSerializer(cs.any_schema()).to_json(value))
        record(f'stored {name} url', lambda: str(Url(value)))
        record(f'stored {name} entries', lambda: SchemaValidator(cs.dict_schema(cs.int_schema(), cs.int_schema())).validate_python({value: value}))
        record(f'stored {name} field', lambda: SchemaValidator(cs.typed_dict_schema({'1': cs.typed_dict_field(cs.int_schema())})).validate_python({value: value}))
    alias = cs.typed_dict_schema({'a': cs.typed_dict_field(cs.int_schema(), validation_alias=Told('b'))}, extra_behavior='allow')
    record('stored alias', lambda: SchemaValidator(alias).validate_python({'b': 1, Told('c'): 2}))


def built_url_cases():
    """A URL is built from the values that were checked."""
    from pydantic_core import Url

    class Port:
        def __index__(self):
            return 8080

        def __str__(self):
            return '80'

    class Number(int):
        def __str__(self):
            return '80'

    class Part(str):
        def __str__(self):
            return 'y'

        def __format__(self, spec):
            return 'y'

        def __bool__(self):
            return False

    for parts in ({'port': Port()}, {'port': Number(8080)}, {'port': True}, {'port': -1}, {'port': -2**70}, {'port': 65536}, {'port': 2**70}, {'port': '1'},
                  {'host': Part('x')}, {'scheme': Part('http')}, {'username': Part('u'), 'password': Part('p')}, {'password': Part('')},
                  {'path': Part('p'), 'query': Part('q'), 'fragment': Part('f')}):
        record(f'built url {[*parts]} {[str.__str__(v) if isinstance(v, str) else type(v).__name__ for v in parts.values()]} {parts.get("port") if type(parts.get("port")) is int else ""}',
               lambda: str(Url.build(**{'scheme': 'http', 'host': 'x', **parts})))


def count_cases():
    """Only ASCII digits are a repetition count."""
    from pydantic_core import SchemaValidator
    from pydantic_core import core_schema as cs

    for pattern in ('x{\uff10}', 'x{1,\uff12}', 'x{\u0663,}'):
        refused(f'pattern {ascii(pattern)}', lambda: SchemaValidator(cs.str_schema(pattern=pattern)).validate_python(pattern),
                f'the pattern {pattern!r}', 'SchemaError')


def midpoint_cases():
    """A float that is halfway between two shortest texts."""
    from pydantic_core import PydanticKnownError, to_json

    rng = random.Random(989)
    near = [1.3076622631878654e+65, 1.3588129002659584e-245, 3.4492932658871003e+180, 1.7706146115181413e+137, 1.6173470704192264e-37]  # up to 35 digits agree with the middle
    exact = [2**50 + .25, 2**50 + .75, 2**49 + .125, 2**52 + .5, 2.0**60, 1e22, 1e23, 5e-324, .1, 100.0, 1e16]
    drawn = [(rng.getrandbits(53) | 1) * 2.0**rng.randint(-60, 20) for _ in range(300)]
    drawn += [2.0**rng.randint(44, 56) + rng.randint(0, 64) / 8 for _ in range(300)]
    strange = decimal.Context(prec=1, rounding=decimal.ROUND_UP, Emin=0, Emax=0, traps=[*decimal.DefaultContext.traps])
    for value in near + exact + drawn:
        for given in (value, -value):
            for context in (decimal.DefaultContext, strange):  # the one of the caller has no influence
                with decimal.localcontext(context):
                    record(f'midpoint {given!r}', lambda: (to_json(complex(given)), to_json(complex(1, given)), to_json(given),
                                                           PydanticKnownError('greater_than', {'gt': given}).message()))


def marker_cases():
    """Only the template of a message has a plural marker."""
    from pydantic_core import PydanticKnownError

    for kind, context in (('value_error', {'error': '{expected_plural}'}), ('assertion_error', {'error': '{expected_plural}'}),
                          ('string_pattern_mismatch', {'pattern': '{expected_plural}'}), ('mapping_type', {'error': '{expected_plural}'}),
                          ('too_short', {'field_type': '{expected_plural}', 'min_length': 2, 'actual_length': 3}),
                          ('too_long', {'field_type': '{expected_plural}', 'max_length': 1, 'actual_length': None})):
        record(f'marker {kind} {context}', lambda: PydanticKnownError(kind, context).message())


def polymorphic_cases():
    """A serializer function reads the setting that the caller gave."""
    from pydantic_core import SchemaSerializer, to_json, to_jsonable_python
    from pydantic_core import core_schema as cs

    def told(value, info):
        return str(info.polymorphic_serialization), repr(info), info.serialize_as_any

    def wrapped(value, handler, info):
        return str(info.polymorphic_serialization), handler(value)

    asked = cs.any_schema(serialization=cs.plain_serializer_function_ser_schema(told, info_arg=True))
    listed = cs.list_schema(asked, serialization=cs.wrap_serializer_function_ser_schema(wrapped, info_arg=True, schema=cs.list_schema(asked)))
    served = type('Served', (), {'__pydantic_serializer__': SchemaSerializer(asked), '__init__': lambda self: setattr(self, 'a', 1)})()
    plain = SchemaSerializer(cs.any_schema())
    for given in ({}, {'polymorphic_serialization': False}, {'polymorphic_serialization': None}, {'serialize_as_any': False}):
        for mode in ('python', 'json'):
            record(f'polymorphic {mode} {given}', lambda: SchemaSerializer(listed).to_python([1], mode=mode, **given))
        record(f'polymorphic text {given}', lambda: SchemaSerializer(listed).to_json([1], **given))
        for function in (to_json, to_jsonable_python, plain.to_json, plain.to_python):
            record(f'polymorphic own serializer {function.__name__} {given}', lambda: function(served, **given))


def prebuilt_cases():
    from pydantic_core import SchemaSerializer, SchemaValidator

    for value in (1, None, 'x', True, False):
        for cls in (SchemaValidator, SchemaSerializer):
            record(f'prebuilt {cls.__name__} {value!r}', lambda: (cls({'type': 'int'}, _use_prebuilt=value), 'made')[1])


def host_cases():
    """The first extra value that a serializer adds is written, a bracket that starts a class of a pattern is one of its
    characters, the digit limit of the interpreter changes nothing and the attributes of ValidationInfo stay."""
    from pydantic import BaseModel, field_serializer
    from pydantic_core import SchemaSerializer, SchemaValidator, from_json
    from pydantic_core import core_schema as cs

    class Adds(BaseModel, extra='allow'):
        x: int = 1

        @field_serializer('x')
        def add(self, value):
            self.a = 'added'
            return value

    record('first extra value of a serializer', lambda: (Adds().model_dump(), Adds().model_dump_json(), Adds(b=2).model_dump()))

    def matched(pattern):
        validator = SchemaValidator(cs.str_schema(pattern=pattern))
        return ''.join(text for text in '-_]^abz5' if validator.isinstance_python(text))

    for pattern in ('^[]-a]$', '^[^]-a]$', r'^[\]-a]$', '^[^\\]-a]$', '^[]a]$', '^[^]a]$', '^[]]$', '^[]-]$', '^[]-a-z]$', '^[]^-a]$', '(?i)^[]-A]$'):
        record(f'leading bracket {pattern}', lambda: matched(pattern))

    number, long = SchemaValidator(cs.int_schema()), '7' * 700
    limit = sys.get_int_max_str_digits()
    sys.set_int_max_str_digits(640)
    try:
        for key, read in (('text', lambda: number.validate_python(long)), ('spaced text', lambda: number.validate_python(f' -{long}.0 ')),
                          ('JSON', lambda: number.validate_json(long)), ('JSON text', lambda: number.validate_json(f'"{long}"')),
                          ('JSON key', lambda: SchemaValidator(cs.dict_schema(cs.int_schema())).validate_json(f'{{"{long}": 1}}')),
                          ('from_json', lambda: from_json(long))):
            record(f'digit limit {key}', lambda: (read() == {int(decimal.Decimal(long)): 1}, decimal.Decimal(read() if key != 'JSON key' else 0)))
        record('digit limit written', lambda: SchemaSerializer(cs.int_schema()).to_json(10**700))
    finally:
        sys.set_int_max_str_digits(limit)

    def changed(value, info):
        out = []
        for name in ('config', 'context', 'data', 'field_name', 'mode'):
            for change in (lambda: setattr(info, name, 'json'), lambda: delattr(info, name)):
                try:
                    change()
                    out.append(f'{name} changed')
                except AttributeError:
                    out.append(name)
        info.data['z'] = info.context['z'] = 1
        return out, info.data, info.context, info.mode

    fields = cs.typed_dict_schema({'a': cs.typed_dict_field(cs.with_info_before_validator_function(changed, cs.any_schema()))})
    record('read-only ValidationInfo', lambda: SchemaValidator(fields).validate_python({'a': 1}, context={}))


def public_cases():
    import pydantic_core as core

    record('from_exception_data', lambda: _raise(core.ValidationError.from_exception_data('T', [
        {'type': 'missing', 'loc': ('a', 0), 'input': {}}, {'type': 'greater_than', 'input': 1, 'ctx': {'gt': 1}},
        {'type': core.PydanticCustomError('c', 'm {a} {b}', {'a': 2}), 'input': 1},
        {'type': 'value_error', 'input': 1, 'ctx': {'error': 'boo'}},
    ])))
    for shown in (str, repr):  # a value without a text
        record(f'silent context {shown.__name__}', lambda: shown(core.PydanticCustomError('a', 'b {c}', {'c': Endless()})), [TOO_DEEP])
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
        for group in (scalar_cases, json_cases, model_cases, jsonable_cases, core_cases, validator_cases,
                      serializer_cases, validator_boundary_cases, serializer_boundary_cases, random_cases, public_cases,
                      openapi_cases, sibling_cases, reused_cases, configured_cases, repeated_cases, full_stack_cases, endless_cases, host_cases, stored_cases, built_url_cases, count_cases, midpoint_cases, marker_cases, polymorphic_cases, prebuilt_cases,
                      drawn_cases):
            if group is drawn_cases or 'RANDOM_GROUPS' not in os.environ:
                group()
        print(json.dumps([results, permitted]))
    else:
        check_comparison()
        sys.exit(compare(__file__))
