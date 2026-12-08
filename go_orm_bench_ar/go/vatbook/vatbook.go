// Package vatbook builds the Argentine sales VAT book TXT files (ARCA
// REGINFO_CV_CBTE and REGINFO_CV_ALICUOTAS) like l10n_ar_reports does, but
// from stored amounts: Odoo runs its tax engine again for every invoice,
// here bases and taxes come from the posted move lines.
package vatbook

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"godoot/orm"
)

// ErrUnsupported marks invoices this port does not handle yet (foreign
// partners, purchases); Odoo must be used for them.
var ErrUnsupported = errors.New("vatbook: unsupported")

type Options struct {
	CompanyIDs []int64
	DateFrom   string // YYYY-MM-DD, optional
	DateTo     string // YYYY-MM-DD
	// SkipUnsupported leaves out the invoices this port can not compute
	// (listed in Result.Unsupported) instead of failing.
	SkipUnsupported bool
}

type Result struct {
	Vouchers, Aliquots []byte
	Unsupported        map[int64]string // invoice id: reason
}

// documents valid as both invoice and refund: refunds are reported negative
var invAndRefCodes = map[string]bool{"99": true, "186": true, "188": true, "189": true, "60": true}

// sale document types reported with due date 00000000
var noDueDateCodes = map[string]bool{}

func init() {
	for _, c := range strings.Fields(`16 19 20 21 22 23 24 27 28 29 33 34 35 37 38 43 44 45 46 47 48 49 54 55 56 57
		58 59 60 61 68 81 82 83 110 111 112 113 114 115 116 117 118 119 120 150 151 157 158 159 160 161 162 163 164
		165 166 167 168 169 170 171 172 180 182 183 185 186 188 189 190 191 201 202 203 206 207 208 211 212 213 331 332`) {
		noDueDateCodes[c] = true
	}
}

type taxInfo struct {
	vatCode     string // tax group l10n_ar_vat_afip_code, "" if none
	tributeCode string // tax group l10n_ar_tribute_afip_code
	profits     bool   // tax group is "percepción ganancias"
	// why the base of this tax is not price_unit * (1 - discount) * quantity, "" if it is
	unsupported string
}

type partnerInfo struct {
	name, vat, afipCode, afipID, respCode string
	isCompany                             bool
	commercialID                          int64
}

type docType struct{ code, letter, prefix string }

type invoice struct {
	id                            int64
	name, date, dateDue, moveType string
	total                         int64 // cents
	rate                          float64
	currencyCode                  string
	doc                           docType
	partnerID, commercialID       int64
	// per invoice aggregates, cents in document sign
	vatOrder   []string           // VAT codes in order of first appearance on base lines
	vatBase    map[string]int64   // base per VAT code
	vatRaw     map[string]float64 // unrounded base per VAT code (round_globally)
	vatTax     map[string]int64   // tax per VAT code
	tributeTax map[string]int64
	profitsTax int64
	anyVatTax  bool                      // a line has a tax whose group has a VAT code other than "0"
	vatTaxIDs  map[string]map[int64]bool // taxes per VAT code, on base lines
	// set when the amounts can not be taken from the stored lines
	unsupported string
}

