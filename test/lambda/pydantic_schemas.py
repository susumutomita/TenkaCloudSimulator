"""Draws random pydantic schemas and values. The same seed gives the same ones in both processes of
test_pydantic_core.py, whichever pydantic_core each of them imports. The other files share the classes, `stable` and
`lacking` with it."""
import dataclasses
import decimal
import enum
import json
import random
import re
import sys

# A program may change what its new contexts start with before it imports a module.
decimal.getcontext()
usual = decimal.DefaultContext.copy()
decimal.DefaultContext.Emax, decimal.DefaultContext.traps[decimal.FloatOperation] = 3, True
import pydantic_core
decimal.DefaultContext.Emax, decimal.DefaultContext.traps = usual.Emax, usual.traps
from pydantic_core import core_schema as cs

KEYS = ['a', 'b', 'tag', 'c', '1']
SCALARS = [1, 2, 0, -3, 1.5, 1.0, True, False, None, 'x', 'y', 'a', '1', float('inf'), b'b', 'é']


class One(enum.IntEnum):
    ONE = 1


ODD_KEYS = [1, None, 1.5, True, float('inf'), (1, 'x'), (), frozenset({1}), One.ONE, b'b', b'\xff']


class Letter(enum.Enum):
    X = 'x'
    ONE = 1


class Word(str, enum.Enum):
    X = 'x'


class Text(str):
    """A text whose `str` differs from its characters, and which a result shows by its type."""

    def __str__(self):
        return f'shown {str.__str__(self)}'

    def __repr__(self):
        return f'Text({str.__repr__(self)})'


class Record:
    """An object whose attributes a model can read."""

    def __init__(self, values):
        self.__dict__.update(values)

    def __hash__(self):
        return 7  # not the address, because the order of a set would depend on it

    def __repr__(self):
        return f'Record({self.__dict__})'


# A text in quotes, or the representation that the interpreter gives a function or an object without one of its own,
# with names such as <lambda> in it.
NAME = r'(?:[\w.]|<\w+>)+'
PARTS = re.compile(r"""'(?:[^'\\]|\\.)*(?:'|$)|"(?:[^"\\]|\\.)*(?:"|$)|"""
                   rf"""(<(?:memory|function {NAME}|(?:built-in method \w+ of )?{NAME} object(?: {NAME})?) at )0x[0-9a-f]+>""", re.DOTALL)


def stable(text):
    """The text without the addresses of objects, which differ from process to process. Only a whole representation of a
    known form outside quotes has one. Any other text of a case stays as it is, also if it looks like an address."""
    return PARTS.sub(lambda part: f'{part[1]}?>' if part[1] else part[0], text)


def lacking(schema, config=None, ways=('validation', 'serialization')):
    """The refusals that a drawn schema and its configuration permit, in the words of the pure module. `ways` names what
    the case does with them."""
    out = []

    def settings(given):
        for key, value in given.items() if isinstance(given, dict) else ():
            out.append(f'the text of a ValidationError with the title {value!r}' if key == 'title' else f'config setting {key!r}={value!r}')

    def walk(part):
        for item in part if isinstance(part, (list, tuple)) else ():
            walk(item)
        if not isinstance(part, dict):
            return
        for key, value in part.items():
            walk(value)
            if key == 'config':
                settings(value)
            elif key in ('validation_alias', 'discriminator'):
                out.append(f'the alias {value!r}')
            elif key == 'function':
                out.append(f'the function schema {value!r}')
            elif key == 'pattern':
                out.append(f'the pattern {value!r}')
            elif key == 'on_error':
                out.append(f'on_error={value!r}')
            elif key == 'type' and value == 'date':
                out.extend(f"{way} of schema type 'date'" for way in ways)
            elif key == 'steps' and value == []:
                out.append('a chain without steps')
            elif key == 'variadic_item_index' and isinstance(value, int) and isinstance(part.get('items_schema'), list):
                out.extend(f'variadic_item_index={int(value)} {text} {len(part["items_schema"])} items' for text in ('on a tuple of', 'with'))
            elif key == 'fields' and isinstance(value, dict):
                known = {*cs.TypedDictField.__annotations__, *cs.ModelField.__annotations__}
                out.extend(f'{sorted(field.keys() - known)} on field {name!r}' for name, field in value.items() if isinstance(field, dict))

    settings(config)
    walk(schema)
    return out


