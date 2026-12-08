# Odoo shell script: export the sales VAT book TXT files with l10n_ar_reports
# (the oracle for the Go port) and print how long it took.
# Env: VATBOOK_FROM, VATBOOK_TO, VATBOOK_OUT (directory).
import os
import time

out = os.environ.get('VATBOOK_OUT', '/tmp/godoot-vatbook-out/odoo')
os.makedirs(out, exist_ok=True)
report = env.ref('l10n_ar_reports.l10n_ar_vat_book_report')
opts = report.get_options({'date': {
    'date_from': os.environ.get('VATBOOK_FROM', '2025-01-01'),
    'date_to': os.environ.get('VATBOOK_TO', '2026-12-31'),
    'mode': 'range', 'filter': 'custom',
}})
for tax_type, vals in opts['ar_vat_book_tax_types_available'].items():
    vals['selected'] = tax_type == 'sale'
opts['txt_type'] = 'sale'

env.invalidate_all()
start = time.perf_counter()
vouchers, aliquots = env['l10n_ar.tax.report.handler']._vat_book_get_txt_files(opts, 'sale')
print(f"odoo: {time.perf_counter() - start:.2f}s ({len(vouchers.splitlines())} vouchers)")
with open(os.path.join(out, 'Ventas.txt'), 'wb') as f:
    f.write(vouchers)
with open(os.path.join(out, 'IVA_Ventas.txt'), 'wb') as f:
    f.write(aliquots)
