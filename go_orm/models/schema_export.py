import json
import logging

from odoo import api, fields, models
from odoo.models import BaseModel

_logger = logging.getLogger(__name__)

SCHEMA_VERSION = 2
# arbitrary key for pg_try_advisory_xact_lock, shared by all workers of the database
EXPORT_LOCK_KEY = 0x60D0_0001


def _literal_default(field):
    """Return the literal default of a field, or None when it is computed."""
    default = field.default
    if default is None:
        return None
    # Odoo wraps literal defaults as `lambda model: value` (see Field._setup_attrs__)
    closure = getattr(default, "__closure__", None)
    code = getattr(default, "__code__", None)
    if not closure or not code or code.co_name != "<lambda>" or not code.co_filename.endswith("fields.py"):
        return None
    value = closure[0].cell_contents
    try:
        json.dumps(value)
    except TypeError:
        return None
    return value


def _field_schema(registry, field):
    data = {
        "name": field.name,
        "type": field.type,
        "store": bool(field.store),
        "column_type": field.column_type[1] if field.column_type else None,
        "required": bool(field.required),
        "readonly": bool(field.readonly),
        "translate": bool(field.translate),
        "company_dependent": bool(field.company_dependent),
        "related": field.related or None,
        "inherited": bool(field.inherited),
        "compute": bool(field.compute),
        "depends": list(registry.field_depends.get(field, ())),
        "default": _literal_default(field),
    }
    if field.relational:
        data["relation"] = field.comodel_name
        data["bypass_search_access"] = bool(getattr(field, "bypass_search_access", False))
    if field.type == "one2many":
        data["inverse_name"] = field.inverse_name
    if field.type == "many2many":
        data["relation_table"] = field.relation
        data["column1"] = field.column1
        data["column2"] = field.column2
    if field.type == "selection" and isinstance(field.selection, list):
        data["selection"] = [list(item) for item in field.selection]
    return data


def model_schema(env, name):
    model = env[name]
    registry = env.registry
    return {
        "name": name,
        "table": model._table,
        # _auto=False models are SQL views (or have no table at all)
        "auto": bool(model._auto),
        "inherits": dict(model._inherits),
        "rec_name": model._rec_name or None,
        "active_name": model._active_name,
        "parent_name": model._parent_name if model._parent_name in model._fields else None,
        "parent_store": bool(model._parent_store),
        # _order can be a property: read it from an instance
        "order": model._order,
        "transient": bool(model._transient),
        "check_company_auto": bool(model._check_company_auto),
        # Python code filters searches: Go must use Odoo's SQL for this model
        "custom_search": registry[name]._search is not BaseModel._search,
        "fields": {fname: _field_schema(registry, f) for fname, f in sorted(model._fields.items())},
    }


class GoOrmSchema(models.Model):
    """One generation of the exported schema; its models are in go_orm.schema.model."""

    _name = "go_orm.schema"
    _description = "Go ORM schema generation"
    _order = "id desc"

    registry_sequence = fields.Integer(readonly=True, index=True)
    schema_version = fields.Integer(readonly=True)
    model_count = fields.Integer(readonly=True)
    model_ids = fields.One2many("go_orm.schema.model", "schema_id", readonly=True)

    def _register_hook(self):
        super()._register_hook()
        try:
            with self.env.cr.savepoint():
                self._export_schema()
        except Exception:
            # never block the registry load because of the export
            _logger.exception("go_orm: schema export failed")

    @api.model
    def _export_schema(self):
        """Export the schema once per registry change.

        Every worker runs this hook when it loads the registry. Only one of them
        builds the schema: the process that installed/updated modules, or the
        first one that finds no generation for the current registry sequence.
        The others do a single SELECT.
        """
        cr = self.env.cr
        cr.execute("SELECT max(id) FROM orm_signaling_registry")
        sequence = cr.fetchone()[0] or 0
        updating = bool(self.env.registry.updated_modules)

        def exists():
            cr.execute("SELECT 1 FROM go_orm_schema WHERE registry_sequence >= %s LIMIT 1", [sequence])
            return bool(cr.fetchone())

        if not updating and exists():
            return None
        cr.execute("SELECT pg_try_advisory_xact_lock(%s)", [EXPORT_LOCK_KEY])
        if not cr.fetchone()[0]:
            return None  # another worker is exporting right now
        if not updating and exists():
            return None

        # the updating process still sees the old sequence: Odoo signals the
        # change after the hooks, so its generation gets the newest id
        cr.execute(
            """INSERT INTO go_orm_schema (registry_sequence, schema_version, model_count,
                   create_uid, write_uid, create_date, write_date)
               VALUES (%s, %s, 0, 1, 1, now() AT TIME ZONE 'UTC', now() AT TIME ZONE 'UTC')
               RETURNING id""",
            [sequence, SCHEMA_VERSION],
        )
        schema_id = cr.fetchone()[0]
        count = 0
        for name in sorted(self.env.registry):
            if self.env[name]._abstract:
                continue
            # one row per model: memory stays at the size of one model
            data = json.dumps(model_schema(self.env, name), default=str)
            cr.execute(
                "INSERT INTO go_orm_schema_model (schema_id, model, data) VALUES (%s, %s, %s)",
                [schema_id, name, data],
            )
            count += 1
        cr.execute("UPDATE go_orm_schema SET model_count = %s WHERE id = %s", [count, schema_id])
        # older generations are useless to the Go service
        cr.execute("DELETE FROM go_orm_schema WHERE id < %s", [schema_id])
        _logger.info("go_orm: exported schema generation %s (%d models, registry %s)", schema_id, count, sequence)
        return schema_id


class GoOrmSchemaModel(models.Model):
    _name = "go_orm.schema.model"
    _description = "Go ORM schema of one model"

    schema_id = fields.Many2one("go_orm.schema", required=True, ondelete="cascade", index=True)
    model = fields.Char(required=True)
    data = fields.Json()

    _schema_model_uniq = models.UniqueIndex("(schema_id, model)")
