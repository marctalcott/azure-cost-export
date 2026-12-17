package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// A costColumn is one column of the costs table and the names it has in the files Azure
// produces. Cost details reports for EA and MCA, and Cost Management exports in the
// FOCUS format, each name things differently; every name present is used, in order.
// Matching ignores case.
type costColumn struct {
	name  string
	kind  string // text, lower, num, date, tags
	names []string
}

var costColumns = []costColumn{
	{"date", "date", []string{"date", "usagedate", "chargeperiodstart"}},
	{"billing_account_id", "text", []string{"billingaccountid"}},
	{"billing_account_name", "text", []string{"billingaccountname"}},
	{"billing_profile_id", "text", []string{"billingprofileid"}},
	{"billing_profile_name", "text", []string{"billingprofilename"}},
	{"invoice_section", "text", []string{"invoicesectionname"}},
	{"subscription_id", "lower", []string{"subscriptionid", "subscriptionguid", "subaccountid"}},
	{"subscription_name", "text", []string{"subscriptionname", "subaccountname"}},
	{"resource_group", "lower", []string{"resourcegroup", "resourcegroupname", "x_resourcegroupname"}},
	{"resource_id", "lower", []string{"resourceid", "instanceid", "instancename"}},
	{"location", "lower", []string{"resourcelocation", "location", "regionid"}},
	{"meter_category", "text", []string{"metercategory", "x_skumetercategory"}},
	{"meter_subcategory", "text", []string{"metersubcategory", "x_skumetersubcategory"}},
	{"meter_name", "text", []string{"metername", "x_skumetername"}},
	{"meter_id", "text", []string{"meterid", "x_skumeterid"}},
	{"product", "text", []string{"productname", "product", "x_skudescription"}},
	{"service", "text", []string{"consumedservice", "servicename"}},
	{"unit", "text", []string{"unitofmeasure", "consumedunit"}},
	{"quantity", "num", []string{"quantity", "consumedquantity"}},
	{"cost", "num", []string{"costinbillingcurrency", "cost", "pretaxcost", "billedcost"}},
	{"cost_usd", "num", []string{"costinusd"}},
	{"payg_cost", "num", []string{"paygcostinbillingcurrency", "listcost"}},
	{"unit_price", "num", []string{"effectiveprice", "unitprice"}},
	{"currency", "text", []string{"billingcurrency", "billingcurrencycode", "currency"}},
	{"charge_type", "text", []string{"chargetype", "chargecategory"}},
	{"pricing_model", "text", []string{"pricingmodel", "pricingcategory"}},
	{"reservation_name", "text", []string{"reservationname", "commitmentdiscountname"}},
	{"benefit_name", "text", []string{"benefitname"}},
	{"frequency", "text", []string{"frequency", "chargefrequency"}},
	{"publisher_type", "text", []string{"publishertype", "x_publishercategory"}},
	{"cost_center", "text", []string{"costcenter", "x_costcenter"}},
	{"tags", "tags", []string{"tags"}},
}

var sqlTypes = map[string]string{"text": "VARCHAR", "lower": "VARCHAR", "num": "DOUBLE", "date": "DATE", "tags": "JSON"}

// costColumnsDDL lists the costs table's columns, for creating it empty.
func costColumnsDDL() string {
	cols := []string{"scope VARCHAR", "metric VARCHAR", "period VARCHAR"}
	for _, c := range costColumns {
		cols = append(cols, c.name+" "+sqlTypes[c.kind])
	}
	cols = append(cols, "resource_name VARCHAR", "resource_type VARCHAR")
	return strings.Join(cols, ", ")
}

var (
	periodRE = regexp.MustCompile(`^\d{4}-\d{2}$`)
	metricRE = regexp.MustCompile(`^[A-Za-z]+$`)
)

var unsafeRE = regexp.MustCompile(`[^A-Za-z0-9_-]+`)

// ScopeKey names a cost scope, such as a billing account or subscription, in file
// paths: readable, and unique because it ends in a hash of the whole scope.
func ScopeKey(scope string) string {
	scope = strings.ToLower(strings.TrimRight(scope, "/"))
	sum := sha256.Sum256([]byte(scope))
	tail := scope[strings.LastIndex(scope, "/")+1:]
	tail = strings.Trim(unsafeRE.ReplaceAllString(tail, "_"), "_")
	if len(tail) > 40 {
		tail = tail[:40]
	}
	return tail + "-" + hex.EncodeToString(sum[:4])
}

