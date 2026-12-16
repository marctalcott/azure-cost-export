-- The 50 resources that cost the most in the last 30 days.
SELECT name, type, subscription_name, resource_group, sku_name, round(cost_30d, 2) AS cost_30d, currency
FROM resource_overview
WHERE cost_30d IS NOT NULL
ORDER BY cost_30d DESC
LIMIT 50;