// SaleTXT returns the vouchers file (Ventas.txt) and the aliquots file
// (IVA_Ventas.txt), byte for byte as Odoo exports them.
func SaleTXT(ctx context.Context, env *orm.Env, opts Options) (*Result, error) {
	invDomain := orm.Domain{
		orm.C("l10n_latam_document_type_id.code", "!=", false),
		orm.C("journal_id.type", "in", []any{"sale"}),
		// l10n_latam_use_documents is searched by Odoo through this domain
		orm.C("journal_id.l10n_latam_use_documents", "=", true),
		orm.C("move_type", "!=", "in_receipt"),
		orm.C("company_id", "in", int64sToAny(opts.CompanyIDs)),
		orm.C("date", "<=", opts.DateTo),
		orm.C("state", "=", "posted"),
	}
	if opts.DateFrom != "" {
		invDomain = append(invDomain, orm.C("date", ">=", opts.DateFrom))
	}

	invs, err := loadInvoices(ctx, env, invDomain)
	if err != nil {
		return nil, err
	}
	if err := loadAmounts(ctx, env, invDomain, invs); err != nil {
		return nil, err
	}
	partners, err := loadPartners(ctx, env, invs)
	if err != nil {
		return nil, err
	}

	res := &Result{Unsupported: map[int64]string{}}
	for _, inv := range invs.list {
		if inv.unsupported != "" {
			res.Unsupported[inv.id] = inv.unsupported
		}
	}
	if len(res.Unsupported) > 0 && !opts.SkipUnsupported {
		for id, why := range res.Unsupported {
			return nil, fmt.Errorf("%w: %d invoices, e.g. %d: %s", ErrUnsupported, len(res.Unsupported), id, why)
		}
	}

	var cbte, alic bytes.Buffer
	first := true
	for _, inv := range invs.list {
		if inv.unsupported != "" {
			continue
		}
		pos, number, err := numberParts(inv)
		if err != nil {
			return nil, err
		}
		rows := aliquotRows(inv, pos, number)
		for _, r := range rows {
			if alic.Len() > 0 {
				alic.WriteString("\r\n")
			}
			alic.WriteString(r)
		}
		row, err := voucherRow(inv, partners, pos, number, len(rows))
		if err != nil {
			return nil, err
		}
		if !first {
			cbte.WriteString("\r\n")
		}
		first = false
		cbte.Write(latin1(row))
	}
	res.Vouchers, res.Aliquots = cbte.Bytes(), alic.Bytes()
	return res, nil
}

type invoiceSet struct {
	list []*invoice
	byID map[int64]*invoice
}

func loadInvoices(ctx context.Context, env *orm.Env, domain orm.Domain) (*invoiceSet, error) {
	recs, err := env.Model("account.move").SearchRead(ctx, domain, []string{
		"name", "invoice_date", "invoice_date_due", "move_type", "amount_total", "invoice_currency_rate",
		"currency_id", "l10n_latam_document_type_id", "partner_id", "commercial_partner_id",
	}, orm.SearchOptions{Order: "invoice_date asc, name asc, id asc"})
	if err != nil {
		return nil, err
	}
	docs, err := readDocTypes(ctx, env, recs)
	if err != nil {
		return nil, err
	}
	currencies, err := readCurrencies(ctx, env, recs)
	if err != nil {
		return nil, err
	}
	set := &invoiceSet{byID: make(map[int64]*invoice, len(recs))}
	for _, r := range recs {
		inv := &invoice{
			id:           r["id"].(int64),
			name:         str(r["name"]),
			date:         str(r["invoice_date"]),
			dateDue:      str(r["invoice_date_due"]),
			moveType:     str(r["move_type"]),
			total:        cents(r["amount_total"]),
			rate:         num(r["invoice_currency_rate"]),
			currencyCode: currencies[m2o(r["currency_id"])],
			doc:          docs[m2o(r["l10n_latam_document_type_id"])],
			partnerID:    m2o(r["partner_id"]),
			commercialID: m2o(r["commercial_partner_id"]),
			vatBase:      map[string]int64{},
			vatTax:       map[string]int64{},
			vatRaw:       map[string]float64{},
			vatTaxIDs:    map[string]map[int64]bool{},
			tributeTax:   map[string]int64{},
		}
		set.list = append(set.list, inv)
		set.byID[inv.id] = inv
	}
	return set, nil
}

func readDocTypes(ctx context.Context, env *orm.Env, recs []orm.Record) (map[int64]docType, error) {
	out := map[int64]docType{}
	rows, err := env.Model("l10n_latam.document.type").Browse(distinct(recs, "l10n_latam_document_type_id")...).
		Read(ctx, []string{"code", "l10n_ar_letter", "doc_code_prefix"})
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		out[r["id"].(int64)] = docType{code: str(r["code"]), letter: str(r["l10n_ar_letter"]), prefix: str(r["doc_code_prefix"])}
	}
	return out, nil
}

func readCurrencies(ctx context.Context, env *orm.Env, recs []orm.Record) (map[int64]string, error) {
	out := map[int64]string{}
	rows, err := env.Model("res.currency").Browse(distinct(recs, "currency_id")...).Read(ctx, []string{"l10n_ar_afip_code"})
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		out[r["id"].(int64)] = str(r["l10n_ar_afip_code"])
	}
	return out, nil
}