// costDir is the folder holding one month's costs for one scope.
func (s *Store) costDir(scopeKey, metric, period string) string {
	return filepath.Join(s.dataDir, "costs", "scope="+scopeKey, "metric="+metric, "period="+period)
}

// PruneCostScopes deletes the cost files of every scope not in keep, so that a scope
// that is no longer wanted stops counting. Call RebuildCosts afterwards.
func (s *Store) PruneCostScopes(keep []string) error {
	want := map[string]bool{}
	for _, k := range keep {
		want["scope="+k] = true
	}
	dirs, err := filepath.Glob(filepath.Join(s.dataDir, "costs", "scope=*"))
	if err != nil {
		return err
	}
	for _, d := range dirs {
		if !want[filepath.Base(d)] {
			if err := os.RemoveAll(d); err != nil {
				return err
			}
		}
	}
	return nil
}

// CostDownloadDir is a fresh, empty directory to download a period's files into.
func (s *Store) CostDownloadDir(scopeKey, metric, period string) (string, error) {
	dir := filepath.Join(s.dataDir, "downloads", scopeKey, metric, period)
	if err := os.RemoveAll(dir); err != nil {
		return "", err
	}
	return dir, os.MkdirAll(dir, 0o755)
}

// ImportCostFiles replaces what is kept for one scope, metric and month with the given
// files: CSV (optionally gzipped) or Parquet, as a cost details report or a Cost
// Management export produces them. Every column is kept, as text. scopeKey comes from
// ScopeKey. Call RebuildCosts afterwards. It returns the number of rows.
func (s *Store) ImportCostFiles(ctx context.Context, scopeKey, metric, period string, files []string) (int64, error) {
	if unsafeRE.MatchString(scopeKey) || scopeKey == "" {
		return 0, fmt.Errorf("scope key %q: use ScopeKey", scopeKey)
	}
	if !metricRE.MatchString(metric) {
		return 0, fmt.Errorf("metric %q: want a name such as ActualCost", metric)
	}
	if !periodRE.MatchString(period) {
		return 0, fmt.Errorf("period %q: want YYYY-MM", period)
	}
	dir := s.costDir(scopeKey, metric, period)
	if len(files) == 0 {
		return 0, os.RemoveAll(dir)
	}
	var csvs, parquets []string
	for _, f := range files {
		abs, err := filepath.Abs(f)
		if err != nil {
			return 0, err
		}
		if strings.HasSuffix(strings.ToLower(f), ".parquet") {
			parquets = append(parquets, lit(abs))
		} else {
			csvs = append(csvs, lit(abs))
		}
	}
	var parts []string
	if len(csvs) > 0 {
		parts = append(parts, fmt.Sprintf(
			"SELECT * FROM read_csv([%s], header=true, all_varchar=true, union_by_name=true, null_padding=true)",
			strings.Join(csvs, ", ")))
	}
	if len(parquets) > 0 {
		parts = append(parts, fmt.Sprintf(
			"SELECT CAST(COLUMNS(*) AS VARCHAR) FROM read_parquet([%s], union_by_name=true)",
			strings.Join(parquets, ", ")))
	}
	src := strings.Join(parts, " UNION ALL BY NAME ")

	tmp := dir + ".tmp"
	if err := os.RemoveAll(tmp); err != nil {
		return 0, err
	}
	if err := os.MkdirAll(tmp, 0o755); err != nil {
		return 0, err
	}
	out := filepath.Join(tmp, "part-0.parquet")
	if _, err := s.db.ExecContext(ctx, fmt.Sprintf(
		"COPY (%s) TO %s (FORMAT parquet, COMPRESSION zstd)", src, lit(out))); err != nil {
		os.RemoveAll(tmp)
		return 0, fmt.Errorf("convert %s %s: %w", metric, period, err)
	}
	var rows int64
	if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM read_parquet("+lit(out)+")").Scan(&rows); err != nil {
		return 0, err
	}
	if err := os.RemoveAll(dir); err != nil {
		return 0, err
	}
	return rows, os.Rename(tmp, dir)
}

