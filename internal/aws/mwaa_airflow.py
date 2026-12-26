"""A small part of the Apache Airflow 2 authoring interface, for the sandbox.

This is not Apache Airflow. The simulator adds this file to the Python files of
an environment's DAG folder and calls handle() to read the DAG files or to run
one task instance. A part of Airflow that is not here fails the import of the
DAG file, so that nothing seems to work that does not.
"""
import sys

# As in Airflow, a file of the DAG folder does not hide a standard module.
sys.path.remove("/var/task")
sys.path.append("/var/task")

import collections.abc
import datetime as _dt
import enum
import functools
import importlib.abc
import importlib.machinery
import importlib.util
import inspect
import io
import json
import logging
import re
import traceback
import types
import typing

_FOLDER = "/usr/local/airflow/dags/"
_UTC = _dt.timezone.utc
_NOTSET = type("ArgNotSet", (), {"__repr__": lambda self: "NOTSET"})()
_KEY = re.compile(r"[\w.-]{1,250}", re.ASCII)
_PRESETS = {"@hourly": "0 * * * *", "@daily": "0 0 * * *", "@weekly": "0 0 * * 0", "@monthly": "0 0 1 * *",
            "@quarterly": "0 0 1 */3 *", "@yearly": "0 0 1 1 *"}
_MAX_TASKS, _MAX_RETRIES = 50, 10
_READS = "_tcsim_airflow reads "  # then the file that is read next


class AirflowException(Exception):
    """Base of the exceptions of Airflow."""

    __module__ = "airflow.exceptions"


class AirflowFailException(AirflowException):
    """Fails the task instance without another try."""

    __module__ = "airflow.exceptions"


class AirflowSkipException(AirflowException):
    """Skips the task instance."""

    __module__ = "airflow.exceptions"


class Unsupported(AirflowException):
    def __init__(self, what):
        super().__init__("The simulator's subset of Apache Airflow does not support " + what + ".")


class TriggerRule(str, enum.Enum):
    ALL_SUCCESS = "all_success"
    ALL_FAILED = "all_failed"
    ALL_DONE = "all_done"
    ONE_SUCCESS = "one_success"
    ONE_FAILED = "one_failed"
    ONE_DONE = "one_done"
    NONE_FAILED = "none_failed"
    NONE_FAILED_MIN_ONE_SUCCESS = "none_failed_min_one_success"
    NONE_SKIPPED = "none_skipped"
    ALL_SKIPPED = "all_skipped"
    ALWAYS = "always"

    def __str__(self):
        return self.value


class DateTime(_dt.datetime):
    """The few methods of pendulum.DateTime that DAG files commonly use."""

    def add(self, **parts):
        return self + _dt.timedelta(**parts)

    def subtract(self, **parts):
        return self - _dt.timedelta(**parts)

    def to_date_string(self):
        return self.strftime("%Y-%m-%d")

    def to_datetime_string(self):
        return self.strftime("%Y-%m-%d %H:%M:%S")

    def to_iso8601_string(self):
        return self.isoformat()


def _utc(value, what):
    """A moment in UTC, the only time zone here. A naive one is in UTC, as in Airflow."""
    if value is None:
        return None
    if isinstance(value, str):
        value = _dt.datetime.fromisoformat(value)
    if not isinstance(value, _dt.datetime):
        raise AirflowException(what + " must be a datetime")
    if value.tzinfo is not None and value.utcoffset():
        raise Unsupported("a time zone other than UTC (" + what + ")")
    return DateTime(value.year, value.month, value.day, value.hour, value.minute, value.second, value.microsecond, _UTC)


def _timezone(name="UTC"):
    if name not in ("UTC", "utc", _UTC):
        raise Unsupported("the time zone " + str(name))
    return _UTC


def _now(tz="UTC"):
    return DateTime.now(_timezone(tz))


def _moment(year, month, day, hour=0, minute=0, second=0, microsecond=0, tz="UTC"):
    return DateTime(year, month, day, hour, minute, second, microsecond, _timezone(tz))


def _today(tz="UTC"):
    return _now(tz).replace(hour=0, minute=0, second=0, microsecond=0)


def _days_ago(n, hour=0, minute=0, second=0, microsecond=0):
    return _today().replace(hour=hour, minute=minute, second=second, microsecond=microsecond) - _dt.timedelta(days=n)


