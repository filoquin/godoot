# Odoo shell script: the Go algorithm of vatbook.go written in Python (set
# based reads, amounts from the posted lines), to tell how much of the gain
# comes from the method and how much from Go.
# Env: VATBOOK_FROM, VATBOOK_TO, VATBOOK_OUT (directory).
import os
import re
import time

from odoo.tools import float_round

out = os.environ.get('VATBOOK_OUT', '/tmp/godoot-vatbook-out/python')
os.makedirs(out, exist_ok=True)
date_from = os.environ.get('VATBOOK_FROM', '2025-01-01')
date_to = os.environ.get('VATBOOK_TO', '2026-12-31')

INV_AND_REF = {'99', '186', '188', '189', '60'}
NO_DUE_DATE = set("""16 19 20 21 22 23 24 27 28 29 33 34 35 37 38 43 44 45 46 47 48 49 54 55 56 57 58 59 60 61 68 81 82
    83 110 111 112 113 114 115 116 117 118 119 120 150 151 157 158 159 160 161 162 163 164 165 166 167 168 169 170 171
    172 180 182 183 185 186 188 189 190 191 201 202 203 206 207 208 211 212 213 331 332""".split())


def cents(v):
    return round(float_round(v or 0.0, precision_digits=2) * 100)


def amount(c):
    return f"{c:015d}"


