# Odoo shell script: export the sales VAT book TXT files with l10n_ar_reports
# (the oracle for the Go port) and print how long it took.
# Env: VATBOOK_FROM, VATBOOK_TO, VATBOOK_OUT (directory), VATBOOK_EXCLUDE (file
# whose lines start with the id of an invoice to leave out, as Go writes it).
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

exclude = set()
if os.path.exists(os.environ.get('VATBOOK_EXCLUDE', '')):
    with open(os.environ['VATBOOK_EXCLUDE']) as f:
        exclude = {int(line.split('\t')[0]) for line in f if line.strip()}
Handler = type(env['l10n_ar.tax.report.handler'])
original = Handler._vat_book_get_txt_invoices


def _vat_book_get_txt_invoices(self, options):
    return original(self, options).filtered(lambda m: m.id not in exclude)


Handler._vat_book_get_txt_invoices = _vat_book_get_txt_invoices

env.invalidate_all()
start = time.perf_counter()
vouchers, aliquots = env['l10n_ar.tax.report.handler']._vat_book_get_txt_files(opts, 'sale')
print(f"odoo: {time.perf_counter() - start:.2f}s ({len(vouchers.splitlines())} vouchers, {len(exclude)} left out)")
with open(os.path.join(out, 'Ventas.txt'), 'wb') as f:
    f.write(vouchers)
with open(os.path.join(out, 'IVA_Ventas.txt'), 'wb') as f:
    f.write(aliquots)