def _key(value, what):
    if not isinstance(value, str) or not _KEY.fullmatch(value):
        raise AirflowException("The %s %r has to be made of 1 to 250 alphanumeric characters, dashes, dots and underscores exclusively" % (what, value))
    return value


def _refuse(options, owner):
    """Options with these values change nothing; any other option would be ignored, so it is refused."""
    for name, value in options.items():
        if value is None or value is False or value == [] or value == {}:
            continue
        if name in ("email", "doc", "doc_md", "provide_context", "default_view", "orientation", "owner_links") or (name, value) in (("pool", "default_pool"), ("queue", "default"), ("weight_rule", "downstream")):
            continue
        if name in ("priority_weight", "pool_slots") and value == 1:
            continue
        raise Unsupported("the argument %s of %s" % (name, owner))


def _untemplated(value, where):
    if isinstance(value, str) and ("{{" in value or "{%" in value):
        raise Unsupported("Jinja templates (" + where + ")")
    if isinstance(value, dict):
        value = list(value.values())
    if isinstance(value, (list, tuple, set)):
        for item in value:
            _untemplated(item, where)


_open_dags = []
_registered = []


class DAG:
    def __init__(self, dag_id, description=None, schedule=_NOTSET, schedule_interval=_NOTSET, start_date=None, end_date=None,
                 default_args=None, max_active_tasks=16, max_active_runs=16, catchup=False, is_paused_upon_creation=None,
                 tags=None, doc_md=None, params=None, dag_display_name=None, render_template_as_native_obj=False, **options):
        self.dag_id = _key(dag_id, "dag_id")
        self.default_args = dict(default_args or {})
        self.description, self.doc_md, self.tags = description, doc_md, sorted(set(tags or []))
        self.dag_display_name = dag_display_name or dag_id
        _refuse(options, "DAG")
        if catchup:
            raise Unsupported("catchup=True")
        if schedule is not _NOTSET and schedule_interval is not _NOTSET:
            raise ValueError("At most one parameter for 'schedule_interval' and 'schedule' may be specified.")
        self.schedule_interval = schedule if schedule is not _NOTSET else schedule_interval if schedule_interval is not _NOTSET else _dt.timedelta(days=1)
        self.catchup, self.is_paused_upon_creation = False, is_paused_upon_creation
        self.start_date = _utc(start_date or self.default_args.get("start_date"), "start_date")
        self.end_date = _utc(end_date or self.default_args.get("end_date"), "end_date")
        self.max_active_tasks, self.max_active_runs = int(max_active_tasks), int(max_active_runs)
        if self.max_active_tasks < 1 or self.max_active_runs < 1:
            raise Unsupported("max_active_tasks or max_active_runs below 1")
        self.params = json.loads(json.dumps(params or {}))
        self.task_dict = {}

    def __enter__(self):
        _open_dags.append(self)
        return self

    def __exit__(self, *_):
        _open_dags.pop()
        _registered.append(self)

    def __repr__(self):
        return "<DAG: %s>" % self.dag_id

    @property
    def tasks(self):
        return list(self.task_dict.values())

    @property
    def task_ids(self):
        return list(self.task_dict)

    def get_task(self, task_id):
        if task_id not in self.task_dict:
            raise AirflowException("Task %s not found" % task_id)
        return self.task_dict[task_id]

    def add_task(self, task):
        if task.task_id in self.task_dict:
            raise AirflowException("Task id '%s' has already been added to the DAG" % task.task_id)
        self.task_dict[task.task_id] = task


def _targets(others):
    if isinstance(others, (list, tuple, set)):
        return [task for other in others for task in _targets(other)]
    if isinstance(others, XComArg):
        return [others.operator]
    if isinstance(others, BaseOperator):
        return [others]
    raise AirflowException("Relationships can only be set between Operators; received " + type(others).__name__)


class _Linked:
    """The dependency operators, shared by operators and by what @task functions return."""

    def _tasks(self):
        return _targets(self)

    def set_downstream(self, others):
        for task in self._tasks():
            for other in _targets(others):
                if task.dag is None or task.dag is not other.dag:
                    raise AirflowException("Tried to set relationships between tasks that are not in the same DAG: %r and %r" % (task, other))
                if other.task_id not in task.downstream_task_ids:
                    task.downstream_task_ids.append(other.task_id)
                    other.upstream_task_ids.append(task.task_id)

    def set_upstream(self, others):
        for other in _targets(others):
            other.set_downstream(self)

    def __rshift__(self, other):
        self.set_downstream(other)
        return other

    def __lshift__(self, other):
        self.set_upstream(other)
        return other

    def __rrshift__(self, other):
        self.set_upstream(other)
        return self

    def __rlshift__(self, other):
        self.set_downstream(other)
        return self


