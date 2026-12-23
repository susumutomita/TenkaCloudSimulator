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


# The settings of a configuration that the pure module takes: these with any value, and those only with the default.
SETTINGS = {
    'title', 'strict', 'extra_fields_behavior', 'from_attributes', 'validate_by_alias', 'validate_by_name', 'revalidate_instances',
    'str_strip_whitespace', 'str_to_lower', 'str_to_upper', 'str_min_length', 'str_max_length', 'validate_default',
    'serialize_by_alias', 'ser_json_inf_nan', 'loc_by_alias', 'cache_strings', 'hide_input_in_errors', 'use_enum_values',
    'allow_inf_nan', 'regex_engine', 'ascii_only', 'url_preserve_empty_path', 'typed_dict_total',
}
DEFAULTS = {
    'ser_json_bytes': 'utf8', 'val_json_bytes': 'utf8', 'ser_json_timedelta': 'iso8601', 'ser_json_temporal': 'iso8601',
    'val_temporal_unit': 'infer', 'validation_error_cause': False, 'coerce_numbers_to_str': False, 'polymorphic_serialization': False,
}


def aliases(alias):
    """Whether the pure module takes an alias: a key, a path of keys or a list of paths."""
    def key(part):
        if isinstance(part, str):
            return not any('\ud800' <= char <= '\udfff' for char in part)
        return isinstance(part, int) and -2**63 <= part < 2**63

    paths = [[alias]] if isinstance(alias, str) else [alias] if isinstance(alias, list) and alias and isinstance(alias[0], str) else alias
    return isinstance(paths, list) and bool(paths) and all(
        isinstance(path, list) and bool(path) and isinstance(path[0], str) and all(map(key, path)) for path in paths)


def lacking(schema, config=None, ways=('validation', 'serialization')):
    """The refusals that a drawn schema and its configuration permit, in the words of the pure module. `ways` names what
    the case does with them. Each follows from a value that such a case uses and that the pure module does not take."""
    out = []
    validates, writes = 'validation' in ways, 'serialization' in ways

    def settings(given):
        for key, value in given.items() if isinstance(given, dict) else ():
            default = DEFAULTS.get(key)
            if key == 'title' and validates and not (isinstance(value, str) and aliases(value)):
                out.append(f'the text of a ValidationError with the title {value!r}')
            elif key not in SETTINGS and (key not in DEFAULTS or type(value) is not type(default) or value != default):
                out.append(f'config setting {key!r}={value!r}')

    def walk(part):
        if isinstance(part, (list, tuple)):
            for item in part:
                walk(item)
        if not isinstance(part, dict):
            return
        kind = part.get('type')
        kind = kind if isinstance(kind, str) else ''
        settings(part.get('config'))
        if kind == 'date':
            out.extend(f"{way} of schema type 'date'" for way in ways)
        if kind == 'tagged-union' and 'discriminator' in part:
            tag = part['discriminator']
            if not callable(tag) and not aliases(tag):
                out.append(f'the alias {tag!r}')
        if kind == 'tuple':
            index, items = part.get('variadic_item_index'), part.get('items_schema')
            if isinstance(index, int) and isinstance(items, list) and index >= len(items):
                out.extend(f'variadic_item_index={int(index)} {text} {len(items)} items'
                           for text, used in (('on a tuple of', validates), ('with', writes)) if used)
        if validates:
            if kind == 'str' and 'pattern' in part:
                out.append(f'the pattern {part["pattern"]!r}')
            if kind == 'default' and isinstance(part.get('on_error'), str) and part['on_error'] not in ('raise', 'omit', 'default'):
                out.append(f'on_error={part["on_error"]!r}')
            spec = part.get('function')
            if kind.startswith('function-') and isinstance(spec, dict):
                if spec.get('type') not in ('with-info', 'no-info') or spec.keys() - {'type', 'function', 'field_name'}:
                    out.append(f'the function schema {spec!r}')
            fields = part.get('fields')
            named = []
            if kind in ('typed-dict', 'model-fields') and isinstance(fields, dict):
                named = list(fields.items())
                known = {*cs.TypedDictField.__annotations__, *cs.ModelField.__annotations__}
                out.extend(f'{sorted(field.keys() - known)} on field {name!r}' for name, field in named
                           if isinstance(field, dict) and field.keys() - known)
            elif kind == 'dataclass-args' and isinstance(fields, list):
                named = [(None, field) for field in fields]
            out.extend(f'the alias {field["validation_alias"]!r}' for _, field in named
                       if isinstance(field, dict) and 'validation_alias' in field and not aliases(field['validation_alias']))
        elif kind == 'chain' and part.get('steps') == []:
            out.append('a chain without steps')
        # Serialization builds only one branch of these, and only validation builds what serializes nothing.
        skipped = {'json_schema_input_schema'}
        if not validates:
            skipped |= {'lax_schema'} if kind == 'lax-or-strict' else set()
            if kind == 'chain' and isinstance(part.get('steps'), list):
                skipped.add('steps')
                walk(part['steps'][-1:])
        if not writes:
            skipped.add('serialization')
        for key, value in part.items():
            if key not in skipped:
                walk(value)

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
