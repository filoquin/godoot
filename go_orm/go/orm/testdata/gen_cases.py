# Run inside `odoo-bin shell` (./godoot cases): builds the oracle that the Go
# integration test compares against. For each case it stores the ids Odoo
# returns and the SQL Odoo generates (only for debugging, never compared).
import json

OUT = "/home/odoo/custom/repositories/godoot/go_orm/go/orm/testdata/odoo_cases.json"

if not env["res.lang"].search([("code", "=", "es_AR")]).active:  # noqa: F821
    env["res.lang"]._activate_lang("es_AR")  # noqa: F821
    env["ir.module.module"].search([("state", "=", "installed")])._update_translations(["es_AR"])  # noqa: F821
    env.cr.commit()  # noqa: F821

CASES = [
    # basic operators
    ("res.partner", []),
    ("res.partner", [("name", "ilike", "a")]),
    ("res.partner", [("name", "not ilike", "a")]),
    ("res.partner", [("name", "=like", "A%")]),
    ("res.partner", [("name", "=ilike", "a%")]),
    ("res.partner", [("email", "=", False)]),
    ("res.partner", [("email", "!=", False)]),
    ("res.partner", [("email", "not like", "example")]),
    ("res.partner", [("id", "in", [1, 2, 3, 7])]),
    ("res.partner", [("id", "not in", [1, 2, 3])]),
    ("res.partner", [("id", ">", 10), ("id", "<=", 20)]),
    ("res.partner", [("is_company", "=", True)]),
    ("res.partner", [("is_company", "=", False)]),
    ("res.partner", [("is_company", "!=", True)]),
    ("res.partner", [("color", "=", 0)]),
    ("res.partner", [("ref", "=?", False)]),
    # polish notation
    ("res.partner", ["|", ("is_company", "=", True), ("name", "ilike", "w")]),
    ("res.partner", ["!", ("name", "ilike", "a")]),
    ("res.partner", ["!", "|", ("email", "=", False), ("is_company", "=", True)]),
    ("res.partner", ["&", "|", ("id", "<", 5), ("id", ">", 30), "!", ("is_company", "=", True)]),
    # active
    ("res.partner", [("active", "=", False)]),
    ("res.partner", [("active", "in", [True, False])]),
    ("res.partner", [], {"active_test": False}),
    # many2one
    ("res.partner", [("country_id", "=", False)]),
    ("res.partner", [("country_id", "!=", False)]),
    ("res.partner", [("parent_id", "in", [1, 3])]),
    ("res.partner", [("parent_id", "not in", [1, 3])]),
    ("res.partner", [("country_id.code", "=", "US")]),
    ("res.partner", [("country_id.code", "!=", "US")]),
    ("res.partner", [("parent_id.name", "ilike", "a")]),
    ("res.partner", [("parent_id.country_id.code", "in", ["US", "BE"])]),
    ("res.partner", [("country_id", "ilike", "united")]),
    ("res.partner", [("country_id", "not ilike", "united")]),
    ("res.partner", [("commercial_partner_id.is_company", "=", True)]),
    # x2many
    ("res.partner", [("child_ids", "!=", False)]),
    ("res.partner", [("child_ids", "=", False)]),
    ("res.partner", [("child_ids.email", "ilike", "example")]),
    ("res.partner", [("child_ids", "in", [7, 8, 9, 10])]),
    ("res.partner", [("category_id", "!=", False)]),
    ("res.partner", [("category_id.name", "ilike", "a")]),
    ("res.partner", [("category_id", "not in", [1])]),
    ("res.partner", [("user_ids", "=", False)]),
    # hierarchy
    ("res.partner", [("id", "child_of", [1])]),
    ("res.partner", [("id", "parent_of", [10, 20])]),
    ("res.partner", [("parent_id", "child_of", [1])]),
    ("res.partner.category", [("id", "child_of", [1])]),
    ("res.partner.category", [("id", "parent_of", [4])]),
    # _inherits
    ("res.users", [("name", "ilike", "a")]),
    ("res.users", [("email", "!=", False), ("share", "=", False)]),
    ("product.product", [("name", "ilike", "desk")]),
    ("product.product", [("list_price", ">", 100)]),
    ("product.product", [("categ_id.name", "ilike", "a")]),
    # translated
    ("res.country", [("name", "ilike", "united")]),
    ("res.country", [("name", "ilike", "unidos")], {"lang": "es_AR"}),
    ("res.country", [("name", "=", "Argentina")]),
    # company dependent
    ("res.partner", [("property_account_receivable_id", "!=", False)]),
    ("res.partner", [("property_account_receivable_id.code", "=like", "1%")]),
    ("res.partner", [("barcode", "=", False)]),
    # dates and accounting
    ("account.move", [("date", ">=", "2026-01-01")]),
    ("account.move", [("state", "=", "posted"), ("move_type", "in", ["out_invoice", "out_refund"])]),
    ("account.move.line", [("account_id.account_type", "=", "asset_receivable")]),
    ("account.move.line", [("move_id.state", "=", "posted"), ("debit", ">", 0)]),
    ("account.move.line", [("partner_id.country_id.code", "=", "US")]),
]