class XComArg(_Linked):
    """What a task returns, for the arguments of another task."""

    def __init__(self, operator, key="return_value"):
        self.operator, self.key = operator, key

    def __getitem__(self, key):
        if not isinstance(key, str):
            raise ValueError("XComArg only supports str lookup, received " + type(key).__name__)
        return XComArg(self.operator, key)

    def __iter__(self):
        raise TypeError("'XComArg' object is not iterable")


def _arguments(value, found):
    """Collects the XComArgs in nested arguments."""
    if isinstance(value, XComArg):
        found.append(value)
    elif isinstance(value, dict):
        for item in value.values():
            _arguments(item, found)
    elif isinstance(value, (list, tuple, set)):
        for item in value:
            _arguments(item, found)
    return found


def _resolve(value, ti):
    if isinstance(value, XComArg):
        return ti._pull_argument(value)
    if isinstance(value, dict):
        return {key: _resolve(item, ti) for key, item in value.items()}
    if isinstance(value, (list, tuple, set)):
        return type(value)(_resolve(item, ti) for item in value)
    return value


class BaseOperator(_Linked):
    template_fields = ()

    def __init__(self, task_id, dag=None, owner=_NOTSET, retries=_NOTSET, retry_delay=_NOTSET, execution_timeout=_NOTSET,
                 trigger_rule=_NOTSET, do_xcom_push=_NOTSET, task_display_name=None, start_date=None, end_date=None, **options):
        self.dag = dag or (_open_dags[-1] if _open_dags else None)
        defaults = dict(self.dag.default_args) if self.dag else {}
        given = {"owner": owner, "retries": retries, "retry_delay": retry_delay, "execution_timeout": execution_timeout, "trigger_rule": trigger_rule,
                 "do_xcom_push": do_xcom_push}
        fallback = {"owner": "airflow", "retries": 0, "retry_delay": _dt.timedelta(seconds=300), "execution_timeout": None, "trigger_rule": "all_success",
                    "do_xcom_push": True}
        chosen = {name: value if value is not _NOTSET else defaults.get(name, fallback[name]) for name, value in given.items()}
        if start_date or end_date:
            raise Unsupported("start_date and end_date of a task")
        inherited = {name: value for name, value in defaults.items() if name not in fallback and name in _TASK_OPTIONS}
        _refuse({**inherited, **options}, type(self).__name__)
        self.task_id = _key(task_id, "task_id")
        self.task_display_name = task_display_name or task_id
        self.owner, self.do_xcom_push = str(chosen["owner"]), bool(chosen["do_xcom_push"])
        self.trigger_rule = TriggerRule(chosen["trigger_rule"]).value
        self.retries = int(chosen["retries"] or 0)
        if not 0 <= self.retries <= _MAX_RETRIES:
            raise Unsupported("more than %d retries" % _MAX_RETRIES)
        self.retry_delay = _seconds(chosen["retry_delay"])
        self.execution_timeout = None if chosen["execution_timeout"] is None else _seconds(chosen["execution_timeout"])
        self.upstream_task_ids, self.downstream_task_ids = [], []
        if self.dag:
            self.dag.add_task(self)

    def __setattr__(self, name, value):
        super().__setattr__(name, value)
        # A task whose templated argument is the result of another runs after it.
        if name in type(self).template_fields and getattr(self, "dag", None):
            for argument in _arguments(value, []):
                self.set_upstream(argument)

    def __repr__(self):
        return "<Task(%s): %s>" % (type(self).__name__, self.task_id)

    @property
    def dag_id(self):
        return self.dag.dag_id if self.dag else "adhoc_" + self.owner

    @property
    def log(self):
        return logging.getLogger("airflow.task.operators")

    @property
    def output(self):
        return XComArg(self)

    @property
    def upstream_list(self):
        return [self.dag.task_dict[t] for t in self.upstream_task_ids]

    @property
    def downstream_list(self):
        return [self.dag.task_dict[t] for t in self.downstream_task_ids]

    def get_flat_relative_ids(self, upstream=False):
        found, waiting = set(), [self]
        while waiting:
            task = waiting.pop()
            for other in task.upstream_list if upstream else task.downstream_list:
                if other.task_id not in found:
                    found.add(other.task_id)
                    waiting.append(other)
        return found

    def execute(self, context):
        raise NotImplementedError()