// loadAmounts aggregates base and tax amounts per invoice, grouped like
// account.tax._aggregate_base_lines_tax_details: a base line adds its base
// once per grouping key, a tax line adds its amount to its tax's key.
func loadAmounts(ctx context.Context, env *orm.Env, invDomain orm.Domain, invs *invoiceSet) error {
	lines, err := env.Model("account.move.line").SearchRead(ctx, orm.Domain{
		orm.C("move_id", "any", invDomain),
		orm.C("display_type", "in", []any{"product", "tax", "rounding", "epd", "discount",
			"non_deductible_product", "non_deductible_product_total", "non_deductible_tax"}),
	}, []string{"move_id", "display_type", "tax_ids", "tax_line_id", "price_subtotal", "amount_currency",
		"price_unit", "quantity", "discount"},
		orm.SearchOptions{Order: "id"})
	if err != nil {
		return err
	}
	taxIDs := map[int64]bool{}
	for _, l := range lines {
		if id := m2o(l["tax_line_id"]); id != 0 {
			taxIDs[id] = true
		}
		ids, _ := l["tax_ids"].([]int64)
		for _, id := range ids {
			taxIDs[id] = true
		}
	}
	company, err := readCompany(ctx, env)
	if err != nil {
		return err
	}
	taxes, err := loadTaxes(ctx, env, keys(taxIDs), company.priceInclude)
	if err != nil {
		return err
	}
	for _, l := range lines {
		inv := invs.byID[m2o(l["move_id"])]
		if inv == nil {
			continue
		}
		switch kind := str(l["display_type"]); kind {
		case "tax", "product":
		default:
			inv.markUnsupported(kind + " line")
			continue
		}
		if str(l["display_type"]) == "tax" {
			t := taxes[m2o(l["tax_line_id"])]
			amount := cents(l["amount_currency"]) * directionSign(inv.moveType)
			inv.vatTax[t.vatCode] += amount
			inv.tributeTax[t.tributeCode] += amount
			if t.profits {
				inv.profitsTax += amount
			}
			continue
		}
		base := cents(l["price_subtotal"])
		raw := num(l["price_unit"]) * (1 - num(l["discount"])/100) * num(l["quantity"])
		ids, _ := l["tax_ids"].([]int64)
		if len(ids) == 0 {
			inv.addVatBase("", base, raw)
			continue
		}
		seen := map[string]bool{}
		for _, id := range ids {
			t := taxes[id]
			if t.unsupported != "" {
				inv.markUnsupported(t.unsupported)
			}
			code := t.vatCode
			if code != "" && code != "0" {
				inv.anyVatTax = true
				if seen[code] {
					// Odoo rounds and spreads the base per tax, not per VAT code
					inv.markUnsupported("two taxes with VAT code " + code + " on one line")
				}
				if inv.vatTaxIDs[code] == nil {
					inv.vatTaxIDs[code] = map[int64]bool{}
				}
				inv.vatTaxIDs[code][id] = true
			}
			if !seen[code] {
				seen[code] = true
				inv.addVatBase(code, base, raw)
			}
		}
	}
	if company.roundGlobally {
		// round_globally: the base of a group is its unrounded total, rounded once
		for _, inv := range invs.list {
			for code, ids := range inv.vatTaxIDs {
				if len(ids) > 1 {
					inv.markUnsupported("several taxes with VAT code " + code)
				}
			}
			for code, raw := range inv.vatRaw {
				inv.vatBase[code] = int64(math.Round(floatRound(raw, 2) * 100))
			}
		}
	}
	return nil
}

func (inv *invoice) addVatBase(code string, base int64, raw float64) {
	if _, ok := inv.vatBase[code]; !ok {
		inv.vatOrder = append(inv.vatOrder, code)
	}
	inv.vatBase[code] += base
	inv.vatRaw[code] += raw
}

func (inv *invoice) markUnsupported(why string) {
	if inv.unsupported == "" {
		inv.unsupported = why
	}
}