# (login, model, domain): searched as that user, not sudo, so access applies
USER_MODELS = [
    ("res.partner", []),
    ("res.partner", [("name", "ilike", "a")]),
    ("res.users", []),
    ("res.company", []),
    ("account.move", []),
    ("account.move.line", []),
    ("account.move.line", [("partner_id.country_id.code", "=", "US")]),
    ("account.account", [("code", "=like", "1%")]),
    ("product.product", []),
    ("res.partner.category", []),
    ("discuss.channel", []),
    ("mail.message", []),
    ("ir.attachment", []),
]
USER_CASES = [(login, model, dom) for login in ("admin", "demo", "portal", "public") for model, dom in USER_MODELS]


def query_sql(model, domain):
    query = model._search(domain)
    sql = query.select()
    code, params, _flush = sql._sql_tuple
    return env.cr.mogrify(code, params).decode()  # noqa: F821


out = []
for case in CASES:
    model_name, domain = case[0], case[1]
    ctx = case[2] if len(case) > 2 else {}
    model = env[model_name].sudo().with_context(**ctx)  # noqa: F821
    try:
        ids = sorted(model.search(domain).ids)
        sql = query_sql(model, domain)
        error = None
    except Exception as e:  # noqa: BLE001
        ids, sql, error = None, None, str(e)
    out.append({"model": model_name, "domain": domain, "context": ctx, "ids": ids, "odoo_sql": sql, "error": error})

for login, model_name, domain in USER_CASES:
    user = env["res.users"].with_context(active_test=False).search([("login", "=", login)])  # noqa: F821
    if model_name not in env:  # noqa: F821
        continue
    model = env[model_name].with_user(user)  # noqa: F821
    # without allowed_company_ids, env.companies are all the companies of the user
    ctx = {"uid": user.id, "company_ids": [user.company_id.id, *(user.company_ids - user.company_id).ids]}
    try:
        ids, error = sorted(model.search(domain).ids), None
    except Exception as e:  # noqa: BLE001
        ids, error = None, f"{type(e).__name__}: {str(e).splitlines()[0]}"
    out.append({"model": model_name, "domain": domain, "context": ctx, "login": login, "ids": ids, "odoo_sql": None, "error": error})
    env.invalidate_all()  # noqa: F821

with open(OUT, "w") as fh:
    json.dump(out, fh, indent=1, default=list)
print(f"go_orm cases: {len(out)} written to {OUT}, errors: {sum(1 for c in out if c['error'])}")
for c in out:
    if c["error"]:
        print("  ERROR", c["model"], c["domain"], c["error"])
