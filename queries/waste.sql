-- Resources that are probably paid for and unused, most expensive first.
SELECT finding, subscription_name, resource_group, name, detail, round(cost_30d, 2) AS cost_30d
FROM waste_with_cost;