TOO_DEEP = 'a value or a schema that nests deeper than this interpreter allows'


def with_frames(count, function):
    """Runs a function when only this many frames of the stack are left. The native module needs none of them."""
    frame, used = sys._getframe(), 1
    while frame is not None:
        frame, used = frame.f_back, used + 1

    def dive(left):
        return function() if left <= 0 else dive(left - 1)

    return dive(sys.getrecursionlimit() - used - count)


def same(value):
    return value


def upper(value):
    return value.upper()


def add_one(value):
    return value + 1


def fail(value):
    raise ValueError('refused')


def omit_x(value):
    if value == 'x':
        raise pydantic_core.PydanticOmit
    return value


def default_x(value):
    if value == 'x':
        raise pydantic_core.PydanticUseDefault
    return value


def passed(value, handler):
    return handler(value)


def caught(value, handler):
    try:
        return handler(value)
    except pydantic_core.ValidationError:
        return 'caught'


def informed(value, info):
    return info.field_name, info.mode, None if info.data is None else dict(info.data), value


class Drawer:
    def __init__(self, seed):
        self.random = random.Random(seed)
        self.classes = 0

    def chance(self, part):
        return self.random.random() < part

    def pick(self, choices):
        return self.random.choice(choices)

    def some(self, choices, low, high):
        return self.random.sample(choices, self.random.randint(low, high))

    # schemas

    def schema(self, depth):
        if depth <= 0:
            return self.pick([
                cs.int_schema, cs.str_schema, cs.float_schema, cs.bool_schema, cs.any_schema, cs.none_schema, cs.url_schema,
                lambda: cs.int_schema(strict=True), lambda: cs.literal_schema(self.some(['x', 'y', 1, 2, True, None], 2, 2)),
                lambda: cs.enum_schema(Letter, list(Letter)), lambda: cs.enum_schema(Word, list(Word), sub_type='str')])()
        return self.pick([self.typed_dict, self.typed_dict, self.model, self.dataclass, self.union, self.union, self.tagged_union,
                          self.container, self.container, self.function, self.wrapper])(depth)

    def field(self, depth, kind):
        schema, options = self.schema(depth - 1), {}
        if self.chance(.3):
            options['serialization_alias'] = self.pick(['z', 'a', 'Z'])
        if self.chance(.3):
            options['validation_alias'] = self.pick(['b', 'z', ['a', 'b'], [['c', 0], ['b']]])
        if self.chance(.15):
            options['serialization_exclude'] = True
        if schema['type'] != 'default' and self.chance(.2):
            schema = cs.with_default_schema(schema, default=self.pick([1, 'x', None]), on_error=self.pick(['default', 'raise']))
        elif kind == 'typed-dict-field' and self.chance(.3):
            options['required'] = self.pick([True, False])
        return {'type': kind, 'schema': schema, **options}

    def extra(self):
        options = {'extra_behavior': self.pick(['allow', 'forbid', 'ignore'])} if self.chance(.3) else {}
        if options.get('extra_behavior') == 'allow' and self.chance(.4):
            return options, {'extras_schema': self.schema(0)}
        return options, {}

    def typed_dict(self, depth):
        extra, extras = self.extra()
        fields = {key: self.field(depth, 'typed-dict-field') for key in self.some(KEYS, 1, 3)}
        config = {self.pick(['serialize_by_alias', 'validate_by_name', 'strict']): True} if self.chance(.2) else None
        return cs.typed_dict_schema(fields, total=self.chance(.7), config=config, **extra, **extras)

    def model(self, depth):
        extra, extras = self.extra()
        fields = {key: self.field(depth, 'model-field') for key in self.some(KEYS, 1, 3)}
        self.classes += 1
        cls = type(f'Model{self.classes}', (), {
            '__slots__': ('__dict__', '__pydantic_fields_set__', '__pydantic_extra__', '__pydantic_private__'),
            '__repr__': lambda self: f'{type(self).__name__}({self.__dict__}, {sorted(self.__pydantic_fields_set__)}, '
                                     f'{self.__pydantic_extra__})'})
        flag = self.pick(['from_attributes', 'validate_by_name', 'strict', 'loc_by_alias'])
        return cs.model_schema(
            cls, cs.model_fields_schema(fields, model_name=cls.__name__, from_attributes=flag == 'from_attributes', **extra, **extras),
            config={flag: self.pick([True, False])} if self.chance(.3) else None,
            revalidate_instances=self.pick(['never', 'always', 'subclass-instances']), **extra)

    def dataclass(self, depth):
        fields = []
        for name in self.some(KEYS[:4], 1, 3):
            field = {**self.field(depth, 'dataclass-field'), 'name': name, 'kw_only': self.chance(.5)}
            if field['schema']['type'] == 'default':
                field['schema'].pop('on_error', None)
                field['init'] = self.chance(.7)
            fields.append({**field, 'init_only': self.chance(.15)})
        fields.sort(key=lambda field: field['kw_only'])
        names, extra = [field['name'] for field in fields], self.extra()[0]
        self.classes += 1
        cls = dataclasses.make_dataclass(f'Data{self.classes}', [(name, object, None) for name in names], repr=False, namespace={
            '__repr__': lambda self: f'{type(self).__name__}({self.__dict__})',
            '__post_init__': lambda self, *values: self.__dict__.update(post=values)})
        return cs.dataclass_schema(cls, cs.dataclass_args_schema(cls.__name__, fields, collect_init_only=True, **extra), names,
                                   post_init=True, config={'validate_by_name': True} if self.chance(.2) else None)

    def union(self, depth):
        choices = [self.schema(depth - 1) for _ in range(self.random.randint(1, 3))]
        return cs.union_schema(choices, mode=self.pick(['smart', 'smart', 'left_to_right']))

    def tagged_union(self, depth):
        choices = {tag: self.typed_dict(depth - 1) if self.chance(.8) else self.schema(depth - 1)
                   for tag in self.some(['x', 'y', 1, 'z'], 1, 3)}
        return cs.tagged_union_schema(choices, self.pick(['tag', 'a', [['c', 0], ['tag']], lambda value: value['tag']]))

    def container(self, depth):
        item, limits = self.schema(depth - 1), {'max_length': self.random.randint(0, 2)} if self.chance(.3) else {}
        return self.pick([
            lambda: cs.list_schema(item, **limits), lambda: cs.set_schema(self.schema(0), **limits),
            lambda: cs.frozenset_schema(self.schema(0), **limits), lambda: cs.dict_schema(self.schema(self.pick([0, 0, 1])), item, **limits),
            lambda: cs.tuple_schema([item, self.schema(0)], variadic_item_index=self.pick([None, 0, 1]), **limits)])()

    def function(self, depth):
        inner = self.schema(depth - 1)
        return self.pick([
            lambda: cs.no_info_plain_validator_function(self.pick([same, upper, fail, add_one, omit_x, default_x])),
            lambda: cs.no_info_before_validator_function(self.pick([same, upper, fail, omit_x, default_x]), inner),
            lambda: cs.no_info_after_validator_function(self.pick([same, upper, fail, add_one]), inner),
            lambda: cs.no_info_wrap_validator_function(self.pick([passed, caught]), inner),
            lambda: cs.with_info_plain_validator_function(informed),
            lambda: self.written(inner)])()

    def written(self, inner):
        """A schema with a serializer of its own."""
        when = self.pick(['always', 'unless-none', 'json', 'json-unless-none'])
        return {**inner, 'serialization': self.pick([
            lambda: cs.plain_serializer_function_ser_schema(self.pick([same, upper, add_one]), when_used=when),
            lambda: cs.plain_serializer_function_ser_schema(same, when_used=when, return_schema=self.schema(0)),
            lambda: cs.wrap_serializer_function_ser_schema(passed, when_used=when, schema=self.pick([None, inner])),
            lambda: cs.to_string_ser_schema(when_used=when)])()}

    def wrapper(self, depth):
        inner = self.schema(depth - 1)
        options = {'default': self.pick([1, 'x', None, [1], (1, [2])]), 'validate_default': self.chance(.3)}
        return self.pick([
            lambda: cs.nullable_schema(inner), lambda: cs.lax_or_strict_schema(inner, self.schema(depth - 1)),
            lambda: cs.json_or_python_schema(inner, self.schema(depth - 1)), lambda: cs.with_default_schema(inner, on_error='omit'),
            lambda: cs.with_default_schema(inner, on_error=self.pick(['default', 'raise', 'omit']), **options)])()

    # values and options

    def value(self, depth):
        if depth <= 0 or self.chance(.25):
            return self.pick([*SCALARS, Text('x'), One.ONE])
        named = {key: self.value(depth - 1) for key in self.some(KEYS + ['z'], 0, 3)}
        listed = [self.value(depth - 1) for _ in range(self.random.randint(0, 3))]
        return self.pick([
            named, {**named, 'tag': self.pick(['x', 'y', 1, 'q'])}, {**named, self.pick(ODD_KEYS): 1}, {self.pick(ODD_KEYS): 1}, listed, tuple(listed),
            {1, self.pick([1, 2, 'x'])}, Record(named), pydantic_core.ArgsKwargs(tuple(listed), named)])

    def text(self, depth):
        """JSON for a value, sometimes with a key that is repeated, or None."""
        try:
            text = json.dumps(self.value(depth))
            return f'{{"a": {json.dumps(self.value(1))}, "tag": "x", "a": {text}}}' if self.chance(.15) else text
        except TypeError:
            return None

    def filter(self, depth):
        keys = [*KEYS, 0, 1, -1, -3, '__all__']
        if depth <= 0 or self.chance(.3):
            return set(self.some(keys, 0, 2))
        return {self.pick(keys): self.pick([True, ..., self.filter(depth - 1)]) for _ in range(self.random.randint(0, 3))}

    def options(self, parts):
        return {name: self.pick(values) for name, (part, values) in parts.items() if self.chance(part)}

    def validation(self):
        return self.options({'strict': (.2, [True]), 'by_name': (.1, [True, False]), 'by_alias': (.1, [True, False]),
                             'extra': (.1, ['allow', 'forbid', 'ignore'])})

    def serialization(self):
        options = self.options({name: (.15, [True]) for name in ('by_alias', 'exclude_none', 'exclude_defaults', 'round_trip')})
        return {**options, **{name: self.filter(2) for name in ('include', 'exclude') if self.chance(.2)}}


def reached(schema, inside):
    """The references that a schema follows: for the same value, or also for a value inside it."""
    if isinstance(schema, dict):
        if schema.get('type') == 'definition-ref':
            return {schema['schema_ref']}
        schema = [] if not inside and schema.get('type') in ('list', 'dict', 'tuple', 'typed-dict') else [*schema.values()]
    return set().union(*(reached(part, inside) for part in schema)) if isinstance(schema, (list, tuple)) else set()


def is_endless(definitions, inside=False):
    """Whether a reference leads back to itself, which the native module often follows until its process ends."""
    steps = {definition['ref']: reached(definition, inside) for definition in definitions}
    for _ in steps:
        steps = {ref: found.union(*(steps.get(other, ()) for other in found)) for ref, found in steps.items()}
    return any(ref in found for ref, found in steps.items())