def vat_book(env):
    company = env.company
    domain = [
        ('l10n_latam_document_type_id.code', '!=', False),
        ('journal_id.type', 'in', ['sale']),
        ('l10n_latam_use_documents', '=', True),
        ('company_id', 'in', company.ids),
        ('date', '<=', date_to), ('date', '>=', date_from),
        ('state', '=', 'posted'),
    ]
    invs = env['account.move'].search_read(domain, [
        'name', 'invoice_date', 'invoice_date_due', 'move_type', 'amount_total', 'invoice_currency_rate',
        'currency_id', 'l10n_latam_document_type_id', 'partner_id', 'commercial_partner_id',
    ], order='invoice_date asc, name asc, id asc', load=None)
    by_id = {}
    for inv in invs:
        inv.update(vat_order=[], vat_base={}, vat_raw={}, vat_tax={}, tribute={}, profits=0, any_vat=False,
                   vat_tax_ids={}, unsupported='')
        by_id[inv['id']] = inv

    docs = {d['id']: d for d in env['l10n_latam.document.type'].browse(
        {i['l10n_latam_document_type_id'] for i in invs}).read(['code', 'l10n_ar_letter', 'doc_code_prefix'])}
    currencies = {c['id']: c['l10n_ar_afip_code'] for c in env['res.currency'].browse(
        {i['currency_id'] for i in invs}).read(['l10n_ar_afip_code'])}

    lines = env['account.move.line'].search_read([
        ('move_id', 'any', domain), ('display_type', 'in', ['product', 'tax', 'rounding', 'epd', 'discount',
            'non_deductible_product', 'non_deductible_product_total', 'non_deductible_tax']),
    ], ['move_id', 'display_type', 'tax_ids', 'tax_line_id', 'price_subtotal', 'amount_currency',
        'price_unit', 'quantity', 'discount'], order='id', load=None)

    tax_ids = {l['tax_line_id'] for l in lines if l['tax_line_id']} | {t for l in lines for t in l['tax_ids']}
    taxes = env['account.tax'].browse(tax_ids).read(
        ['tax_group_id', 'amount_type', 'price_include_override', 'include_base_amount'], load=None)
    groups = {g['id']: g for g in env['account.tax.group'].browse({t['tax_group_id'] for t in taxes}).read(
        ['l10n_ar_vat_afip_code', 'l10n_ar_tribute_afip_code'])}
    profits = env['account.chart.template'].with_company(company).ref('tax_group_percepcion_ganancias', raise_if_not_found=False)
    company_price_include = company.account_price_include == 'tax_included'
    tax_info, tax_unsupported = {}, {}
    for t in taxes:
        g = groups[t['tax_group_id']]
        tax_info[t['id']] = (g['l10n_ar_vat_afip_code'] or '', g['l10n_ar_tribute_afip_code'] or '',
                             bool(profits) and t['tax_group_id'] == profits.id)
        override = t['price_include_override']
        if t['amount_type'] != 'percent':
            tax_unsupported[t['id']] = f"{t['amount_type']} tax"
        elif override == 'tax_included' or (not override and company_price_include):
            tax_unsupported[t['id']] = 'price included tax'
        elif t['include_base_amount']:
            tax_unsupported[t['id']] = 'tax affecting the base of other taxes'

    def mark(inv, why):
        inv['unsupported'] = inv['unsupported'] or why

    for l in lines:
        inv = by_id.get(l['move_id'])
        if inv is None:
            continue
        if l['display_type'] not in ('tax', 'product'):
            mark(inv, f"{l['display_type']} line")
            continue
        if l['display_type'] == 'tax':
            vat, tribute, is_profit = tax_info[l['tax_line_id']]
            sign = -1 if inv['move_type'] in ('out_invoice', 'out_receipt', 'in_refund') else 1
            a = cents(l['amount_currency']) * sign
            inv['vat_tax'][vat] = inv['vat_tax'].get(vat, 0) + a
            inv['tribute'][tribute] = inv['tribute'].get(tribute, 0) + a
            if is_profit:
                inv['profits'] += a
            continue
        base = cents(l['price_subtotal'])
        raw = l['price_unit'] * (1 - l['discount'] / 100) * l['quantity']
        codes = []
        for t in l['tax_ids'] or [None]:
            code = tax_info[t][0] if t else ''
            if t in tax_unsupported:
                mark(inv, tax_unsupported[t])
            if code not in ('', '0'):
                inv['any_vat'] = True
                if code in codes:
                    mark(inv, f"two taxes with VAT code {code} on one line")
                inv['vat_tax_ids'].setdefault(code, set()).add(t)
            if code not in codes:
                codes.append(code)
        for code in codes:
            if code not in inv['vat_base']:
                inv['vat_order'].append(code)
            inv['vat_base'][code] = inv['vat_base'].get(code, 0) + base
            inv['vat_raw'][code] = inv['vat_raw'].get(code, 0.0) + raw

    if company.tax_calculation_rounding_method == 'round_globally':
        for inv in invs:
            for code, ids in inv['vat_tax_ids'].items():
                if len(ids) > 1:
                    mark(inv, f"several taxes with VAT code {code}")
            for code, raw in inv['vat_raw'].items():
                inv['vat_base'][code] = cents(raw)

    partner_ids = {i['partner_id'] for i in invs} | {i['commercial_partner_id'] for i in invs}
    partners = {p['id']: p for p in env['res.partner'].browse(partner_ids).read([
        'name', 'vat', 'is_company', 'commercial_partner_id', 'l10n_ar_afip_code', 'l10n_ar_afip_id_value',
        'l10n_ar_afip_responsibility_type_id'], load=None)}
    resp = {r['id']: r['code'] for r in env['l10n_ar.afip.responsibility.type'].with_context(active_test=False).search_read([], ['code'])}

    cbte, alic = [], []
    unsupported = {inv['id']: inv['unsupported'] for inv in invs if inv['unsupported']}
    for inv in invs:
        if inv['unsupported']:
            continue
        doc = docs[inv['l10n_latam_document_type_id']]
        code = doc['code']
        if code in ('66', '67'):
            pos, number = f"{0:05d}", f"{0:020d}"
        else:
            doc_number = inv['name'].split(' ', 1)[-1] if doc['doc_code_prefix'] else inv['name']
            p, n = doc_number.split('-')
            pos, number = f"{int(p):05d}", f"{int(n):020d}"
        s = -1 if inv['move_type'] in ('out_refund', 'in_refund') and code in INV_AND_REF else 1
        doc_code = f"{int(code):03d}"

        rows = []
        for vat in inv['vat_order']:
            if vat in ('', '0', '1', '2'):
                continue
            base, tax = s * inv['vat_base'][vat], s * inv['vat_tax'].get(vat, 0)
            if not base and not tax:
                continue
            if vat == '3':
                tax = 0
            rows.append(doc_code + pos + number + amount(base) + vat.rjust(4, '0') + amount(tax))
        if not rows and inv['any_vat']:
            rows.append(doc_code + pos + number + amount(0) + '0003' + amount(0))
        alic += rows

        partner = partners[inv['partner_id']]
        rcode = resp.get(partner['l10n_ar_afip_responsibility_type_id'])
        if rcode == '5' or (rcode == '10' and not partners[partner['commercial_partner_id']]['is_company']):
            pdoc = f"{int(partner['l10n_ar_afip_code'] or 0):0>2d}"
            pnum = re.sub("[^0-9]", "", partner['l10n_ar_afip_id_value'] or '')
        elif rcode in ('8', '9'):
            raise NotImplementedError('foreign partner')
        else:
            pdoc, pnum = '80', partner['vat']
        exempt, untaxed = s * inv['vat_base'].get('2', 0), s * inv['vat_base'].get('1', 0)
        total = cents(inv['amount_total']) * s
        if exempt:
            op = 'Z' if rcode == '10' else 'X' if doc['l10n_ar_letter'] == 'E' else 'E'
        elif code == '66':
            op = 'E'
        elif untaxed:
            op = 'N'
        else:
            op = ' '
        t = inv['tribute']
        row = [
            inv['invoice_date'].strftime('%Y%m%d'), doc_code, pos, number, number, pdoc, pnum.rjust(20, '0'),
            partners[inv['commercial_partner_id']]['name'].ljust(30, ' ')[:30],
            amount(total), amount(untaxed), amount(0), amount(exempt),
            amount(s * (inv['profits'] + t.get('06', 0))),
            amount(s * t.get('07', 0)), amount(s * t.get('08', 0)), amount(s * t.get('04', 0)),
            str(currencies[inv['currency_id']]),
            f"{round(float_round(1 / inv['invoice_currency_rate'], precision_digits=6) * 10**6):010d}",
            str(len(rows)), op, amount(s * t.get('99', 0)),
            '00000000' if code in NO_DUE_DATE else inv['invoice_date_due'].strftime('%Y%m%d'),
        ]
        cbte.append(''.join(row))
    return '\r\n'.join(cbte).encode('ISO-8859-1', 'ignore'), '\r\n'.join(alic).encode('ISO-8859-1'), unsupported


env.invalidate_all()
start = time.perf_counter()
vouchers, aliquots, unsupported = vat_book(env)
print(f"python: {time.perf_counter() - start:.2f}s ({len(unsupported)} unsupported invoices left out)")
with open(os.path.join(out, 'unsupported.txt'), 'w') as f:
    f.writelines(f"{i}\t{unsupported[i]}\n" for i in sorted(unsupported))
with open(os.path.join(out, 'Ventas.txt'), 'wb') as f:
    f.write(vouchers)
with open(os.path.join(out, 'IVA_Ventas.txt'), 'wb') as f:
    f.write(aliquots)
