package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// Table is a query result ready to send as JSON.
type Table struct {
	Columns []string `json:"columns"`
	Rows    [][]any  `json:"rows"`
}

// SetSelectedSubscriptions records which subscriptions the app reports on.
func (s *Store) SetSelectedSubscriptions(ctx context.Context, ids []string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "DELETE FROM selected_subscriptions"); err != nil {
			return err
		}
		for _, id := range ids {
			if _, err := tx.ExecContext(ctx, "INSERT INTO selected_subscriptions VALUES (lower(?))", id); err != nil {
				return err
			}
		}
		return nil
	})
}

// subFilter limits a report to subs, or to the selected subscriptions when subs is
// empty, or to everything when none are selected either.
func subFilter(subs []string) string {
	if len(subs) == 0 {
		return `(subscription_id IN (SELECT subscription_id FROM selected_subscriptions)
            OR NOT EXISTS (SELECT 1 FROM selected_subscriptions))`
	}
	q := make([]string, len(subs))
	for i, s := range subs {
		q[i] = lit(strings.ToLower(s))
	}
	return "subscription_id IN (" + strings.Join(q, ", ") + ")"
}

// query runs a query, with {filter} replaced by the subscription filter.
func (s *Store) query(ctx context.Context, q string, subs []string) (Table, error) {
	q = strings.ReplaceAll(q, "{filter}", subFilter(subs))
	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return Table{}, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return Table{}, err
	}
	t := Table{Columns: cols, Rows: [][]any{}}
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return Table{}, err
		}
		for i, v := range vals {
			switch x := v.(type) {
			case time.Time:
				vals[i] = x.Format(time.DateOnly)
			case []byte:
				vals[i] = string(x)
			}
		}
		t.Rows = append(t.Rows, vals)
	}
	return t, rows.Err()
}

// Reports names every report the app can show. Each returns tables by name.
var Reports = map[string]func(*Store, context.Context, []string) (map[string]Table, error){
	"overview":    (*Store).overviewReport,
	"rightsizing": single(rightsizingSQL),
	"idle":        single(idleSQL),
	"commitments": (*Store).commitmentsReport,
	"advisor":     single(advisorSQL),
}

// Report runs a named report for the given subscriptions (all selected when empty).
func (s *Store) Report(ctx context.Context, name string, subs []string) (map[string]Table, error) {
	f, ok := Reports[name]
	if !ok {
		return nil, fmt.Errorf("no report %q", name)
	}
	return f(s, ctx, subs)
}

// single makes a report from one query, returning its result as a table named "rows". It
// returns a function, to go in the Reports list above.
func single(q string) func(*Store, context.Context, []string) (map[string]Table, error) {
	return func(s *Store, ctx context.Context, subs []string) (map[string]Table, error) {
		t, err := s.query(ctx, q, subs)
		if err != nil {
			return nil, err
		}
		return map[string]Table{"rows": t}, nil
	}
}

// many runs several named queries and returns one table for each.
func (s *Store) many(ctx context.Context, subs []string, queries map[string]string) (map[string]Table, error) {
	out := map[string]Table{}
	for name, q := range queries {
		t, err := s.query(ctx, q, subs)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		out[name] = t
	}
	return out, nil
}

// actual is the actual cost rows in the filter, with the last day loaded.
const actual = `c AS (SELECT * FROM costs WHERE metric = 'ActualCost' AND {filter}),
last AS (SELECT max(date) AS d, min(date) AS first FROM c)`

// commitmentMonthly is what the best commitment recommendation per subscription would
// save a month. Alternatives for the same spend are not added up.
const commitmentMonthly = `SELECT coalesce(sum(best), 0) / 12 FROM (
    SELECT subscription_id, max(annual_savings) AS best FROM commitment_recommendations
    WHERE {filter} GROUP BY subscription_id)`