# The arguments of BaseOperator that default_args can hold and that are not
# implemented. Airflow ignores any other name there.
_TASK_OPTIONS = {"email", "email_on_retry", "email_on_failure", "retry_exponential_backoff", "max_retry_delay", "depends_on_past",
                 "ignore_first_depends_on_past", "wait_for_past_depends_before_skipping", "wait_for_downstream", "priority_weight",
                 "weight_rule", "queue", "pool", "pool_slots", "sla", "on_execute_callback", "on_failure_callback", "on_success_callback",
                 "on_retry_callback", "on_skipped_callback", "pre_execute", "post_execute", "resources", "run_as_user", "task_concurrency",
                 "max_active_tis_per_dag", "max_active_tis_per_dagrun", "executor", "executor_config", "inlets", "outlets", "task_group",
                 "allow_nested_operators", "params"}


def _seconds(value):
    seconds = value.total_seconds() if isinstance(value, _dt.timedelta) else float(value)
    if not 0 <= seconds <= 86400:
        raise Unsupported("a retry_delay or execution_timeout of more than a day")
    return seconds


class EmptyOperator(BaseOperator):
    def execute(self, context):
        pass


class SkipMixin:
    pass


def _call(function, args, kwargs, context):
    """Calls a function as Airflow does: with its arguments, and with what it names of the context and the keyword arguments."""
    named, offered = inspect.signature(function).parameters, {**context, **kwargs}
    for name in list(named)[:len(args)]:
        if name in offered:
            raise ValueError(f"The key {name!r} in args is a part of kwargs and therefore reserved.")
    if not any(p.kind is p.VAR_KEYWORD for p in named.values()):
        offered = {name: offered[name] for name in named if name in offered}
    result = function(*args, **offered)
    if not inspect.isgeneratorfunction(function):
        return result
    while True:  # The body of a generator runs as its values are taken.
        try:
            next(result)
        except StopIteration as end:
            return end.value


class PythonOperator(BaseOperator):
    template_fields = ("op_args", "op_kwargs")

    def __init__(self, *, python_callable, op_args=None, op_kwargs=None, show_return_value_in_logs=True, **kwargs):
        super().__init__(**kwargs)
        if not callable(python_callable):
            raise AirflowException("`python_callable` param must be callable")
        self.python_callable, self.show_return_value_in_logs = python_callable, show_return_value_in_logs
        self.op_args, self.op_kwargs = list(op_args or []), dict(op_kwargs or {})

    def execute(self, context):
        value = _call(self.python_callable, self.op_args, self.op_kwargs, context)
        self.log.info("Done. Returned value was: %s", value if self.show_return_value_in_logs else "not shown")
        return value


class BranchPythonOperator(PythonOperator):
    def execute(self, context):
        chosen = super().execute(context)
        context["ti"]._skip(self._others(chosen))
        return chosen

    def _others(self, chosen):
        if chosen is None:
            follow = set()
        elif isinstance(chosen, str):
            follow = {chosen}
        elif isinstance(chosen, collections.abc.Iterable):
            follow = set(chosen)
        else:
            raise AirflowException("'branch_task_ids' must be either None, a task ID, or an Iterable of IDs, but got %r." % type(chosen).__name__)
        invalid = follow - set(self.dag.task_dict)
        if invalid:
            raise AirflowException("'branch_task_ids' must contain only valid task_ids. Invalid tasks found: %s." % invalid)
        self.log.info("Following branch %s", follow)
        # A join right after the branch still runs when a chosen task leads to it.
        for task_id in list(follow):
            follow |= self.dag.task_dict[task_id].get_flat_relative_ids()
        return [t for t in self.downstream_task_ids if t not in follow]