// RebuildCosts recreates the costs table from every period kept, mapping each file's
// columns onto the common ones. It returns the number of rows.
func (s *Store) RebuildCosts(ctx context.Context) (int64, error) {
	glob := filepath.Join(s.dataDir, "costs", "*", "*", "*", "*.parquet")
	matches, err := filepath.Glob(glob)
	if err != nil {
		return 0, err
	}
	if len(matches) == 0 {
		_, err := s.db.ExecContext(ctx, "CREATE OR REPLACE TABLE costs ("+costColumnsDDL()+")")
		return 0, err
	}
	src := fmt.Sprintf("read_parquet(%s, union_by_name=true, hive_partitioning=true, "+
		"hive_types={'scope': VARCHAR, 'metric': VARCHAR, 'period': VARCHAR})", lit(glob))

	rows, err := s.db.QueryContext(ctx, "SELECT column_name FROM (DESCRIBE SELECT * FROM "+src+")")
	if err != nil {
		return 0, fmt.Errorf("read cost columns: %w", err)
	}
	present := map[string][]string{} // lower-case name -> names as spelled in the files
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return 0, err
		}
		key := strings.ToLower(strings.TrimPrefix(name, "\ufeff"))
		present[key] = append(present[key], name)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	sel := []string{"scope", "metric", "period"}
	for _, c := range costColumns {
		sel = append(sel, costExpr(c, present)+" AS "+c.name)
	}
	query := fmt.Sprintf(`CREATE OR REPLACE TABLE costs AS
SELECT *,
    nullif(regexp_extract(resource_id, '[^/]+$'), '') AS resource_name,
    %s AS resource_type
FROM (SELECT %s FROM %s)`, resourceTypeExpr("resource_id"), strings.Join(sel, ",\n    "), src)
	if _, err := s.db.ExecContext(ctx, query); err != nil {
		return 0, fmt.Errorf("rebuild costs: %w", err)
	}
	var n int64
	err = s.db.QueryRowContext(ctx, "SELECT count(*) FROM costs").Scan(&n)
	return n, err
}

// costExpr builds the expression for one common column from the file columns present.
func costExpr(c costColumn, present map[string][]string) string {
	var cols []string
	for _, n := range c.names {
		for _, actual := range present[n] {
			cols = append(cols, ident(actual))
		}
	}
	if len(cols) == 0 {
		return "NULL::" + sqlTypes[c.kind]
	}
	each := func(f func(string) string) string {
		parts := make([]string, len(cols))
		for i, col := range cols {
			parts[i] = f(col)
		}
		if len(parts) == 1 {
			return parts[0]
		}
		return "coalesce(" + strings.Join(parts, ", ") + ")"
	}
	text := each(func(col string) string { return "nullif(trim(" + col + "), '')" })
	switch c.kind {
	case "lower":
		return "lower(" + text + ")"
	case "num":
		return each(func(col string) string { return "TRY_CAST(" + col + " AS DOUBLE)" })
	case "date":
		// EA files write dates as MM/DD/YYYY; MCA and FOCUS use ISO 8601.
		return each(func(col string) string {
			return "coalesce(try_strptime(" + col + ", '%m/%d/%Y')::DATE, TRY_CAST(left(" + col + ", 10) AS DATE))"
		})
	case "tags":
		// Older EA files write tags without the outer braces.
		return fmt.Sprintf(`CASE WHEN %[1]s IS NULL THEN NULL
        WHEN json_valid(%[1]s) THEN (%[1]s)::JSON
        WHEN json_valid('{' || %[1]s || '}') THEN ('{' || %[1]s || '}')::JSON END`, text)
	}
	return text
}

// resourceTypeExpr derives a resource's full type from its id:
// .../providers/Microsoft.Sql/servers/s1/databases/d1 is microsoft.sql/servers/databases.
func resourceTypeExpr(id string) string {
	return fmt.Sprintf(`nullif(lower(
        regexp_extract(%[1]s, '/providers/([^/]+)/', 1) || '/' ||
        rtrim(regexp_replace(regexp_extract(%[1]s, '/providers/[^/]+/(.+)$', 1), '([^/]+)/[^/]+(/|$)', '\1/', 'g'), '/')
    ), '/')`, id)
}