// overviewReport gathers the Overview page: totals, spend by month, service and
// subscription, the biggest changes, and savings found.
func (s *Store) overviewReport(ctx context.Context, subs []string) (map[string]Table, error) {
	return s.many(ctx, subs, map[string]string{
		"kpis": `WITH ` + actual + `
SELECT
    (SELECT sum(cost) FROM c, last WHERE c.date > last.d - INTERVAL 30 DAY) AS cost_30d,
    (SELECT CASE WHEN min(last.first) <= max(last.d) - INTERVAL 59 DAY THEN sum(cost) END
       FROM c, last WHERE c.date > last.d - INTERVAL 60 DAY AND c.date <= last.d - INTERVAL 30 DAY) AS prev_30d,
    (SELECT any_value(currency) FROM c) AS currency,
    (SELECT d FROM last) AS data_through,
    (SELECT first FROM last) AS data_from,
    (SELECT count(DISTINCT subscription_id) FROM c) AS subscriptions,
    (SELECT count(*) FROM resources WHERE {filter}) AS resources`,

		"monthly": `WITH ` + actual + `
SELECT period, sum(cost) AS cost,
       period = strftime(any_value(last.d), '%Y-%m') AND any_value(last.d) < last_day(any_value(last.d)) AS partial
FROM c, last GROUP BY period ORDER BY period`,

		"by_service": `WITH ` + actual + `,
s AS (SELECT coalesce(meter_category, 'Other') AS service, sum(cost) AS cost
      FROM c, last WHERE c.date > last.d - INTERVAL 30 DAY GROUP BY 1),
r AS (SELECT *, row_number() OVER (ORDER BY cost DESC) AS n FROM s)
SELECT CASE WHEN n <= 8 THEN service ELSE 'Everything else' END AS service, sum(cost) AS cost
FROM r GROUP BY 1 ORDER BY max(CASE WHEN n <= 8 THEN 0 ELSE 1 END), cost DESC`,

		"by_subscription": `WITH ` + actual + `
SELECT coalesce(any_value(s.name), any_value(c.subscription_name), c.subscription_id) AS subscription,
       c.subscription_id, sum(c.cost) AS cost
FROM c CROSS JOIN last LEFT JOIN subscriptions s USING (subscription_id)
WHERE c.date > last.d - INTERVAL 30 DAY
GROUP BY c.subscription_id ORDER BY cost DESC LIMIT 15`,

		"movers": `WITH ` + actual + `,
p AS (
    SELECT resource_id, any_value(resource_name) AS name, any_value(resource_type) AS type,
           any_value(subscription_name) AS subscription,
           sum(cost) FILTER (WHERE c.date > last.d - INTERVAL 30 DAY) AS latest,
           sum(cost) FILTER (WHERE c.date <= last.d - INTERVAL 30 DAY AND c.date > last.d - INTERVAL 60 DAY) AS previous
    FROM c, last WHERE resource_id IS NOT NULL GROUP BY resource_id
)
SELECT name, type, subscription, coalesce(previous, 0) AS previous, coalesce(latest, 0) AS latest,
       coalesce(latest, 0) - coalesce(previous, 0) AS change
FROM p WHERE (SELECT first FROM last) <= (SELECT d FROM last) - INTERVAL 59 DAY
ORDER BY abs(coalesce(latest, 0) - coalesce(previous, 0)) DESC LIMIT 10`,

		"savings": `SELECT 'Idle and orphaned resources' AS category,
       (SELECT coalesce(sum(cost_30d), 0) FROM waste_with_cost WHERE {filter}) AS monthly,
       (SELECT count(*) FROM waste_with_cost WHERE {filter}) AS items, 'idle' AS report
UNION ALL
SELECT 'Rightsizing', (SELECT coalesce(sum(est_monthly_savings), 0) FROM rightsizing_candidates WHERE {filter}),
       (SELECT count(*) FROM rightsizing_candidates WHERE {filter}), 'rightsizing'
UNION ALL
SELECT 'Reservations and savings plans', (` + commitmentMonthly + `),
       (SELECT count(*) FROM commitment_recommendations WHERE {filter}), 'commitments'`,
	})
}

const rightsizingSQL = `SELECT name, type, subscription_name, resource_group, location, sku_name,
       cpu_avg, cpu_peak, memory_avg, memory_peak, ru_peak, points AS metric_points,
       confidence, recommendation, caveat, cost_30d, est_monthly_savings, currency, resource_id
FROM rightsizing_candidates
WHERE {filter}
ORDER BY est_monthly_savings DESC`

const idleSQL = `SELECT finding, name, type, subscription_name, resource_group, detail, cost_30d, currency, resource_id
FROM waste_with_cost
WHERE {filter}
ORDER BY cost_30d DESC NULLS LAST, finding, name`