class ShortCircuitOperator(PythonOperator):
    def __init__(self, *, ignore_downstream_trigger_rules=True, **kwargs):
        super().__init__(**kwargs)
        self.ignore_downstream_trigger_rules = ignore_downstream_trigger_rules

    def execute(self, context):
        condition = super().execute(context)
        if not condition:
            self.log.info("Skipping downstream tasks...")
            context["ti"]._skip(sorted(self.get_flat_relative_ids()) if self.ignore_downstream_trigger_rules else self.downstream_task_ids)
        return condition


_CONTEXT = ("dag", "dag_run", "data_interval_end", "data_interval_start", "ds", "ds_nodash", "execution_date", "logical_date", "params",
            "run_id", "task", "task_instance", "ti", "ts", "ts_nodash", "ts_nodash_with_tz")


class _TaskFunction:
    """A function with the @task decorator. A call adds a task to the current DAG."""

    def __init__(self, function, operator, multiple_outputs, options):
        functools.update_wrapper(self, function)
        self.function, self._operator, self._multiple, self._options = function, operator, multiple_outputs, options

    def override(self, **options):
        multiple = options.pop("multiple_outputs", self._multiple)
        return _TaskFunction(self.function, self._operator, multiple, {**self._options, **options})

    def __getattr__(self, name):
        if name in ("expand", "expand_kwargs", "partial"):
            raise Unsupported("dynamic task mapping (" + name + ")")
        raise AttributeError(name)

    def __call__(self, *args, **kwargs):
        # A part of the context that the function names arrives when it runs.
        signature = inspect.signature(self.function)
        bound = signature.bind_partial(*args, **kwargs).arguments
        for p in signature.parameters.values():
            if p.default is p.empty and p.kind not in (p.VAR_POSITIONAL, p.VAR_KEYWORD) and p.name not in bound and p.name not in _CONTEXT:
                raise TypeError("missing a required argument: %r" % p.name)
        options = dict(self._options)
        dag = options.get("dag") or (_open_dags[-1] if _open_dags else None)
        task_id = base = options.pop("task_id", self.function.__name__)
        number = 0
        while dag and task_id in dag.task_dict:
            number += 1
            task_id = "%s__%d" % (base, number)
        multiple = self._multiple
        if multiple is None:
            try:
                returned = typing.get_type_hints(self.function).get("return")
                returned = getattr(returned, "__origin__", returned)
                multiple = isinstance(returned, type) and issubclass(returned, collections.abc.Mapping)
            except Exception:
                multiple = False
        operator = self._operator(task_id=task_id, python_callable=self.function, op_args=args, op_kwargs=kwargs, **options)
        operator.multiple_outputs = multiple
        operator.decorated = True
        return XComArg(operator)


def _task_decorator(operator):
    def decorate(python_callable=None, multiple_outputs=None, **options):
        if python_callable is not None:
            return _TaskFunction(python_callable, operator, multiple_outputs, options)
        return lambda function: _TaskFunction(function, operator, multiple_outputs, options)
    return decorate


class _TaskDecorator:
    """The object `task`: @task, @task.python, @task.branch and @task.short_circuit."""

    python = staticmethod(_task_decorator(PythonOperator))
    branch = staticmethod(_task_decorator(BranchPythonOperator))
    short_circuit = staticmethod(_task_decorator(ShortCircuitOperator))

    def __call__(self, *args, **kwargs):
        return self.python(*args, **kwargs)

    def __getattr__(self, name):
        raise Unsupported("the decorator @task." + name)


def _dag_decorator(dag_id="", **options):
    def decorate(function):
        @functools.wraps(function)
        def build(*args, **kwargs):
            given = inspect.signature(function).bind(*args, **kwargs)
            given.apply_defaults()
            if given.arguments:
                raise Unsupported("parameters of a @dag function")
            with DAG(dag_id or function.__name__, **{"doc_md": function.__doc__, **options}) as built:
                function()
            return built
        return build
    if callable(dag_id):
        function, dag_id = dag_id, ""
        return decorate(function)
    return decorate


def _chain(*tasks):
    for up, down in zip(tasks, tasks[1:]):
        if isinstance(up, (list, tuple)) and isinstance(down, (list, tuple)):
            if len(up) != len(down):
                raise AirflowException("Chain not supported for different length Iterable. Got %d and %d." % (len(up), len(down)))
            for one, other in zip(up, down):
                _targets(one)[0].set_downstream(other)
        else:
            for one in _targets(up):
                one.set_downstream(down)