type companySettings struct {
	roundGlobally bool // tax_calculation_rounding_method; otherwise bases are rounded per line
	priceInclude  bool // account_price_include: default of taxes without price_include_override
}

func readCompany(ctx context.Context, env *orm.Env) (companySettings, error) {
	recs, err := env.Model("res.company").Browse(env.Ctx.CompanyID).
		Read(ctx, []string{"tax_calculation_rounding_method", "account_price_include"})
	if err != nil || len(recs) == 0 {
		return companySettings{}, fmt.Errorf("vatbook: read company: %w", err)
	}
	return companySettings{
		roundGlobally: str(recs[0]["tax_calculation_rounding_method"]) == "round_globally",
		priceInclude:  str(recs[0]["account_price_include"]) == "tax_included",
	}, nil
}

// loadTaxes reads taxes by id: account.tax overrides _search, so it can not be searched from Go.
func loadTaxes(ctx context.Context, env *orm.Env, ids []int64, companyPriceInclude bool) (map[int64]taxInfo, error) {
	recs, err := env.Model("account.tax").Browse(ids...).
		Read(ctx, []string{"tax_group_id", "amount_type", "price_include_override", "include_base_amount"})
	if err != nil {
		return nil, err
	}
	groups, err := env.Model("account.tax.group").Browse(distinct(recs, "tax_group_id")...).
		Read(ctx, []string{"l10n_ar_vat_afip_code", "l10n_ar_tribute_afip_code"})
	if err != nil {
		return nil, err
	}
	profitIDs, err := profitsGroupIDs(ctx, env)
	if err != nil {
		return nil, err
	}
	byGroup := map[int64]taxInfo{}
	for _, g := range groups {
		id := g["id"].(int64)
		byGroup[id] = taxInfo{vatCode: str(g["l10n_ar_vat_afip_code"]), tributeCode: str(g["l10n_ar_tribute_afip_code"]), profits: profitIDs[id]}
	}
	out := map[int64]taxInfo{}
	for _, t := range recs {
		info := byGroup[m2o(t["tax_group_id"])]
		override := str(t["price_include_override"])
		switch {
		case str(t["amount_type"]) != "percent":
			info.unsupported = str(t["amount_type"]) + " tax"
		case override == "tax_included" || (override == "" && companyPriceInclude):
			info.unsupported = "price included tax"
		case t["include_base_amount"] == true:
			info.unsupported = "tax affecting the base of other taxes"
		}
		out[t["id"].(int64)] = info
	}
	return out, nil
}

// profitsGroupIDs finds the per company "tax_group_percepcion_ganancias" groups.
func profitsGroupIDs(ctx context.Context, env *orm.Env) (map[int64]bool, error) {
	recs, err := env.Model("ir.model.data").SearchRead(ctx, orm.Domain{
		orm.C("module", "=", "account"),
		orm.C("model", "=", "account.tax.group"),
		orm.C("name", "=like", "%\\_tax\\_group\\_percepcion\\_ganancias"),
	}, []string{"res_id"}, orm.SearchOptions{})
	if err != nil {
		return nil, err
	}
	out := map[int64]bool{}
	for _, r := range recs {
		out[toInt(r["res_id"])] = true
	}
	return out, nil
}

func loadPartners(ctx context.Context, env *orm.Env, invs *invoiceSet) (map[int64]partnerInfo, error) {
	idset := map[int64]bool{}
	for _, inv := range invs.list {
		idset[inv.partnerID] = true
		idset[inv.commercialID] = true
	}
	recs, err := env.Model("res.partner").Browse(keys(idset)...).Read(ctx, []string{
		"name", "vat", "is_company", "commercial_partner_id", "l10n_ar_afip_code", "l10n_ar_afip_id_value",
		"l10n_ar_afip_responsibility_type_id",
	})
	if err != nil {
		return nil, err
	}
	resp, err := noActive(env).Model("l10n_ar.afip.responsibility.type").SearchRead(ctx, nil, []string{"code"}, orm.SearchOptions{})
	if err != nil {
		return nil, err
	}
	respCode := map[int64]string{}
	for _, r := range resp {
		respCode[r["id"].(int64)] = str(r["code"])
	}
	out := map[int64]partnerInfo{}
	for _, r := range recs {
		out[r["id"].(int64)] = partnerInfo{
			name:         str(r["name"]),
			vat:          str(r["vat"]),
			isCompany:    r["is_company"] == true,
			commercialID: m2o(r["commercial_partner_id"]),
			afipCode:     str(r["l10n_ar_afip_code"]),
			afipID:       str(r["l10n_ar_afip_id_value"]),
			respCode:     respCode[m2o(r["l10n_ar_afip_responsibility_type_id"])],
		}
	}
	return out, nil
}

