from datetime import date

from .utils import make_cuit


def post_init_hook(env):
    """Make the main company a valid Argentine RI issuer for pre-printed invoices."""
    company = env.ref("base.main_company")
    vat = next(v for n in range(71000000, 71000100) if (v := make_cuit(30, n)))
    company.write({
        "name": "Godoot AR SA",
        "vat": vat,
        "l10n_ar_afip_responsibility_type_id": env.ref("l10n_ar.res_IVARI").id,
        "l10n_ar_afip_start_date": date(2020, 1, 1),
        "l10n_ar_gross_income_type": "local",
        "l10n_ar_gross_income_number": vat,
    })