def _cross_downstream(from_tasks, to_tasks):
    for task in _targets(from_tasks):
        task.set_downstream(to_tasks)


_current = []


def _current_context():
    if not _current:
        raise AirflowException("Current context was requested but no context was found! Are you running within an Airflow task?")
    return _current[-1]


class _Context(dict):
    def __missing__(self, key):
        raise KeyError("%s is not in the context that the simulator gives a task" % key)


class _TaskInstance:
    def __init__(self, task, event, run):
        self.task, self.task_id, self.dag_id, self.run_id = task, task.task_id, task.dag_id, run.run_id
        self.try_number, self.max_tries, self.map_index = event["try"], event["max_tries"], -1
        self.start_date, self.execution_date, self.dag_run = _utc(event["start"], "start"), run.logical_date, run
        self.log = logging.getLogger("airflow.task")
        self._stored, self._pushed, self._skipped = event["xcoms"], {}, []

    def xcom_push(self, key, value, **options):
        _refuse(options, "xcom_push")
        if not isinstance(key, str) or not 1 <= len(key) <= 512:
            raise AirflowException("An XCom key has 1 to 512 characters")
        try:
            text = json.dumps(value, allow_nan=False)
        except (TypeError, ValueError) as error:
            raise TypeError("The simulator stores only JSON values as XComs: %s" % error) from None
        if len(text) > 16384:
            raise AirflowException("The simulator stores XComs of at most 16 KiB, and %s has %d bytes" % (key, len(text)))
        self._pushed[key] = [text, str(json.loads(text))]

    def xcom_pull(self, task_ids=None, dag_id=None, key="return_value", default=None, **options):
        _refuse(options, "xcom_pull")
        if dag_id not in (None, self.dag_id):
            raise Unsupported("the XComs of another DAG")
        own = [(self.task_id, json.loads(self._pushed[key][0]))] if key in self._pushed else []
        values = [(x["task"], json.loads(x["value"])) for x in self._stored if x["key"] == key and not (own and x["task"] == self.task_id)] + own
        if task_ids is None:
            return values[-1][1] if values else default
        if isinstance(task_ids, str):
            return next((value for task, value in values if task == task_ids), default)
        return [value for wanted in task_ids for task, value in values if task == wanted]

    def _pull_argument(self, argument):
        missing = object()
        value = self.xcom_pull(argument.operator.task_id, key=argument.key, default=missing)
        if value is missing:
            if argument.key != "return_value":
                raise AirflowException("XComArg result from %s at %s with key=%r is not found!" % (argument.operator.task_id, argument.operator.dag_id, argument.key))
            return None
        return value

    def _skip(self, task_ids):
        self._skipped = list(task_ids)


def _dag_modules():
    """The modules of Airflow and pendulum that a DAG file can import."""
    task = _TaskDecorator()
    models = {"DAG": DAG, "BaseOperator": BaseOperator, "XComArg": XComArg}
    python = {"PythonOperator": PythonOperator, "BranchPythonOperator": BranchPythonOperator, "ShortCircuitOperator": ShortCircuitOperator, "get_current_context": _current_context}
    exceptions = {"AirflowException": AirflowException, "AirflowFailException": AirflowFailException, "AirflowSkipException": AirflowSkipException}
    return {
        "airflow": {"DAG": DAG, "XComArg": XComArg},
        "airflow.models": models,
        "airflow.models.dag": {"DAG": DAG, "dag": _dag_decorator},
        "airflow.models.baseoperator": {"BaseOperator": BaseOperator, "chain": _chain, "cross_downstream": _cross_downstream},
        "airflow.models.xcom_arg": {"XComArg": XComArg},
        "airflow.decorators": {"dag": _dag_decorator, "task": task},
        "airflow.exceptions": exceptions,
        "airflow.operators": {},
        "airflow.operators.empty": {"EmptyOperator": EmptyOperator},
        "airflow.operators.python": python,
        "airflow.utils": {},
        "airflow.utils.dates": {"days_ago": _days_ago},
        "airflow.utils.trigger_rule": {"TriggerRule": TriggerRule},
        "pendulum": {"DateTime": DateTime, "datetime": _moment, "duration": _dt.timedelta, "now": _now, "today": _today, "timezone": _timezone, "UTC": _UTC,
                     "parse": lambda text: _utc(text, "the time")},
    }


