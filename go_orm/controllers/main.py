import datetime
import hmac
import json
import logging

from odoo import SUPERUSER_ID, api, http
from odoo.exceptions import AccessError
from odoo.http import request
from odoo.orm.domains import Domain, DomainBool, DomainCondition, DomainCustom, DomainNary, DomainNot
from odoo.tools import SQL

_logger = logging.getLogger(__name__)


class UnserializableDomain(Exception):
    pass


def _sql_text(cr, sql):
    code, params, _to_flush = sql._sql_tuple
    return cr.mogrify(code, params).decode()


def serialize_domain(cr, domain):
    """Return an optimized Domain in Polish notation, as JSON-friendly lists.

    Query and SQL values become {"sql": "<self-contained subselect>"}.
    """
    if isinstance(domain, DomainBool):
        return [[1, "=", 1]] if domain.value else [[0, "=", 1]]
    if isinstance(domain, DomainNot):
        return ["!", *serialize_domain(cr, domain.child)]
    if isinstance(domain, DomainNary):
        children = [serialize_domain(cr, child) for child in domain.children]
        return [domain.OPERATOR] * (len(children) - 1) + [item for child in children for item in child]
    if isinstance(domain, DomainCondition):
        return [[domain.field_expr, domain.operator, _serialize_value(cr, domain.value)]]
    if isinstance(domain, DomainCustom):
        raise UnserializableDomain("custom SQL domain conditions cannot leave Odoo")
    raise UnserializableDomain(f"unknown domain node {type(domain).__name__}")


def _serialize_value(cr, value):
    if isinstance(value, Domain):
        return serialize_domain(cr, value)
    if hasattr(value, "subselect"):  # Query
        return {"sql": _sql_text(cr, value.subselect())}
    if isinstance(value, SQL):
        return {"sql": _sql_text(cr, value)}
    if isinstance(value, datetime.datetime):
        return value.strftime("%Y-%m-%d %H:%M:%S")
    if isinstance(value, datetime.date):
        return value.strftime("%Y-%m-%d")
    if isinstance(value, (list, tuple, set, frozenset)) or type(value).__name__ == "OrderedSet":
        return [_serialize_value(cr, v) for v in value]
    return value


class GoOrmController(http.Controller):
    def _check_token(self, env):
        expected = env["ir.config_parameter"].sudo().get_str("go_orm.token")
        auth = request.httprequest.headers.get("Authorization", "")
        return bool(expected) and hmac.compare_digest(auth, f"Bearer {expected}")

    @http.route("/go_orm/resolve", type="http", auth="none", methods=["POST"], csrf=False, readonly=True)
    def resolve(self):
        """Resolve a domain as Odoo would before generating SQL: search methods,
        inherited and related fields are expanded, and optionally the access
        domain of the user is added. The result only has stored fields."""
        env = api.Environment(request.cr, SUPERUSER_ID, {})
        if not self._check_token(env):
            return request.make_json_response({"error": "unauthorized"}, status=401)
        try:
            payload = json.loads(request.httprequest.get_data() or b"{}")
            ctx = payload.get("context") or {}
            uid = ctx.get("uid") or SUPERUSER_ID
            odoo_ctx = {"lang": ctx.get("lang") or "en_US", "active_test": ctx.get("active_test", True)}
            if ctx.get("company_ids"):
                odoo_ctx["allowed_company_ids"] = ctx["company_ids"]
            model = api.Environment(request.cr, uid, odoo_ctx)[payload["model"]]
            with_access = bool(payload.get("with_access")) and not model.env.su
            raw = Domain(payload.get("domain") or [])
            # the reference: what Odoo itself runs, overrides of _search included
            try:
                query = model._search(raw, active_test=odoo_ctx["active_test"], bypass_access=not with_access)
                result = {"sql": _sql_text(request.cr, query.subselect())}
            except AccessError:
                # some models check access in search() itself (e.g. ir.attachment):
                # run it and hand over the ids
                ids = model.search(raw).ids
                result = {"sql": "(%s)" % ", ".join(map(str, ids)) if ids else "(SELECT NULL::int4 WHERE FALSE)"}
            try:
                domain = raw.optimize_full(model)
                if with_access:
                    # like BaseModel._search: the access domain is optimized as superuser
                    sec = model._access_domain("read")
                    domain &= sec.optimize_full(model.sudo().with_context(active_test=False))
                result["domain"] = serialize_domain(request.cr, domain)
            except Exception as e:  # noqa: BLE001
                result["domain_error"] = f"{type(e).__name__}: {e}"
            return request.make_json_response(result)
        except Exception as e:  # noqa: BLE001
            _logger.info("go_orm: cannot resolve domain: %s", e)
            return request.make_json_response({"error": f"{type(e).__name__}: {e}"}, status=422)