// advisorSQL adds the details that tell apart Advisor's alternatives for the same spend:
// the term, the lookback period, the benefit scope and what to buy. Advisor spells some
// of these keys with a capital letter, so both spellings are read.
const advisorSQL = `WITH x AS (
    SELECT a.*, json_extract(a.properties, '$.extendedProperties') AS ep FROM advisor_cost a
)
SELECT a.impact, a.impacted_type, a.impacted_name, a.problem, a.solution,
       a.annual_savings, a.savings_currency, s.name AS subscription_name, a.resource_group,
       CASE coalesce(json_extract_string(ep, '$.term'), json_extract_string(ep, '$.Term'))
            WHEN 'P1Y' THEN '1 year' WHEN 'P3Y' THEN '3 years'
            ELSE coalesce(json_extract_string(ep, '$.term'), json_extract_string(ep, '$.Term')) END AS term,
       TRY_CAST(regexp_extract(coalesce(json_extract_string(ep, '$.lookbackPeriod'),
            json_extract_string(ep, '$.LookbackPeriod')), '(\d+)', 1) AS INTEGER) AS lookback_days,
       coalesce(json_extract_string(ep, '$.scope'), json_extract_string(ep, '$.Scope')) AS benefit_scope,
       coalesce(json_extract_string(ep, '$.displaySKU'), json_extract_string(ep, '$.vmSize'),
            json_extract_string(ep, '$.sku'), json_extract_string(ep, '$.targetSku')) AS sku,
       coalesce(json_extract_string(ep, '$.region'), json_extract_string(ep, '$.location')) AS region,
       a.last_updated, a.resource_id
FROM x a LEFT JOIN subscriptions s USING (subscription_id)
WHERE {filter}
ORDER BY a.annual_savings DESC NULLS LAST, CASE a.impact WHEN 'High' THEN 1 WHEN 'Medium' THEN 2 ELSE 3 END`

// eligible are the meter categories reservations or savings plans can cover. Approximate:
// coverage within a category varies by SKU.
const eligible = `('Virtual Machines', 'SQL Database', 'SQL Managed Instance', 'Azure Cosmos DB',
    'Azure App Service', 'Redis Cache', 'Azure Cache for Redis', 'Azure Database for PostgreSQL',
    'Azure Database for MySQL', 'Azure Synapse Analytics', 'Azure Data Explorer', 'Azure Dedicated Host',
    'Container Instances', 'Azure Container Apps', 'Functions', 'Azure Databricks')`

// commitmentsReport gathers the Reservations and savings plans page: what Advisor
// suggests, how much usage is already covered, and what runs all the time at full price.
func (s *Store) commitmentsReport(ctx context.Context, subs []string) (map[string]Table, error) {
	return s.many(ctx, subs, map[string]string{
		"recommendations": `SELECT kind, term, sku, reserved_resource_type, region, quantity, hourly_commitment,
       benefit_scope, lookback_days, annual_savings, annual_savings / 12 AS monthly_savings,
       savings_currency, subscription_name, problem
FROM commitment_recommendations WHERE {filter}
ORDER BY annual_savings DESC NULLS LAST`,

		// Coverage is measured at pay-as-you-go prices, because in actual cost the usage
		// a reservation covers costs nothing (the purchase is a separate charge).
		"coverage": `WITH ` + actual + `,
u AS (
    SELECT meter_category,
           coalesce(payg_cost, cost) AS payg,
           CASE WHEN pricing_model ILIKE 'reservation' THEN 'reservation'
                WHEN pricing_model ILIKE 'savingsplan' THEN 'savings_plan'
                WHEN pricing_model ILIKE 'spot' THEN 'spot'
                ELSE 'on_demand' END AS model
    FROM c, last
    WHERE c.date > last.d - INTERVAL 30 DAY
      AND coalesce(charge_type, 'Usage') = 'Usage'
      AND meter_category IN ` + eligible + `
)
SELECT meter_category AS service,
       sum(payg) FILTER (WHERE model = 'on_demand') AS on_demand,
       sum(payg) FILTER (WHERE model = 'reservation') AS reservation,
       sum(payg) FILTER (WHERE model = 'savings_plan') AS savings_plan,
       sum(payg) FILTER (WHERE model = 'spot') AS spot,
       sum(payg) AS total,
       (coalesce(sum(payg) FILTER (WHERE model IN ('reservation', 'savings_plan')), 0)) / nullif(sum(payg), 0) AS covered
FROM u GROUP BY meter_category ORDER BY total DESC`,

		// Resources billed at on-demand rates on nearly every day: steady usage that a
		// commitment would cover in full.
		"always_on": `WITH ` + actual + `,
d AS (
    SELECT resource_id, any_value(resource_name) AS name, meter_category, meter_name,
           any_value(location) AS location, any_value(subscription_name) AS subscription_name,
           count(DISTINCT c.date) AS days, sum(cost) AS cost_30d, any_value(currency) AS currency
    FROM c, last
    WHERE c.date > last.d - INTERVAL 30 DAY
      AND coalesce(pricing_model, 'OnDemand') ILIKE 'ondemand'
      AND coalesce(charge_type, 'Usage') = 'Usage'
      AND cost > 0
      AND meter_category IN ` + eligible + `
    GROUP BY resource_id, meter_category, meter_name
)
SELECT name, meter_category AS service, meter_name AS meter, location, subscription_name, days, cost_30d, currency, resource_id
FROM d, last WHERE days >= least(28, date_diff('day', last.first, last.d) + 1 - 2)
ORDER BY cost_30d DESC LIMIT 200`,

		"summary": `SELECT (` + commitmentMonthly + `) AS best_monthly_savings`,
	})
}