class _Finder(importlib.abc.MetaPathFinder):
    def find_spec(self, name, path, target=None):
        if name.split(".")[0] in ("airflow", "pendulum"):
            raise ModuleNotFoundError("The simulator's subset of Apache Airflow has no module %r" % name, name=name)
        return None


def _missing(module):
    def get(name):
        if name.startswith("__"):
            raise AttributeError(name)
        raise ImportError("The simulator's subset of Apache Airflow has no %s.%s" % (module, name))
    return get


def _install(version):
    for name, members in _dag_modules().items():
        module = types.ModuleType(name)
        module.__path__ = []
        module.__dict__.update(members, __getattr__=_missing(name))
        sys.modules[name] = module
        parent, _, child = name.rpartition(".")
        if parent:
            setattr(sys.modules[parent], child, module)
    sys.modules["airflow"].__version__ = version
    sys.meta_path.insert(0, _Finder())


def _load(path):
    """Runs a DAG file and returns its DAGs, as DagBag of Airflow collects them."""
    _registered.clear()
    _open_dags.clear()
    with open("/var/task/" + path, "rb") as file:
        source = file.read()
    name = "unusual_prefix_" + re.sub(r"\W", "_", path)
    module = types.ModuleType(name)
    module.__file__ = _FOLDER + path
    sys.modules[name] = module
    exec(compile(source, module.__file__, "exec"), module.__dict__)
    found = [value for value in module.__dict__.values() if isinstance(value, DAG)] + _registered
    return list({id(dag): dag for dag in found}.values())


def _describe(dag):
    if len(dag.task_dict) > _MAX_TASKS:
        raise Unsupported("more than %d tasks in a DAG" % _MAX_TASKS)
    schedule, described = dag.schedule_interval, {"kind": "none"}
    if isinstance(schedule, _dt.timedelta):
        if schedule < _dt.timedelta(minutes=1):
            raise Unsupported("a schedule of less than a minute")
        described = {"kind": "delta", "seconds": schedule.total_seconds()}
    elif schedule == "@once":
        described = {"kind": "once", "text": schedule}
    elif isinstance(schedule, str) and schedule:
        if schedule.startswith("@") and schedule not in _PRESETS:
            raise Unsupported("the schedule " + schedule)
        described = {"kind": "cron", "text": schedule, "cron": _PRESETS.get(schedule, schedule)}
    elif schedule is not None:
        raise Unsupported("a schedule of the type " + type(schedule).__name__)
    if described["kind"] != "none" and dag.start_date is None:
        raise AirflowException("DAG is missing the start_date parameter")
    tasks = []
    for task in dag.tasks:
        for field in task.template_fields:
            _untemplated(getattr(task, field, None), "%s of the task %s" % (field, task.task_id))
        below = task.get_flat_relative_ids()
        if task.task_id in below:
            raise AirflowException("Cycle detected in DAG: %s. Faulty task: %s" % (dag.dag_id, task.task_id))
        operator = type(task).__name__
        if getattr(task, "decorated", False):
            operator = {"PythonOperator": "_PythonDecoratedOperator", "BranchPythonOperator": "_BranchPythonDecoratedOperator", "ShortCircuitOperator": "_ShortCircuitDecoratedOperator"}[operator]
        tasks.append({"id": task.task_id, "display": task.task_display_name, "operator": operator, "owner": task.owner, "rule": task.trigger_rule,
                      "retries": task.retries, "retry_delay": task.retry_delay, "timeout": task.execution_timeout, "weight": 1 + len(below),
                      "empty": type(task) is EmptyOperator, "up": task.upstream_task_ids, "down": task.downstream_task_ids})
    paused = dag.is_paused_upon_creation
    return {"id": dag.dag_id, "display": str(dag.dag_display_name), "description": dag.description and str(dag.description), "doc": dag.doc_md and str(dag.doc_md),
            "tags": [str(tag) for tag in dag.tags], "schedule": described, "start": dag.start_date and dag.start_date.isoformat(), "end": dag.end_date and dag.end_date.isoformat(),
            "max_tasks": dag.max_active_tasks, "max_runs": dag.max_active_runs, "paused": True if paused is None else bool(paused), "params": dag.params, "tasks": tasks}