func numberParts(inv *invoice) (pos, number string, err error) {
	if inv.doc.code == "66" || inv.doc.code == "67" {
		return fmt.Sprintf("%05d", 0), fmt.Sprintf("%020d", 0), nil
	}
	docNumber := inv.name
	if inv.doc.prefix != "" {
		if _, after, ok := strings.Cut(docNumber, " "); ok {
			docNumber = after
		}
	}
	p, n, ok := strings.Cut(docNumber, "-")
	pi, err1 := strconv.Atoi(p)
	ni, err2 := strconv.Atoi(n)
	if !ok || err1 != nil || err2 != nil {
		return "", "", fmt.Errorf("vatbook: invoice %d: bad document number %q", inv.id, docNumber)
	}
	return fmt.Sprintf("%05d", pi), fmt.Sprintf("%020d", ni), nil
}

func (inv *invoice) sign() int64 {
	if isRefund(inv.moveType) && invAndRefCodes[inv.doc.code] {
		return -1
	}
	return 1
}

// aliquotRows mirrors _vat_book_get_REGINFO_CV_ALICUOTAS for sales.
func aliquotRows(inv *invoice, pos, number string) []string {
	docCode := fmt.Sprintf("%03d", atoi(inv.doc.code))
	row := func(base, tax int64, code string) string {
		return docCode + pos + number + amount(base) + padZero(code, 4) + amount(tax)
	}
	var rows []string
	s := inv.sign()
	for _, code := range inv.vatOrder {
		if code == "" || code == "0" || code == "1" || code == "2" {
			continue
		}
		base, tax := s*inv.vatBase[code], s*inv.vatTax[code]
		if base == 0 && tax == 0 {
			continue
		}
		if code == "3" {
			tax = 0
		}
		rows = append(rows, row(base, tax, code))
	}
	if len(rows) == 0 && inv.anyVatTax {
		rows = append(rows, row(0, 0, "3"))
	}
	return rows
}

// voucherRow mirrors _vat_book_get_REGINFO_CV_CBTE for sales.
func voucherRow(inv *invoice, partners map[int64]partnerInfo, pos, number string, aliquotCount int) (string, error) {
	partner := partners[inv.partnerID]
	docCode, docNumber, err := partnerDocument(inv, partner, partners)
	if err != nil {
		return "", err
	}
	s := inv.sign()
	exempt, untaxed := s*inv.vatBase["2"], s*inv.vatBase["1"]
	total := inv.total
	if isRefund(inv.moveType) && invAndRefCodes[inv.doc.code] {
		total = -total
	}
	operation := " "
	switch {
	case exempt != 0 && partner.respCode == "10":
		operation = "Z"
	case exempt != 0 && inv.doc.letter == "E":
		operation = "X"
	case exempt != 0:
		operation = "E"
	case inv.doc.code == "66":
		operation = "E"
	case untaxed != 0:
		operation = "N"
	}
	due := "00000000"
	if !noDueDateCodes[inv.doc.code] {
		due = strings.ReplaceAll(inv.dateDue, "-", "")
	}
	// perc_imp_nacionales (profits + other_perc, never set by Odoo) + vat_perc
	perc := s * (inv.profitsTax + inv.tributeTax["06"])
	name := []rune(partners[inv.commercialID].name)
	for len(name) < 30 {
		name = append(name, ' ')
	}
	var b strings.Builder
	b.WriteString(strings.ReplaceAll(inv.date, "-", ""))
	b.WriteString(fmt.Sprintf("%03d", atoi(inv.doc.code)))
	b.WriteString(pos)
	b.WriteString(number)
	b.WriteString(number)
	b.WriteString(docCode)
	b.WriteString(docNumber)
	b.WriteString(string(name[:30]))
	b.WriteString(amount(total))
	b.WriteString(amount(untaxed))
	b.WriteString(amount(0))
	b.WriteString(amount(exempt))
	b.WriteString(amount(perc))
	b.WriteString(amount(s * inv.tributeTax["07"]))
	b.WriteString(amount(s * inv.tributeTax["08"]))
	b.WriteString(amount(s * inv.tributeTax["04"]))
	b.WriteString(inv.currencyCode)
	b.WriteString(fmt.Sprintf("%010d", int64(floatRound(floatRound(1/inv.rate, 6)*1e6, 0))))
	b.WriteString(strconv.Itoa(aliquotCount))
	b.WriteString(operation)
	b.WriteString(amount(s * inv.tributeTax["99"]))
	b.WriteString(due)
	return b.String(), nil
}

func partnerDocument(inv *invoice, p partnerInfo, partners map[int64]partnerInfo) (string, string, error) {
	switch {
	case p.respCode == "5" || (p.respCode == "10" && !partners[p.commercialID].isCompany):
		digits := strings.Map(func(r rune) rune {
			if r >= '0' && r <= '9' {
				return r
			}
			return -1
		}, p.afipID)
		return fmt.Sprintf("%02d", atoi(p.afipCode)), padZero(digits, 20), nil
	case p.respCode == "8" || p.respCode == "9":
		return "", "", fmt.Errorf("%w: invoice %d: foreign partner", ErrUnsupported, inv.id)
	default:
		if p.afipCode != "80" || p.vat == "" {
			return "", "", fmt.Errorf("vatbook: invoice %d: no VAT configured for partner %q", inv.id, p.name)
		}
		return "80", padZero(p.vat, 20), nil
	}
}

// amount is _vat_book_format_amount with the default padding and decimals.
func amount(c int64) string { return fmt.Sprintf("%015d", c) }

// floatRound is odoo.tools.float_round (half away from zero, with Odoo's epsilon).
func floatRound(v float64, digits int) float64 {
	scale := math.Pow10(digits)
	n := v * scale
	if n == 0 {
		return 0
	}
	eps := math.Pow(2, math.Log2(math.Abs(n))-52)
	n += math.Copysign(eps, n)
	return math.Round(n) / scale
}

func directionSign(moveType string) int64 {
	switch moveType {
	case "out_invoice", "out_receipt", "in_refund":
		return -1
	}
	return 1
}

func isRefund(moveType string) bool { return moveType == "out_refund" || moveType == "in_refund" }

// latin1 encodes to ISO-8859-1 dropping what does not fit, like encode('ISO-8859-1', 'ignore').
func latin1(s string) []byte {
	out := make([]byte, 0, len(s))
	for _, r := range s {
		if r < 256 {
			out = append(out, byte(r))
		}
	}
	return out
}

func cents(v any) int64 { return int64(math.Round(floatRound(num(v), 2) * 100)) }

func num(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case int64:
		return float64(x)
	}
	return 0
}

func str(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func m2o(v any) int64 {
	if a, ok := v.([]any); ok && len(a) == 2 {
		return toInt(a[0])
	}
	return 0
}

func toInt(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case int32:
		return int64(x)
	case float64:
		return int64(x)
	}
	return 0
}

func atoi(s string) int { n, _ := strconv.Atoi(s); return n }

// padZero is Python's str.rjust(width, '0').
func padZero(s string, width int) string {
	if n := width - len([]rune(s)); n > 0 {
		return strings.Repeat("0", n) + s
	}
	return s
}

func noActive(env *orm.Env) *orm.Env {
	ctx, f := env.Ctx, false
	ctx.ActiveTest = &f
	return env.WithContext(ctx)
}

func distinct(recs []orm.Record, field string) []int64 {
	seen := map[int64]bool{}
	var out []int64
	for _, r := range recs {
		if id := m2o(r[field]); id != 0 && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

func keys(set map[int64]bool) []int64 {
	out := make([]int64, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	return out
}

func int64sToAny(ids []int64) []any {
	out := make([]any, len(ids))
	for i, id := range ids {
		out[i] = id
	}
	return out
}