def _trace(error):
    """The traceback without the frames of this file."""
    steps = traceback.TracebackException.from_exception(error)
    steps.stack = traceback.StackSummary.from_list([frame for frame in steps.stack if not frame.filename.endswith("_tcsim_airflow.py")])
    return "".join(steps.format())[-8192:]


class _Nowhere(io.TextIOBase):
    def write(self, text):
        return len(text)


def _parse(files, progress):
    dags, errors = [], {}
    for path in files:
        print(_READS + path, file=progress, flush=True)
        before = set(sys.modules)
        try:
            found = _load(path)
        except BaseException as error:
            found, errors[path] = [], _trace(error)
        for dag in found:
            try:
                dags.append({**_describe(dag), "file": path})
            except Exception as error:
                errors[path] = _trace(error)
        for name in set(sys.modules) - before:
            if str(getattr(sys.modules[name], "__file__", "")).startswith("/var/task/"):
                del sys.modules[name]  # Airflow reads each file in its own process.
    print(_READS, file=progress, flush=True)
    return {"dags": dags, "errors": [{"file": path, "trace": trace} for path, trace in errors.items()]}


def _run(event):
    log = logging.getLogger("airflow.task")
    ti, state, failure = None, "success", ""
    try:
        dag = next((dag for dag in _load(event["file"]) if dag.dag_id == event["dag"]), None)
        if dag is None:
            raise AirflowException("The DAG %s is no longer in %s" % (event["dag"], event["file"]))
        task, facts = dag.get_task(event["task"]), event["run"]
        logical, start, end = (_utc(facts[name], name) for name in ("logical_date", "start", "end"))
        run = types.SimpleNamespace(dag_id=dag.dag_id, run_id=facts["id"], conf=facts["conf"], run_type=facts["type"], external_trigger=facts["external"],
                                    logical_date=logical, execution_date=logical, data_interval_start=start, data_interval_end=end)
        ti = _TaskInstance(task, event, run)
        context = _Context(dag=dag, dag_run=run, data_interval_end=end, data_interval_start=start, ds=logical.strftime("%Y-%m-%d"), ds_nodash=logical.strftime("%Y%m%d"),
                           execution_date=logical, logical_date=logical, params={**dag.params, **facts["conf"]}, run_id=run.run_id, task=task, task_instance=ti, ti=ti,
                           ts=logical.isoformat(), ts_nodash=logical.strftime("%Y%m%dT%H%M%S"), ts_nodash_with_tz=logical.isoformat().replace("-", "").replace(":", ""))
        _current.append(context)
        for field in task.template_fields:
            object.__setattr__(task, field, _resolve(getattr(task, field), ti))
        value = task.execute(context)
        if value is not None and task.do_xcom_push:
            if getattr(task, "multiple_outputs", False):
                if not isinstance(value, dict) or not all(isinstance(key, str) for key in value):
                    raise AirflowException("Returned output was type %s expected dictionary with string keys for multiple_outputs" % type(value))
                for key, item in value.items():
                    ti.xcom_push(key, item)
            ti.xcom_push("return_value", value)
    except AirflowSkipException as error:
        state = "skipped"
        log.info("%s", error)
    except BaseException as error:
        state, failure = "failed", "final" if isinstance(error, AirflowFailException) else "again"
        log.error("Task failed with exception\n%s", _trace(error).rstrip())
    log.info("The task instance ended as %s.", state)
    pushed = [{"key": key, "value": text, "shown": shown[:16384]} for key, (text, shown) in (ti._pushed if ti else {}).items()]
    return {"state": state, "final": failure == "final", "xcoms": pushed, "skip": ti._skipped if ti and state == "success" else []}


def handle(event, context):
    # What a stopped run printed is kept only when it left the interpreter.
    stdout, stderr = sys.stdout, sys.stderr
    stdout.reconfigure(line_buffering=True)
    if "task" not in event:
        # The simulator learns from the output which file stopped the interpreter.
        sys.stdout = sys.stderr = _Nowhere()
    logging.basicConfig(level=logging.INFO, stream=sys.stdout, force=True, datefmt="%Y-%m-%dT%H:%M:%S",
                        format="[%(asctime)s.%(msecs)03d+0000] {%(filename)s:%(lineno)d} %(levelname)s - %(message)s")
    _install(event["version"])
    if "task" in event:
        return _run(event)
    try:
        return _parse(event["files"], stdout)
    finally:
        sys.stdout, sys.stderr = stdout, stderr
